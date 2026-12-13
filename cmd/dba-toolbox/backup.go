package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var safeComponent = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func (c *cli) backup(db connection, alias, bucket, prefix string) error {
	var err error
	alias, bucket, prefix, err = c.backupLocation(alias, bucket, prefix)
	if err != nil {
		return err
	}
	fmt.Printf("Back up %s to %s/%s/%s\n", db.label(), alias, bucket, prefix)
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}
	date := time.Now().UTC().Format("20060102T150405Z")
	dir, err := os.MkdirTemp(c.workspace, "backup-"+date+"-")
	if err != nil {
		return err
	}
	file := filepath.Join(dir, "database.dump")
	destination := path.Join(alias, bucket, prefix, db.operator, db.namespace, db.cluster, filepath.Base(dir)+".dump")
	if _, err := run(c.ctx, db.env(), nil, "pg_dump", "--no-password", "--format=custom", "--file="+file); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	defer func() { fmt.Printf("Local backup workspace: %s\n", dir) }()
	if _, err := run(c.ctx, nil, nil, "pg_restore", "--list", file); err != nil {
		return err
	}
	archive, err := os.Open(file)
	if err != nil {
		return err
	}
	digest := sha256.New()
	_, copyErr := io.Copy(digest, archive)
	err = archive.Close()
	if copyErr != nil {
		return copyErr
	}
	if err != nil {
		return err
	}
	sum := digest.Sum(nil)
	checksum := file + ".sha256"
	if err := os.WriteFile(checksum, []byte(fmt.Sprintf("%x  %s\n", sum, path.Base(destination))), 0600); err != nil {
		return err
	}
	if _, err := run(c.ctx, nil, nil, "mc", "cp", file, destination); err != nil {
		return err
	}
	remote := sha256.New()
	cmd := exec.CommandContext(c.ctx, "mc", "cat", destination)
	cmd.Stdout, cmd.Stderr = remote, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("verify uploaded backup: %w", err)
	}
	if !bytes.Equal(remote.Sum(nil), sum) {
		return fmt.Errorf("uploaded backup has a different checksum: %s", destination)
	}
	if _, err := run(c.ctx, nil, nil, "mc", "cp", checksum, destination+".sha256"); err != nil {
		return err
	}
	fmt.Printf("Verified backup %s (SHA256 %x)\n", destination, sum)
	return nil
}

type backupObject struct {
	Object       string
	LastModified string
	Size         int64
}

type mcListEntry struct {
	Key          string `json:"key"`
	LastModified string `json:"lastModified"`
	Size         int64  `json:"size"`
	Type         string `json:"type"`
	Status       string `json:"status"`
}

func bucketMappings() (map[string]string, error) {
	mappings := make(map[string]string)
	mappingFile := defaultValue(os.Getenv("S3_BUCKETS_FILE"), filepath.Join(os.Getenv("HOME"), ".s3-buckets"))
	data, err := os.ReadFile(mappingFile)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if ok && name != "" && value != "" {
			mappings[name] = value
		}
	}
	return mappings, nil
}

func (c *cli) backupLocation(alias, bucket, prefix string) (string, string, string, error) {
	mappings, err := bucketMappings()
	if err != nil {
		return "", "", "", err
	}
	if alias == "" {
		names := make([]string, 0, len(mappings))
		for name := range mappings {
			names = append(names, name)
		}
		sort.Strings(names)
		alias, err = c.pick("MinIO alias", names)
		if err != nil {
			return "", "", "", err
		}
	}
	bucket = defaultValue(bucket, mappings[alias])
	if !safeComponent.MatchString(alias) || !safeComponent.MatchString(bucket) {
		return "", "", "", fmt.Errorf("select a configured MinIO alias and bucket, or specify --alias and --bucket")
	}
	for component := range strings.SplitSeq(prefix, "/") {
		if !safeComponent.MatchString(component) {
			return "", "", "", fmt.Errorf("invalid backup object prefix %q", prefix)
		}
	}
	return alias, bucket, prefix, nil
}

func (c *cli) backups(alias, bucket, prefix string) ([]backupObject, error) {
	alias, bucket, prefix, err := c.backupLocation(alias, bucket, prefix)
	if err != nil {
		return nil, err
	}
	location := path.Join(alias, bucket, prefix)
	out, err := run(c.ctx, nil, nil, "mc", "ls", "--recursive", "--json", location)
	if err != nil {
		return nil, fmt.Errorf("list S3 backups under %s: %w", location, err)
	}
	var backups []backupObject
	for _, line := range bytes.Split(out, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var item mcListEntry
		if err := json.Unmarshal(line, &item); err != nil {
			return nil, fmt.Errorf("parse MinIO listing: %w", err)
		}
		if item.Status != "" && item.Status != "success" {
			return nil, fmt.Errorf("MinIO could not list %s: %s", location, item.Status)
		}
		if item.Type != "file" || !strings.HasSuffix(item.Key, ".dump") {
			continue
		}
		key := strings.TrimLeft(path.Clean(item.Key), "/")
		if strings.HasPrefix(key, bucket+"/") {
			key = strings.TrimPrefix(key, bucket+"/")
		}
		if key != prefix && !strings.HasPrefix(key, strings.TrimSuffix(prefix, "/")+"/") {
			key = path.Join(prefix, key)
		}
		backups = append(backups, backupObject{
			Object: path.Join(alias, bucket, key), LastModified: item.LastModified, Size: item.Size,
		})
	}
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].LastModified == backups[j].LastModified {
			return backups[i].Object > backups[j].Object
		}
		return backups[i].LastModified > backups[j].LastModified
	})
	return backups, nil
}

func humanBytes(size int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	value := float64(size)
	unit := 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d %s", size, units[unit])
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

func (c *cli) listBackups(alias, bucket, prefix string) error {
	backups, err := c.backups(alias, bucket, prefix)
	if err != nil {
		return err
	}
	if len(backups) == 0 {
		fmt.Println("No logical dump backups found.")
		return nil
	}
	fmt.Printf("S3 backups (%d)\n", len(backups))
	for _, item := range backups {
		fmt.Printf("%s\t%s\t%s\n", item.LastModified, humanBytes(item.Size), item.Object)
	}
	return nil
}

func (c *cli) pickBackupObject(alias, bucket, prefix string) (string, error) {
	backups, err := c.backups(alias, bucket, prefix)
	if err != nil {
		return "", err
	}
	choices := make([]string, len(backups))
	objects := make(map[string]string, len(backups))
	for i, item := range backups {
		choice := fmt.Sprintf("%s  (%s, %s)", item.Object, humanBytes(item.Size), item.LastModified)
		choices[i] = choice
		objects[choice] = item.Object
	}
	choice, err := c.pick("Backup to restore", choices)
	if err != nil {
		return "", err
	}
	return objects[choice], nil
}

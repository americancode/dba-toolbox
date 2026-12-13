package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type cli struct {
	ctx                           context.Context
	input                         *bufio.Reader
	interactive                   bool
	apply                         bool
	namespace, workspace, sslmode string
	kubeconfig                    string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	info, _ := os.Stdin.Stat()
	nullInput, _ := os.Stat(os.DevNull)
	interactive := info != nil && info.Mode()&os.ModeCharDevice != 0 &&
		(nullInput == nil || !os.SameFile(info, nullInput))
	c := cli{ctx: ctx, input: bufio.NewReader(os.Stdin), interactive: interactive}
	if err := c.run(filepath.Base(os.Args[0]), os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "dba-toolbox:", err)
		os.Exit(1)
	}
}

func (c *cli) run(name string, args []string) error {
	directions := map[string][2]string{
		"crunchy_to_cnpg": {"crunchy", "cnpg"}, "cnpg_to_cnpg": {"cnpg", "cnpg"},
		"crunchy_to_crunchy": {"crunchy", "crunchy"}, "cnpg_to_crunchy": {"cnpg", "crunchy"},
	}
	if name == "dba-toolbox" {
		if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
			fmt.Println("Usage: dba-toolbox <crunchy_to_cnpg|cnpg_to_cnpg|crunchy_to_crunchy|cnpg_to_crunchy|migrate_schema|deleting_role|backup|list_backups|restore_backup|migration_preflight|migration_verify|database_inventory|database_health|drop_database|pitr_restore> [options]")
			return nil
		}
		name, args = args[0], args[1:]
	}
	direction, migrate := directions[name]
	known := map[string]bool{"backup": true, "list_backups": true, "migrate_schema": true, "deleting_role": true, "restore_backup": true, "migration_preflight": true, "migration_verify": true, "database_inventory": true, "database_health": true, "drop_database": true, "pitr_restore": true}
	if !migrate && !known[name] {
		return fmt.Errorf("unknown command %q", name)
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.BoolVar(&c.apply, "apply", false, "execute the displayed plan")
	flags.StringVar(&c.namespace, "namespace", defaultValue(os.Getenv("POD_NAMESPACE"), "default"), "default Kubernetes namespace")
	flags.StringVar(&c.workspace, "work-dir", defaultValue(os.Getenv("DBA_WORK_DIR"), "/work"), "local directory for dumps")
	flags.StringVar(&c.sslmode, "sslmode", "require", "PostgreSQL TLS mode (require, verify-ca, or verify-full)")
	source := selectorFlags(flags, "source-")
	source.operator = direction[0]
	var target *selection
	var sourceSchema, targetSchema, tables, owner, extensions, alias, bucket, prefix, role string
	var backupObject, databaseName, restoreCluster, restoreNamespace, restoreTime, repo string
	var testRestore, terminateSessions bool
	var err error
	switch {
	case migrate, name == "migration_preflight", name == "migration_verify":
		target = selectorFlags(flags, "target-")
		if migrate {
			target.operator = direction[1]
		}
		flags.StringVar(&sourceSchema, "source-schema", "", "schema to rename during a full database migration")
		flags.StringVar(&targetSchema, "target-schema", "", "new schema name; requires --source-schema")
		flags.StringVar(&extensions, "extensions", "", "for schema remapping, all non-plpgsql source extensions installed at matching versions on target")
	case name == "migrate_schema":
		target = selectorFlags(flags, "target-")
		flags.StringVar(&sourceSchema, "source-schema", "", "schema containing the tables")
		flags.StringVar(&targetSchema, "target-schema", "", "destination schema")
		flags.StringVar(&tables, "tables", "", "comma-separated table names")
		flags.StringVar(&extensions, "extensions", "", "comma-separated extension dependencies already installed on target")
	case name == "backup", name == "list_backups":
		flags.StringVar(&alias, "alias", "", "configured MinIO alias")
		flags.StringVar(&bucket, "bucket", "", "bucket override")
		flags.StringVar(&prefix, "prefix", "postgres", "object prefix")
	case name == "deleting_role":
		flags.StringVar(&role, "role", "", "role to remove")
	case name == "restore_backup":
		target = selectorFlags(flags, "target-")
		flags.StringVar(&alias, "alias", "", "configured MinIO alias for interactive backup selection")
		flags.StringVar(&bucket, "bucket", "", "bucket filter for interactive backup selection")
		flags.StringVar(&prefix, "prefix", "postgres", "object prefix for interactive backup selection")
		flags.StringVar(&backupObject, "backup-object", "", "MinIO alias/bucket/object.dump (omit for interactive selection)")
		flags.StringVar(&databaseName, "database-name", "", "new database name to restore into")
		flags.BoolVar(&testRestore, "test-restore", false, "restore to a temporary database and drop it after validation")
	case name == "drop_database":
		flags.StringVar(&databaseName, "database-name", "", "database to drop")
		flags.BoolVar(&terminateSessions, "terminate-sessions", false, "terminate connected sessions before dropping")
	case name == "pitr_restore":
		flags.StringVar(&restoreCluster, "restore-cluster", "", "new cluster name for the recovery")
		flags.StringVar(&restoreNamespace, "restore-namespace", "", "namespace for the new cluster (defaults to source namespace)")
		flags.StringVar(&restoreTime, "target-time", "", "RFC3339 recovery timestamp")
		flags.StringVar(&repo, "repo", "repo1", "Crunchy pgBackRest repository")
	}
	if migrate || name == "deleting_role" || name == "migration_verify" {
		flags.StringVar(&owner, "owner", "", "destination owner or successor role")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %v", flags.Args())
	}
	if migrate && (source.operator != direction[0] || target.operator != direction[1]) {
		return fmt.Errorf("%s requires a %s source and a %s destination", name, direction[0], direction[1])
	}
	switch c.sslmode {
	case "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("invalid TLS mode %q", c.sslmode)
	}
	if err := c.configureKubernetes(); err != nil {
		return err
	}
	if c.kubeconfig != "" {
		defer os.Remove(c.kubeconfig)
	}
	if name == "pitr_restore" {
		if restoreCluster == "" {
			restoreCluster, err = c.ask("New recovery cluster name")
			if err != nil {
				return err
			}
		}
		if restoreTime == "" {
			restoreTime, err = c.ask("Recovery target time (RFC3339)")
			if err != nil {
				return err
			}
		}
		return c.pitrRestore(*source, restoreCluster, restoreNamespace, restoreTime, repo)
	}
	if name == "list_backups" {
		return c.listBackups(alias, bucket, prefix)
	}
	if name == "restore_backup" {
		source = target
	}
	src, err := c.connect(*source)
	if err != nil {
		return err
	}
	defer src.close()
	switch {
	case migrate:
		dst, err := c.connect(*target)
		if err != nil {
			return err
		}
		defer dst.close()
		return c.migrate(src, dst, sourceSchema, targetSchema, owner, split(extensions))
	case name == "migrate_schema":
		if *target != (selection{}) {
			if tables != "" || sourceSchema == "" || targetSchema == "" {
				return fmt.Errorf("cross-database schema migration requires --source-schema and --target-schema and moves the whole schema")
			}
			dst, err := c.connect(*target)
			if err != nil {
				return err
			}
			defer dst.close()
			return c.migrate(src, dst, sourceSchema, targetSchema, owner, split(extensions))
		}
		return c.moveTables(src, sourceSchema, targetSchema, split(tables), owner)
	case name == "deleting_role":
		return c.deleteRole(src, role, owner)
	case name == "migration_preflight", name == "migration_verify":
		dst, err := c.connect(*target)
		if err != nil {
			return err
		}
		defer dst.close()
		if name == "migration_preflight" {
			return c.migrationPreflight(src, dst, sourceSchema, targetSchema)
		}
		return c.migrationVerify(src, dst, sourceSchema, targetSchema, owner)
	case name == "database_inventory":
		return c.databaseInventory(src)
	case name == "database_health":
		return c.databaseHealth(src)
	case name == "drop_database":
		return c.dropDatabase(src, databaseName, terminateSessions)
	case name == "restore_backup":
		if backupObject == "" {
			backupObject, err = c.pickBackupObject(alias, bucket, prefix)
			if err != nil {
				return err
			}
		}
		if databaseName == "" && !testRestore {
			databaseName, err = c.ask("New database name")
			if err != nil {
				return err
			}
		}
		return c.restoreBackup(src, backupObject, databaseName, testRestore)
	default:
		return c.backup(src, alias, bucket, prefix)
	}
}

func defaultValue(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func split(input string) []string {
	var values []string
	for value := range strings.SplitSeq(input, ",") {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func (c *cli) ask(label string) (string, error) {
	if !c.interactive {
		return "", fmt.Errorf("%s requires an explicit flag in non-interactive mode", label)
	}
	fmt.Fprintf(os.Stderr, "%s: ", label)
	line, err := c.input.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (c *cli) pick(label string, choices []string) (string, error) {
	if len(choices) == 0 {
		return "", fmt.Errorf("no choices available for %s", label)
	}
	if !c.interactive {
		return "", fmt.Errorf("%s requires an explicit flag in non-interactive mode", label)
	}
	for i, choice := range choices {
		fmt.Fprintf(os.Stderr, "  %d. %s\n", i+1, choice)
	}
	answer, err := c.ask(label)
	if err != nil {
		return "", err
	}
	index, err := strconv.Atoi(answer)
	if err != nil || index < 1 || index > len(choices) {
		return "", fmt.Errorf("invalid selection for %s", label)
	}
	return choices[index-1], nil
}

func (c *cli) confirm() (bool, error) {
	if c.apply {
		return true, nil
	}
	if !c.interactive {
		fmt.Println("Preview only. Use --apply to execute.")
		return false, nil
	}
	answer, err := c.ask("Type apply to execute")
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	return answer == "apply", err
}

func run(ctx context.Context, env []string, input io.Reader, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env, cmd.Stdin, cmd.Stderr = env, input, os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

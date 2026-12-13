package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const applicationSchemas = `SELECT nspname FROM pg_catalog.pg_namespace
WHERE nspname NOT LIKE 'pg\_%' AND nspname NOT LIKE 'cnpg\_%'
AND nspname NOT IN ('information_schema', 'pgbouncer', 'crunchy', 'crunchy_monitor', 'pgnodemx')
ORDER BY nspname`

func applicationSchemaPredicate(alias, schema string) string {
	if schema != "" {
		return alias + ".nspname=" + literal(schema)
	}
	return alias + `.nspname NOT LIKE 'pg\_%' AND ` + alias + `.nspname NOT LIKE 'cnpg\_%' AND ` + alias + `.nspname NOT IN ('information_schema','pgbouncer','crunchy','crunchy_monitor','pgnodemx')`
}

const applicationExtensionPredicate = `e.extname <> 'plpgsql' AND n.nspname NOT LIKE 'pg\_%'
AND n.nspname NOT LIKE 'cnpg\_%' AND n.nspname NOT IN
('information_schema','pgbouncer','crunchy','crunchy_monitor','pgnodemx')`

func protectedSchema(s string) bool {
	return s == "information_schema" || s == "pgbouncer" || s == "crunchy" ||
		s == "crunchy_monitor" || s == "pgnodemx" || strings.HasPrefix(s, "pg_") || strings.HasPrefix(s, "cnpg_")
}

func scalar(ctx context.Context, p connection, sql string) (string, error) {
	rows, err := p.rows(ctx, sql)
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("expected one result from %s", p.label())
	}
	return rows[0], nil
}

func available(ctx context.Context, p connection, sql string) (bool, error) {
	value, err := scalar(ctx, p, "SELECT EXISTS ("+sql+");")
	return value == "t", err
}

func (c *cli) migrate(src, dst connection, sourceSchema, targetSchema, owner string, extensions []string) error {
	if src.host == dst.host && src.port == dst.port && src.database == dst.database {
		return fmt.Errorf("source and target database are identical, use migrate_schema for an in-place table move")
	}
	if targetSchema != "" && sourceSchema == "" {
		return fmt.Errorf("--target-schema requires --source-schema")
	}
	if sourceSchema != "" && targetSchema == "" {
		return fmt.Errorf("schema-filtered database dumps can omit cross-schema dependencies; set --target-schema to rename that schema during a full database migration, or use migrate_schema for an in-database table move")
	}
	if protectedSchema(sourceSchema) || protectedSchema(targetSchema) {
		return fmt.Errorf("operator and PostgreSQL schemas are excluded from migration")
	}
	srcVersion, err := scalar(c.ctx, src, "SHOW server_version_num")
	if err != nil {
		return err
	}
	dstVersion, err := scalar(c.ctx, dst, "SHOW server_version_num")
	if err != nil {
		return err
	}
	sourceMajor, err := strconv.Atoi(srcVersion)
	if err != nil {
		return err
	}
	targetMajor, err := strconv.Atoi(dstVersion)
	if err != nil {
		return err
	}
	if sourceMajor/10000 > targetMajor/10000 {
		return fmt.Errorf("PostgreSQL downgrade from %s to %s is unsupported", srcVersion, dstVersion)
	}
	ready, err := scalar(c.ctx, dst, "SELECT NOT pg_catalog.pg_is_in_recovery() AND current_setting('transaction_read_only') = 'off'")
	if err != nil {
		return err
	}
	if ready != "t" {
		return fmt.Errorf("destination is read-only")
	}
	schemas, err := src.rows(c.ctx, applicationSchemas)
	if err != nil {
		return err
	}
	if sourceSchema != "" {
		found := false
		for _, schema := range schemas {
			found = found || schema == sourceSchema
		}
		if !found {
			return fmt.Errorf("application schema %q does not exist", sourceSchema)
		}
		if targetSchema == "" {
			schemas = []string{sourceSchema}
		}
	}
	if len(schemas) == 0 {
		return fmt.Errorf("source has no application schemas")
	}
	if owner == "" {
		owner = dst.user
	}
	if err := validateOwner(c.ctx, dst, owner); err != nil {
		return err
	}
	if targetSchema != "" && targetSchema != sourceSchema {
		exists, err := available(c.ctx, dst, "SELECT FROM pg_catalog.pg_namespace WHERE nspname="+literal(targetSchema))
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("target schema %q already exists; schema remapping requires a fresh schema name", targetSchema)
		}
	}
	extSQL, err := c.extensionPlan(src, dst, extensions, sourceSchema, targetSchema)
	if err != nil {
		return err
	}
	if err := c.migrationPreflight(src, dst, sourceSchema, targetSchema); err != nil {
		return fmt.Errorf("migration stopped during preflight: %w", err)
	}
	fmt.Printf("Migrate %s -> %s\nApplication schemas: %q\nDestination owner: %q\n", src.label(), dst.label(), schemas, owner)
	if targetSchema != "" {
		fmt.Printf("Map schema %q -> %q\n", sourceSchema, targetSchema)
	}
	fmt.Println("Destination privileges are managed on the target. Source roles, ACLs, and operator objects are excluded.")
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}

	dir, err := os.MkdirTemp(c.workspace, "migration-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "source.dump")
	// Database migration uses a complete logical dump. A selected schema is
	// renamed within that full dump so cross-schema dependencies are retained.
	if err := migrationDump(c.ctx, src, archive); err != nil {
		return err
	}

	if targetSchema != "" && targetSchema != sourceSchema {
		if err := c.remap(dst, dir, archive, sourceSchema, targetSchema, owner, extSQL); err != nil {
			return err
		}
	} else if err := restore(c.ctx, dst, dir, archive, owner); err != nil {
		return err
	}
	fmt.Println("Migration committed.")
	return nil
}

func validateOwner(ctx context.Context, p connection, owner string) error {
	exists, err := available(ctx, p, "SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = "+literal(owner))
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("role %q does not exist on %s", owner, p.label())
	}
	return nil
}

func (c *cli) extensionPlan(src, dst connection, names []string, from, to string) ([]string, error) {
	extensions, err := src.rows(c.ctx, "SELECT e.extname FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid=e.extnamespace WHERE "+applicationExtensionPredicate+" ORDER BY e.extname")
	if err != nil {
		return nil, err
	}
	if len(extensions) > 0 {
		fmt.Printf("Source extensions: %q. Their objects and configuration data are excluded from the archive.\n", extensions)
	}
	if to != "" && to != from {
		declared := make(map[string]bool, len(names))
		for _, name := range names {
			declared[name] = true
		}
		var missing []string
		for _, name := range extensions {
			if !declared[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("schema remapping uses a clean staging database and excludes extension-owned objects; declare every source extension with --extensions before proceeding (missing: %s)", strings.Join(missing, ", "))
		}
		for name := range declared {
			found := false
			for _, extension := range extensions {
				found = found || name == extension
			}
			if !found {
				return nil, fmt.Errorf("extension %q is not installed on the source database", name)
			}
		}
	}
	var commands []string
	for _, name := range names {
		query := " FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = " + literal(name)
		schema, err := scalar(c.ctx, src, "SELECT n.nspname"+query)
		if err != nil {
			return nil, fmt.Errorf("source extension %q: %w", name, err)
		}
		version, err := scalar(c.ctx, src, "SELECT e.extversion"+query)
		if err != nil {
			return nil, err
		}
		match, err := available(c.ctx, dst, "SELECT 1"+query+" AND n.nspname = "+literal(schema)+" AND e.extversion = "+literal(version))
		if err != nil {
			return nil, err
		}
		if !match {
			return nil, fmt.Errorf("target requires extension %q version %s in %q", name, version, schema)
		}
		if to != "" && to != from && (schema == from || schema == to) {
			return nil, fmt.Errorf("extension %q occupies a schema involved in the remap, use a separate extension schema", name)
		}
		if schema != "public" && schema != "pg_catalog" {
			commands = append(commands, "CREATE SCHEMA IF NOT EXISTS "+ident(schema)+";")
		}
		commands = append(commands, "CREATE EXTENSION "+ident(name)+" WITH SCHEMA "+ident(schema)+" VERSION "+literal(version)+";")
	}
	return commands, nil
}

func migrationDump(ctx context.Context, p connection, archive string) error {
	args := []string{"--no-password", "--format=custom", "--file=" + archive, "--quote-all-identifiers",
		"--no-publications", "--no-subscriptions", "--no-security-labels", "--no-tablespaces",
		"--exclude-extension=*", "--exclude-schema=pgbouncer", "--exclude-schema=crunchy",
		"--exclude-schema=crunchy_monitor", "--exclude-schema=pgnodemx", "--exclude-schema=cnpg_*"}
	if _, err := run(ctx, p.env(), nil, "pg_dump", args...); err != nil {
		return err
	}
	return verifyRoutineCoverage(ctx, p, archive)
}

func verifyRoutineCoverage(ctx context.Context, db connection, archive string) error {
	expected, err := scalar(ctx, db, `SELECT count(*) FROM pg_catalog.pg_proc p
JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace
WHERE `+applicationSchemaPredicate("n", "")+`
AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d
 WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid
 AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e')`)
	if err != nil {
		return fmt.Errorf("inventory source functions and procedures: %w", err)
	}
	toc, err := run(ctx, db.env(), nil, "pg_restore", "--list", archive)
	if err != nil {
		return err
	}
	actual := countRoutineTOC(toc)
	if actual != atoi(expected) {
		return fmt.Errorf("archive routine coverage check failed: source has %s non-extension functions/procedures/aggregates, archive contains %d; refusing to restore", expected, actual)
	}
	fmt.Printf("Routine coverage: %d functions, procedures, and aggregates included in archive\n", actual)
	return nil
}

func countRoutineTOC(toc []byte) int {
	count := 0
	for _, line := range bytes.Split(toc, []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) < 5 || !bytes.HasSuffix(fields[0], []byte(";")) {
			continue
		}
		switch string(fields[3]) {
		case "FUNCTION", "PROCEDURE", "AGGREGATE":
			count++
		}
	}
	return count
}

func restore(ctx context.Context, p connection, dir, archive, owner string) error {
	toc, err := run(ctx, p.env(), nil, "pg_restore", "--list", archive)
	if err != nil {
		return err
	}
	// PostgreSQL creates public during bootstrap, and target extensions create
	// their own schemas. Keep those schemas and their ownership intact.
	existingSchemas, err := p.rows(ctx, `SELECT DISTINCT n.nspname FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_namespace n ON n.oid=e.extnamespace`)
	if err != nil {
		return fmt.Errorf("inventory target extension schemas: %w", err)
	}
	toc = filterArchive(toc, existingSchemas...)
	list := filepath.Join(dir, "restore.list")
	if err := os.WriteFile(list, toc, 0600); err != nil {
		return err
	}
	args := []string{"--no-password", "--dbname=dbname=" + conninfo(p.database), "--single-transaction", "--exit-on-error",
		"--no-owner", "--no-acl", "--no-tablespaces", "--no-security-labels", "--use-list=" + list}
	if owner != "" {
		args = append(args, "--role="+owner)
	}
	_, err = run(ctx, p.env(), nil, "pg_restore", append(args, archive)...)
	return err
}

func filterArchive(toc []byte, existingSchemas ...string) []byte {
	schemas := map[string]bool{"public": true}
	for _, schema := range existingSchemas {
		schemas[schema] = true
	}
	var list bytes.Buffer
	for _, line := range bytes.SplitAfter(toc, []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) >= 6 && bytes.HasSuffix(fields[0], []byte(";")) &&
			string(fields[3]) == "SCHEMA" && string(fields[4]) == "-" && schemas[string(fields[5])] {
			continue
		}
		list.Write(line)
	}
	return list.Bytes()
}

func (c *cli) remap(dst connection, dir, archive, from, to, owner string, extensions []string) (result error) {
	admin := dst
	admin.database = "postgres"
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	staging := dst
	staging.database = "dba_toolbox_" + hex.EncodeToString(nonce[:])
	if _, err := admin.sql(c.ctx, "CREATE DATABASE "+ident(staging.database)+" TEMPLATE template0;"); err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := admin.sql(ctx, "DROP DATABASE "+ident(staging.database)+";"); err != nil {
			fmt.Fprintf(os.Stderr, "Staging cleanup failed for %s: %v\n", staging.database, err)
			if result == nil {
				result = err
			}
		}
	}()
	if len(extensions) > 0 {
		if _, err := staging.sql(c.ctx, strings.Join(extensions, "\n")); err != nil {
			return err
		}
	}
	if err := restore(c.ctx, staging, dir, archive, ""); err != nil {
		return err
	}
	blocked, err := staging.rows(c.ctx, "SELECT p.oid::pg_catalog.regprocedure::text FROM pg_catalog.pg_proc p "+
		"JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace JOIN pg_catalog.pg_language l ON l.oid=p.prolang "+
		"WHERE "+applicationSchemaPredicate("n", "")+" AND l.lanname IN ('sql','plpgsql') AND p.prosqlbody IS NULL "+
		"AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e')")
	if err != nil {
		return err
	}
	if len(blocked) != 0 {
		return fmt.Errorf("schema remap requires review of routine bodies with textual references: %q", blocked)
	}
	if _, err := staging.sql(c.ctx, "ALTER SCHEMA "+ident(from)+" RENAME TO "+ident(to)+";"); err != nil {
		return err
	}
	remapped := filepath.Join(dir, "remapped.dump")
	if err := migrationDump(c.ctx, staging, remapped); err != nil {
		return err
	}
	return restore(c.ctx, dst, dir, remapped, owner)
}

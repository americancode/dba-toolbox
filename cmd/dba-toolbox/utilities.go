package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (c *cli) migrationPreflight(src, dst connection, from, to string) error {
	fromLabel, toLabel := from, to
	if fromLabel == "" {
		fromLabel = "all application schemas"
	}
	if toLabel == "" {
		toLabel = "all application schemas"
	}
	fmt.Printf("Migration preflight: %s -> %s (schema %s -> %s)\n", src.label(), dst.label(), fromLabel, toLabel)
	for _, item := range []struct {
		label string
		db    connection
	}{{"source", src}, {"target", dst}} {
		version, err := scalar(c.ctx, item.db, "SELECT current_setting('server_version')")
		if err != nil {
			return err
		}
		fmt.Printf("%s PostgreSQL: %s\n", item.label, version)
	}
	srcVersion, err := scalar(c.ctx, src, "SELECT current_setting('server_version_num')::int")
	if err != nil {
		return err
	}
	dstVersion, err := scalar(c.ctx, dst, "SELECT current_setting('server_version_num')::int")
	if err != nil {
		return err
	}
	blockers := 0
	for _, item := range []struct {
		label string
		db    connection
	}{{"source", src}, {"target", dst}} {
		template, err := scalar(c.ctx, item.db, "SELECT datistemplate FROM pg_catalog.pg_database WHERE datname=current_database()")
		if err != nil {
			return err
		}
		if template == "t" {
			fmt.Printf("BLOCKER: %s database %q is marked as a template; template databases require a separate migration plan\n", item.label, item.db.database)
			blockers++
		}
	}
	if atoi(srcVersion)/10000 > atoi(dstVersion)/10000 {
		fmt.Println("BLOCKER: target PostgreSQL major version is older than source")
		blockers++
	} else {
		fmt.Println("PostgreSQL version direction: supported (same or newer target major)")
	}
	srcExt, err := src.rows(c.ctx, `SELECT e.extname || E'\t' || e.extversion FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid=e.extnamespace WHERE `+applicationExtensionPredicate+` ORDER BY e.extname`)
	if err != nil {
		return err
	}
	dstExt, err := dst.rows(c.ctx, `SELECT e.extname || E'\t' || e.extversion FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid=e.extnamespace WHERE `+applicationExtensionPredicate+` ORDER BY e.extname`)
	if err != nil {
		return err
	}
	installed := make(map[string]string)
	for _, row := range dstExt {
		k, v, _ := strings.Cut(row, "\t")
		installed[k] = v
	}
	for _, row := range srcExt {
		name, version, _ := strings.Cut(row, "\t")
		if targetVersion, ok := installed[name]; !ok {
			fmt.Printf("BLOCKER: extension %s is missing on target\n", name)
			blockers++
		} else if targetVersion != version {
			fmt.Printf("BLOCKER: extension %s version differs (source=%s target=%s)\n", name, version, targetVersion)
			blockers++
		}
	}
	if len(srcExt) > 0 {
		fmt.Printf("Extension-owned objects/configuration data are excluded from the database archive; source extensions: %q\n", srcExt)
	}
	for _, item := range []struct {
		label  string
		db     connection
		schema string
	}{{"source", src, from}, {"target", dst, to}} {
		count, err := scalar(c.ctx, item.db, "SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE "+applicationSchemaPredicate("n", item.schema)+" AND c.relkind IN ('r','p','v','m','S','f')")
		if err != nil {
			return err
		}
		schemaLabel := item.schema
		if schemaLabel == "" {
			schemaLabel = "all application schemas"
		}
		fmt.Printf("%s application relations in %s: %s\n", item.label, schemaLabel, count)
	}
	owners, err := src.rows(c.ctx, "SELECT DISTINCT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE "+applicationSchemaPredicate("n", "")+" AND c.relkind IN ('r','p','v','m','S','f') ORDER BY 1")
	if err != nil {
		return err
	}
	for _, role := range owners {
		exists, e := available(c.ctx, dst, "SELECT FROM pg_catalog.pg_roles WHERE rolname="+literal(role))
		if e != nil {
			return e
		}
		if !exists {
			fmt.Printf("WARNING: source object owner role %q is missing on target\n", role)
		}
	}
	routineCounts, err := src.rows(c.ctx, "SELECT CASE p.prokind WHEN 'f' THEN 'functions' WHEN 'p' THEN 'procedures' WHEN 'a' THEN 'aggregates' ELSE 'other' END||E'\t'||l.lanname||E'\t'||count(*) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace JOIN pg_catalog.pg_language l ON l.oid=p.prolang WHERE "+applicationSchemaPredicate("n", "")+" AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e') GROUP BY p.prokind,l.lanname ORDER BY 1")
	if err != nil {
		return err
	}
	if len(routineCounts) > 0 {
		fmt.Println("Source non-extension routines (these are included in the full archive):")
		for _, row := range routineCounts {
			fmt.Printf("  %s\n", strings.ReplaceAll(row, "\t", " / "))
		}
	}
	if from != "" && to != "" && from != to {
		textualRoutines, err := src.rows(c.ctx, "SELECT p.oid::pg_catalog.regprocedure::text FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace JOIN pg_catalog.pg_language l ON l.oid=p.prolang WHERE "+applicationSchemaPredicate("n", "")+" AND l.lanname IN ('sql','plpgsql') AND p.prosqlbody IS NULL AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e') ORDER BY 1")
		if err != nil {
			return err
		}
		if len(textualRoutines) > 0 {
			fmt.Printf("BLOCKER: schema remapping cannot safely rewrite SQL/PLpgSQL routine bodies across schemas; review or migrate these routines separately: %q\n", textualRoutines)
			blockers++
		}
	}
	sourceLanguages, err := src.rows(c.ctx, "SELECT DISTINCT l.lanname FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace JOIN pg_catalog.pg_language l ON l.oid=p.prolang WHERE "+applicationSchemaPredicate("n", "")+" AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e') ORDER BY l.lanname")
	if err != nil {
		return err
	}
	targetLanguages, err := dst.rows(c.ctx, "SELECT lanname FROM pg_catalog.pg_language ORDER BY lanname")
	if err != nil {
		return err
	}
	availableLanguages := make(map[string]bool, len(targetLanguages))
	for _, language := range targetLanguages {
		availableLanguages[language] = true
	}
	for _, language := range sourceLanguages {
		if !availableLanguages[language] {
			fmt.Printf("BLOCKER: target does not have procedural language %q required by source routines\n", language)
			blockers++
		}
	}
	nativeRoutines, err := scalar(c.ctx, src, "SELECT count(*) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace JOIN pg_catalog.pg_language l ON l.oid=p.prolang WHERE "+applicationSchemaPredicate("n", "")+" AND l.lanname='c' AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid AND d.refclassid='pg_catalog.pg_extension'::pg_catalog.regclass AND d.deptype='e')")
	if err != nil {
		return err
	}
	if nativeRoutines != "0" {
		fmt.Printf("BLOCKER: source has %s non-extension C-language routines; their shared libraries cannot be verified on the target. Install and validate matching libraries, then migrate these routines separately.\n", nativeRoutines)
		blockers++
	}
	foreignTables, err := scalar(c.ctx, src, "SELECT count(*) FROM pg_catalog.pg_foreign_table ft JOIN pg_catalog.pg_class c ON c.oid=ft.ftrelid JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE "+applicationSchemaPredicate("n", ""))
	if err != nil {
		return err
	}
	if foreignTables != "0" {
		fmt.Printf("BLOCKER: source has %s foreign tables; pg_dump does not move the remote data or credentials. Migrate those separately before retrying.\n", foreignTables)
		blockers++
	}
	largeObjects, err := scalar(c.ctx, src, "SELECT count(*) FROM pg_catalog.pg_largeobject_metadata")
	if err != nil {
		return err
	}
	if largeObjects != "0" {
		fmt.Printf("Source has %s large objects; the full-database dump includes them.\n", largeObjects)
	}
	excludedSchemas, err := src.rows(c.ctx, `SELECT n.nspname||E'\t'||count(*) FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname IN ('pgbouncer','crunchy','crunchy_monitor','pgnodemx') OR n.nspname LIKE 'cnpg\_%'
GROUP BY n.nspname ORDER BY n.nspname`)
	if err != nil {
		return err
	}
	if len(excludedSchemas) > 0 {
		fmt.Printf("EXCLUDED operator-reserved schema relations (not copied): %q\n", excludedSchemas)
	}
	nonDefaultTablespace, err := scalar(c.ctx, src, `SELECT count(*) FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_tablespace t ON t.oid=c.reltablespace
WHERE t.spcname NOT IN ('pg_default','pg_global')`)
	if err != nil {
		return err
	}
	if nonDefaultTablespace != "0" {
		fmt.Printf("REVIEW: %s relations use non-default tablespaces; the migration maps them to the target default tablespace.\n", nonDefaultTablespace)
	}
	aclObjects, err := scalar(c.ctx, src, `SELECT
(SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE `+applicationSchemaPredicate("n", "")+` AND c.relacl IS NOT NULL)+
(SELECT count(*) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace WHERE `+applicationSchemaPredicate("n", "")+` AND p.proacl IS NOT NULL)+
(SELECT count(*) FROM pg_catalog.pg_namespace n WHERE `+applicationSchemaPredicate("n", "")+` AND n.nspacl IS NOT NULL)`)
	if err != nil {
		return err
	}
	if aclObjects != "0" {
		fmt.Printf("REVIEW: %s application objects have explicit ACLs; migration intentionally omits source grants and privileges.\n", aclObjects)
	}
	publications, err := scalar(c.ctx, src, "SELECT count(*) FROM pg_catalog.pg_publication")
	if err != nil {
		return err
	}
	subscriptions, err := scalar(c.ctx, src, "SELECT count(*) FROM pg_catalog.pg_subscription")
	if err != nil {
		return err
	}
	if publications != "0" || subscriptions != "0" {
		fmt.Printf("BLOCKER: source has %s publications and %s subscriptions; these are deliberately excluded to prevent source-cluster replication configuration being copied. Plan them separately before retrying.\n", publications, subscriptions)
		blockers++
	}
	eventTriggers, err := scalar(c.ctx, src, "SELECT count(*) FROM pg_catalog.pg_event_trigger WHERE evtenabled <> 'D'")
	if err != nil {
		return err
	}
	if eventTriggers != "0" {
		canCreate, err := scalar(c.ctx, dst, "SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname=current_user")
		if err != nil {
			return err
		}
		if canCreate != "t" {
			fmt.Printf("BLOCKER: source has %s enabled event triggers and target login is not a superuser; PostgreSQL requires superuser access to recreate them.\n", eventTriggers)
			blockers++
		} else {
			fmt.Printf("Source has %s enabled event triggers; target login is superuser and the full archive will include them.\n", eventTriggers)
		}
	}
	securityLabels, err := src.rows(c.ctx, "SELECT DISTINCT provider FROM pg_catalog.pg_seclabel ORDER BY provider")
	if err != nil {
		return err
	}
	if len(securityLabels) > 0 {
		fmt.Printf("BLOCKER: source has security labels from providers %q; validate target providers and labels before retrying.\n", securityLabels)
		blockers++
	}
	dbSettings, err := src.rows(c.ctx, "SELECT COALESCE(r.rolname,'*')||E'\t'||s.setconfig FROM pg_catalog.pg_db_role_setting s LEFT JOIN pg_catalog.pg_roles r ON r.oid=s.setrole WHERE s.setdatabase=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database()) ORDER BY 1")
	if err != nil {
		return err
	}
	if len(dbSettings) > 0 {
		fmt.Printf("REVIEW: source database has role/database-specific settings (not included without --create): %q\n", dbSettings)
	}
	{
		targetRelations, err := scalar(c.ctx, dst, "SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE "+applicationSchemaPredicate("n", "")+" AND c.relkind IN ('r','p','v','m','S','f') AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_class'::pg_catalog.regclass AND d.objid=c.oid AND d.deptype='e')")
		if err != nil {
			return err
		}
		targetRoutines, err := scalar(c.ctx, dst, "SELECT count(*) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace WHERE "+applicationSchemaPredicate("n", "")+" AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::pg_catalog.regclass AND d.objid=p.oid AND d.deptype='e')")
		if err != nil {
			return err
		}
		targetTypes, err := scalar(c.ctx, dst, "SELECT count(*) FROM pg_catalog.pg_type t JOIN pg_catalog.pg_namespace n ON n.oid=t.typnamespace WHERE "+applicationSchemaPredicate("n", "")+" AND t.typtype IN ('c','d','e','m','r') AND t.typrelid=0 AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_type'::pg_catalog.regclass AND d.objid=t.oid AND d.deptype='e')")
		if err != nil {
			return err
		}
		if targetRelations != "0" || targetRoutines != "0" || targetTypes != "0" {
			fmt.Printf("BLOCKER: target already contains %s application relations, %s routines, and %s standalone types. The utility will not merge into or overwrite a populated database.\n", targetRelations, targetRoutines, targetTypes)
			blockers++
		}
	}
	if from != "" && to != "" && from != to {
		exists, err := available(c.ctx, dst, "SELECT FROM pg_catalog.pg_namespace WHERE nspname="+literal(to))
		if err != nil {
			return err
		}
		if exists {
			fmt.Printf("BLOCKER: target schema %q already exists; rename into a fresh schema to avoid collisions.\n", to)
			blockers++
		}
	}
	fmt.Println("The migration uses a full database archive, then verifies that every non-extension function, procedure, and aggregate is present in the archive before restore.")
	fmt.Println("Source roles, ACLs, tablespace placement, database settings, publications, subscriptions, and operator-reserved schemas are not copied automatically.")
	if blockers > 0 {
		return fmt.Errorf("migration preflight found %d blocker(s)", blockers)
	}
	return nil
}

func atoi(s string) int { var n int; _, _ = fmt.Sscanf(s, "%d", &n); return n }

func (c *cli) migrationVerify(src, dst connection, from, to, owner string) error {
	if from == "" {
		from = "public"
	}
	if to == "" {
		to = from
	}
	rows, err := src.rows(c.ctx, `SELECT c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=`+literal(from)+` AND c.relkind IN ('r','p') AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_class'::pg_catalog.regclass AND d.objid=c.oid AND d.deptype='e') ORDER BY c.relname`)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return fmt.Errorf("no application tables found in source schema %q; refusing to report an empty migration as verified", from)
	}
	var failures int
	srcExt, e := src.rows(c.ctx, "SELECT e.extname||'='||e.extversion FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid=e.extnamespace WHERE "+applicationExtensionPredicate+" ORDER BY e.extname")
	if e != nil {
		return e
	}
	dstExt, e := dst.rows(c.ctx, "SELECT e.extname||'='||e.extversion FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid=e.extnamespace WHERE "+applicationExtensionPredicate+" ORDER BY e.extname")
	if e != nil {
		return e
	}
	if strings.Join(srcExt, "\n") != strings.Join(dstExt, "\n") {
		fmt.Printf("DIFFERENT extension inventories: source=%q target=%q\n", srcExt, dstExt)
		failures++
	}
	if owner == "" {
		owner, err = scalar(c.ctx, dst, "SELECT current_user")
		if err != nil {
			return err
		}
	}
	for _, table := range rows {
		srcCount, err := scalar(c.ctx, src, "SELECT count(*) FROM "+ident(from)+"."+ident(table))
		if err != nil {
			return err
		}
		present, err := available(c.ctx, dst, "SELECT FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname="+literal(to)+" AND c.relname="+literal(table)+" AND c.relkind IN ('r','p')")
		if err != nil {
			return err
		}
		if !present {
			fmt.Printf("MISSING target table %s.%s\n", to, table)
			failures++
			continue
		}
		dstCount, err := scalar(c.ctx, dst, "SELECT count(*) FROM "+ident(to)+"."+ident(table))
		if err != nil {
			return err
		}
		srcShape, err := scalar(c.ctx, src, "SELECT COALESCE(string_agg(column_name||':'||data_type||':'||is_nullable, ',' ORDER BY ordinal_position),'') FROM information_schema.columns WHERE table_schema="+literal(from)+" AND table_name="+literal(table))
		if err != nil {
			return err
		}
		dstShape, err := scalar(c.ctx, dst, "SELECT COALESCE(string_agg(column_name||':'||data_type||':'||is_nullable, ',' ORDER BY ordinal_position),'') FROM information_schema.columns WHERE table_schema="+literal(to)+" AND table_name="+literal(table))
		if err != nil {
			return err
		}
		srcOwner, err := scalar(c.ctx, src, "SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname="+literal(from)+" AND c.relname="+literal(table))
		if err != nil {
			return err
		}
		dstOwner, err := scalar(c.ctx, dst, "SELECT pg_catalog.pg_get_userbyid(c.relowner) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname="+literal(to)+" AND c.relname="+literal(table))
		if err != nil {
			return err
		}
		if srcCount != dstCount || srcShape != dstShape || dstOwner != owner {
			fmt.Printf("DIFFERENT %s: rows %s/%s, columns_match=%t, owner=%s (expected %s; source %s)\n", table, srcCount, dstCount, srcShape == dstShape, dstOwner, owner, srcOwner)
			failures++
		} else {
			fmt.Printf("OK %s: %s rows, columns match, owner=%s\n", table, srcCount, dstOwner)
		}
	}
	if failures > 0 {
		return fmt.Errorf("migration verification found %d discrepancies", failures)
	}
	fmt.Printf("Verified %d application tables from %s to %s\n", len(rows), src.label(), dst.label())
	return nil
}

func (c *cli) databaseInventory(db connection) error {
	rows, err := db.rows(c.ctx, `SELECT datname || E'\t' || pg_catalog.pg_get_userbyid(datdba) || E'\t' || pg_catalog.pg_size_pretty(pg_catalog.pg_database_size(oid)) || E'\t' || datallowconn FROM pg_catalog.pg_database ORDER BY datname`)
	if err != nil {
		return err
	}
	fmt.Printf("Database inventory: %s\nNAME\tOWNER\tSIZE\tALLOW_CONNECTIONS\tAPPLICATION_SCHEMAS\tEXTENSIONS\n", db.label())
	for _, row := range rows {
		parts := strings.Split(row, "\t")
		if len(parts) < 4 {
			fmt.Println(row)
			continue
		}
		if parts[3] != "true" {
			fmt.Printf("%s\t(not connectable)\t(not inspected)\n", row)
			continue
		}
		session := db
		session.database = parts[0]
		schemas, err := session.rows(c.ctx, "SELECT nspname FROM pg_catalog.pg_namespace WHERE nspname NOT LIKE 'pg\\_%' AND nspname<>'information_schema' AND nspname<>'public' ORDER BY nspname")
		if err != nil {
			fmt.Printf("%s\t(unavailable: %v)\t(unavailable)\n", row, err)
			continue
		}
		extensions, err := session.rows(c.ctx, "SELECT extname||'='||extversion FROM pg_catalog.pg_extension ORDER BY extname")
		if err != nil {
			fmt.Printf("%s\t%q\t(unavailable: %v)\n", row, schemas, err)
			continue
		}
		fmt.Printf("%s\t%q\t%q\n", row, schemas, extensions)
	}
	roles, err := db.rows(c.ctx, "SELECT rolname||E'\t'||rolcanlogin||E'\t'||rolcreatedb||E'\t'||rolcreaterole||E'\t'||rolreplication FROM pg_catalog.pg_roles WHERE rolname NOT LIKE 'pg\\_%' ORDER BY rolname")
	if err != nil {
		return err
	}
	fmt.Println("\nRoles\nNAME\tLOGIN\tCREATEDB\tCREATEROLE\tREPLICATION")
	for _, role := range roles {
		fmt.Println(role)
	}
	return nil
}

func (c *cli) databaseHealth(db connection) error {
	queries := []struct{ title, sql string }{
		{"Connections", `SELECT COALESCE(datname,'')||E'\t'||COALESCE(usename,'')||E'\t'||COALESCE(state,'')||E'\t'||count(*) FROM pg_catalog.pg_stat_activity WHERE pid<>pg_backend_pid() GROUP BY datname,usename,state ORDER BY count(*) DESC`},
		{"Long running queries (> 5 minutes)", `SELECT pid||E'\t'||usename||E'\t'||COALESCE(datname,'')||E'\t'||now()-query_start||E'\t'||COALESCE(wait_event_type,'')||E'\t'||COALESCE(wait_event,'') FROM pg_catalog.pg_stat_activity WHERE state='active' AND query_start<now()-interval '5 minutes' AND pid<>pg_backend_pid() ORDER BY query_start`},
		{"Blocked sessions", `SELECT blocked.pid||E'\t'||blocked.usename||E'\t'||blocking.pid||E'\t'||blocking.usename||E'\t'||COALESCE(blocked.wait_event_type,'')||'/'||COALESCE(blocked.wait_event,'') FROM pg_catalog.pg_stat_activity blocked CROSS JOIN LATERAL unnest(pg_catalog.pg_blocking_pids(blocked.pid)) p(pid) JOIN pg_catalog.pg_stat_activity blocking ON blocking.pid=p.pid ORDER BY blocked.pid`},
		{"Vacuum/analyze status", `SELECT schemaname||'.'||relname||E'\t'||n_live_tup||E'\t'||n_dead_tup||E'\t'||COALESCE(last_autovacuum::text,'never')||E'\t'||COALESCE(last_autoanalyze::text,'never') FROM pg_catalog.pg_stat_user_tables ORDER BY n_dead_tup DESC LIMIT 30`},
		{"Replication", `SELECT application_name||E'\t'||state||E'\t'||sync_state||E'\t'||COALESCE(pg_catalog.pg_size_pretty(pg_catalog.pg_wal_lsn_diff(pg_catalog.pg_current_wal_lsn(),replay_lsn)),'') FROM pg_catalog.pg_stat_replication ORDER BY application_name`},
	}
	for _, q := range queries {
		fmt.Printf("\n%s\n", q.title)
		rows, err := db.rows(c.ctx, q.sql)
		if err != nil {
			if strings.Contains(err.Error(), "pg_current_wal_lsn") {
				fmt.Println("(replication details unavailable to this role or server)")
				continue
			}
			return err
		}
		if len(rows) == 0 {
			fmt.Println("(none)")
		}
		for _, row := range rows {
			fmt.Println(row)
		}
	}
	return nil
}

func (c *cli) dropDatabase(db connection, name string, terminate bool) error {
	if name == "" {
		if !c.interactive {
			return errors.New("--database-name is required in non-interactive mode")
		}
		choices, err := db.rows(c.ctx, "SELECT datname FROM pg_catalog.pg_database WHERE datallowconn AND NOT datistemplate AND datname NOT IN ('postgres', current_database()) ORDER BY datname")
		if err != nil {
			return err
		}
		name, err = c.pick("Database to drop", choices)
		if err != nil {
			return err
		}
	}
	if name == db.database || name == "postgres" || name == "template0" || name == "template1" {
		return fmt.Errorf("refusing to drop protected/current database %q", name)
	}
	exists, err := available(c.ctx, db, "SELECT FROM pg_catalog.pg_database WHERE datname="+literal(name))
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("database %q does not exist", name)
	}
	connections, err := scalar(c.ctx, db, "SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE datname="+literal(name))
	if err != nil {
		return err
	}
	if connections != "0" && !terminate {
		if !c.interactive {
			return fmt.Errorf("database has %s active sessions; pass --terminate-sessions to explicitly terminate them", connections)
		}
		fmt.Printf("Database %q has %s active sessions.\n", name, connections)
		answer, err := c.ask("Type terminate to allow ending those sessions")
		if err != nil {
			return err
		}
		if answer != "terminate" {
			return errors.New("database drop cancelled; active sessions were left untouched")
		}
		terminate = true
	}
	fmt.Printf("Drop database %q on %s (active sessions: %s)\n", name, db.label(), connections)
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}
	if terminate {
		if _, err := db.sql(c.ctx, "SELECT pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE datname="+literal(name)+" AND pid<>pg_backend_pid();"); err != nil {
			return err
		}
	}
	_, err = db.sql(c.ctx, "DROP DATABASE "+ident(name)+" WITH (FORCE);")
	return err
}

func (c *cli) restoreBackup(target connection, object, database string, test bool) error {
	if object == "" {
		return errors.New("--backup-object is required (MinIO alias/bucket/path.dump)")
	}
	if !strings.Contains(object, "/") || strings.ContainsAny(object, " \r\n\x00") {
		return fmt.Errorf("invalid backup object %q", object)
	}
	if !test && database == "" {
		return errors.New("--database-name is required unless --test-restore is set")
	}
	if test {
		database = "dba_toolbox_restore_test_" + time.Now().UTC().Format("20060102_150405")
	}
	if database == "postgres" || database == "template0" || database == "template1" {
		return fmt.Errorf("refusing to restore over protected database %q", database)
	}
	dir, err := os.MkdirTemp(c.workspace, "restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "restore.dump")
	if _, err := run(c.ctx, nil, nil, "mc", "cp", object, archive); err != nil {
		return err
	}
	if _, err := run(c.ctx, nil, nil, "pg_restore", "--list", archive); err != nil {
		return fmt.Errorf("invalid PostgreSQL archive: %w", err)
	}
	exists, err := available(c.ctx, target, "SELECT FROM pg_catalog.pg_database WHERE datname="+literal(database))
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("target database %q already exists; restore only creates new databases", database)
	}
	fmt.Printf("Restore %s into new database %q on %s", object, database, target.label())
	if test {
		fmt.Print(" (test database will be dropped afterward)")
	}
	fmt.Println()
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}
	if _, err := target.sql(c.ctx, "CREATE DATABASE "+ident(database)+" TEMPLATE template0;"); err != nil {
		return err
	}
	keepDatabase := false
	defer func() {
		if !keepDatabase {
			if _, e := target.sql(context.Background(), "DROP DATABASE "+ident(database)+" WITH (FORCE);"); e != nil {
				fmt.Fprintf(os.Stderr, "warning: remove incomplete restore database %s: %v\n", database, e)
			}
		}
	}()
	db := target
	db.database = database
	if _, err := run(c.ctx, db.env(), nil, "pg_restore", "--no-owner", "--no-acl", "--exit-on-error", "--dbname", database, archive); err != nil {
		return fmt.Errorf("restore failed (database %q may be incomplete): %w", database, err)
	}
	count, err := scalar(c.ctx, db, "SELECT count(*) FROM pg_catalog.pg_class WHERE relkind IN ('r','p','v','m') AND relnamespace NOT IN ('pg_catalog'::regnamespace,'information_schema'::regnamespace)")
	if err != nil {
		return err
	}
	fmt.Printf("Restore completed; %s user relations present in %q\n", count, database)
	if !test {
		keepDatabase = true
	}
	return nil
}

func (c *cli) pitrRestore(source selection, targetName, targetNamespace, targetTime, repo string) error {
	if targetName == "" || targetTime == "" {
		return errors.New("--restore-cluster and --target-time are required")
	}
	if _, err := time.Parse(time.RFC3339, targetTime); err != nil {
		return fmt.Errorf("--target-time must be RFC3339, such as 2026-05-04T12:30:00Z: %w", err)
	}
	source.namespace = defaultValue(source.namespace, c.namespace)
	if source.operator == "" {
		var err error
		source.operator, err = c.pick("PostgreSQL operator", []string{"cnpg", "crunchy"})
		if err != nil {
			return err
		}
	}
	if _, ok := operators[source.operator]; !ok {
		return fmt.Errorf("unknown operator %q", source.operator)
	}
	if source.cluster == "" {
		var list struct {
			Items []struct{ Metadata struct{ Name string } }
		}
		if err := c.kube(source.namespace, &list, operators[source.operator]); err != nil {
			return err
		}
		choices := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			choices = append(choices, item.Metadata.Name)
		}
		var err error
		source.cluster, err = c.pick("Source cluster in "+source.namespace, choices)
		if err != nil {
			return err
		}
	}
	targetNamespace = defaultValue(targetNamespace, source.namespace)
	resourceName := operators[source.operator]
	var raw map[string]any
	if err := c.kube(source.namespace, &raw, resourceName+"/"+source.cluster); err != nil {
		return err
	}
	var spec map[string]any
	spec, _ = raw["spec"].(map[string]any)
	if spec == nil {
		return errors.New("source cluster has no spec")
	}
	var manifest map[string]any
	switch source.operator {
	case "cnpg":
		backup, ok := spec["backup"].(map[string]any)
		if !ok {
			return errors.New("CNPG source has no backup configuration")
		}
		var external map[string]any
		if store, ok := backup["barmanObjectStore"].(map[string]any); ok {
			external = map[string]any{"name": source.cluster, "barmanObjectStore": store}
		} else if plugins, ok := spec["plugins"].([]any); ok {
			for _, value := range plugins {
				plugin, _ := value.(map[string]any)
				if plugin["isWALArchiver"] != true {
					continue
				}
				pluginName, _ := plugin["name"].(string)
				params, _ := plugin["parameters"].(map[string]any)
				if pluginName == "barman-cloud.cloudnative-pg.io" && params["barmanObjectName"] != "" {
					if params["serverName"] == nil {
						params["serverName"] = source.cluster
					}
					external = map[string]any{"name": source.cluster, "plugin": map[string]any{"name": pluginName, "parameters": params}}
					break
				}
			}
		}
		if external == nil {
			return errors.New("CNPG source has no supported Barman Cloud WAL archive configuration")
		}
		clone, _ := jsonClone(raw)
		manifest = clone
		removeServerMetadata(manifest)
		meta := manifest["metadata"].(map[string]any)
		meta["name"] = targetName
		newSpec := manifest["spec"].(map[string]any)
		newSpec["bootstrap"] = map[string]any{"recovery": map[string]any{"source": source.cluster, "recoveryTarget": map[string]any{"targetTime": targetTime}}}
		newSpec["externalClusters"] = []any{external}
		if store, ok := backup["barmanObjectStore"].(map[string]any); ok && store["serverName"] != nil {
			newBackup := newSpec["backup"].(map[string]any)
			newStore := newBackup["barmanObjectStore"].(map[string]any)
			newStore["serverName"] = targetName
		}
		if plugins, ok := newSpec["plugins"].([]any); ok {
			for _, value := range plugins {
				plugin, _ := value.(map[string]any)
				if plugin["name"] != "barman-cloud.cloudnative-pg.io" {
					continue
				}
				params, _ := plugin["parameters"].(map[string]any)
				if params["serverName"] != nil {
					params["serverName"] = targetName
				}
			}
		}
	case "crunchy":
		backups, ok := spec["backups"].(map[string]any)
		if !ok {
			return errors.New("Crunchy source has no pgBackRest configuration")
		}
		pgbr, ok := backups["pgbackrest"].(map[string]any)
		if !ok {
			return errors.New("Crunchy source has no pgBackRest configuration")
		}
		repos, _ := pgbr["repos"].([]any)
		var repoEntry map[string]any
		for _, r := range repos {
			entry, _ := r.(map[string]any)
			if entry["name"] == repo {
				repoEntry = entry
				break
			}
		}
		if repoEntry == nil {
			return fmt.Errorf("pgBackRest repository %q not found on source", repo)
		}
		clone, _ := jsonClone(raw)
		manifest = clone
		removeServerMetadata(manifest)
		meta := manifest["metadata"].(map[string]any)
		meta["name"] = targetName
		newSpec := manifest["spec"].(map[string]any)
		dataSource := map[string]any{"repo": repoEntry, "stanza": "db", "options": []any{"--type=time", "--target=" + targetTime}}
		if configuration, ok := pgbr["configuration"]; ok {
			dataSource["configuration"] = configuration
		}
		sourceGlobal := make(map[string]any)
		if global, ok := pgbr["global"].(map[string]any); ok {
			for key, value := range global {
				sourceGlobal[key] = value
			}
		}
		pathKey := repo + "-path"
		if sourceGlobal[pathKey] == nil {
			sourceGlobal[pathKey] = "/pgbackrest/postgres-operator/" + source.cluster + "/" + repo
		}
		dataSource["global"] = sourceGlobal
		newSpec["dataSource"] = map[string]any{"pgbackrest": dataSource}
		// The restore must read from the source path, but future target backups
		// must use the operator-generated target-cluster path.
		if targetBackups, ok := newSpec["backups"].(map[string]any); ok {
			if targetPGBackrest, ok := targetBackups["pgbackrest"].(map[string]any); ok {
				if global, ok := targetPGBackrest["global"].(map[string]any); ok {
					for key := range global {
						if strings.HasPrefix(key, "repo") && strings.HasSuffix(key, "-path") {
							delete(global, key)
						}
					}
				}
			}
		}
	default:
		return fmt.Errorf("unsupported PITR operator %q", source.operator)
	}
	// Never silently replace a cluster. The target resource is created only if absent.
	if source.namespace != targetNamespace {
		return errors.New("cross-namespace PITR requires manually copying referenced object-store Secrets and reviewing the generated operator configuration; use the same namespace")
	}
	var existing struct {
		Items []struct{ Metadata struct{ Name string } }
	}
	if err := c.kube(targetNamespace, &existing, resourceName); err != nil {
		return err
	}
	for _, item := range existing.Items {
		if item.Metadata.Name == targetName {
			return fmt.Errorf("target cluster %s/%s already exists", targetNamespace, targetName)
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	fmt.Printf("Create a new %s PITR cluster %s/%s from %s/%s at %s\n", source.operator, targetNamespace, targetName, source.namespace, source.cluster, targetTime)
	preview, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(preview))
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}
	args := []string{"--request-timeout=15s"}
	if c.kubeconfig != "" {
		args = append(args, "--kubeconfig="+c.kubeconfig)
	}
	args = append(args, "--namespace="+targetNamespace, "create", "-f", "-")
	if _, err := run(c.ctx, nil, bytes.NewReader(data), "kubectl", args...); err != nil {
		return err
	}
	fmt.Printf("PITR cluster %s/%s created; monitor the operator until recovery completes.\n", targetNamespace, targetName)
	return nil
}

func jsonClone(in map[string]any) (map[string]any, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = json.Unmarshal(data, &out)
	return out, err
}
func removeServerMetadata(obj map[string]any) {
	delete(obj, "status")
	meta, _ := obj["metadata"].(map[string]any)
	for _, k := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "ownerReferences", "finalizers"} {
		delete(meta, k)
	}
	labels, _ := meta["labels"].(map[string]any)
	for k := range labels {
		if strings.HasPrefix(k, "cnpg.io/") || strings.HasPrefix(k, "postgres-operator.crunchydata.com/") {
			delete(labels, k)
		}
	}
	annotations, _ := meta["annotations"].(map[string]any)
	delete(annotations, "kubectl.kubernetes.io/last-applied-configuration")
	for k := range annotations {
		if strings.HasPrefix(k, "cnpg.io/") || strings.HasPrefix(k, "postgres-operator.crunchydata.com/") {
			delete(annotations, k)
		}
	}
}

func sortedUnique(values []string) []string {
	sort.Strings(values)
	out := values[:0]
	for _, v := range values {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	return out
}

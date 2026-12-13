package main

import (
	"fmt"
	"strings"
)

func (c *cli) moveTables(db connection, from, to string, names []string, owner string) error {
	var err error
	if from == "" {
		schemas, err := db.rows(c.ctx, applicationSchemas)
		if err != nil {
			return err
		}
		from, err = c.pick("Source schema", schemas)
		if err != nil {
			return err
		}
	}
	if to == "" {
		to, err = c.ask("Destination schema")
		if err != nil {
			return err
		}
	}
	if to == "" || from == to || protectedSchema(from) || protectedSchema(to) {
		return fmt.Errorf("choose two different application schemas")
	}
	if owner != "" {
		if err := validateOwner(c.ctx, db, owner); err != nil {
			return err
		}
	}
	eligible, err := db.rows(c.ctx, `SELECT c.relname
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
WHERE c.relkind IN ('r','p') AND n.nspname=`+literal(from)+`
AND NOT EXISTS (SELECT FROM pg_catalog.pg_depend d
 WHERE d.classid='pg_catalog.pg_class'::pg_catalog.regclass AND d.objid=c.oid AND d.deptype='e')
ORDER BY c.relname`)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		if c.interactive {
			fmt.Printf("Available tables: %q\n", eligible)
			value, err := c.ask("Comma-separated table names, or * for all")
			if err != nil {
				return err
			}
			names = split(value)
		} else {
			return fmt.Errorf("--tables is required (use '*' for all application tables)")
		}
	}
	if len(names) == 1 && names[0] == "*" {
		names = eligible
	}
	if len(names) == 0 {
		return fmt.Errorf("no tables selected")
	}
	allowed := make(map[string]bool)
	for _, table := range eligible {
		allowed[table] = true
	}
	for _, table := range names {
		if !allowed[table] {
			return fmt.Errorf("table %q is missing, duplicated, or managed by an extension", table)
		}
		delete(allowed, table)
	}
	fmt.Printf("Move tables %q from %q to %q on %s\n", names, from, to, db.label())
	if owner != "" {
		fmt.Printf("Assign table ownership to %q\n", owner)
	}
	refs := make([]string, 0, len(names))
	for _, name := range names {
		refs = append(refs, literal(name))
	}
	edges, err := db.rows(c.ctx, `SELECT pg_catalog.format('%I.%I -> %I.%I', pn.nspname, parent.relname, cn.nspname, child.relname)
FROM pg_catalog.pg_inherits i JOIN pg_catalog.pg_class parent ON i.inhparent=parent.oid
JOIN pg_catalog.pg_class child ON i.inhrelid=child.oid
JOIN pg_catalog.pg_namespace pn ON pn.oid=parent.relnamespace
JOIN pg_catalog.pg_namespace cn ON cn.oid=child.relnamespace
WHERE (pn.nspname=`+literal(from)+` AND parent.relname IN (`+strings.Join(refs, ",")+`))
 <> (cn.nspname=`+literal(from)+` AND child.relname IN (`+strings.Join(refs, ",")+`))`)
	if err != nil {
		return err
	}
	if len(edges) > 0 {
		return fmt.Errorf("select all members of each partition or inheritance tree: %q", edges)
	}
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}
	var script strings.Builder
	fmt.Fprintf(&script, "BEGIN;\nSET LOCAL lock_timeout = '10s';\nCREATE SCHEMA IF NOT EXISTS %s", ident(to))
	if owner != "" {
		fmt.Fprintf(&script, " AUTHORIZATION %s", ident(owner))
	}
	script.WriteString(";\n")
	if owner != "" {
		fmt.Fprintf(&script, "GRANT USAGE ON SCHEMA %s TO %s;\n", ident(to), ident(owner))
	}
	for _, table := range names {
		fmt.Fprintf(&script, "ALTER TABLE %s.%s SET SCHEMA %s;\n", ident(from), ident(table), ident(to))
		if owner != "" {
			fmt.Fprintf(&script, "ALTER TABLE %s.%s OWNER TO %s;\n", ident(to), ident(table), ident(owner))
		}
	}
	script.WriteString("COMMIT;")
	if _, err := db.sql(c.ctx, script.String()); err != nil {
		return err
	}
	fmt.Println("Table move committed.")
	return nil
}

func (c *cli) deleteRole(db connection, role, owner string) error {
	if role == "" {
		choices, err := db.rows(c.ctx, "SELECT rolname FROM pg_catalog.pg_roles WHERE NOT rolsuper AND rolname NOT LIKE 'pg\\_%' AND rolname NOT LIKE 'cnpg\\_%' AND rolname <> current_user ORDER BY rolname")
		if err != nil {
			return err
		}
		role, err = c.pick("Role to remove", choices)
		if err != nil {
			return err
		}
	}
	current, err := scalar(c.ctx, db, "SELECT current_user")
	if err != nil {
		return err
	}
	if role == current || role == "postgres" || role == "streaming_replica" || role == "replicator" || role == "pgbouncer" || role == "_crunchypgbouncer" ||
		strings.HasPrefix(role, "pg_") || strings.HasPrefix(role, "cnpg_") {
		return fmt.Errorf("role %q is protected", role)
	}
	if err := validateOwner(c.ctx, db, role); err != nil {
		return err
	}
	superuser, err := available(c.ctx, db, "SELECT FROM pg_catalog.pg_roles WHERE rolsuper AND rolname="+literal(role))
	if err != nil {
		return err
	}
	if superuser {
		return fmt.Errorf("superuser role %q is protected", role)
	}
	if err := c.requireUnmanagedRole(db, role); err != nil {
		return err
	}
	if !c.interactive && owner == "" {
		return fmt.Errorf("--owner is required to identify a successor role")
	}
	if owner == "" {
		owner, err = c.ask("Successor role for owned objects")
		if err != nil {
			return err
		}
	}
	if owner == role || owner == "" {
		return fmt.Errorf("choose a different successor role")
	}
	if err := validateOwner(c.ctx, db, owner); err != nil {
		return err
	}

	deps := " FROM pg_catalog.pg_shdepend d JOIN pg_catalog.pg_roles r ON r.oid=d.refobjid " +
		"WHERE d.refclassid='pg_catalog.pg_authid'::pg_catalog.regclass AND r.rolname=" + literal(role)
	inaccessible, err := db.rows(c.ctx, "SELECT datname FROM pg_catalog.pg_database WHERE "+
		"(NOT datallowconn OR NOT pg_catalog.has_database_privilege(datname,'CONNECT')) "+
		"AND oid IN (SELECT d.dbid"+deps+")")
	if err != nil {
		return err
	}
	if len(inaccessible) > 0 {
		return fmt.Errorf("role has dependencies in inaccessible databases: %q", inaccessible)
	}
	names, err := db.rows(c.ctx, "SELECT datname FROM pg_catalog.pg_database WHERE oid IN (SELECT d.dbid"+deps+") ORDER BY datname")
	if err != nil {
		return err
	}
	global, err := available(c.ctx, db, "SELECT 1"+deps+" AND d.dbid=0")
	if err != nil {
		return err
	}
	fmt.Printf("Remove role %q on %s after transferring ownership to %q\n", role, db.label(), owner)
	fmt.Printf("Databases with dependencies: %q. Shared dependencies: %t.\n", names, global)
	ok, err := c.confirm()
	if err != nil || !ok {
		return err
	}

	if global && len(names) == 0 {
		names = []string{db.database}
	}
	for _, name := range names {
		session := db
		session.database = name
		guard := "SELECT 1" + deps + " AND d.deptype='o' AND (d.dbid=0 OR d.dbid=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database()))"
		sql := fmt.Sprintf("BEGIN;\nSET LOCAL lock_timeout = '10s';\nREASSIGN OWNED BY %s TO %s;\n", ident(role), ident(owner))
		sql += "DO LANGUAGE plpgsql " + literal("BEGIN IF EXISTS ("+guard+") THEN RAISE EXCEPTION 'owned objects remain, aborting role cleanup'; END IF; END;") + ";\n"
		sql += "DROP OWNED BY " + ident(role) + " RESTRICT;\nCOMMIT;"
		if _, err := session.sql(c.ctx, sql); err != nil {
			return fmt.Errorf("role still present, cleanup stopped in %q: %w", name, err)
		}
		fmt.Printf("Cleaned dependencies in %q\n", name)
	}
	if _, err := db.sql(c.ctx, "DROP ROLE "+ident(role)+";"); err != nil {
		return err
	}
	fmt.Printf("Removed role %q.\n", role)
	return nil
}

func (c *cli) requireUnmanagedRole(db connection, role string) error {
	managed := func() error {
		return fmt.Errorf("role %q is operator-managed, update its Kubernetes declaration first", role)
	}
	if db.operator == "crunchy" {
		for _, user := range db.resource.Spec.Users {
			if user.Name == role {
				return managed()
			}
		}
		if db.resource.Spec.Users == nil && db.cluster == role {
			return managed()
		}
		return nil
	}
	if defaultValue(db.resource.Spec.Bootstrap.InitDB.Owner, "app") == role {
		return managed()
	}
	for _, entry := range db.resource.Spec.Managed.Roles {
		if entry.Name == role {
			return managed()
		}
	}
	discovery, err := c.kubectl("api-resources", "--api-group=postgresql.cnpg.io", "-o", "name")
	if err != nil {
		return err
	}
	if !strings.Contains(string(discovery), "databaseroles.postgresql.cnpg.io") {
		return nil
	}
	var list struct {
		Items []struct {
			Spec struct {
				Name    string
				Cluster struct{ Name string }
			}
		}
	}
	if err := c.kube(db.namespace, &list, "databaseroles.postgresql.cnpg.io"); err != nil {
		return err
	}
	for _, item := range list.Items {
		if item.Spec.Name == role && item.Spec.Cluster.Name == db.cluster {
			return managed()
		}
	}
	return nil
}

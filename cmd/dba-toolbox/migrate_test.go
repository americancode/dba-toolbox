package main

import (
	"strings"
	"testing"
)

func TestFilterArchiveKeepsUserObjects(t *testing.T) {
	toc := "; archive\n1; 2615 2200 SCHEMA - public pg_database_owner\n" +
		"2; 2615 14000 SCHEMA - ext app\n3; 2615 14001 SCHEMA - orders app\n" +
		"4; 1259 14002 TABLE public orders app\n"
	want := "; archive\n3; 2615 14001 SCHEMA - orders app\n" +
		"4; 1259 14002 TABLE public orders app\n"
	if got := string(filterArchive([]byte(toc), "ext")); got != want {
		t.Fatalf("unexpected archive contents: %q", got)
	}
}

func TestConnectionEnvironmentUsesExplicitCredentials(t *testing.T) {
	t.Setenv("PGSERVICE", "unrelated")
	t.Setenv("PGSSLROOTCERT", "/etc/dba-toolbox/postgres-root.crt")
	p := connection{selection: selection{database: "target"}, host: "target.db.svc",
		port: "5432", user: "backup", passfile: "/tmp/private", sslmode: "require"}
	env := "\n" + strings.Join(p.env(), "\n") + "\n"
	for _, value := range []string{"PGHOST=target.db.svc", "PGDATABASE=target",
		"PGPASSFILE=/tmp/private", "PGSSLROOTCERT=/etc/dba-toolbox/postgres-root.crt", "PGSSLMODE=require"} {
		if !strings.Contains(env, "\n"+value+"\n") {
			t.Errorf("missing %s", value)
		}
	}
	if strings.Contains(env, "PGSERVICE=") {
		t.Error("inherited a different PostgreSQL service")
	}
}

func TestConninfoAndPassfileEscapes(t *testing.T) {
	if got := conninfo(`example"'\name`); got != `'example"\'\\name'` {
		t.Errorf("incorrect libpq quoting: %q", got)
	}
	if got := passEscape(`pass:with\separator`); got != `pass\:with\\separator` {
		t.Errorf("incorrect passfile quoting: %q", got)
	}
}

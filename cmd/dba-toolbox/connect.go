package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
)

var operators = map[string]string{
	"crunchy": "postgresclusters.postgres-operator.crunchydata.com",
	"cnpg":    "clusters.postgresql.cnpg.io",
}

type selection struct {
	operator, namespace, cluster, secret, database string
}

func selectorFlags(flags *flag.FlagSet, prefix string) *selection {
	s := new(selection)
	flags.StringVar(&s.operator, prefix+"operator", "", "crunchy or cnpg (optional when fixed by the command)")
	flags.StringVar(&s.namespace, prefix+"namespace", "", "Kubernetes namespace override")
	flags.StringVar(&s.cluster, prefix+"cluster", "", "Kubernetes PostgreSQL cluster")
	flags.StringVar(&s.secret, prefix+"secret", "", "credential Secret override")
	flags.StringVar(&s.database, prefix+"database", "", "database override")
	return s
}

type cluster struct {
	Metadata struct{ Name string }
	Status   struct{ WriteService string }
	Spec     struct {
		Users     []struct{ Name string }
		Bootstrap struct {
			InitDB struct {
				Owner  string
				Secret struct{ Name string }
			}
		}
		Managed struct{ Roles []struct{ Name string } }
	}
}

type connection struct {
	selection
	resource                            cluster
	host, port, user, passfile, sslmode string
}

func (c *cli) configureKubernetes() error {
	if os.Getenv("KUBECONFIG") != "" {
		return nil
	}
	const account = "/var/run/secrets/kubernetes.io/serviceaccount/"
	if _, err := os.Stat(account + "token"); err != nil {
		if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
			return fmt.Errorf("Kubernetes service account token is unavailable, enable Helm automation or provide KUBECONFIG")
		}
		return nil
	}
	server := "https://kubernetes.default.svc"
	if host := os.Getenv("KUBERNETES_SERVICE_HOST"); host != "" {
		server = "https://" + net.JoinHostPort(host, defaultValue(os.Getenv("KUBERNETES_SERVICE_PORT"), "443"))
	}
	file, err := os.CreateTemp("", "dba-toolbox-kubeconfig-*")
	if err != nil {
		return err
	}
	config := fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"toolbox",`+
		`"clusters":[{"name":"local","cluster":{"server":%q,"certificate-authority":%q}}],`+
		`"users":[{"name":"toolbox","user":{"tokenFile":%q}}],`+
		`"contexts":[{"name":"toolbox","context":{"cluster":"local","user":"toolbox"}}]}`,
		server, account+"ca.crt", account+"token")
	_, writeErr := file.WriteString(config)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(file.Name())
		if writeErr != nil {
			return writeErr
		}
		return closeErr
	}
	c.kubeconfig = file.Name()
	return nil
}

func (c *cli) kubectl(args ...string) ([]byte, error) {
	options := []string{"--request-timeout=15s"}
	if c.kubeconfig != "" {
		options = append(options, "--kubeconfig="+c.kubeconfig)
	}
	return run(c.ctx, nil, nil, "kubectl", append(options, args...)...)
}

func (c *cli) kube(namespace string, out any, args ...string) error {
	query := []string{"--namespace=" + namespace, "get"}
	query = append(query, args...)
	query = append(query, "-o", "json")
	data, err := c.kubectl(query...)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (c *cli) connect(s selection) (connection, error) {
	var conn connection
	var err error
	s.namespace = defaultValue(s.namespace, c.namespace)
	if s.operator == "" {
		s.operator, err = c.pick("PostgreSQL operator", []string{"crunchy", "cnpg"})
		if err != nil {
			return conn, err
		}
	}
	resource, ok := operators[s.operator]
	if !ok {
		return conn, fmt.Errorf("unknown operator %q", s.operator)
	}
	if s.cluster == "" {
		var list struct{ Items []cluster }
		if err := c.kube(s.namespace, &list, resource); err != nil {
			return conn, err
		}
		names := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			names = append(names, item.Metadata.Name)
		}
		s.cluster, err = c.pick("Cluster in "+s.namespace, names)
		if err != nil {
			return conn, err
		}
	}
	if err := c.kube(s.namespace, &conn.resource, resource+"/"+s.cluster); err != nil {
		return conn, err
	}
	service := s.cluster + "-primary"
	if s.operator == "cnpg" {
		service = defaultValue(conn.resource.Status.WriteService, s.cluster+"-rw")
		if s.secret == "" {
			s.secret = defaultValue(conn.resource.Spec.Bootstrap.InitDB.Secret.Name, s.cluster+"-app")
		}
	} else if s.secret == "" {
		users := conn.resource.Spec.Users
		user := s.cluster
		if len(users) == 1 {
			user = users[0].Name
		} else if len(users) > 1 {
			names := make([]string, 0, len(users))
			for _, entry := range users {
				names = append(names, entry.Name)
			}
			if !c.interactive {
				return conn, fmt.Errorf("cluster %s has multiple users, specify its credential Secret", s.cluster)
			}
			user, err = c.pick("Crunchy user", names)
			if err != nil {
				return conn, err
			}
		} else if users != nil {
			return conn, fmt.Errorf("cluster %s has no managed users, specify a credential Secret", s.cluster)
		}
		s.secret = s.cluster + "-pguser-" + user
	}
	var secret struct{ Data map[string][]byte }
	if err := c.kube(s.namespace, &secret, "secret/"+s.secret); err != nil {
		return conn, err
	}
	get := func(key string) string { return string(secret.Data[key]) }
	uri := defaultValue(get("uri"), get("connectionString"))
	var uriUser, uriPassword, uriPort, uriDB string
	if uri != "" {
		parsed, err := url.Parse(uri)
		if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
			return conn, fmt.Errorf("Secret %s/%s contains an invalid PostgreSQL URI", s.namespace, s.secret)
		}
		if parsed.User != nil {
			uriUser = parsed.User.Username()
			uriPassword, _ = parsed.User.Password()
		}
		uriPort, uriDB = parsed.Port(), strings.TrimPrefix(parsed.Path, "/")
	}
	conn.host = service + "." + s.namespace + ".svc"
	conn.port = defaultValue(get("port"), defaultValue(uriPort, "5432"))
	conn.user = defaultValue(get("user"), defaultValue(get("username"), uriUser))
	password := defaultValue(get("password"), uriPassword)
	if conn.user == "" || password == "" {
		return conn, fmt.Errorf("Secret %s/%s requires user or username and password keys", s.namespace, s.secret)
	}
	if port, err := strconv.Atoi(conn.port); err != nil || port < 1 || port > 65535 {
		return conn, fmt.Errorf("Secret %s/%s has an invalid port", s.namespace, s.secret)
	}
	for _, field := range []string{conn.host, conn.port, conn.user, password} {
		if strings.ContainsAny(field, "\r\n\x00") {
			return conn, fmt.Errorf("credential cannot be represented in a PostgreSQL password file")
		}
	}
	file, err := os.CreateTemp("", "dba-toolbox-pgpass-*")
	if err != nil {
		return conn, err
	}
	conn.passfile = file.Name()
	_, writeErr := fmt.Fprintln(file, strings.Join([]string{passEscape(conn.host), conn.port, "*", passEscape(conn.user), passEscape(password)}, ":"))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		conn.close()
		if writeErr != nil {
			return conn, writeErr
		}
		return conn, closeErr
	}
	conn.selection, conn.sslmode = s, c.sslmode
	if conn.database == "" {
		conn.database = defaultValue(get("dbname"), defaultValue(uriDB, "postgres"))
		if c.interactive {
			dbs, err := conn.rows(c.ctx, "SELECT datname FROM pg_catalog.pg_database WHERE datallowconn AND NOT datistemplate AND pg_catalog.has_database_privilege(datname, 'CONNECT') ORDER BY datname")
			if err != nil {
				conn.close()
				return conn, err
			}
			conn.database, err = c.pick("Database on "+s.cluster, dbs)
			if err != nil {
				conn.close()
				return conn, err
			}
		}
	}
	return conn, nil
}

func passEscape(s string) string { return strings.NewReplacer("\\", "\\\\", ":", "\\:").Replace(s) }
func ident(s string) string      { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func literal(s string) string {
	return "E'" + strings.NewReplacer("\\", "\\\\", "'", "''").Replace(s) + "'"
}
func conninfo(s string) string {
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(s) + "'"
}

func (p connection) close() { _ = os.Remove(p.passfile) }
func (p connection) label() string {
	return p.operator + ":" + path.Join(p.namespace, p.cluster) + "/" + p.database
}

func (p connection) env() []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") && key != "PGSSLROOTCERT" {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "PGHOST="+p.host, "PGPORT="+p.port, "PGUSER="+p.user,
		"PGDATABASE="+p.database, "PGPASSFILE="+p.passfile, "PGSSLMODE="+p.sslmode,
		"PGCONNECT_TIMEOUT=10", "PGGSSENCMODE=disable")
}

func (p connection) sql(ctx context.Context, statement string) ([]byte, error) {
	return run(ctx, p.env(), strings.NewReader(statement+"\n"), "psql", "-XwqAt0", "-v", "ON_ERROR_STOP=1", "-f", "-")
}

func (p connection) rows(ctx context.Context, statement string) ([]string, error) {
	out, err := p.sql(ctx, statement)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

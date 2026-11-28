package source

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/engine"
)

// A Docker app's databases are dumped as well as copied: each database in
// each database container gets a dump under docker/databases/<container>/,
// with the users and roles beside them. A restore test loads PostgreSQL
// dumps it finds into a fresh server, and any of them can be loaded into a
// replacement whose volume copy won't start.

// dbEngine says which database a container runs, from its image, or "".
func dbEngine(image string) string {
	name := strings.ToLower(image)
	if i := strings.LastIndex(name, "@"); i >= 0 {
		name = name[:i]
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	base := path.Base(name)
	switch {
	case strings.Contains(base, "postgres") || strings.Contains(base, "postgis") || strings.Contains(base, "timescale") ||
		strings.Contains(base, "pgvector") || base == "supabase-db":
		return "postgres"
	case strings.Contains(base, "mysql") || strings.Contains(base, "mariadb") || strings.Contains(base, "percona"):
		return "mysql"
	case base == "mongo" || strings.Contains(base, "mongodb"):
		return "mongodb"
	}
	return ""
}

// mysqlSystemDBs are MySQL's own databases: users are saved separately.
var mysqlSystemDBs = map[string]bool{"information_schema": true, "performance_schema": true, "mysql": true, "sys": true}

// dumpContainerDatabases dumps every database in the app's running database
// containers. A dump that fails is a warning, not a failed backup: the
// volume copy is still there, but someone should know the dump isn't.
func dumpContainerDatabases(ctx context.Context, cs []dockerContainer, b *engine.Builder, log engine.Logger) []string {
	var done []string
	for _, c := range cs {
		kind := dbEngine(c.Image)
		if kind == "" || !c.Run {
			continue
		}
		s := Spec{Kind: kind, Container: c.Name}
		dir := "docker/databases/" + c.Name + "/"
		fail := func(what string, err error) {
			b.Warn("the %s in container %s couldn't be dumped (%v), so this backup has only a copy of its files, which may not open if the database was busy", what, c.Name, err)
		}
		if kind == "mongodb" {
			env, err := containerEnv(ctx, c.Name)
			if err != nil {
				fail("MongoDB databases", err)
				continue
			}
			script := "exec mongodump --archive"
			e := map[string]string{}
			if u := env["MONGO_INITDB_ROOT_USERNAME"]; u != "" {
				e["BP_MU"], e["BP_MP"] = u, env["MONGO_INITDB_ROOT_PASSWORD"]
				script += ` --username "$BP_MU" --password "$BP_MP" --authenticationDatabase admin`
			}
			log("dumping the MongoDB databases in container %s", c.Name)
			if _, err := streamCommand(ctx, b, dir+"all.archive", toolCmd(ctx, s, e, "sh", "-c", script)); err != nil {
				fail("MongoDB databases", err)
				continue
			}
			done = append(done, c.Name+": all")
			continue
		}
		if err := resolveCredentials(ctx, &s); err != nil {
			fail("databases", err)
			continue
		}
		var names []string
		var err error
		if kind == "postgres" {
			names, err = postgresDatabases(ctx, s)
		} else {
			names, err = mysqlDatabases(ctx, s)
		}
		if err != nil {
			fail("databases", err)
			continue
		}
		for _, db := range names {
			one := s
			one.Database = db
			log("dumping database %s in container %s", db, c.Name)
			var cmd = toolCmd(ctx, one, pgEnv(one), "pg_dump", PostgresDumpArgs(one)...)
			file := dir + safeFileName(db) + ".dump"
			if kind == "mysql" {
				_, tool := mysqlTools(ctx, one)
				args := MySQLDumpArgs(one)
				if tool == "mariadb-dump" {
					args = removeArg(args, "--set-gtid-purged=OFF")
				}
				cmd, file = toolCmd(ctx, one, myEnv(one), tool, args...), dir+safeFileName(db)+".sql"
			}
			if _, err := streamCommand(ctx, b, file, cmd); err != nil {
				fail("database "+db, err)
				continue
			}
			done = append(done, c.Name+": "+db)
		}
		// Users and roles: without them the app's own login doesn't exist on a
		// new database server.
		if kind == "postgres" {
			if _, err := streamCommand(ctx, b, dir+"globals.sql", toolCmd(ctx, s, pgEnv(s), "pg_dumpall", append(pgConnArgs(s), "--globals-only", "--no-password")...)); err != nil {
				fail("users and roles", err)
			}
		} else if err := addMySQLUsers(ctx, s, b, dir+"users.sql"); err != nil {
			fail("users", err)
		}
	}
	return done
}

func postgresDatabases(ctx context.Context, s Spec) ([]string, error) {
	out, err := runOutput(toolCmd(ctx, s, pgEnv(s), "psql", append(pgConnArgs(s), "-X", "-At", "--no-password", "-d", s.Database,
		"-c", "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1")...))
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

func mysqlDatabases(ctx context.Context, s Spec) ([]string, error) {
	client, _ := mysqlTools(ctx, s)
	out, err := runOutput(toolCmd(ctx, s, myEnv(s), client, append(myConnArgs(s), "-N", "-B", "-e", "SHOW DATABASES")...))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Fields(out) {
		if !mysqlSystemDBs[n] {
			names = append(names, n)
		}
	}
	return names, nil
}

// addMySQLUsers saves the statements that recreate the server's own users
// and their grants (not its built-in accounts).
func addMySQLUsers(ctx context.Context, s Spec, b *engine.Builder, name string) error {
	sql, err := MySQLUsersSQL(ctx, s)
	if err != nil {
		return err
	}
	_, err = b.AddReader(ctx, name, 0o600, time.Now(), strings.NewReader(sql))
	return err
}

// MySQLUsersSQL returns CREATE USER and GRANT statements for the server's
// accounts, leaving out root and the built-in ones.
func MySQLUsersSQL(ctx context.Context, s Spec) (string, error) {
	client, _ := mysqlTools(ctx, s)
	run := func(q string) (string, error) {
		return runOutput(toolCmd(ctx, s, myEnv(s), client, append(myConnArgs(s), "-N", "-B", "-r", "-e", q)...))
	}
	list, err := run(`SELECT CONCAT(QUOTE(user),'@',QUOTE(host)) FROM mysql.user WHERE user NOT IN ('root','mysql.sys','mysql.session','mysql.infoschema','mariadb.sys','healthcheck','') ORDER BY user, host`)
	if err != nil {
		return "", err
	}
	var q strings.Builder
	accounts := strings.Fields(list)
	for _, a := range accounts {
		fmt.Fprintf(&q, "SHOW CREATE USER %s; SHOW GRANTS FOR %s; ", a, a)
	}
	var out strings.Builder
	out.WriteString("-- Users and grants, saved by BackupProof. Load with: mysql -u root -p < users.sql\n")
	if len(accounts) == 0 {
		return out.String(), nil
	}
	stmts, err := run(q.String())
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimSpace(stmts), "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if strings.HasPrefix(line, "CREATE USER") {
			line = "CREATE USER IF NOT EXISTS" + strings.TrimPrefix(line, "CREATE USER")
		}
		out.WriteString(line + ";\n")
	}
	return out.String(), nil
}

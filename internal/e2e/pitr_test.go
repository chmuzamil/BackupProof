package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/agent"
	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/server"
)

// TestPointInTimeRecovery backs up real PostgreSQL, MySQL and MariaDB
// servers with point-in-time recovery on, copies their change log, proves
// the copies replay in a restore test, and puts each database back as it was
// at a moment between two sets of changes. It needs Docker, so it runs in its
// own CI workflow (BP_PITR_TEST=1).
func TestPointInTimeRecovery(t *testing.T) {
	if os.Getenv("BP_PITR_TEST") == "" {
		t.Skip("set BP_PITR_TEST=1 to run against real databases in Docker")
	}
	old := engine.Version
	engine.Version = "backupproof/1.2.0"
	defer func() { engine.Version = old }()
	for _, db := range []pitrDB{
		{name: "postgres", image: "postgres:17", kind: "postgres", user: "postgres", env: []string{"POSTGRES_PASSWORD=pw", "POSTGRES_DB=shop"}},
		{name: "mysql", image: "mysql:8.4", kind: "mysql", user: "root", password: "pw", env: []string{"MYSQL_ROOT_PASSWORD=pw", "MYSQL_DATABASE=shop"}},
		{name: "mariadb", image: "mariadb:11.4", kind: "mysql", user: "root", password: "pw", env: []string{"MARIADB_ROOT_PASSWORD=pw", "MARIADB_DATABASE=shop"}, args: []string{"--log-bin=mysql-bin", "--binlog-format=ROW"}},
	} {
		t.Run(db.name, func(t *testing.T) { testPITR(t, db) })
	}
}

type pitrDB struct {
	name, image, kind, user, password string
	env, args                         []string
}

func (d pitrDB) container() string { return "bp-pitr-" + d.name }

// sql runs a statement in the database container and returns its output.
func (d pitrDB) sql(t *testing.T, db, q string) string {
	t.Helper()
	var args []string
	if d.kind == "postgres" {
		args = []string{"exec", d.container(), "psql", "-U", d.user, "-d", db, "-X", "-At", "-v", "ON_ERROR_STOP=1", "-c", q}
	} else {
		client := "mysql"
		if d.name == "mariadb" {
			client = "mariadb"
		}
		args = []string{"exec", "-e", "MYSQL_PWD=" + d.password, d.container(), client, "-u" + d.user, "-N", "-B", db, "-e", q}
	}
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", q, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (d pitrDB) count(t *testing.T, db string) int {
	t.Helper()
	n, err := strconv.Atoi(d.sql(t, db, "SELECT count(*) FROM orders"))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (d pitrDB) now(t *testing.T) time.Time {
	t.Helper()
	q := "SELECT extract(epoch from clock_timestamp())"
	if d.kind == "mysql" {
		q = "SELECT UNIX_TIMESTAMP(NOW(6))"
	}
	f, err := strconv.ParseFloat(d.sql(t, "shop", q), 64)
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(0, int64(f*1e9)).UTC()
}

func (d pitrDB) start(t *testing.T) {
	_ = exec.Command("docker", "rm", "-f", d.container()).Run()
	args := []string{"run", "-d", "--name", d.container()}
	for _, e := range d.env {
		args = append(args, "-e", e)
	}
	args = append(append(args, d.image), d.args...)
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("starting %s: %v\n%s", d.image, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", d.container()).Run() })
	deadline := time.Now().Add(3 * time.Minute)
	for {
		var err error
		if d.kind == "postgres" {
			err = exec.Command("docker", "exec", d.container(), "psql", "-h", "127.0.0.1", "-U", d.user, "-d", "shop", "-c", "select 1").Run()
		} else {
			client := "mysql"
			if d.name == "mariadb" {
				client = "mariadb"
			}
			err = exec.Command("docker", "exec", "-e", "MYSQL_PWD="+d.password, d.container(), client, "-h127.0.0.1", "-u"+d.user, "shop", "-e", "select 1").Run()
		}
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", "--tail", "30", d.container()).CombinedOutput()
			t.Fatalf("%s didn't start: %v\n%s", d.image, err, logs)
		}
		time.Sleep(2 * time.Second)
	}
}

func testPITR(t *testing.T, d pitrDB) {
	ctx := context.Background()
	d.start(t)
	d.sql(t, "shop", "CREATE TABLE orders (id int PRIMARY KEY, note varchar(40))")
	insert := func(from, to int) {
		var vals []string
		for i := from; i <= to; i++ {
			vals = append(vals, fmt.Sprintf("(%d, 'order %d')", i, i))
		}
		d.sql(t, "shop", "INSERT INTO orders VALUES "+strings.Join(vals, ","))
	}
	insert(1, 10)

	dir := t.TempDir()
	srv, err := server.New(server.Config{DataDir: filepath.Join(dir, "server"), NoLocalAgent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	a := &api{t: t, base: ts.URL, c: &http.Client{Jar: jar}}
	var setup struct{ CSRF string }
	a.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "a-long-admin-password"}, &setup)
	a.csrf = setup.CSRF
	a.do("PUT", "/api/settings/tsa", map[string]any{"urls": []string{}}, &map[string]bool{})
	var tok struct{ Token string }
	a.do("POST", "/api/agents/enroll-token", nil, &tok)
	if _, err := agent.Enroll(ctx, ts.URL, tok.Token, "db", filepath.Join(dir, "agent")); err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(filepath.Join(dir, "agent"))
	if err != nil {
		t.Fatal(err)
	}
	var agents []server.Agent
	a.do("GET", "/api/agents", nil, &agents)
	var repo struct{ ID int64 }
	a.do("POST", "/api/repositories", map[string]any{"name": "main", "backend": map[string]any{"type": "local", "path": filepath.Join(dir, "repo")}, "password": "repository-password-123"}, &repo)
	spec := map[string]any{"kind": d.kind, "container": d.container(), "user": d.user, "database": "shop", "pitr": map[string]int{"everyMinutes": 15, "keepDays": 7}}
	if d.password != "" {
		spec["password"] = d.password
	}
	var src struct{ ID int64 }
	if code := a.do("POST", "/api/sources", map[string]any{"name": "shop-" + d.name, "agentId": agents[0].ID, "repoId": repo.ID, "spec": spec,
		"backupCron": "@daily", "drillCron": "0 4 * * 0", "enabled": true}, &src); code != 200 {
		t.Fatalf("saving the item: HTTP %d", code)
	}
	run := func(kind string) {
		t.Helper()
		var r struct{ JobID int64 }
		if code := a.do("POST", fmt.Sprintf("/api/sources/%d/run", src.ID), map[string]string{"kind": kind}, &r); code != 200 {
			t.Fatalf("starting a %s: HTTP %d", kind, code)
		}
		poll(t, ctx, ag)
	}
	type check struct {
		Name, Detail string
		Passed       bool
	}
	type status struct {
		LastDrill *struct {
			Passed    bool
			Predicate struct{ Checks []check }
		}
		PITR *server.PITRStatus
	}
	lastJob := func(kind string) map[string]any {
		var jobs []map[string]any
		a.do("GET", fmt.Sprintf("/api/jobs?source=%d&limit=50", src.ID), nil, &jobs)
		for _, j := range jobs {
			if j["kind"] == kind {
				return j
			}
		}
		return nil
	}
	drillChecks := func() []check {
		t.Helper()
		var st status
		a.do("GET", fmt.Sprintf("/api/sources/%d", src.ID), nil, &st)
		if st.LastDrill == nil || !st.LastDrill.Passed {
			if j := lastJob("drill"); j != nil {
				t.Logf("restore test job: %v\n%v", j["error"], j["log"])
			}
			t.Fatalf("the restore test didn't pass: %+v", st.LastDrill)
		}
		return st.LastDrill.Predicate.Checks
	}
	hasCheck := func(checks []check, name string) bool {
		for _, c := range checks {
			if c.Name == name && c.Passed {
				return true
			}
		}
		return false
	}

	// The backup, then its first restore test, from the backup alone.
	run("backup")
	if j := lastJob("backup"); j == nil || j["state"] != "succeeded" {
		t.Fatalf("backup: %v", j)
	}
	poll(t, ctx, ag)
	checks := drillChecks()
	if d.kind == "postgres" && !hasCheck(checks, "point-in-time-recovery") {
		t.Errorf("a PostgreSQL backup with point-in-time recovery wasn't started from its own files: %+v", checks)
	}

	// Changes before and after the moment to go back to.
	insert(11, 20)
	time.Sleep(1500 * time.Millisecond)
	moment := d.now(t)
	time.Sleep(1500 * time.Millisecond)
	d.sql(t, "shop", "DELETE FROM orders WHERE id <= 5")
	insert(21, 30)
	time.Sleep(2 * time.Second) // so the table statistics have caught up

	run("logs")
	if j := lastJob("logs"); j != nil && j["state"] == "failed" {
		t.Fatalf("copying the change log: %v\n%v", j["error"], j["log"])
	}
	var st status
	a.do("GET", fmt.Sprintf("/api/sources/%d", src.ID), nil, &st)
	if st.PITR == nil || len(st.PITR.Windows) != 1 || st.PITR.Windows[0].To.Before(moment) || st.PITR.Problem != "" {
		t.Fatalf("recovery window: %+v", st.PITR)
	}

	// A restore test replays the change log on the backup.
	run("drill")
	checks = drillChecks()
	if !hasCheck(checks, "change-log-from-storage") || !hasCheck(checks, "point-in-time-recovery") {
		t.Errorf("the restore test didn't replay the change log: %+v", checks)
	}

	// Put the database back as it was at the moment, into a new database.
	restore := func(body map[string]any, into string, want int) {
		t.Helper()
		var r struct{ JobID int64 }
		if code := a.do("POST", fmt.Sprintf("/api/sources/%d/restore-db", src.ID), body, &r); code != 200 {
			t.Fatalf("restore %v: HTTP %d", body, code)
		}
		poll(t, ctx, ag)
		var job map[string]any
		a.do("GET", fmt.Sprintf("/api/jobs/%d", r.JobID), nil, &job)
		if job["state"] != "succeeded" {
			t.Fatalf("restore %v: %v\n%v", body, job["error"], job["log"])
		}
		if got := d.count(t, into); got != want {
			t.Errorf("restored into %s: %d orders, want %d", into, got, want)
		}
	}
	restore(map[string]any{"pointInTime": moment.Format(time.RFC3339Nano), "dbTarget": "shop_moment"}, "shop_moment", 20)
	if got := d.count(t, "shop"); got != 25 {
		t.Errorf("the original database changed: %d orders", got)
	}
	if d.kind == "postgres" {
		// The backup itself, as it was taken.
		var pts struct{ Points []struct{ SnapshotID string } }
		a.do("GET", fmt.Sprintf("/api/sources/%d/restore-points", src.ID), nil, &pts)
		restore(map[string]any{"snapshotId": pts.Points[0].SnapshotID, "dbTarget": "shop_backup"}, "shop_backup", 10)

		// Turning point-in-time recovery off removes the replication slot.
		var cur struct{ Source map[string]any }
		a.do("GET", fmt.Sprintf("/api/sources/%d", src.ID), nil, &cur)
		s := cur.Source
		sp := s["spec"].(map[string]any)
		delete(sp, "pitr")
		if code := a.do("PUT", fmt.Sprintf("/api/sources/%d", src.ID), s, nil); code != 200 {
			t.Fatalf("turning it off: HTTP %d", code)
		}
		poll(t, ctx, ag)
		if n := d.sql(t, "shop", "SELECT count(*) FROM pg_replication_slots"); n != "0" {
			t.Errorf("%s replication slots left", n)
		}
	}
}

func poll(t *testing.T, ctx context.Context, ag *agent.Agent) {
	t.Helper()
	if ran, err := ag.PollOnce(ctx); err != nil || !ran {
		t.Fatalf("no job ran: ran=%v err=%v", ran, err)
	}
}

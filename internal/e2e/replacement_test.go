package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"net/http"

	"github.com/chmuzamil/backupproof/internal/agent"
	"github.com/chmuzamil/backupproof/internal/server"
)

// TestRestoreOntoReplacementServer: the server an item was backed up on is
// gone, and everything goes back from the dashboard onto another one: files
// in their original places, and the database, replacing it only after a copy
// of what was there is saved.
func TestRestoreOntoReplacementServer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	data := filepath.Join(dir, "server")
	srv, err := server.New(server.Config{DataDir: data, NoLocalAgent: true})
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

	enroll := func(name string) *agent.Agent {
		var tok struct{ Token string }
		a.do("POST", "/api/agents/enroll-token", nil, &tok)
		d := filepath.Join(dir, name)
		if _, err := agent.Enroll(ctx, ts.URL, tok.Token, name, d); err != nil {
			t.Fatal(err)
		}
		ag, err := agent.New(d)
		if err != nil {
			t.Fatal(err)
		}
		return ag
	}
	oldServer := enroll("old")
	newServer := enroll("new")
	// The dashboard proves its key to an agent moving to its address.
	if _, err := agent.SetServer(ctx, filepath.Join(dir, "new"), ts.URL); err != nil {
		t.Fatalf("set-server against the real dashboard: %v", err)
	}
	var agents []server.Agent
	a.do("GET", "/api/agents", nil, &agents)
	ids := map[string]int64{}
	for _, ag := range agents {
		ids[ag.Name] = ag.ID
	}
	var repo struct{ ID int64 }
	a.do("POST", "/api/repositories", map[string]any{"name": "disk", "backend": map[string]any{"type": "local", "path": filepath.Join(dir, "repo")}, "password": "repository-password-123"}, &repo)

	site := filepath.Join(dir, "site")
	_ = os.MkdirAll(filepath.Join(site, "img"), 0o755)
	_ = os.WriteFile(filepath.Join(site, "index.html"), []byte("<h1>hello</h1>"), 0o644)
	_ = os.WriteFile(filepath.Join(site, "img", "logo.svg"), []byte("<svg/>"), 0o644)
	dbPath := filepath.Join(dir, "billing.db")
	makeDB(t, dbPath)

	newItem := func(name string, spec map[string]any) int64 {
		var src struct{ ID int64 }
		a.do("POST", "/api/sources", map[string]any{"name": name, "agentId": ids["old"], "repoId": repo.ID, "spec": spec,
			"backupCron": "@daily", "drillCron": "0 4 * * 0"}, &src)
		return src.ID
	}
	files := newItem("site", map[string]any{"kind": "files", "paths": []string{site}})
	billing := newItem("billing", map[string]any{"kind": "sqlite", "paths": []string{dbPath}})
	runJob := func(on *agent.Agent, path string, body any) server.Job {
		t.Helper()
		var r struct{ JobID int64 }
		a.do("POST", path, body, &r)
		for {
			ran, err := on.PollOnce(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var j server.Job
			a.do("GET", fmt.Sprintf("/api/jobs/%d", r.JobID), nil, &j)
			if j.State == "succeeded" || j.State == "failed" {
				return j
			}
			if !ran {
				t.Fatalf("job #%d never ran on that server", r.JobID)
			}
		}
	}
	point := func(id int64) string {
		var pts struct{ Points []struct{ SnapshotID string } }
		a.do("GET", fmt.Sprintf("/api/sources/%d/restore-points", id), nil, &pts)
		if len(pts.Points) == 0 {
			t.Fatalf("item %d has no restore points", id)
		}
		return pts.Points[0].SnapshotID
	}
	for _, id := range []int64{files, billing} {
		if j := runJob(oldServer, fmt.Sprintf("/api/sources/%d/run", id), map[string]string{"kind": "backup"}); j.State != "succeeded" {
			t.Fatalf("backup: %s\n%s", j.Error, j.Log)
		}
		if ran, err := oldServer.PollOnce(ctx); err != nil || !ran {
			t.Fatalf("first restore test did not run: %v", err)
		}
	}

	// The old server is lost with its files.
	if err := os.RemoveAll(site); err != nil {
		t.Fatal(err)
	}
	j := runJob(newServer, fmt.Sprintf("/api/sources/%d/restore", files), map[string]any{"snapshotId": point(files), "agentId": ids["new"]})
	if j.State != "succeeded" {
		t.Fatalf("put back on the new server: %s\n%s", j.Error, j.Log)
	}
	if b, _ := os.ReadFile(filepath.Join(site, "img", "logo.svg")); string(b) != "<svg/>" {
		t.Fatalf("logo.svg after putting back on the new server: %q", b)
	}

	// The database: into a new file on the new server, then replacing the
	// original there, with a copy of what it replaced saved first.
	copyPath := filepath.Join(dir, "billing-new.db")
	j = runJob(newServer, fmt.Sprintf("/api/sources/%d/restore-db", billing), map[string]any{"snapshotId": point(billing), "dbTarget": copyPath, "agentId": ids["new"]})
	if j.State != "succeeded" || countRows(t, copyPath) != 250 {
		t.Fatalf("database into a new file on the new server: %s\n%s", j.Error, j.Log)
	}
	db, _ := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	db.Exec("DELETE FROM invoices WHERE rowid > 10")
	db.Close()
	j = runJob(newServer, fmt.Sprintf("/api/sources/%d/restore-db", billing), map[string]any{"snapshotId": point(billing), "dbReplace": true, "agentId": ids["new"]})
	if j.State != "succeeded" || countRows(t, dbPath) != 250 {
		t.Fatalf("replacing the database on the new server: %s\n%s", j.Error, j.Log)
	}
	var res struct{ SavedCopy string }
	_ = json.Unmarshal(j.Result, &res)
	if res.SavedCopy == "" || countRows(t, res.SavedCopy) != 10 {
		t.Fatalf("the replaced database wasn't saved first: %q\n%s", res.SavedCopy, j.Log)
	}

	// The item moves to the new server, and its backups carry on there.
	var st struct{ Source map[string]any }
	a.do("GET", fmt.Sprintf("/api/sources/%d", files), nil, &st)
	st.Source["agentId"] = ids["new"]
	if code := a.do("PUT", fmt.Sprintf("/api/sources/%d", files), st.Source, nil); code != 200 {
		t.Fatalf("moving the item: HTTP %d", code)
	}
	if j := runJob(newServer, fmt.Sprintf("/api/sources/%d/run", files), map[string]string{"kind": "backup"}); j.State != "succeeded" {
		t.Fatalf("backup on the new server: %s\n%s", j.Error, j.Log)
	}
	if j := runJob(newServer, fmt.Sprintf("/api/sources/%d/run", files), map[string]string{"kind": "drill"}); j.State != "succeeded" {
		t.Fatalf("restore test on the new server: %s\n%s", j.Error, j.Log)
	}
	var after struct{ Status string }
	a.do("GET", fmt.Sprintf("/api/sources/%d", files), nil, &after)
	if after.Status != "proven" {
		t.Fatalf("after moving and backing up on the new server, the item is %q", after.Status)
	}
}

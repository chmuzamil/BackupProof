package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chmuzamil/backupproof/internal/agent"
	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/server"
)

// TestRecoveryDrill acts out losing a server: its items are restore-tested on
// another server, the drill fails while one of them was never backed up, and
// passes once everything on it comes back. It doesn't change the items' own
// restore-test status.
func TestRecoveryDrill(t *testing.T) {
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
		t.Helper()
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
	web, spare := enroll("web"), enroll("spare")
	var agents []server.Agent
	a.do("GET", "/api/agents", nil, &agents)
	ids := map[string]int64{}
	for _, ag := range agents {
		ids[ag.Name] = ag.ID
	}
	var repo struct{ ID int64 }
	a.do("POST", "/api/repositories", map[string]any{"name": "main", "backend": map[string]any{"type": "local", "path": filepath.Join(dir, "repo")}, "password": "repository-password-123"}, &repo)
	docs := filepath.Join(dir, "docs")
	_ = os.MkdirAll(docs, 0o755)
	_ = os.WriteFile(filepath.Join(docs, "a.txt"), []byte("hello"), 0o644)
	item := func(name string) int64 {
		var src struct{ ID int64 }
		a.do("POST", "/api/sources", map[string]any{"name": name, "agentId": ids["web"], "repoId": repo.ID,
			"spec": map[string]any{"kind": "files", "paths": []string{docs}}, "backupCron": "@daily", "drillCron": "0 4 * * 0", "enabled": true}, &src)
		return src.ID
	}
	docsID, neverID := item("docs"), item("never-backed-up")
	var r struct{ JobID int64 }
	a.do("POST", fmt.Sprintf("/api/sources/%d/run", docsID), map[string]string{"kind": "backup"}, &r)
	for i := 0; i < 2; i++ { // the backup, then its first restore test
		if ran, err := web.PollOnce(ctx); err != nil || !ran {
			t.Fatalf("job %d did not run: %v", i, err)
		}
	}
	type status struct {
		LastDrill *struct{ ID int64 }
	}
	var before status
	a.do("GET", fmt.Sprintf("/api/sources/%d", docsID), nil, &before)

	drillPath := fmt.Sprintf("/api/agents/%d/recovery-drills", ids["web"])
	if code := a.do("POST", drillPath, map[string]int64{"testerId": ids["web"]}, nil); code != http.StatusBadRequest {
		t.Errorf("a drill on the server it acts out losing: HTTP %d, want 400", code)
	}
	type drill struct {
		ID         int64
		Finished   string
		Passed     *bool
		TesterName string
		LedgerSeq  int64
		Items      []struct {
			Name, State, Level, Error string
			ProofID                   int64
		}
	}
	var started drill
	if code := a.do("POST", drillPath, map[string]int64{"testerId": ids["spare"]}, &started); code != 200 {
		t.Fatalf("starting a drill: HTTP %d", code)
	}
	if code := a.do("POST", drillPath, map[string]int64{"testerId": ids["spare"]}, nil); code != http.StatusBadRequest {
		t.Errorf("a second drill while one runs: HTTP %d, want 400", code)
	}
	if ran, err := web.PollOnce(ctx); err != nil || ran {
		t.Errorf("the lost server ran part of its own drill: ran=%v err=%v", ran, err)
	}
	if ran, err := spare.PollOnce(ctx); err != nil || !ran {
		t.Fatalf("the drill did not run on the spare server: %v", err)
	}
	var got struct{ Drills []drill }
	a.do("GET", drillPath, nil, &got)
	d := got.Drills[0]
	if d.Finished == "" || d.Passed == nil || *d.Passed || d.TesterName != "spare" || d.LedgerSeq == 0 {
		t.Fatalf("drill with an item never backed up: %+v", d)
	}
	states := map[string]string{}
	var proofID int64
	for _, it := range d.Items {
		states[it.Name] = it.State
		if it.Name == "docs" {
			proofID = it.ProofID
			if it.Level != proof.LevelRestored {
				t.Errorf("docs proved %q, want %q", it.Level, proof.LevelRestored)
			}
		}
	}
	if states["docs"] != "passed" || states["never-backed-up"] != "failed" {
		t.Errorf("item results: %+v", d.Items)
	}
	openAlerts := func() map[string]bool {
		var alerts []struct{ Kind string }
		a.do("GET", "/api/alerts?open=1", nil, &alerts)
		out := map[string]bool{}
		for _, al := range alerts {
			out[al.Kind] = true
		}
		return out
	}
	if !openAlerts()["recovery-drill-failed"] {
		t.Error("a failed drill raised no alert")
	}

	// The item's proof is an ordinary signed restore test, made on the spare server.
	var bundle proof.Bundle
	a.do("GET", fmt.Sprintf("/api/proofs/%d/bundle", proofID), nil, &bundle)
	if rep := proof.VerifyBundle(&bundle, proof.VerifyOptions{}); !rep.Valid || rep.Level != proof.LevelRestored || !strings.Contains(rep.Signer, "spare") {
		t.Errorf("drill proof: %+v", rep)
	}
	var after status
	a.do("GET", fmt.Sprintf("/api/sources/%d", docsID), nil, &after)
	if after.LastDrill == nil || after.LastDrill.ID != before.LastDrill.ID {
		t.Errorf("the drill counted as the item's own restore test: %+v then %+v", before.LastDrill, after.LastDrill)
	}

	// Once everything on the server is backed up, the drill passes.
	if code := a.do("DELETE", fmt.Sprintf("/api/sources/%d", neverID), nil, nil); code != 200 {
		t.Fatalf("removing the item: HTTP %d", code)
	}
	a.do("POST", drillPath, map[string]int64{"testerId": ids["spare"]}, &started)
	if ran, err := spare.PollOnce(ctx); err != nil || !ran {
		t.Fatalf("the second drill did not run: %v", err)
	}
	a.do("GET", drillPath, nil, &got)
	if d := got.Drills[0]; d.Passed == nil || !*d.Passed || len(d.Items) != 1 {
		t.Fatalf("drill of a fully backed-up server: %+v", d)
	}
	if openAlerts()["recovery-drill-failed"] {
		t.Error("the alert stayed open after a drill passed")
	}
	var plan struct{ Text string }
	a.do("GET", fmt.Sprintf("/api/agents/%d/recovery-plan", ids["web"]), nil, &plan)
	if !strings.Contains(plan.Text, "brought all 1 items back on spare") {
		t.Errorf("the recovery plan doesn't report the drill:\n%s", plan.Text)
	}

	// Planned drills: every 30 or 90 days, on another server.
	planPath := fmt.Sprintf("/api/agents/%d/recovery-drill-plan", ids["web"])
	for _, c := range []struct {
		body map[string]int64
		want int
	}{
		{map[string]int64{"testerId": ids["spare"], "everyDays": 30}, 200},
		{map[string]int64{"testerId": ids["web"], "everyDays": 30}, 400},
		{map[string]int64{"testerId": ids["spare"], "everyDays": 7}, 400},
		{map[string]int64{"everyDays": 0}, 200},
	} {
		if code := a.do("PUT", planPath, c.body, nil); code != c.want {
			t.Errorf("plan %v: HTTP %d, want %d", c.body, code, c.want)
		}
	}
}

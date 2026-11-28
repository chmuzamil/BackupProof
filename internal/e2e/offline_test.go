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
	"time"

	"github.com/chmuzamil/backupproof/internal/agent"
	"github.com/chmuzamil/backupproof/internal/server"
)

// TestBackupsWhileDashboardIsDown: a backup due while the dashboard can't be
// reached runs on the agent, is reported when the dashboard is back, and is
// recorded like any other: a job, a verified proof, and the first restore
// test after it. A report sent twice counts once.
func TestBackupsWhileDashboardIsDown(t *testing.T) {
	ctx := context.Background()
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
	agentDir := filepath.Join(dir, "agent")
	if _, err := agent.Enroll(ctx, ts.URL, tok.Token, "web", agentDir); err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var agents []server.Agent
	a.do("GET", "/api/agents", nil, &agents)
	var repo struct{ ID int64 }
	a.do("POST", "/api/repositories", map[string]any{"name": "disk", "backend": map[string]any{"type": "local", "path": filepath.Join(dir, "repo")}, "password": "repository-password-123"}, &repo)
	site := filepath.Join(dir, "site")
	_ = os.MkdirAll(site, 0o755)
	_ = os.WriteFile(filepath.Join(site, "index.html"), []byte("<h1>hello</h1>"), 0o644)
	var src struct{ ID int64 }
	a.do("POST", "/api/sources", map[string]any{"name": "site", "agentId": agents[0].ID, "repoId": repo.ID,
		"spec": map[string]any{"kind": "files", "paths": []string{site}}, "backupCron": "0 3 * * *", "drillCron": "0 4 * * 0", "enabled": true}, &src)

	// While the dashboard answers, the agent learns the item's due times.
	if _, err := ag.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	runs := ag.StandbyRuns(src.ID)
	if len(runs) < 7 {
		t.Fatalf("standby due times: %v", runs)
	}

	// The dashboard is unreachable from before the first due time until well
	// after it: the agent runs that backup itself.
	ag.RunDue(ctx, runs[0].Add(11*time.Minute))
	reports, _ := filepath.Glob(filepath.Join(agentDir, "offline", "*.json"))
	if len(reports) != 1 {
		t.Fatalf("%d reports kept, want 1", len(reports))
	}
	raw, _ := os.ReadFile(reports[0])
	if strings.Contains(string(raw), "repository-password-123") {
		t.Fatal("the report on disk holds the storage password")
	}
	// The same due time doesn't run twice.
	ag.RunDue(ctx, runs[0].Add(12*time.Minute))
	if again, _ := filepath.Glob(filepath.Join(agentDir, "offline", "*.json")); len(again) != 1 {
		t.Fatalf("the backup ran again: %d reports", len(again))
	}

	// The dashboard is back: the report goes in, and the restore test follows.
	if _, err := ag.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(agentDir, "offline", "*.json")); len(left) != 0 {
		t.Fatalf("reports left after the dashboard came back: %v", left)
	}
	var jobs []server.Job
	a.do("GET", fmt.Sprintf("/api/jobs?source=%d", src.ID), nil, &jobs)
	var offline *server.Job
	for i := range jobs {
		if strings.HasPrefix(jobs[i].Trigger, "offline:") {
			offline = &jobs[i]
		}
	}
	if offline == nil || offline.State != "succeeded" {
		t.Fatalf("the offline backup wasn't recorded: %+v", jobs)
	}
	var detail server.Job
	a.do("GET", fmt.Sprintf("/api/jobs/%d", offline.ID), nil, &detail)
	if !strings.Contains(detail.Log, "couldn't be reached") || !strings.Contains(detail.Log, "snapshot") {
		t.Fatalf("the offline backup's log: %q", detail.Log)
	}
	for i := 0; i < 3; i++ {
		if ran, err := ag.PollOnce(ctx); err != nil || !ran {
			break
		}
	}
	var st struct{ Status string }
	a.do("GET", fmt.Sprintf("/api/sources/%d", src.ID), nil, &st)
	if st.Status != "proven" {
		t.Fatalf("after the offline backup and its restore test, the item is %q", st.Status)
	}

	// A report resent (the answer was lost) is recorded once.
	if err := os.MkdirAll(filepath.Join(agentDir, "offline"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reports[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ag.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var after []server.Job
	a.do("GET", fmt.Sprintf("/api/jobs?source=%d", src.ID), nil, &after)
	n := 0
	for _, j := range after {
		if strings.HasPrefix(j.Trigger, "offline:") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d offline jobs after resending the report, want 1", n)
	}
}

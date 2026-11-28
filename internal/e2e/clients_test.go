package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/chmuzamil/backupproof/internal/agent"
	"github.com/chmuzamil/backupproof/internal/server"
)

// An account limited to a client sees that client's items, their jobs,
// proofs and alerts, and nothing else: no other client's item by any route,
// and none of the dashboard's servers' discoveries, storage, settings,
// accounts, activity or shared ledger. Alerts about a client's items also go
// to the client's own channel.
func TestClientAccountSeesOnlyItsClient(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srv, err := server.New(server.Config{DataDir: filepath.Join(dir, "server"), NoLocalAgent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// The clients' own alert channels.
	var mu sync.Mutex
	got := map[string][]string{}
	hook := func(name string) string {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got[name] = append(got[name], string(b))
			mu.Unlock()
		}))
		t.Cleanup(h.Close)
		return h.URL
	}

	jar, _ := cookiejar.New(nil)
	admin := &api{t: t, base: ts.URL, c: &http.Client{Jar: jar}}
	var setup struct{ CSRF string }
	admin.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "a-long-admin-password"}, &setup)
	admin.csrf = setup.CSRF
	admin.do("PUT", "/api/settings/tsa", map[string]any{"urls": []string{}}, &map[string]bool{})
	var acme, other struct{ ID int64 }
	admin.do("POST", "/api/clients", map[string]any{"name": "Acme", "notify": map[string]string{"webhookUrl": hook("acme")}}, &acme)
	admin.do("POST", "/api/clients", map[string]any{"name": "Other Co", "notify": map[string]string{"webhookUrl": hook("other")}}, &other)
	if code := admin.do("POST", "/api/users", map[string]any{"username": "boss", "password": "client-password-1", "role": "admin", "clientId": acme.ID}, nil); code != 400 {
		t.Errorf("made an administrator limited to a client: %d", code)
	}
	admin.do("POST", "/api/users", map[string]any{"username": "alice", "password": "client-password-1", "role": "operator", "clientId": acme.ID}, &map[string]int64{})

	var tok struct{ Token string }
	admin.do("POST", "/api/agents/enroll-token", nil, &tok)
	agentDir := filepath.Join(dir, "agent")
	if _, err := agent.Enroll(ctx, ts.URL, tok.Token, "web", agentDir); err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var agents []server.Agent
	admin.do("GET", "/api/agents", nil, &agents)
	var repo struct{ ID int64 }
	admin.do("POST", "/api/repositories", map[string]any{"name": "disk", "backend": map[string]any{"type": "local", "path": filepath.Join(dir, "repo")}, "password": "repository-password-123"}, &repo)
	item := func(name string, clientID int64) int64 {
		folder := filepath.Join(dir, name)
		_ = os.MkdirAll(folder, 0o755)
		_ = os.WriteFile(filepath.Join(folder, "index.html"), []byte(name), 0o644)
		var src struct{ ID int64 }
		admin.do("POST", "/api/sources", map[string]any{"name": name, "agentId": agents[0].ID, "repoId": repo.ID,
			"spec": map[string]any{"kind": "files", "paths": []string{folder}}, "backupCron": "manual", "drillCron": "manual", "enabled": true}, &src)
		admin.do("PUT", fmt.Sprintf("/api/sources/%d/client", src.ID), map[string]any{"clientId": clientID}, &map[string]bool{})
		return src.ID
	}
	mine, theirs := item("acme-site", acme.ID), item("other-site", other.ID)
	unassigned := item("own-site", 0)
	for _, id := range []int64{mine, theirs, unassigned} {
		admin.do("POST", fmt.Sprintf("/api/sources/%d/run", id), map[string]string{"kind": "backup"}, &map[string]int64{})
	}
	for i := 0; i < 6; i++ {
		if ran, err := ag.PollOnce(ctx); err != nil || !ran {
			break
		}
	}

	ajar, _ := cookiejar.New(nil)
	alice := &api{t: t, base: ts.URL, c: &http.Client{Jar: ajar}}
	var login struct {
		CSRF string
		User server.User
	}
	alice.do("POST", "/api/login", map[string]string{"username": "alice", "password": "client-password-1"}, &login)
	alice.csrf = login.CSRF
	if login.User.ClientName != "Acme" {
		t.Errorf("signed in as %+v", login.User)
	}

	var srcs []server.Source
	alice.do("GET", "/api/sources", nil, &srcs)
	if len(srcs) != 1 || srcs[0].ID != mine {
		t.Fatalf("items seen: %+v", srcs)
	}
	var dash struct {
		Sources []server.SourceStatus
		Agents  []server.Agent
		Notices []any
	}
	alice.do("GET", "/api/dashboard", nil, &dash)
	if len(dash.Sources) != 1 || len(dash.Notices) != 0 {
		t.Errorf("home page: %d items, %d notices", len(dash.Sources), len(dash.Notices))
	}
	for _, a := range dash.Agents {
		if len(a.Inventory) != 0 {
			t.Error("the home page shows what discovery found on a server")
		}
	}
	alice.do("GET", "/api/agents", nil, &agents)
	for _, a := range agents {
		if len(a.Inventory) != 0 {
			t.Error("the servers list shows what discovery found on a server")
		}
	}
	var jobs []server.Job
	alice.do("GET", "/api/jobs", nil, &jobs)
	for _, j := range jobs {
		if j.SourceID != mine {
			t.Errorf("sees job #%d of item %d", j.ID, j.SourceID)
		}
	}
	if len(jobs) == 0 {
		t.Error("sees no jobs of its own item")
	}
	alice.do("GET", fmt.Sprintf("/api/jobs?source=%d", theirs), nil, &jobs)
	if len(jobs) != 0 {
		t.Error("sees another client's jobs by asking for them")
	}
	var proofs []struct {
		ID       int64
		SourceID *int64
	}
	alice.do("GET", "/api/proofs", nil, &proofs)
	if len(proofs) == 0 {
		t.Error("sees no proofs of its own item")
	}
	for _, p := range proofs {
		if p.SourceID == nil || *p.SourceID != mine {
			t.Errorf("sees proof #%d", p.ID)
		}
	}
	var allProofs []struct {
		ID       int64
		SourceID *int64
	}
	admin.do("GET", "/api/proofs", nil, &allProofs)
	var allJobs []server.Job
	admin.do("GET", "/api/jobs", nil, &allJobs)
	for _, p := range allProofs {
		if p.SourceID != nil && *p.SourceID != mine {
			if code := alice.do("GET", fmt.Sprintf("/api/proofs/%d", p.ID), nil, nil); code != 404 {
				t.Errorf("another client's proof #%d: %d", p.ID, code)
			}
		}
	}
	for _, j := range allJobs {
		if j.SourceID != mine {
			if code := alice.do("GET", fmt.Sprintf("/api/jobs/%d", j.ID), nil, nil); code != 404 {
				t.Errorf("another client's job #%d: %d", j.ID, code)
			}
		}
	}

	// Other items, by every item route.
	for _, id := range []int64{theirs, unassigned} {
		for _, path := range []string{"/api/sources/%d", "/api/sources/%d/recovery"} {
			if code := alice.do("GET", fmt.Sprintf(path, id), nil, nil); code != 404 {
				t.Errorf("GET "+path+": %d", id, code)
			}
		}
		if code := alice.do("POST", fmt.Sprintf("/api/sources/%d/run", id), map[string]string{"kind": "backup"}, nil); code != 404 {
			t.Errorf("ran a backup of item %d: %d", id, code)
		}
	}
	if code := alice.do("POST", fmt.Sprintf("/api/sources/%d/run", mine), map[string]string{"kind": "backup"}, nil); code != 200 {
		t.Errorf("can't back up its own item: %d", code)
	}
	if code := alice.do("POST", fmt.Sprintf("/api/sources/%d/run", mine), map[string]string{"kind": "check"}, nil); code != 403 {
		t.Errorf("ran a storage check: %d", code)
	}

	// Nothing outside the client's items.
	for _, route := range [][2]string{
		{"GET", "/api/repositories"}, {"GET", "/api/repositories/stats"}, {"GET", "/api/ledger"}, {"GET", "/api/ledger/verify"},
		{"GET", "/api/activity"}, {"GET", "/api/evidence"}, {"GET", "/api/settings/tsa"}, {"GET", "/api/settings/transparency"},
		{"GET", "/metrics"}, {"GET", "/api/app-templates"}, {"GET", "/api/browse"},
		{"GET", fmt.Sprintf("/api/proofs/%d/bundle", proofs[0].ID)},
		{"PUT", fmt.Sprintf("/api/sources/%d", mine)}, {"POST", "/api/sources"},
	} {
		if code := alice.do(route[0], route[1], map[string]any{}, nil); code != 403 {
			t.Errorf("%s %s: %d, want 403", route[0], route[1], code)
		}
	}
	resp, err := alice.c.Get(ts.URL + "/api/evidence/report?from=2000-01-01&to=2100-01-01")
	if err != nil {
		t.Fatal(err)
	}
	report, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(report), "acme-site") || strings.Contains(string(report), "other-site") || strings.Contains(string(report), "own-site") {
		t.Errorf("report (%d) has the wrong items", resp.StatusCode)
	}
	// A removed item's proofs don't join a new item of the same name.
	admin.do("DELETE", fmt.Sprintf("/api/sources/%d", theirs), nil, &map[string]bool{})
	reused := item("other-site", acme.ID)
	resp, err = alice.c.Get(ts.URL + "/api/evidence/report?from=2000-01-01&to=2100-01-01")
	if err != nil {
		t.Fatal(err)
	}
	report, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(report), "other-site") {
		t.Error("the report shows the proofs of a removed item that another client had, under a new item of the same name")
	}
	// Acme's item is then the only one on the storage, so the check is filed under it.
	for _, id := range []int64{reused, unassigned} {
		admin.do("DELETE", fmt.Sprintf("/api/sources/%d", id), nil, &map[string]bool{})
	}

	// A storage health check is about the whole storage, shared with other
	// clients, even though it's filed under one item.
	admin.do("POST", fmt.Sprintf("/api/repositories/%d/check", repo.ID), map[string]any{}, &map[string]any{})
	admin.do("GET", "/api/jobs", nil, &allJobs)
	checks := 0
	for _, j := range allJobs {
		if j.Kind == "check" {
			checks++
			if j.SourceID != mine {
				t.Fatalf("the storage check is filed under item %d, not Acme's", j.SourceID)
			}
			if code := alice.do("GET", fmt.Sprintf("/api/jobs/%d", j.ID), nil, nil); code != 404 {
				t.Errorf("a client account sees the storage check job #%d: %d", j.ID, code)
			}
		}
	}
	if checks == 0 {
		t.Fatal("no storage check was queued; the test needs one")
	}
	alice.do("GET", "/api/jobs", nil, &jobs)
	for _, j := range jobs {
		if j.Kind == "check" {
			t.Errorf("a client account lists the storage check job #%d", j.ID)
		}
	}

	var clients []server.Client
	alice.do("GET", "/api/clients", nil, &clients)
	if len(clients) != 1 || clients[0].Name != "Acme" || clients[0].Notify.WebhookURL != "" {
		t.Errorf("clients seen: %+v", clients)
	}

	// An alert about Acme's item reaches Acme's channel, not the other
	// client's: the backup Alice started fails, its folder gone.
	if err := os.RemoveAll(filepath.Join(dir, "acme-site")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if ran, err := ag.PollOnce(ctx); err != nil || !ran {
			break
		}
	}
	srv.Close() // waits for alerts being sent
	mu.Lock()
	defer mu.Unlock()
	if len(got["acme"]) == 0 || len(got["other"]) != 0 {
		t.Errorf("alerts sent: acme %d, other %d", len(got["acme"]), len(got["other"]))
	}
	for _, m := range got["acme"] {
		var body map[string]string
		_ = json.Unmarshal([]byte(m), &body)
		if !strings.Contains(body["text"], "acme-site") {
			t.Errorf("Acme's alert: %s", m)
		}
	}
}

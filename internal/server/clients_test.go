package server

import (
	"path/filepath"
	"testing"

	"github.com/chmuzamil/backupproof/internal/backend"
	"github.com/chmuzamil/backupproof/internal/source"
)

// A client's own jobs, proofs and alerts are listed however busy other
// clients are: the limit counts only that client's rows.
func TestClientListsAreNotCrowdedOut(t *testing.T) {
	dir := t.TempDir()
	srv, err := New(Config{DataDir: filepath.Join(dir, "s"), NoLocalAgent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	st := srv.store
	res, _ := st.db.Exec("INSERT INTO agents(name,public_key,token_hash,created) VALUES('web','key','hash',?)", now())
	agentID, _ := res.LastInsertId()
	repoID, _ := st.CreateRepository("disk", backend.Config{Type: "local", Path: filepath.Join(dir, "r")}, RepoSecret{Password: "a-long-repository-password"})
	mineC, _ := st.SaveClient(&Client{Name: "Mine"})
	busyC, _ := st.SaveClient(&Client{Name: "Busy"})
	item := func(name string, client int64) int64 {
		id, err := st.SaveSource(&Source{Name: name, AgentID: agentID, RepoID: repoID, BackupCron: "@daily", DrillCron: "@weekly", Enabled: true,
			Spec: source.Spec{Kind: "files", Paths: []string{dir}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = st.SetSourceClient(id, &client)
		return id
	}
	mine, busy := item("mine", mineC), item("busy", busyC)
	st.RaiseAlert("backup-failed", &mine, nil, "mine failed")
	if _, err := st.EnqueueJob("backup", mine, agentID, "manual"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		_, _ = st.db.Exec("INSERT INTO jobs(kind,source_id,agent_id,state,trigger,created) VALUES('backup',?,?,'succeeded','schedule',?)", busy, agentID, now())
		_, _ = st.db.Exec("INSERT INTO alerts(source_id,kind,message,created,resolved) VALUES(?,'backup-failed','busy',?,?)", busy, now(), now())
	}
	jobs, _ := st.ClientJobs(&mineC, 0, 50)
	if len(jobs) != 1 || jobs[0].SourceID != mine {
		t.Errorf("the client's jobs: %+v", jobs)
	}
	alerts, _ := st.ClientAlerts(&mineC, false, 200)
	if len(alerts) != 1 || *alerts[0].SourceID != mine {
		t.Errorf("the client's alerts: %+v", alerts)
	}
	if other, _ := st.ClientJobs(&mineC, busy, 50); len(other) != 0 {
		t.Errorf("another client's item's jobs by asking for it: %d", len(other))
	}
}

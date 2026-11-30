package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/source"
)

// call sends an API request with a token and returns the status and body.
func call(t *testing.T, srv *Server, tok, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func userToken(t *testing.T, srv *Server, name, role string, client *int64) string {
	t.Helper()
	uid, err := srv.store.CreateClientUser(name, "a-long-enough-password", role, client)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := srv.store.CreateAPIToken(uid, "test", role, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestSharedSettings(t *testing.T) {
	f := newPlanFixture(t)
	st := f.srv.store
	a := f.item(t, "a", source.Spec{Kind: "files", Paths: []string{"/a"}}, nil)
	b := f.item(t, "b", source.Spec{Kind: "files", Paths: []string{"/b"}}, nil)
	c := f.item(t, "c", source.Spec{Kind: "files", Paths: []string{"/c"}}, nil)
	client, _ := st.SaveClient(&Client{Name: "Acme"})
	_ = st.SetSourceClient(b.ID, &client)
	admin := adminToken(t, f.srv)
	get := func(id int64) *Source {
		src, err := st.Source(id)
		if err != nil {
			t.Fatal(err)
		}
		return src
	}

	// For the whole client, and item a as well.
	code, body := call(t, f.srv, admin, "POST", "/api/shared-settings",
		`{"name":"Agency","clientId":`+itoa(client)+`,"backupCron":"0 1 * * *","drillCron":"0 5 * * 6","retention":{"keepDaily":7},"proofMaxAgeHours":48,"rpoTargetHours":24,"addItems":[`+itoa(a.ID)+`]}`)
	if code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	var res struct{ ID int64 }
	_ = json.Unmarshal([]byte(body), &res)
	for _, id := range []int64{a.ID, b.ID} {
		src := get(id)
		if src.SharedID == nil || *src.SharedID != res.ID || src.BackupCron != "0 1 * * *" || src.Retention.KeepDaily != 7 || src.ProofMaxAgeHours != 48 || src.RPOTargetHours != 24 {
			t.Errorf("%s doesn't follow: %+v", src.Name, src)
		}
	}
	if src := get(c.ID); src.SharedID != nil || src.BackupCron != "0 2 * * *" {
		t.Errorf("c follows without being asked: %+v", src)
	}

	// Item a keeps its own backup schedule.
	if code, body := call(t, f.srv, admin, "PUT", "/api/sources/"+itoa(a.ID)+"/shared", `{"sharedId":`+itoa(res.ID)+`,"except":["backup","nonsense"]}`); code != 200 {
		t.Fatalf("exception: %d %s", code, body)
	}
	if _, err := st.db.Exec("UPDATE sources SET backup_cron='0 3 * * *' WHERE id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	code, body = call(t, f.srv, admin, "PUT", "/api/shared-settings/"+itoa(res.ID),
		`{"name":"Agency","clientId":`+itoa(client)+`,"backupCron":"30 0 * * *","drillCron":"0 5 * * 6","retention":{"keepDaily":14},"proofMaxAgeHours":48}`)
	if code != 200 {
		t.Fatalf("change: %d %s", code, body)
	}
	if src := get(a.ID); src.BackupCron != "0 3 * * *" || src.Retention.KeepDaily != 14 || strings.Join(src.SharedExcept, ",") != "backup" {
		t.Errorf("a's exception: %+v", src)
	}
	if src := get(b.ID); src.BackupCron != "30 0 * * *" || src.RPOTargetHours != 0 || src.NextBackup != nil {
		t.Errorf("b not changed: %+v", src)
	}

	// Editing b can't quietly drift from them.
	edit := *get(b.ID)
	edit.BackupCron, edit.Retention.KeepDaily = "@hourly", 1
	js, _ := json.Marshal(edit)
	if code, body := call(t, f.srv, admin, "PUT", "/api/sources/"+itoa(b.ID), string(js)); code != 200 {
		t.Fatalf("edit: %d %s", code, body)
	}
	if src := get(b.ID); src.BackupCron != "30 0 * * *" || src.Retention.KeepDaily != 14 {
		t.Errorf("an edit changed shared values: %+v", src)
	}

	// A new item of the client follows them; one taken out of it doesn't.
	if code, _ := call(t, f.srv, admin, "PUT", "/api/sources/"+itoa(c.ID)+"/client", `{"clientId":`+itoa(client)+`}`); code != 200 {
		t.Fatal("moving c")
	}
	if src := get(c.ID); src.SharedID == nil || src.BackupCron != "30 0 * * *" {
		t.Errorf("c under the client doesn't follow: %+v", src)
	}
	if code, _ := call(t, f.srv, admin, "PUT", "/api/sources/"+itoa(b.ID)+"/client", `{"clientId":null}`); code != 200 {
		t.Fatal("moving b")
	}
	if src := get(b.ID); src.SharedID != nil || src.BackupCron != "30 0 * * *" {
		t.Errorf("b out of the client still follows, or lost its values: %+v", src)
	}
	// Only one set of shared settings per client.
	if code, _ := call(t, f.srv, admin, "POST", "/api/shared-settings", `{"name":"Other","clientId":`+itoa(client)+`,"backupCron":"@daily","drillCron":"@weekly"}`); code != 400 {
		t.Errorf("second for a client: %d", code)
	}

	// Removing them leaves the items' values as their own.
	if code, _ := call(t, f.srv, admin, "DELETE", "/api/shared-settings/"+itoa(res.ID), ""); code != 200 {
		t.Fatal("delete")
	}
	if src := get(a.ID); src.SharedID != nil || src.Retention.KeepDaily != 14 {
		t.Errorf("a after removing: %+v", src)
	}

	// Operators can't change them.
	op := userToken(t, f.srv, "op", "operator", nil)
	if code, _ := call(t, f.srv, op, "POST", "/api/shared-settings", `{"name":"X","backupCron":"@daily","drillCron":"@weekly"}`); code != 403 {
		t.Errorf("operator saved shared settings: %d", code)
	}
}

func TestRestoreRequests(t *testing.T) {
	f := newPlanFixture(t)
	st := f.srv.store
	acme, _ := st.SaveClient(&Client{Name: "Acme"})
	other, _ := st.SaveClient(&Client{Name: "Other"})
	item := f.item(t, "site", source.Spec{Kind: "files", Paths: []string{"/srv/site"}}, nil)
	_ = st.SetSourceClient(item.ID, &acme)
	f.addProof(t, item, "backup", "snap1", true, time.Now(), nil)
	res, _ := st.db.Exec("INSERT INTO agents(name,public_key,token_hash,created,last_seen,os) VALUES('elsewhere','key9','hash9',?,?,'linux/amd64')", now(), now())
	elsewhere, _ := res.LastInsertId()

	admin := adminToken(t, f.srv)
	clientOp := userToken(t, f.srv, "acme-op", "operator", &acme)
	clientAud := userToken(t, f.srv, "acme-aud", "auditor", &acme)
	stranger := userToken(t, f.srv, "other-op", "operator", &other)
	path := "/api/sources/" + itoa(item.ID)

	// A client can't restore directly, only ask.
	if code, _ := call(t, f.srv, clientOp, "POST", path+"/restore", `{"snapshotId":"snap1"}`); code != 403 {
		t.Errorf("client restored directly: %d", code)
	}
	if code, _ := call(t, f.srv, clientAud, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1"}`); code != 403 {
		t.Errorf("auditor asked: %d", code)
	}
	if code, _ := call(t, f.srv, stranger, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1"}`); code != 404 {
		t.Errorf("another client asked for this item: %d", code)
	}
	if code, body := call(t, f.srv, clientOp, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1","agentId":`+itoa(elsewhere)+`,"folder":"/tmp/x"}`); code != 400 || !strings.Contains(body, "your own items") {
		t.Errorf("to a server that isn't the client's: %d %s", code, body)
	}
	if code, body := call(t, f.srv, clientOp, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"made-up"}`); code != 400 {
		t.Errorf("an unsigned backup: %d %s", code, body)
	}
	code, body := call(t, f.srv, clientOp, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1","folder":"/root/restored","note":"lost a page"}`)
	if code != 200 {
		t.Fatalf("ask: %d %s", code, body)
	}
	var rq struct{ ID int64 }
	_ = json.Unmarshal([]byte(body), &rq)
	rpath := "/api/restore-requests/" + itoa(rq.ID)

	// The client's people see it; another client's don't.
	if code, body := call(t, f.srv, clientAud, "GET", "/api/restore-requests", ""); code != 200 || !strings.Contains(body, "lost a page") || !strings.Contains(body, `"pending"`) {
		t.Errorf("client list: %d %s", code, body)
	}
	if code, body := call(t, f.srv, stranger, "GET", "/api/restore-requests", ""); code != 200 || body != "[]\n" {
		t.Errorf("another client's list: %d %s", code, body)
	}
	if code, _ := call(t, f.srv, stranger, "POST", rpath+"/cancel", ""); code != 404 {
		t.Errorf("another client cancelled it: %d", code)
	}
	if code, _ := call(t, f.srv, clientOp, "POST", rpath+"/approve", ""); code != 403 {
		t.Errorf("client approved its own request: %d", code)
	}
	if st.PendingRequests() != 1 || len(f.srv.requestNotice()) != 1 {
		t.Error("no notice for the administrator")
	}

	// Approved: the restore runs as asked.
	code, body = call(t, f.srv, admin, "POST", rpath+"/approve", "")
	if code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	var started struct{ JobID int64 }
	_ = json.Unmarshal([]byte(body), &started)
	job, err := st.Job(started.JobID)
	if err != nil || job.Kind != "restore" || job.AgentID != f.agent || job.Trigger != "request:acme-op" {
		t.Fatalf("job: %+v %v", job, err)
	}
	raw, _ := st.JobParams(job.ID)
	if !strings.Contains(string(raw), `"/root/restored"`) {
		t.Errorf("job settings: %s", raw)
	}
	if code, _ := call(t, f.srv, admin, "POST", rpath+"/approve", ""); code != 409 {
		t.Errorf("approved twice: %d", code)
	}
	if got, _ := st.RestoreRequest(rq.ID); got.State != "approved" || got.JobID == nil || *got.JobID != job.ID || got.DecidedBy != "owner" {
		t.Errorf("after approving: %+v", got)
	}

	// Declined, and cancelled.
	_, body = call(t, f.srv, clientOp, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1"}`)
	_ = json.Unmarshal([]byte(body), &rq)
	if code, _ := call(t, f.srv, admin, "POST", "/api/restore-requests/"+itoa(rq.ID)+"/decline", `{"reason":"use the folder"}`); code != 200 {
		t.Error("decline")
	}
	if got, _ := st.RestoreRequest(rq.ID); got.State != "declined" || got.Reason != "use the folder" {
		t.Errorf("after declining: %+v", got)
	}
	_, body = call(t, f.srv, clientOp, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1"}`)
	_ = json.Unmarshal([]byte(body), &rq)
	if code, _ := call(t, f.srv, clientOp, "POST", "/api/restore-requests/"+itoa(rq.ID)+"/cancel", ""); code != 200 {
		t.Error("cancel")
	}
	if code, _ := call(t, f.srv, admin, "POST", "/api/restore-requests/"+itoa(rq.ID)+"/approve", ""); code != 409 {
		t.Errorf("approved a cancelled request: %d", code)
	}

	// A request whose server stopped running the client's items can't be approved.
	_, body = call(t, f.srv, clientOp, "POST", path+"/restore-requests", `{"kind":"restore","snapshotId":"snap1"}`)
	_ = json.Unmarshal([]byte(body), &rq)
	if _, err := st.db.Exec("UPDATE sources SET agent_id=? WHERE id=?", elsewhere, item.ID); err != nil {
		t.Fatal(err)
	}
	if code, body := call(t, f.srv, admin, "POST", "/api/restore-requests/"+itoa(rq.ID)+"/approve", ""); code != 400 || !strings.Contains(body, "your own items") {
		t.Errorf("approved onto a server that isn't the client's any more: %d %s", code, body)
	}
}

package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chmuzamil/backupproof/internal/protocol"
	"github.com/chmuzamil/backupproof/internal/source"
)

// Putting files back in their original places on another server only works
// where the paths mean the same: not from Linux onto Windows.
func TestPutBackOnAnotherSystemRefused(t *testing.T) {
	srv, id := newFindingsServer(t)
	if _, err := srv.store.db.Exec("UPDATE agents SET os='linux/amd64'"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.db.Exec("INSERT INTO agents(name,public_key,token_hash,created,os) VALUES('win','key2','hash2',?,'windows/amd64')", now()); err != nil {
		t.Fatal(err)
	}
	var win int64
	srv.store.db.QueryRow("SELECT id FROM agents WHERE name='win'").Scan(&win)
	tok := adminToken(t, srv)
	post := func(path, body string) (int, string) {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	snap := strings.Repeat("ab", 32)
	code, body := post("/api/sources/"+itoa(id)+"/restore", `{"snapshotId":"`+snap+`","agentId":`+itoa(win)+`}`)
	if code != 400 || !strings.Contains(body, "made on Linux") {
		t.Fatalf("put-back onto Windows: %d %s", code, body)
	}
	// Into a folder there is fine (it fails later only because the backup is made up).
	code, body = post("/api/sources/"+itoa(id)+"/restore", `{"snapshotId":"`+snap+`","agentId":`+itoa(win)+`,"folder":"C:\\Restored"}`)
	if code != 400 || strings.Contains(body, "made on Linux") {
		t.Fatalf("restore to a folder on Windows: %d %s", code, body)
	}
}

// A database restored on another server can name where it is there, and the
// job's settings point the agent at it.
func TestDatabaseOnAnotherServer(t *testing.T) {
	spec := source.Spec{Kind: "postgres", Database: "shop", Container: "shop-db-1", Port: 5432}
	cases := []struct {
		name  string
		req   protocol.Restore
		other bool
		want  string // error substring
		cont  string
		host  string
	}{
		{"same server ignores it", protocol.Restore{DBContainer: "x"}, false, "", "", ""},
		{"container", protocol.Restore{DBContainer: " app_db_1 "}, true, "", "app_db_1", ""},
		{"host", protocol.Restore{DBHost: "10.0.0.5"}, true, "", "", "10.0.0.5"},
		{"both", protocol.Restore{DBContainer: "a", DBHost: "b"}, true, "not both", "", ""},
		{"bad container", protocol.Restore{DBContainer: "-rm"}, true, "valid container", "", ""},
		{"option as host", protocol.Restore{DBHost: "--help"}, true, "valid database server", "", ""},
	}
	for _, c := range cases {
		r := c.req
		err := checkDBPlace(&r, spec, c.other)
		if c.want != "" {
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: err = %v", c.name, err)
			}
			continue
		}
		if err != nil || r.DBContainer != c.cont || r.DBHost != c.host {
			t.Errorf("%s: %v %+v", c.name, err, r)
		}
		if c.host != "" && r.DBPort != 5432 {
			t.Errorf("%s: port %d, want the original's", c.name, r.DBPort)
		}
	}

	// The job's settings point the agent at the new place.
	got := spec
	applyDBPlace(&got, &protocol.Restore{DBHost: "10.0.0.5", DBPort: 5433})
	if got.Host != "10.0.0.5" || got.Container != "" || got.Port != 5433 {
		t.Fatalf("restore source: %+v", got)
	}
	got = spec
	applyDBPlace(&got, &protocol.Restore{DBContainer: "app_db_1"})
	if got.Container != "app_db_1" || got.Database != "shop" {
		t.Fatalf("restore source: %+v", got)
	}
}

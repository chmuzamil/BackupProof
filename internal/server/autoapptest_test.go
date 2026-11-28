package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chmuzamil/backupproof/internal/backend"
	"github.com/chmuzamil/backupproof/internal/discover"
	"github.com/chmuzamil/backupproof/internal/source"
)

// A Docker item a built-in template fits gets a complete app test from what
// discovery found on its server; when something is missing it says what.
func TestSuggestAppTest(t *testing.T) {
	dir := t.TempDir()
	srv, err := New(Config{DataDir: filepath.Join(dir, "s"), NoLocalAgent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	st := srv.store
	res, _ := st.db.Exec("INSERT INTO agents(name,public_key,token_hash,created) VALUES('web','key','hash',?)", now())
	agentID, _ := res.LastInsertId()
	res, _ = st.db.Exec("INSERT INTO agents(name,public_key,token_hash,created) VALUES('tester','key2','hash2',?)", now())
	otherID, _ := res.LastInsertId()
	inv := discover.Inventory{DockerApps: []discover.DockerApp{
		{Name: "shop", Template: &discover.TemplateHint{Template: "wordpress", AppImage: "wordpress:6.8-apache", AppFrom: "docker/volumes/shop_wp",
			DatabaseImage: "mariadb:11.4", DatabaseFrom: "docker/volumes/shop_db", AppContainer: "shop-wordpress-1", DBName: "shopdb", DBUser: "shopuser", DBPasswordSet: true}},
		{Name: "flows", Template: &discover.TemplateHint{Template: "n8n", AppImage: "n8nio/n8n:1.80.0", AppFrom: "docker/volumes/n8n_data", AppContainer: "flows-n8n-1"}},
		{Name: "plain"},
	}}
	b, _ := json.Marshal(inv)
	if err := st.SetInventory(agentID, b); err != nil {
		t.Fatal(err)
	}
	repoID, _ := st.CreateRepository("disk", backend.Config{Type: "local", Path: filepath.Join(dir, "r")}, RepoSecret{Password: "a-long-repository-password"})
	item := func(project string, stop bool) *Source {
		return &Source{Name: project, AgentID: agentID, RepoID: repoID, BackupCron: "@daily", DrillCron: "@weekly", Enabled: true,
			Spec: source.Spec{Kind: "docker", Docker: &source.DockerSpec{Project: project, Stop: stop}}}
	}

	at, why := srv.suggestAppTest(item("shop", true))
	if at == nil {
		t.Fatalf("no WordPress app test: %s", why)
	}
	if at.Template != "wordpress" || at.App.Image != "wordpress:6.8-apache" || at.App.Mounts[0].From != "docker/volumes/shop_wp" ||
		at.Database.Image != "mariadb:11.4" || at.Database.Mounts[0].From != "docker/volumes/shop_db" {
		t.Errorf("WordPress app test: %+v", at)
	}
	env := map[string]source.AppEnv{}
	for _, e := range at.App.Env {
		env[e.Name] = e
	}
	if env["WORDPRESS_DB_NAME"].Value != "shopdb" || env["WORDPRESS_DB_USER"].Value != "shopuser" ||
		env["WORDPRESS_DB_PASSWORD"].FromContainer != "shop-wordpress-1" || env["WORDPRESS_DB_PASSWORD"].Value != "" || env["WORDPRESS_DB_PASSWORD"].SecretEnv != "" {
		t.Errorf("WordPress settings: %+v", at.App.Env)
	}

	if at, why := srv.suggestAppTest(item("shop", false)); at != nil || !strings.Contains(why, "Stop the containers") {
		t.Errorf("without stopping the containers: %v, %q", at, why)
	}
	tested := item("shop", true)
	tested.VerifierID = &otherID
	if at, why := srv.suggestAppTest(tested); at != nil || !strings.Contains(why, "another server") {
		t.Errorf("tested on another server: %v, %q", at, why)
	}
	if at, why := srv.suggestAppTest(item("flows", false)); at == nil || at.App.Image != "n8nio/n8n:1.80.0" || at.App.Mounts[0].From != "docker/volumes/n8n_data" {
		t.Errorf("n8n: %+v, %q", at, why)
	}
	if at, why := srv.suggestAppTest(item("plain", true)); at != nil || why != "" {
		t.Errorf("an app no template fits: %v, %q", at, why)
	}
	files := item("x", false)
	files.Spec = source.Spec{Kind: "files", Paths: []string{dir}}
	if at, why := srv.suggestAppTest(files); at != nil || why != "" {
		t.Errorf("a files item: %v, %q", at, why)
	}

	// Made with autoAppTest, the item has its app test from the start.
	src := item("shop", true)
	id, err := st.SaveSource(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	src.ID = id
	src.Spec.Drill.AppTest, _ = srv.suggestAppTest(src)
	if _, err := st.SaveSource(src, nil); err != nil {
		t.Fatalf("saving the suggested app test: %v", err)
	}
	got, _ := st.Source(id)
	if got.Spec.Drill.AppTest == nil || got.Spec.Drill.AppTest.Template != "wordpress" {
		t.Errorf("saved: %+v", got.Spec.Drill.AppTest)
	}
}

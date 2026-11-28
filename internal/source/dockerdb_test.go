package source

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/backend"
	"github.com/chmuzamil/backupproof/internal/chunker"
	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
)

func TestDBEngine(t *testing.T) {
	for image, want := range map[string]string{
		"postgres:17-alpine": "postgres", "postgis/postgis:16-3.4": "postgres", "timescale/timescaledb:latest-pg16": "postgres",
		"pgvector/pgvector:pg17": "postgres", "bitnami/postgresql:16": "postgres", "mysql:8.4": "mysql", "mariadb:11@sha256:abc": "mysql",
		"percona/percona-server:8.0": "mysql", "mongo:7": "mongodb", "nginx:1.27": "", "registry:5000/postgres-exporter:1": "postgres",
		"wordpress:6": "", "redis:7": "",
	} {
		if got := dbEngine(image); got != want {
			t.Errorf("dbEngine(%q) = %q, want %q", image, got, want)
		}
	}
}

func needLinuxDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	out, err := exec.Command("docker", "info", "--format", "{{.OSType}}").Output()
	if err != nil || strings.TrimSpace(string(out)) != "linux" {
		t.Skip("needs Docker with Linux containers")
	}
}

// waitExec waits until a command succeeds. Database images start a server
// only on a socket while they set up, then restart it: wait over TCP, which
// only the real server listens on.
func waitExec(t *testing.T, ctr string, args ...string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, err := exec.Command("docker", append([]string{"exec", ctr}, args...)...).CombinedOutput()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not ready: %v\n%s", ctr, err, out)
		}
		time.Sleep(time.Second)
	}
}

func dexec(t *testing.T, ctr string, args ...string) {
	t.Helper()
	if out, err := exec.Command("docker", append([]string{"exec", ctr}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("docker exec %s %v: %v\n%s", ctr, args, err, out)
	}
}

// Every database in a Docker app's database containers is dumped, with its
// users and roles, while the containers run.
func TestDockerAppDatabasesDumped(t *testing.T) {
	needLinuxDocker(t)
	ctx := context.Background()
	id := fmt.Sprintf("bpdb%06d", rand.IntN(1e6))
	pg, my := id+"-pg", id+"-my"
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", pg, my).Run() })
	for _, args := range [][]string{
		{"run", "-d", "--name", pg, "-e", "POSTGRES_PASSWORD=pw-for-test", "postgres:17-alpine"},
		{"run", "-d", "--name", my, "-e", "MARIADB_ROOT_PASSWORD=root-pw-for-test", "-e", "MARIADB_DATABASE=app", "-e", "MARIADB_USER=shop", "-e", "MARIADB_PASSWORD=shop-pw", "mariadb:11"},
	} {
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
	}
	waitExec(t, pg, "psql", "-h", "127.0.0.1", "-U", "postgres", "-Atc", "select 1")
	dexec(t, pg, "psql", "-U", "postgres", "-c", "CREATE ROLE shop LOGIN PASSWORD 'x'")
	dexec(t, pg, "psql", "-U", "postgres", "-c", "CREATE DATABASE orders OWNER shop")
	dexec(t, pg, "psql", "-U", "postgres", "-d", "orders", "-c", "CREATE TABLE o(id int); INSERT INTO o VALUES (1),(2)")
	waitExec(t, my, "mariadb", "-h127.0.0.1", "--protocol=tcp", "-uroot", "-proot-pw-for-test", "-e", "select 1")
	dexec(t, my, "mariadb", "-uroot", "-proot-pw-for-test", "app", "-e", "CREATE TABLE t(id int); INSERT INTO t VALUES (7)")

	dir := t.TempDir()
	be, _ := backend.NewLocal(filepath.Join(dir, "repo"))
	r, err := repo.Init(ctx, be, []byte("correct horse battery"), chunker.Params{Min: 4 << 10, Avg: 16 << 10, Max: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	b, err := engine.NewBuilder(ctx, r, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := Backup(ctx, Spec{Name: "app", Kind: "docker", Docker: &DockerSpec{Containers: []string{pg, my}}}, b, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if w := b.Warnings(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	s, err := b.Commit(ctx, &snapshot.Snapshot{Source: snapshot.Source{Name: "app", Kind: "docker"}})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if _, err := engine.Restore(ctx, r, s.Snapshot, out, engine.RestoreOptions{Include: []string{"docker/databases"}}); err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(out, "docker", "databases", filepath.FromSlash(p)))
		if err != nil {
			t.Fatalf("%s: %v (dumped: %v)", p, err, meta["databases"])
		}
		return string(b)
	}
	if d := read(pg + "/orders.dump"); !strings.HasPrefix(d, "PGDMP") {
		t.Errorf("orders.dump isn't a pg_dump archive")
	}
	if d := read(pg + "/postgres.dump"); !strings.HasPrefix(d, "PGDMP") {
		t.Errorf("postgres.dump isn't a pg_dump archive")
	}
	if g := read(pg + "/globals.sql"); !strings.Contains(g, "CREATE ROLE shop") {
		t.Errorf("globals.sql has no role shop:\n%s", g)
	}
	// mariadb-dump 11 puts the values on the next line.
	if d := read(my + "/app.sql"); !strings.Contains(d, "INSERT INTO `t` VALUES") || !strings.Contains(d, "(7)") {
		i := strings.Index(d, "INSERT")
		t.Errorf("app.sql has no data (first INSERT at %d):\n%.300s", i, d[max(i, 0):])
	}
	if u := read(my + "/users.sql"); !strings.Contains(u, "CREATE USER IF NOT EXISTS `shop`") || !strings.Contains(u, "GRANT") || strings.Contains(u, "`root`") {
		t.Errorf("users.sql:\n%s", u)
	}
}

// A Docker app's project folder is backed up without its data folders, and
// an image built on the server is saved and loads again.
func TestDockerProjectAndLocalImage(t *testing.T) {
	needLinuxDocker(t)
	ctx := context.Background()
	id := fmt.Sprintf("bpimg%06d", rand.IntN(1e6))
	home, _ := os.UserHomeDir()
	proj, err := os.MkdirTemp(home, "bptest-project-")
	if err != nil {
		t.Fatal(err)
	}
	image := id + ":local"
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", id).Run()
		exec.Command("docker", "rmi", "-f", image).Run()
		os.RemoveAll(proj)
	})
	files := map[string]string{
		"compose.yaml":            "services:\n  web:\n    build: .\n",
		".env":                    "SECRET=from-env\n",
		"secrets/db_password.txt": "s3cret\n",
		"Dockerfile":              "FROM busybox:1.36\nLABEL made-by=backupproof-test\n",
		"data/big.db":             "app data, mounted into the container",
		"node_modules/x/index.js": "rebuilt, not configured",
	}
	for name, body := range files {
		p := filepath.Join(proj, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"build", "-q", "-t", image, proj},
		{"run", "-d", "--name", id, "--label", "com.docker.compose.project=" + id, "--label", "com.docker.compose.project.working_dir=" + proj,
			"-v", filepath.Join(proj, "data") + ":/data", image, "sleep", "600"},
	} {
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
	}
	dir := t.TempDir()
	be, _ := backend.NewLocal(filepath.Join(dir, "repo"))
	r, err := repo.Init(ctx, be, []byte("correct horse battery"), chunker.Params{Min: 4 << 10, Avg: 16 << 10, Max: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := engine.NewBuilder(ctx, r, engine.Options{})
	if _, err := Backup(ctx, Spec{Name: "app", Kind: "docker", Docker: &DockerSpec{Containers: []string{id}}}, b, t.Logf); err != nil {
		t.Fatal(err)
	}
	if w := b.Warnings(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
	have := map[string]bool{}
	for _, e := range b.Entries() {
		have[e.Path] = true
	}
	pp := ProjectPrefix + filepath.ToSlash(proj) + "/"
	for _, want := range []string{"compose.yaml", ".env", "secrets/db_password.txt", "Dockerfile"} {
		if !have[pp+want] {
			t.Errorf("%s isn't in the backup", want)
		}
	}
	for _, not := range []string{"data/big.db", "node_modules/x/index.js"} {
		if have[pp+not] {
			t.Errorf("%s shouldn't be in the project folder copy", not)
		}
	}
	tarPath := ImagePrefix + imageFileName(image)
	if !have[tarPath] {
		t.Fatalf("the local image wasn't saved (entries: %d)", len(have))
	}
	s, err := b.Commit(ctx, &snapshot.Snapshot{Source: snapshot.Source{Name: "app", Kind: "docker"}})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	if _, err := engine.Restore(ctx, r, s.Snapshot, out, engine.RestoreOptions{Include: []string{tarPath}}); err != nil {
		t.Fatal(err)
	}
	exec.Command("docker", "rm", "-f", id).Run()
	if o, err := exec.Command("docker", "rmi", "-f", image).CombinedOutput(); err != nil {
		t.Fatalf("removing the image: %v %s", err, o)
	}
	if err := LoadImage(ctx, filepath.Join(out, filepath.FromSlash(tarPath))); err != nil {
		t.Fatal(err)
	}
	if o, err := exec.Command("docker", "image", "inspect", "--format", "{{index .Config.Labels \"made-by\"}}", image).Output(); err != nil || strings.TrimSpace(string(o)) != "backupproof-test" {
		t.Fatalf("the loaded image: %q %v", o, err)
	}
}

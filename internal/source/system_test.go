package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/backend"
	"github.com/chmuzamil/backupproof/internal/chunker"
	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// The replacement-server script is valid shell for every kind of server,
// and only applies anything with --apply.
func TestRebuildScriptParses(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for name, saved := range map[string]map[string]string{
		"debian with ufw": {"packages-manual.txt": "nginx\n", "ufw-status.txt": "Status: active", "services-enabled.txt": "nginx.service\n", "docker-version.txt": "29.1.3\n"},
		"fedora":          {"packages-manual-rpm.txt": "nginx\n", "firewalld.txt": "public"},
		"iptables only":   {"iptables.rules": "*filter\nCOMMIT\n", "ip6tables.rules": "*filter\nCOMMIT\n"},
		"nothing":         {},
	} {
		script := RebuildScript("web1", "Debian GNU/Linux 12", time.Now(), saved)
		f := filepath.Join(t.TempDir(), "rebuild.sh")
		if err := os.WriteFile(f, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sh, "-n", f).CombinedOutput(); err != nil {
			t.Errorf("%s: not valid shell: %v\n%s\n%s", name, err, out, script)
		}
		if !strings.Contains(script, "--apply") || strings.Contains(script, "%!") {
			t.Errorf("%s: script:\n%s", name, script)
		}
	}
}

// On Linux: the server's settings are saved, restore-tested like files, and
// the script in the restored copy shows its plan without changing anything.
func TestServerSettingsItem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("server settings are saved on Linux")
	}
	ctx := context.Background()
	dir := t.TempDir()
	be, _ := backend.NewLocal(filepath.Join(dir, "repo"))
	r, err := repo.Init(ctx, be, []byte("correct horse battery"), chunker.Params{Min: 4 << 10, Avg: 16 << 10, Max: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := engine.NewBuilder(ctx, r, engine.Options{})
	if _, err := Backup(ctx, Spec{Name: "settings", Kind: "system"}, b, t.Logf); err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range b.Entries() {
		have[e.Path] = true
	}
	for _, want := range []string{"etc/os-release", "system/rebuild.sh"} {
		if !have[want] {
			t.Fatalf("%s isn't in the backup", want)
		}
	}
	s, err := b.Commit(ctx, &snapshot.Snapshot{Source: snapshot.Source{Name: "settings", Kind: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "restored")
	if _, err := engine.Restore(ctx, r, s.Snapshot, out, engine.RestoreOptions{Include: []string{"system"}}); err != nil {
		t.Fatal(err)
	}
	res, err := exec.Command("sh", filepath.Join(out, "system", "rebuild.sh")).CombinedOutput()
	if err != nil || !strings.Contains(string(res), "Showing what would be done") {
		t.Fatalf("dry run: %v\n%s", err, res)
	}
	t.Logf("dry run:\n%s", res)
}

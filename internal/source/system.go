package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/engine"
)

// A "system" item saves what it takes to set up a replacement for this
// server, beyond its data: its settings (/etc, cron jobs, programs in
// /usr/local), what was installed, its firewall rules and enabled services,
// and a script that applies them to a fresh server.

// SystemPaths are the folders a server-settings item backs up.
var SystemPaths = []string{"/etc", "/var/spool/cron", "/usr/local/bin", "/usr/local/sbin"}

// captures are commands whose output is saved under system/. A missing
// program is skipped: each server has only some of them.
var captures = []struct {
	file string
	args []string
}{
	{"packages-manual.txt", []string{"apt-mark", "showmanual"}},
	{"packages-all.txt", []string{"dpkg-query", "-W", "-f", "${Package}\\t${Version}\\n"}},
	{"packages-manual-rpm.txt", []string{"dnf", "repoquery", "--userinstalled", "--qf", "%{name}"}},
	{"packages-all-rpm.txt", []string{"rpm", "-qa"}},
	{"packages-manual-pacman.txt", []string{"pacman", "-Qqe"}},
	{"iptables.rules", []string{"iptables-save"}},
	{"ip6tables.rules", []string{"ip6tables-save"}},
	{"nftables.rules", []string{"nft", "list", "ruleset"}},
	{"ufw-status.txt", []string{"ufw", "status", "verbose"}},
	{"firewalld.txt", []string{"firewall-cmd", "--list-all-zones"}},
	{"services-enabled.txt", []string{"systemctl", "list-unit-files", "--state=enabled", "--type=service", "--no-legend", "--no-pager"}},
	{"docker-version.txt", []string{"docker", "version", "--format", "{{.Server.Version}}"}},
}

func backupSystem(ctx context.Context, b *engine.Builder, log engine.Logger) (map[string]any, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("server settings can only be saved on Linux servers")
	}
	for _, p := range SystemPaths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		log("backing up %s", p)
		if err := b.AddPath(ctx, p); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
	}
	saved := map[string]string{}
	for _, c := range captures {
		if _, err := exec.LookPath(c.args[0]); err != nil {
			continue
		}
		out, err := runOutput(exec.CommandContext(ctx, c.args[0], c.args[1:]...))
		if err != nil || strings.TrimSpace(out) == "" {
			if err != nil {
				log("note: %s: %v", strings.Join(c.args, " "), err)
			}
			continue
		}
		if c.file == "services-enabled.txt" {
			out = firstColumn(out)
		}
		if _, err := b.AddReader(ctx, "system/"+c.file, 0o600, time.Now(), strings.NewReader(out)); err != nil {
			return nil, err
		}
		saved[c.file] = out
	}
	host, _ := os.Hostname()
	osName := "Linux"
	if raw, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, l := range strings.Split(string(raw), "\n") {
			if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
				osName = strings.Trim(v, `"`)
			}
		}
	}
	script := RebuildScript(host, osName, time.Now(), saved)
	if _, err := b.AddReader(ctx, "system/rebuild.sh", 0o700, time.Now(), strings.NewReader(script)); err != nil {
		return nil, err
	}
	var files []string
	for f := range saved {
		files = append(files, f)
	}
	return map[string]any{"host": host, "os": osName, "captured": uniq(files)}, nil
}

func firstColumn(s string) string {
	var out strings.Builder
	for _, l := range strings.Split(s, "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			out.WriteString(f[0] + "\n")
		}
	}
	return out.String()
}

// RebuildScript writes the script that sets a fresh server up like the
// saved one. It shows what it would do unless run with --apply, and never
// copies /etc wholesale: a new server's own settings (network, disks, its
// SSH host keys) must stay.
func RebuildScript(host, osName string, at time.Time, saved map[string]string) string {
	var s strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&s, format+"\n", a...) }
	w("#!/bin/sh")
	w("# Sets up a replacement for %s (%s), from the server settings", host, osName)
	w("# BackupProof saved on %s.", at.UTC().Format("2 January 2006 at 15:04 UTC"))
	w("#")
	w("# Read it before running it. Run it as root on a fresh server, from the")
	w("# restored backup: sh system/rebuild.sh shows what it would do, and")
	w("# sh system/rebuild.sh --apply does it. It installs the packages that were")
	w("# installed by hand, puts the firewall rules and cron jobs back, and enables")
	w("# the services that were enabled. It doesn't copy /etc wholesale: compare")
	w("# and copy the settings your apps need (it lists the usual ones).")
	w("set -eu")
	w(`DIR=$(cd "$(dirname "$0")" && pwd)`)
	w(`ROOT=$(dirname "$DIR")`)
	w(`APPLY=0; [ "${1:-}" = "--apply" ] && APPLY=1`)
	w(`run() { echo "+ $*"; if [ "$APPLY" = 1 ]; then sh -c "$*"; fi; }`)
	w(`step() { printf '\n== %%s\n' "$1"; }`)
	w(`[ "$APPLY" = 1 ] || echo "Showing what would be done. Run with --apply to do it."`)
	w(`[ "$APPLY" = 0 ] || [ "$(id -u)" = 0 ] || { echo "Run it as root." >&2; exit 1; }`)

	w(`step "Packages installed by hand"`)
	switch {
	case saved["packages-manual.txt"] != "":
		w(`run 'apt-get update && xargs -a "'"$DIR"'/packages-manual.txt" apt-get install -y --no-install-recommends'`)
	case saved["packages-manual-rpm.txt"] != "":
		w(`run 'xargs dnf install -y < "'"$DIR"'/packages-manual-rpm.txt"'`)
	case saved["packages-manual-pacman.txt"] != "":
		w(`run 'pacman -Sy --needed --noconfirm - < "'"$DIR"'/packages-manual-pacman.txt"'`)
	default:
		w(`echo "No package list was saved: install what your apps need by hand."`)
	}

	w(`step "Firewall"`)
	w(`echo "The old server's rules are applied as they were. Check they allow your SSH port first, or you may be locked out."`)
	switch {
	case saved["ufw-status.txt"] != "":
		w(`run 'cp -a "'"$ROOT"'/etc/ufw/." /etc/ufw/ && ufw --force enable'`)
	case saved["firewalld.txt"] != "":
		w(`run 'cp -a "'"$ROOT"'/etc/firewalld/." /etc/firewalld/ && firewall-cmd --reload'`)
	case saved["nftables.rules"] != "":
		w(`run 'nft -f "'"$DIR"'/nftables.rules"'`)
	case saved["iptables.rules"] != "":
		w(`run 'iptables-restore < "'"$DIR"'/iptables.rules"'`)
		if saved["ip6tables.rules"] != "" {
			w(`run 'ip6tables-restore < "'"$DIR"'/ip6tables.rules"'`)
		}
	default:
		w(`echo "No firewall rules were saved."`)
	}

	w(`step "Cron jobs"`)
	w(`if [ -d "$ROOT/etc/cron.d" ]; then run 'cp -an "'"$ROOT"'/etc/cron.d/." /etc/cron.d/'; fi`)
	w(`if [ -d "$ROOT/var/spool/cron" ]; then run 'cp -a "'"$ROOT"'/var/spool/cron/." /var/spool/cron/'; fi`)
	w(`if [ -d "$ROOT/usr/local/bin" ]; then run 'cp -an "'"$ROOT"'/usr/local/bin/." /usr/local/bin/'; fi`)

	if svc := saved["services-enabled.txt"]; svc != "" {
		w(`step "Services that were enabled"`)
		w(`echo "Services whose program isn't installed are skipped."`)
		w(`for s in $(cat "$DIR/services-enabled.txt"); do`)
		w(`  if systemctl cat "$s" >/dev/null 2>&1; then run "systemctl enable $s"; else echo "  skipped $s: not on this server"; fi`)
		w(`done`)
	}

	w(`step "Settings to compare and copy"`)
	w(`echo "Compare each with diff -r, and copy what your apps need. Settings of the server itself (network, disks, SSH host keys) belong to the new server."`)
	w(`for d in nginx apache2 httpd caddy letsencrypt php mysql postgresql redis docker systemd/system ssh/sshd_config.d; do`)
	w(`  if [ -e "$ROOT/etc/$d" ]; then echo "  diff -r $ROOT/etc/$d /etc/$d"; fi`)
	w(`done`)
	w(`echo "  Users and groups: compare $ROOT/etc/passwd and $ROOT/etc/group with /etc/passwd and /etc/group."`)
	if saved["docker-version.txt"] != "" {
		w(`echo "  Docker was %s on the old server: install it, then restore each Docker item with Also set the app up."`, strings.TrimSpace(saved["docker-version.txt"]))
	}
	w(`step "Then"`)
	w(`echo "Connect this server to the dashboard, restore each item onto it (Restore, On server), and move the items to it under Edit."`)
	return s.String()
}

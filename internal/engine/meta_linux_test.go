package engine

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// Setuid, setgid and extended attributes survive a restore in place, where
// the owner is restored too, but setuid doesn't survive a restore into a
// folder. Run as any user: an owner may set all of these on their own files.
func TestFileDetailsKept(t *testing.T) {
	ctx := context.Background()
	r, _ := newRepo(t)
	src := t.TempDir()
	shared := filepath.Join(src, "shared")
	prog := filepath.Join(src, "tool")
	if err := os.Mkdir(shared, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o775|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(prog, 0o755|fs.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(prog, "user.backupproof", []byte("kept"), 0); err != nil {
		t.Skipf("this filesystem doesn't take user attributes: %v", err)
	}
	b, err := NewBuilder(ctx, r, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AddTree(ctx, src, "data"); err != nil {
		t.Fatal(err)
	}
	s, err := b.Commit(ctx, &snapshot.Snapshot{Source: snapshot.Source{Name: "x", Kind: "files"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range b.Entries() {
		if e.Path == "data/tool" && (e.Mode != 0o4755 || string(e.Xattrs["user.backupproof"]) != "kept" || e.User == "") {
			t.Fatalf("recorded: mode %o, xattrs %v, user %q", e.Mode, e.Xattrs, e.User)
		}
	}

	// In place: everything comes back.
	dst := t.TempDir()
	if _, err := Restore(ctx, r, s.Snapshot, dst, RestoreOptions{Original: true}); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dst, "data", "tool"))
	if fi.Mode() != 0o755|fs.ModeSetuid {
		t.Errorf("in place: tool is %v", fi.Mode())
	}
	if di, _ := os.Stat(filepath.Join(dst, "data", "shared")); di.Mode()&fs.ModeSetgid == 0 {
		t.Errorf("in place: shared is %v", di.Mode())
	}
	v := make([]byte, 16)
	if n, err := unix.Getxattr(filepath.Join(dst, "data", "tool"), "user.backupproof", v); err != nil || string(v[:n]) != "kept" {
		t.Errorf("in place: attribute %q, %v", v[:n], err)
	}

	// Into a folder: no setuid, no attributes.
	dst = t.TempDir()
	if _, err := Restore(ctx, r, s.Snapshot, dst, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(filepath.Join(dst, "data", "tool"))
	if fi.Mode()&fs.ModeSetuid != 0 {
		t.Errorf("restored into a folder, tool is still setuid: %v", fi.Mode())
	}
}

package engine

import (
	"bytes"
	"os"
	"sort"

	"golang.org/x/sys/unix"

	"github.com/chmuzamil/backupproof/internal/snapshot"
)

// maxXattrBytes caps what one file's extended attributes may add to a backup.
const maxXattrBytes = 64 << 10

// skipXattrs aren't carried over: SELinux labels belong to the server's
// policy, and a restored file should get the label of where it lands.
var skipXattrs = map[string]bool{"security.selinux": true}

// readXattrs returns a file's extended attributes, or nil.
func readXattrs(p string) map[string][]byte {
	n, err := unix.Llistxattr(p, nil)
	if err != nil || n <= 0 {
		return nil
	}
	buf := make([]byte, n)
	if n, err = unix.Llistxattr(p, buf); err != nil || n <= 0 {
		return nil
	}
	out := map[string][]byte{}
	total := 0
	for _, name := range bytes.Split(buf[:n], []byte{0}) {
		k := string(name)
		if k == "" || skipXattrs[k] {
			continue
		}
		sz, err := unix.Lgetxattr(p, k, nil)
		if err != nil || sz < 0 {
			continue
		}
		v := make([]byte, sz)
		if sz > 0 {
			if sz, err = unix.Lgetxattr(p, k, v); err != nil {
				continue
			}
		}
		if total += len(k) + sz; total > maxXattrBytes {
			break
		}
		out[k] = v[:sz]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// restoreXattrs sets the recorded extended attributes on name in root (a
// file or folder, never a link). Only when its owner was restored too:
// capabilities and ACLs are only safe with the original owner. Attributes
// this server's filesystem doesn't take are left out.
func restoreXattrs(root *os.Root, name string, e *snapshot.Entry, withOwner bool) {
	if !withOwner || len(e.Xattrs) == 0 {
		return
	}
	f, err := root.Open(name)
	if err != nil {
		return
	}
	defer f.Close()
	keys := make([]string, 0, len(e.Xattrs))
	for k := range e.Xattrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_ = unix.Fsetxattr(int(f.Fd()), k, e.Xattrs[k], 0)
	}
}

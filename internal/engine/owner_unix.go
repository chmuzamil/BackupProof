//go:build !windows

package engine

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strconv"
	"sync"
	"syscall"

	"github.com/chmuzamil/backupproof/internal/snapshot"
)

func ownerOf(fi fs.FileInfo) (uid, gid int, ok bool) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid), true
	}
	return -1, -1, false
}

// adoptParentOwner gives a newly restored file or folder (name, directly in
// parent) the owner of that folder, as if the folder's owner had created it.
func adoptParentOwner(parent *os.Root, name string) {
	fi, err := parent.Stat(".")
	if err != nil {
		return
	}
	if uid, gid, ok := ownerOf(fi); ok {
		_ = parent.Lchown(name, uid, gid)
	}
}

// trustedLink reports whether a symlink found on the way to an in-place
// restore was made by root in a folder only root can change (such as
// /var/run -> /run), so following it can't be someone else's doing.
func trustedLink(parent *os.Root, link fs.FileInfo) bool {
	dir, err := parent.Stat(".")
	if err != nil {
		return false
	}
	luid, _, ok1 := ownerOf(link)
	duid, _, ok2 := ownerOf(dir)
	return ok1 && ok2 && luid == 0 && duid == 0 && dir.Mode().Perm()&0o022 == 0
}

func pathExists(root *os.Root, name string) bool {
	_, err := root.Lstat(name)
	return err == nil
}

// entryOwner records a file's owner for the backup.
func entryOwner(fi fs.FileInfo) (*int, *int) {
	uid, gid, ok := ownerOf(fi)
	if !ok {
		return nil, nil
	}
	return &uid, &gid
}

// restoreOwner sets the owner recorded in the backup, when there is one:
// the account with the recorded name if this server has it (on a replacement
// server, "www-data" may have another number), otherwise the recorded number.
func restoreOwner(root *os.Root, name string, e *snapshot.Entry) bool {
	if e.UID == nil || e.GID == nil {
		return false
	}
	uid, gid := *e.UID, *e.GID
	if e.User != "" {
		if id, ok := idOf(e.User, false); ok {
			uid = id
		}
	}
	if e.Group != "" {
		if id, ok := idOf(e.Group, true); ok {
			gid = id
		}
	}
	return root.Lchown(name, uid, gid) == nil
}

var (
	nameCache sync.Map // "u:1000" or "g:1000" -> name ("" if none)
	idCache   sync.Map // "u:www-data" or "g:www-data" -> id (-1 if none)
)

// ownerNames names a file's owner and group on this server.
func ownerNames(uid, gid *int) (string, string) {
	if uid == nil || gid == nil {
		return "", ""
	}
	return nameOf(*uid, false), nameOf(*gid, true)
}

func nameOf(id int, group bool) string {
	key := fmt.Sprintf("u:%d", id)
	if group {
		key = fmt.Sprintf("g:%d", id)
	}
	if v, ok := nameCache.Load(key); ok {
		return v.(string)
	}
	name := ""
	if group {
		if g, err := user.LookupGroupId(strconv.Itoa(id)); err == nil {
			name = g.Name
		}
	} else if u, err := user.LookupId(strconv.Itoa(id)); err == nil {
		name = u.Username
	}
	nameCache.Store(key, name)
	return name
}

func idOf(name string, group bool) (int, bool) {
	key := "u:" + name
	if group {
		key = "g:" + name
	}
	if v, ok := idCache.Load(key); ok {
		return v.(int), v.(int) >= 0
	}
	id := -1
	if group {
		if g, err := user.LookupGroup(name); err == nil {
			id, _ = strconv.Atoi(g.Gid)
		}
	} else if u, err := user.Lookup(name); err == nil {
		id, _ = strconv.Atoi(u.Uid)
	}
	idCache.Store(key, id)
	return id, id >= 0
}

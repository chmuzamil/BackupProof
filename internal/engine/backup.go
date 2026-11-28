// Package engine implements backup, restore, check and prune on top of the
// repository format.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chmuzamil/backupproof/internal/chunker"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
	"github.com/chmuzamil/backupproof/internal/transfer"
	"lukechampine.com/blake3"
)

// Version is stamped at release time with
// -ldflags "-X github.com/chmuzamil/backupproof/internal/engine.Version=backupproof/X.Y.Z".
var Version = "backupproof/0.1.1"

// Logger receives human readable progress lines.
type Logger func(format string, args ...any)

func nopLog(string, ...any) {}

// Builder accumulates files and streams into a single snapshot.
type Builder struct {
	r        *repo.Repo
	log      Logger
	entries  []*snapshot.Entry
	seen     map[string]bool
	parent   map[string]*snapshot.Entry
	parentID string
	stats    snapshot.Stats
	started  time.Time
	excludes []string
	deny     []string

	up       *Uploader
	errMu    sync.Mutex
	err      error
	newBytes atomic.Int64
	newChunk atomic.Int64
	// Where the time went, for the job log: reading the source (for a
	// command, waiting for its output) and waiting for uploads to make room.
	readTime, readBytes, upWait atomic.Int64

	// Files the walk couldn't read (permission denied, I/O errors). A file
	// that vanished while the backup ran isn't counted: that is normal.
	skipped       int
	skippedSample []string
	// Warnings are problems worth an alert even though the backup was saved.
	warnings []string
	// pseudo caches, per device, whether a folder is a pseudo filesystem
	// (/proc, /sys) whose "files" aren't data.
	pseudo map[uint64]string
}

// maxSkippedSample is how many unreadable paths a warning names.
const maxSkippedSample = 5

// skip records a file or folder the backup couldn't read.
func (b *Builder) skip(p string, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		b.log("note: %s disappeared while the backup ran", p)
		return
	}
	b.log("warning: cannot read %s: %v", p, err)
	b.skipped++
	if len(b.skippedSample) < maxSkippedSample {
		b.skippedSample = append(b.skippedSample, p)
	}
}

// Warn records a problem that doesn't stop the backup but should reach a
// person: the dashboard raises an alert for it.
func (b *Builder) Warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	b.log("warning: %s", msg)
	b.warnings = append(b.warnings, msg)
}

// Warnings lists what Warn recorded, plus a summary of unreadable files.
func (b *Builder) Warnings() []string {
	out := append([]string(nil), b.warnings...)
	if b.skipped > 0 {
		what := "file or folder"
		if b.skipped > 1 {
			what = "files or folders"
		}
		msg := fmt.Sprintf("%d %s couldn't be read and aren't in this backup, such as %s.", b.skipped, what, strings.Join(b.skippedSample, ", "))
		if hint := unreadableHint(); hint != "" {
			msg += " " + hint
		}
		out = append(out, msg)
	}
	return out
}

type Options struct {
	Parent    *snapshot.WithID // previous snapshot of the same source, for fast incrementals
	Excludes  []string         // glob patterns matched against base names and manifest paths
	DenyPaths []string         // never read these (and anything below them)
	Workers   int              // a fixed number of parallel uploads; 0 uses the transfer settings in ctx
	Log       Logger
}

func NewBuilder(ctx context.Context, r *repo.Repo, opts Options) (*Builder, error) {
	if err := r.LoadIndex(ctx); err != nil {
		return nil, fmt.Errorf("load index: %w", err)
	}
	if opts.Workers > 0 {
		ctx = transfer.WithSettings(ctx, transfer.Settings{Concurrency: opts.Workers, MaxInflight: transfer.SettingsFrom(ctx).MaxInflight})
	}
	if opts.Log == nil {
		opts.Log = nopLog
	}
	b := &Builder{
		r: r, log: opts.Log, seen: map[string]bool{}, parent: map[string]*snapshot.Entry{},
		started: time.Now(), excludes: opts.Excludes, deny: opts.DenyPaths, up: NewUploader(ctx),
	}
	if opts.Parent != nil {
		entries, err := snapshot.ReadManifest(ctx, r, opts.Parent.Snapshot)
		if err != nil {
			opts.Log("parent snapshot unreadable, doing a full backup: %v", err)
		} else {
			for _, e := range entries {
				b.parent[e.Path] = e
			}
			b.parentID = opts.Parent.ID.String()
		}
	}
	return b, nil
}

func (b *Builder) setErr(err error) {
	b.errMu.Lock()
	if b.err == nil {
		b.err = err
	}
	b.errMu.Unlock()
}

func (b *Builder) failed() error {
	b.errMu.Lock()
	defer b.errMu.Unlock()
	return b.err
}

func (b *Builder) add(e *snapshot.Entry) error {
	if !snapshot.SafeRelPath(e.Path) {
		return fmt.Errorf("unsafe manifest path %q", e.Path)
	}
	if b.seen[e.Path] {
		return nil
	}
	b.seen[e.Path] = true
	b.entries = append(b.entries, e)
	return nil
}

// addParents records the directory chain of p so restores recreate it.
func (b *Builder) addParents(p string) error {
	for dir := pathDir(p); dir != ""; dir = pathDir(dir) {
		if b.seen[dir] {
			return nil
		}
		if err := b.add(&snapshot.Entry{Path: dir, Type: snapshot.TypeDir}); err != nil {
			return err
		}
		b.stats.Dirs++
	}
	return nil
}

func pathDir(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return ""
	}
	return p[:i]
}

func (b *Builder) excluded(osPath, name string) bool {
	for _, pat := range b.excludes {
		if ok, _ := filepath.Match(pat, name); ok {
			return true
		}
		if ok, _ := filepath.Match(pat, filepath.ToSlash(osPath)); ok {
			return true
		}
	}
	return false
}

// AddPath walks a file or directory tree.
func (b *Builder) AddPath(ctx context.Context, root string) error {
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return fmt.Errorf("source path %s: %w", root, err)
	}
	// A protected folder that is itself a link (/var/www/site -> /home/u/site,
	// or a deploy tool's current -> releases/42) would otherwise be saved as
	// just the link. Keep the link and back up the folder it points to.
	if fi.Mode()&fs.ModeSymlink != 0 {
		if target, err := filepath.EvalSymlinks(abs); err == nil {
			if ti, err := os.Stat(target); err == nil && ti.IsDir() && target != abs {
				if err := b.walk(ctx, abs); err != nil {
					return err
				}
				b.log("%s is a link to %s: backing up that folder too", abs, target)
				return b.walk(ctx, target)
			}
		} else {
			b.Warn("%s is a link to a folder that doesn't exist (%v): only the link is in this backup", abs, err)
		}
	}
	return b.walk(ctx, abs)
}

// walk adds abs and everything below it.
func (b *Builder) walk(ctx context.Context, abs string) error {
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			b.skip(p, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e := b.failed(); e != nil {
			return e
		}
		// Checked per directory (and for the start path): files inside a denied
		// directory are never reached because the walk skips it.
		if (d.IsDir() || p == abs) && IsDenied(p, b.deny) {
			b.log("skipping %s: protected by this server", p)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p != abs && b.excluded(p, d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			b.skip(p, err)
			return nil
		}
		// /proc, /sys and the like hold the kernel's view of the system, not
		// data, and reading them can hang or return endless "files". Skipped
		// when the walk reaches them, but not when asked for one directly.
		if d.IsDir() && p != abs {
			if fsType := b.pseudoFS(p, info); fsType != "" {
				b.log("skipping %s: a %s filesystem, which holds no files to back up", p, fsType)
				return fs.SkipDir
			}
		}
		mp := snapshot.CleanPath(p)
		if mp == "" {
			return nil
		}
		if err := b.addParents(mp); err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				b.skip(p, err)
				return nil
			}
			e := &snapshot.Entry{Path: mp, Type: snapshot.TypeSymlink, Link: filepath.ToSlash(target), MTime: info.ModTime().UnixNano()}
			b.entryMeta(e, p, info)
			return b.add(e)
		case info.IsDir():
			if !b.seen[mp] {
				b.stats.Dirs++
			}
			e := &snapshot.Entry{Path: mp, Type: snapshot.TypeDir, MTime: info.ModTime().UnixNano()}
			b.entryMeta(e, p, info)
			return b.add(e)
		case info.Mode().IsRegular():
			return b.addFile(ctx, p, mp, info)
		default:
			b.log("skipping special file %s", p)
			return nil
		}
	})
}

func (b *Builder) addFile(ctx context.Context, osPath, mp string, info fs.FileInfo) error {
	b.stats.Files++
	b.stats.Bytes += info.Size()
	if prev, ok := b.parent[mp]; ok && prev.Type == snapshot.TypeFile &&
		prev.Size == info.Size() && prev.MTime == info.ModTime().UnixNano() {
		e := *prev
		b.entryMeta(&e, osPath, info)
		b.stats.Unchanged++
		b.stats.Chunks += len(e.Chunks)
		return b.add(&e)
	}
	f, err := os.Open(osPath)
	if err != nil {
		b.skip(osPath, err)
		b.stats.Files--
		b.stats.Bytes -= info.Size()
		return nil
	}
	defer f.Close()
	e := &snapshot.Entry{Path: mp, Type: snapshot.TypeFile, MTime: info.ModTime().UnixNano()}
	b.entryMeta(e, osPath, info)
	if err := b.chunkInto(ctx, f, e); err != nil {
		return fmt.Errorf("%s: %w", osPath, err)
	}
	if e.Size != info.Size() {
		b.log("note: %s changed size while being read (%d -> %d bytes)", osPath, info.Size(), e.Size)
		b.stats.Bytes += e.Size - info.Size()
	}
	return b.add(e)
}

// AddStream stores a generated artifact (e.g. a database dump) read from r.
func (b *Builder) AddStream(ctx context.Context, name string, r io.Reader) (*snapshot.Entry, error) {
	mp := snapshot.CleanPath(name)
	if err := b.addParents(mp); err != nil {
		return nil, err
	}
	e := &snapshot.Entry{Path: mp, Type: snapshot.TypeStream, Mode: 0o600, MTime: time.Now().UnixNano()}
	if err := b.chunkInto(ctx, r, e); err != nil {
		return nil, err
	}
	b.stats.Streams++
	b.stats.Bytes += e.Size
	return e, b.add(e)
}

func (b *Builder) chunkInto(ctx context.Context, r io.Reader, e *snapshot.Entry) error {
	h := blake3.New(32, nil)
	ch := chunker.New(io.TeeReader(&timedReader{r: r, b: b}, h), b.r.Gear(), b.r.ChunkerParams())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, err := ch.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		data := append([]byte(nil), c...)
		id := b.r.ContentID(data)
		e.Chunks = append(e.Chunks, id.String())
		e.Size += int64(len(data))
		b.stats.Chunks++
		waitStart := time.Now()
		err = b.up.Go(int64(len(data)), func(ctx context.Context) (int64, error) {
			_, n, err := b.r.PutBlobID(ctx, id, data)
			if err != nil {
				return 0, fmt.Errorf("chunk %s: %w", id, err)
			}
			if n > 0 {
				b.newBytes.Add(int64(n))
				b.newChunk.Add(1)
			}
			return int64(n), nil
		})
		b.upWait.Add(int64(time.Since(waitStart)))
		if err != nil {
			return err
		}
		if err := b.failed(); err != nil {
			return err
		}
	}
	e.Hash = fmt.Sprintf("%x", h.Sum(nil))
	return nil
}

// Commit waits for uploads, writes the manifest and the snapshot record.
// Nothing is written unless every chunk upload succeeded.
func (b *Builder) Commit(ctx context.Context, snap *snapshot.Snapshot) (snapshot.WithID, error) {
	if err := b.up.Wait(); err != nil {
		b.setErr(err)
	}
	defer b.up.Close()
	if err := b.failed(); err != nil {
		return snapshot.WithID{}, err
	}
	if len(b.entries) == 0 {
		return snapshot.WithID{}, errors.New("nothing to back up: no readable files or streams")
	}
	snapshot.SortEntries(b.entries)
	manifest, err := snapshot.WriteManifest(ctx, b.r, b.entries)
	if err != nil {
		return snapshot.WithID{}, err
	}
	b.logTiming()
	b.stats.NewChunks = int(b.newChunk.Load())
	b.stats.Uploaded = b.newBytes.Load()
	b.stats.DurationMs = time.Since(b.started).Milliseconds()
	snap.Manifest = manifest
	snap.Entries = len(b.entries)
	snap.Root = snapshot.Root(b.entries).String()
	b.stats.Skipped = b.skipped
	snap.Stats = b.stats
	snap.Parent = b.parentID
	snap.Engine = Version
	if snap.Time.IsZero() {
		snap.Time = time.Now().UTC()
	}
	if snap.Host == "" {
		snap.Host, _ = os.Hostname()
	}
	id, err := snapshot.Save(ctx, b.r, snap)
	if err != nil {
		return snapshot.WithID{}, err
	}
	return snapshot.WithID{ID: id, Snapshot: snap}, nil
}

// timedReader counts the time spent waiting for the source.
type timedReader struct {
	r io.Reader
	b *Builder
}

func (t *timedReader) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := t.r.Read(p)
	t.b.readTime.Add(int64(time.Since(start)))
	t.b.readBytes.Add(int64(n))
	return n, err
}

// logTiming says where a backup's time went, so a slow backup shows whether
// the source or the upload held it back.
func (b *Builder) logTiming() {
	total := time.Since(b.started)
	if total < time.Second {
		return // nothing worth explaining
	}
	read, wait := time.Duration(b.readTime.Load()), time.Duration(b.upWait.Load())
	up := b.up.Stats()
	b.log("timing: %s in total; reading the source %s (%s, %s); waiting for uploads %s; uploaded %s in %s (%s, up to %d at once)",
		roundDur(total), roundDur(read), humanBytes(b.readBytes.Load()), rateWords(b.readBytes.Load(), read),
		roundDur(wait), humanBytes(up.Bytes), roundDur(up.Busy), rateWords(up.Bytes, up.Busy), up.Peak)
	switch {
	case total < 5*time.Second:
		// too short for "the slowest part" to mean much
	case wait > total/5:
		b.log("timing: the upload to storage was the slowest part")
	case read > total/2:
		b.log("timing: reading the source was the slowest part (for a command, producing its output)")
	}
}

// Entries exposes the collected entries (sorted after Commit).
func (b *Builder) Entries() []*snapshot.Entry { return b.entries }

// AddReader stores a file whose content comes from r (used by importers),
// under manifest path name with the given mtime.
func (b *Builder) AddReader(ctx context.Context, name string, mode uint32, mtime time.Time, r io.Reader) (*snapshot.Entry, error) {
	mp := snapshot.CleanPath(name)
	if mp == "" {
		return nil, fmt.Errorf("empty path")
	}
	if err := b.addParents(mp); err != nil {
		return nil, err
	}
	if mode == 0 {
		mode = 0o644
	}
	e := &snapshot.Entry{Path: mp, Type: snapshot.TypeFile, Mode: mode, MTime: mtime.UnixNano()}
	if err := b.chunkInto(ctx, r, e); err != nil {
		return nil, err
	}
	b.stats.Files++
	b.stats.Bytes += e.Size
	return e, b.add(e)
}

// Denied reports whether p is part of this server's own data, which is
// never backed up.
func (b *Builder) Denied(p string) bool { return IsDenied(p, b.deny) }

// SetOwners records owners for entries already added under prefix, keyed by
// their path below it. For files staged by someone who couldn't set their
// owners (such as a Docker volume unpacked without root), so the backup still
// has the real ones. Owners are not part of the content root.
func (b *Builder) SetOwners(prefix string, owners map[string][2]int) {
	for _, e := range b.entries {
		if rel, ok := strings.CutPrefix(e.Path, prefix+"/"); ok {
			if o, ok := owners[rel]; ok {
				uid, gid := o[0], o[1]
				e.UID, e.GID = &uid, &gid
			}
		}
	}
}

// AddTree adds the contents of osRoot with manifest paths relative to it,
// placed under prefix (e.g. a restic restore staged in a temp dir).
func (b *Builder) AddTree(ctx context.Context, osRoot, prefix string) error {
	return b.AddTreeSkipping(ctx, osRoot, prefix, nil)
}

// AddTreeSkipping is AddTree leaving out the files and folders skip picks.
func (b *Builder) AddTreeSkipping(ctx context.Context, osRoot, prefix string, skip func(osPath string) bool) error {
	osRoot, err := filepath.Abs(osRoot)
	if err != nil {
		return err
	}
	return filepath.WalkDir(osRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == osRoot {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(osRoot, p)
		if err != nil {
			return err
		}
		mp := snapshot.CleanPath(prefix + "/" + filepath.ToSlash(rel))
		if d.IsDir() && IsDenied(p, b.deny) {
			b.log("skipping %s: protected by this server", p)
			return fs.SkipDir
		}
		if skip != nil && skip(p) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if err := b.addParents(mp); err != nil {
				return err
			}
			if !b.seen[mp] {
				b.stats.Dirs++
			}
			e := &snapshot.Entry{Path: mp, Type: snapshot.TypeDir, MTime: info.ModTime().UnixNano()}
			b.entryMeta(e, p, info)
			return b.add(e)
		case info.Mode().IsRegular():
			if err := b.addParents(mp); err != nil {
				return err
			}
			return b.addFile(ctx, p, mp, info)
		case info.Mode()&fs.ModeSymlink != 0:
			if err := b.addParents(mp); err != nil {
				return err
			}
			target, err := os.Readlink(p)
			if err != nil {
				b.log("warning: skipping symlink %s: %v", p, err)
				return nil
			}
			e := &snapshot.Entry{Path: mp, Type: snapshot.TypeSymlink, Link: filepath.ToSlash(target), MTime: info.ModTime().UnixNano()}
			b.entryMeta(e, p, info)
			return b.add(e)
		}
		return nil
	})
}

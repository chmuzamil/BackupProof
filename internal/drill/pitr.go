package drill

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/engine"
	"github.com/chmuzamil/backupproof/internal/repo"
	"github.com/chmuzamil/backupproof/internal/snapshot"
	"github.com/chmuzamil/backupproof/internal/source"
)

// Point-in-time recovery in a restore test: the backup goes into a throwaway
// database server, the change-log copies saved since are replayed on top (up
// to a moment, for a restore to that moment), and the usual checks run on
// the result.

// physicalPostgres reports whether a PostgreSQL backup is a copy of the
// server's files (made with point-in-time recovery on) rather than a dump.
func physicalPostgres(s snapshot.WithID) bool {
	v, _ := metaOf(s)["physical"].(bool)
	return v
}

// logSet is the change log restored for a test: flat files in dir, in replay
// order, and what the newest copy recorded.
type logSet struct {
	dir   string
	files []string
	last  map[string]any
	bytes int64
}

// restoreLogs restores the change-log copies from storage, each checked
// against the content root its signed proof gives, into one folder.
func (r *runner) restoreLogs(ctx context.Context, sourceName, engineKind string) (*logSet, bool) {
	if len(r.logs) == 0 {
		return &logSet{}, true
	}
	ls := &logSet{}
	ok := r.check("change-log-from-storage", func() (string, error) {
		dir, err := os.MkdirTemp(r.work, "bp-log-*")
		if err != nil {
			return "", err
		}
		ls.dir = dir
		r.cleanup = append(r.cleanup, func() { RemoveLeftover(dir) })
		// The test database server reads the files as its own user.
		if err := os.Chmod(dir, 0o755); err != nil {
			return "", err
		}
		seen := map[string]bool{}
		for _, ref := range r.logs {
			s, err := snapshot.Resolve(ctx, r.rp, ref.SnapshotID)
			if err != nil {
				return "", fmt.Errorf("change-log copy %s: %w", short(ref.SnapshotID), err)
			}
			if s.Source.Name != source.LogSnapshotName(sourceName) {
				return "", fmt.Errorf("snapshot %s isn't a change-log copy of %s", s.ID.Short(), sourceName)
			}
			if s.Root != ref.Root {
				return "", fmt.Errorf("change-log copy %s doesn't match its signed proof", s.ID.Short())
			}
			tmp, err := os.MkdirTemp(r.work, "bp-logpart-*")
			if err != nil {
				return "", err
			}
			rr, err := engine.Restore(ctx, r.rp, s.Snapshot, tmp, engine.RestoreOptions{Log: r.log})
			if err == nil {
				var root string
				if root, _, err = engine.TreeRoot(tmp); err == nil && root != s.Root {
					err = fmt.Errorf("restored change-log copy %s doesn't reproduce its content root", s.ID.Short())
				}
			}
			if err == nil {
				err = moveLogFiles(tmp, dir, seen)
			}
			RemoveLeftover(tmp)
			if err != nil {
				return "", err
			}
			ls.bytes += rr.Bytes
			ls.last = s.SourceMeta
		}
		for f := range seen {
			ls.files = append(ls.files, f)
		}
		sortLogFiles(ls.files, engineKind)
		if len(ls.files) == 0 {
			return "", errors.New("the change-log copies hold no files")
		}
		return fmt.Sprintf("%d change-log copies (%d files, %d bytes) restored, every chunk authenticated and each copy matching its signed proof",
			len(r.logs), len(ls.files), ls.bytes), nil
	})
	return ls, ok
}

// moveLogFiles moves the change-log files of one restored copy into dir. A
// later copy of a PostgreSQL segment replaces an earlier, partial one.
func moveLogFiles(from, dir string, seen map[string]bool) error {
	for _, sub := range []string{source.WALStreams, source.BinlogStreams} {
		src := filepath.Join(from, filepath.FromSlash(strings.TrimSuffix(sub, "/")))
		ents, err := os.ReadDir(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range ents {
			if !e.Type().IsRegular() {
				continue
			}
			name := strings.TrimSuffix(e.Name(), ".partial")
			if err := os.Rename(filepath.Join(src, e.Name()), filepath.Join(dir, name)); err != nil {
				return err
			}
			// The database server in the test reads the files as its own user.
			_ = os.Chmod(filepath.Join(dir, name), 0o644)
			seen[name] = true
		}
	}
	return nil
}

func sortLogFiles(files []string, engineKind string) {
	sort.Slice(files, func(i, j int) bool {
		if engineKind == "mysql" {
			_, a, _ := source.ParseBinlogName(files[i])
			_, b, _ := source.ParseBinlogName(files[j])
			return a < b
		}
		return files[i] < files[j]
	})
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// expectedCounts are the row counts to reconcile with: the newest change-log
// copy's, when the change log was replayed, else the backup's own.
func expectedCounts(s snapshot.WithID, ls *logSet) (map[string]int64, bool) {
	if ls != nil && ls.last != nil && len(ls.files) > 0 {
		if _, ok := ls.last["tables"]; ok {
			return metaCounts(snapshot.WithID{Snapshot: &snapshot.Snapshot{SourceMeta: ls.last}})
		}
	}
	return metaCounts(s)
}

var preloadRe = regexp.MustCompile(`^[A-Za-z0-9_,. "$/-]*$`)

// pgRecoverySQL prepares the restored files as the test server's data
// folder: it trusts local connections and recovers on start.
const pgRecoverySQL = `set -e
D="$PGDATA"
tar -xf /restore/postgres/base.tar -C "$D"
rm -f "$D/postmaster.pid" "$D/standby.signal"
[ -f "$D/postgresql.conf" ] || : > "$D/postgresql.conf"
: > "$D/recovery.signal"
printf 'local all all trust\nhost all all 127.0.0.1/32 trust\nhost all all ::1/128 trust\n' > /tmp/bp_hba.conf
: > /tmp/bp_ident.conf
chown -R postgres:postgres "$D" /tmp/bp_hba.conf /tmp/bp_ident.conf
chmod 700 "$D"`

// pgServerOptions start the restored copy on its own, with nothing from
// the original server that would reach out or need its files.
func pgServerOptions(s snapshot.WithID, logs bool, target time.Time) string {
	opts := []string{
		"-c listen_addresses=127.0.0.1", "-c port=5432", "-c unix_socket_directories=/tmp",
		"-c hba_file=/tmp/bp_hba.conf", "-c ident_file=/tmp/bp_ident.conf",
		"-c hot_standby=off", "-c archive_mode=off", "-c ssl=off", "-c logging_collector=off",
		"-c shared_buffers=128MB", "-c max_connections=100", "-c recovery_target_action=promote",
	}
	if logs {
		opts = append(opts, "-c 'restore_command=cp /wal/%f %p'")
	} else {
		opts = append(opts, "-c 'restore_command=false'")
	}
	if !target.IsZero() {
		opts = append(opts, "-c 'recovery_target_time="+target.UTC().Format("2006-01-02 15:04:05.000000")+"+00'")
	}
	if p, _ := metaOf(s)["preload"].(string); p != "" && preloadRe.MatchString(p) {
		opts = append(opts, "-c 'shared_preload_libraries="+strings.ReplaceAll(p, `"`, "")+"'")
	}
	return strings.Join(opts, " ")
}

// recoverPostgres starts a physical PostgreSQL backup in a sandbox and
// recovers it, replaying the change log in ls up to target (zero: all of it).
func (r *runner) recoverPostgres(ctx context.Context, dir string, s snapshot.WithID, spec source.Spec, ls *logSet, target time.Time) (*Sandbox, bool) {
	base := filepath.Join(dir, "postgres", "base.tar")
	if !r.check("locate-backup", func() (string, error) {
		if _, err := os.Stat(base); err != nil {
			return "", errors.New("the backup has no copy of the database server's files (postgres/base.tar)")
		}
		return "postgres/base.tar", nil
	}) {
		return nil, false
	}
	if !DockerAvailable(ctx) {
		r.check("sandbox", func() (string, error) { return "", fmt.Errorf("docker is required for PostgreSQL restore tests") })
		return nil, false
	}
	major := intMeta(s, "serverMajor")
	if major == 0 {
		major = 17
	}
	images := PostgresImages(spec, major, metaOf(s))
	extra := []string{"--entrypoint", "sleep"}
	if ls.dir != "" {
		extra = append(extra, "-v", ls.dir+":/wal:ro")
	}
	var sb *Sandbox
	var detail string
	ok := r.check("point-in-time-recovery", func() (string, error) {
		var err error
		sb, _, err = startFirst(ctx, images, SandboxOptions{
			MountDir: dir, DataDir: pgData, DataBytes: fileSize(base) + ls.bytes, Memory: spec.Drill.Memory,
			Env: map[string]string{"PGDATA": pgData}, ExtraArgs: extra, Entrypoint: []string{"infinity"},
		}, func(sb *Sandbox) error {
			if _, err := sb.Exec(ctx, "sh", "-c", pgRecoverySQL); err != nil {
				return sb.Explain(ctx, err)
			}
			start := func(target time.Time) error {
				opts := pgServerOptions(s, ls.dir != "", target)
				if _, err := sb.ExecAs(ctx, "postgres", "pg_ctl", "-D", pgData, "-w", "-t", "86400", "-l", "/tmp/pg.log", "-o", opts, "start"); err != nil {
					logTail, _ := sb.Exec(context.Background(), "tail", "-n", "15", "/tmp/pg.log")
					return sb.Explain(ctx, fmt.Errorf("%w\n%s", err, strings.TrimSpace(logTail)))
				}
				return nil
			}
			err := start(target)
			if err != nil && !target.IsZero() && strings.Contains(err.Error(), "recovery ended before configured recovery target was reached") {
				// Nothing was written between the moment and the end of the
				// change log, so the end is the database as it was then.
				r.log("no change after %s in the change log: recovering to its end, which is the same", target.UTC().Format(time.RFC3339))
				err = start(time.Time{})
			}
			return err
		})
		if err != nil {
			return "", err
		}
		r.res.Sandbox = sb.Describe()
		out, err := sb.Exec(ctx, "psql", "-h", "127.0.0.1", "-U", "postgres", "-d", "postgres", "-X", "-At", "-c",
			"SELECT pg_is_in_recovery()::text||'|'||coalesce(pg_last_xact_replay_timestamp()::text,'')")
		if err != nil {
			return "", err
		}
		inRecovery, replayed, _ := strings.Cut(strings.TrimSpace(lastLine(out)), "|")
		if inRecovery != "false" {
			return "", errors.New("the database server is still recovering")
		}
		detail = "started from the copy of the database server's files in " + sb.Describe()
		if len(ls.files) > 0 {
			detail += fmt.Sprintf(", %d change-log files replayed", len(ls.files))
		}
		if !target.IsZero() {
			detail += ", stopped at " + target.UTC().Format(time.RFC3339)
		}
		if replayed != "" {
			detail += ", last change from " + replayed
		}
		return detail, nil
	})
	if !ok {
		if sb != nil {
			sb.Remove()
		}
		return nil, false
	}
	return sb, true
}

// physicalPostgresChecks restore-tests a physical PostgreSQL backup.
func physicalPostgresChecks(ctx context.Context, r *runner, dir string, s snapshot.WithID, spec source.Spec) {
	ls, ok := r.restoreLogs(ctx, spec.Name, "postgres")
	if !ok {
		return
	}
	sb, ok := r.recoverPostgres(ctx, dir, s, spec, ls, r.target)
	if !ok {
		return
	}
	defer sb.Remove()
	db, _ := metaOf(s)["database"].(string)
	if db == "" {
		db = spec.Database
	}
	expected, exact := expectedCounts(s, ls)
	pgDataChecks(ctx, r, sb, db, expected, exact, spec)
}

// mysqlReplayScript replays binary log files into the test server; the
// first argument is the client, the rest the binlog tool's options and files.
const mysqlReplayScript = `client=$1; shift
t=mysqlbinlog; command -v mariadb-binlog >/dev/null 2>&1 && t=mariadb-binlog
{ "$t" "$@"; echo $? > /tmp/bp_binlog_rc; } | "$client" -h127.0.0.1 -uroot
rc=$?; read brc < /tmp/bp_binlog_rc; [ "$brc" = 0 ] || exit "$brc"; exit $rc`

// replayBinlogs replays the binary logs from the backup's position on, up
// to target (zero: all of them).
func (r *runner) replayBinlogs(ctx context.Context, sb *Sandbox, client string, s snapshot.WithID, ls *logSet, db string, target time.Time) bool {
	lm := source.LogMetaOf(metaOf(s))
	if len(r.logs) == 0 && target.IsZero() {
		return true
	}
	return r.check("point-in-time-recovery", func() (string, error) {
		if lm == nil {
			return "", errors.New("this backup doesn't say where in the binary log it was taken, so no change log can be replayed on it")
		}
		first := lm.Start >> 32
		var files []string
		for _, f := range ls.files {
			if base, n, ok := source.ParseBinlogName(f); ok && base == lm.Chain && n >= first {
				files = append(files, f)
			}
		}
		if len(files) == 0 {
			if target.IsZero() {
				return "no change log after this backup", nil
			}
			return "nothing changed between the backup and " + target.UTC().Format(time.RFC3339), nil
		}
		// The position is in the file the backup was taken in. When nothing
		// was written to that file after the backup, the copies start with
		// the next one, and all of it is replayed.
		startPos := int64(0)
		if files[0] == source.BinlogFile(lm.Chain, lm.Start) {
			startPos = source.BinlogOffset(lm.Start)
		}
		if client != "mariadb" {
			return r.replayMySQL(ctx, sb, ls, files, lm, db, startPos, target)
		}
		args := []string{client, "--database=" + db}
		if startPos > 0 {
			args = append(args, "--start-position="+fmt.Sprint(startPos))
		}
		if !target.IsZero() {
			// Binary log events carry whole seconds: everything in the second
			// of the moment asked for is replayed.
			args = append(args, "--stop-datetime="+target.UTC().Truncate(time.Second).Add(time.Second).Format("2006-01-02 15:04:05"))
		}
		for _, f := range files {
			args = append(args, "/wal/"+f)
		}
		if _, err := sb.Exec(ctx, append([]string{"sh", "-c", mysqlReplayScript, "sh"}, args...)...); err != nil {
			return "", sb.Explain(ctx, err)
		}
		detail := fmt.Sprintf("%d binary log files replayed from %s", len(files), lm.StartText)
		if !target.IsZero() {
			detail += ", stopped at " + target.UTC().Format(time.RFC3339)
		}
		return detail, nil
	})
}

// stopAt is when binary log replay stops for a moment: events carry whole
// seconds, so everything in the second asked for is replayed.
func stopAt(target time.Time) time.Time {
	if target.IsZero() {
		return target
	}
	return target.UTC().Truncate(time.Second).Add(time.Second)
}

// replayMySQL replays MySQL binary logs with BackupProof's own reader, as
// the official MySQL images don't include mysqlbinlog.
func (r *runner) replayMySQL(ctx context.Context, sb *Sandbox, ls *logSet, files []string, lm *source.LogMeta, db string, startPos int64, target time.Time) (string, error) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(ls.dir, f)
	}
	sqlPath := filepath.Join(ls.dir, "replay.sql")
	out, err := os.Create(sqlPath)
	if err != nil {
		return "", err
	}
	n, err := source.BinlogToSQL(paths, out, source.BinlogReplay{Database: db, StartPos: startPos, Stop: stopAt(target)})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("reading the binary log: %w", err)
	}
	_ = os.Chmod(sqlPath, 0o644)
	if _, err := sb.Exec(ctx, "sh", "-c", "mysql -h127.0.0.1 -uroot < /wal/replay.sql"); err != nil {
		return "", sb.Explain(ctx, err)
	}
	detail := fmt.Sprintf("%d binary log files replayed from %s (%d changes)", len(files), lm.StartText, n)
	if !target.IsZero() {
		detail += ", stopped at " + target.UTC().Format(time.RFC3339)
	}
	return detail, nil
}

// RecoverOptions say what RecoverDump puts back.
type RecoverOptions struct {
	Logs    []source.LogRef
	Target  time.Time // zero: everything in the backup and Logs
	WorkDir string
	Log     engine.Logger
}

// RecoverDump puts a database backup back in a throwaway database server,
// replays change-log copies on top up to a moment, and writes a dump of the
// result to out, which restores like any other dump of the item. It's how a
// database with point-in-time recovery is restored.
func RecoverDump(ctx context.Context, rp *repo.Repo, s snapshot.WithID, spec source.Spec, o RecoverOptions, out string) (string, error) {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	res := &Result{StartedAt: time.Now().UTC()}
	r := &runner{res: res, log: o.Log, rp: rp, logs: o.Logs, target: o.Target, work: o.WorkDir}
	defer r.done()
	dir, err := os.MkdirTemp(o.WorkDir, "bp-recover-*")
	if err != nil {
		return "", err
	}
	defer RemoveLeftover(dir)
	failed := func() error {
		for _, c := range res.Checks {
			if !c.Passed {
				return fmt.Errorf("%s: %s", c.Name, c.Detail)
			}
		}
		return errors.New("the database couldn't be put back")
	}
	if !r.check("restore-from-storage", func() (string, error) {
		rr, err := engine.Restore(ctx, rp, s.Snapshot, dir, engine.RestoreOptions{Log: o.Log})
		if err != nil {
			return "", err
		}
		root, _, err := engine.TreeRoot(dir)
		if err != nil {
			return "", err
		}
		if root != s.Root {
			return "", errors.New("the restored backup doesn't reproduce its content root")
		}
		return fmt.Sprintf("%d files, %d bytes", rr.Files, rr.Bytes), nil
	}) {
		return "", failed()
	}
	f, err := os.Create(out)
	if err != nil {
		return "", err
	}
	defer f.Close()
	detail := ""
	switch spec.Kind {
	case "postgres":
		ls, ok := r.restoreLogs(ctx, spec.Name, "postgres")
		if !ok {
			return "", failed()
		}
		sb, ok := r.recoverPostgres(ctx, dir, s, spec, ls, o.Target)
		if !ok {
			return "", failed()
		}
		defer sb.Remove()
		db, _ := metaOf(s)["database"].(string)
		if db == "" {
			db = spec.Database
		}
		if err := sb.ExecTo(ctx, f, "pg_dump", "-h", "127.0.0.1", "-U", "postgres", "--format=custom", "--compress=0", "--dbname="+db); err != nil {
			return "", fmt.Errorf("dumping the recovered database: %w", err)
		}
		detail = res.Checks[len(res.Checks)-1].Detail
	case "mysql":
		ls, ok := r.restoreLogs(ctx, spec.Name, "mysql")
		if !ok {
			return "", failed()
		}
		sb, client, ok := r.mysqlSandbox(ctx, dir, s, spec, ls)
		if !ok {
			return "", failed()
		}
		defer sb.Remove()
		db := spec.Database
		if d, _ := metaOf(s)["database"].(string); d != "" {
			db = d
		}
		if !r.replayBinlogs(ctx, sb, client, s, ls, db, o.Target) {
			return "", failed()
		}
		dumpTool := "mysqldump"
		if client == "mariadb" {
			dumpTool = "mariadb-dump"
		}
		args := []string{dumpTool, "-h127.0.0.1", "-uroot", "--single-transaction", "--quick", "--routines", "--triggers", "--events", "--hex-blob", "--databases", db}
		if client != "mariadb" {
			args = append(args, "--set-gtid-purged=OFF")
		}
		if err := sb.ExecTo(ctx, f, args...); err != nil {
			return "", fmt.Errorf("dumping the recovered database: %w", err)
		}
		detail = res.Checks[len(res.Checks)-1].Detail
	default:
		return "", fmt.Errorf("point-in-time recovery isn't available for %s items", spec.Kind)
	}
	return detail, f.Close()
}

// mysqlSandbox starts a MySQL or MariaDB test server and loads the backup's dump.
func (r *runner) mysqlSandbox(ctx context.Context, dir string, s snapshot.WithID, spec source.Spec, ls *logSet) (*Sandbox, string, bool) {
	dump, err := findStream(dir, "mysql")
	if !r.check("locate-dump", func() (string, error) { return filepath.Base(dump), err }) {
		return nil, "", false
	}
	if !DockerAvailable(ctx) {
		r.check("sandbox", func() (string, error) { return "", fmt.Errorf("docker is required for MySQL restore tests") })
		return nil, "", false
	}
	var extra []string
	if ls.dir != "" {
		extra = []string{"-v", ls.dir + ":/wal:ro"}
	}
	var sb *Sandbox
	var image string
	if !r.check("sandbox-start", func() (string, error) {
		sb, image, err = startFirst(ctx, MySQLImages(spec, metaOf(s)), SandboxOptions{
			MountDir: dir, DataDir: "/var/lib/mysql", DataBytes: fileSize(dump) + ls.bytes, Memory: spec.Drill.Memory,
			Env:       map[string]string{"MYSQL_ALLOW_EMPTY_PASSWORD": "yes", "MARIADB_ALLOW_EMPTY_ROOT_PASSWORD": "1"},
			ExtraArgs: extra,
		}, func(sb *Sandbox) error {
			return sb.WaitReady(ctx, 3*time.Minute, mysqlClient(sb.Image), "-h127.0.0.1", "-uroot", "-e", "SELECT 1")
		})
		if err != nil {
			return "", err
		}
		r.res.Sandbox = sb.Describe()
		return sb.Describe(), nil
	}) {
		return nil, "", false
	}
	client := mysqlClient(image)
	rel, _ := filepath.Rel(dir, dump)
	if !r.check("import-dump", func() (string, error) {
		_, err := sb.Exec(ctx, "sh", "-c", client+" -h127.0.0.1 -uroot < /restore/"+filepath.ToSlash(rel))
		return "imported into " + image, sb.Explain(ctx, err)
	}) {
		sb.Remove()
		return nil, "", false
	}
	return sb, client, true
}

func mysqlClient(image string) string {
	if strings.Contains(image, "mariadb") {
		return "mariadb"
	}
	return "mysql"
}

// ExecAs runs a command inside the sandbox as another user.
func (s *Sandbox) ExecAs(ctx context.Context, user string, args ...string) (string, error) {
	return docker(ctx, append([]string{"exec", "-u", user, s.Name}, args...)...)
}

// ExecTo runs a command inside the sandbox and writes what it prints to w,
// for output too large to keep in memory.
func (s *Sandbox) ExecTo(ctx context.Context, w io.Writer, args ...string) error {
	full := append([]string{"exec", s.Name}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &capWriter{buf: &errb, max: 64 << 10}
	if err := cmd.Run(); err != nil {
		return dockerError(full, err, errb.String())
	}
	return nil
}

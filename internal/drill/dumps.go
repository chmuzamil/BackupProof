package drill

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/chmuzamil/backupproof/internal/source"
)

// dumpChecks finds PostgreSQL dumps inside a restored file backup (for
// example the pg_dump files a nightly script writes before restic runs) and
// proves each one loads into a real database. This closes the classic gap of
// "the dump file exists, but has anyone ever restored it?".
func dumpChecks(ctx context.Context, r *runner, dir string, spec source.Spec) {
	if spec.Drill.SkipDumps {
		return
	}
	var dumps []string
	// The callback never returns an error (unreadable entries are skipped), so neither does WalkDir.
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if isPgCustomDump(p) {
			dumps = append(dumps, p)
		}
		return nil
	})
	if len(dumps) == 0 {
		return
	}
	if !DockerAvailable(ctx) {
		r.check("database-dumps", func() (string, error) {
			return fmt.Sprintf("Found %d PostgreSQL dump(s) but this server has no Docker, so they were not loaded into a test database. Install Docker (or choose a server with Docker for restore tests) to test them.", len(dumps)), nil
		})
		return
	}
	// Dumps from a Docker app's database containers load into the image that
	// container ran (it has the same extensions); others into postgres 17,
	// whose pg_restore reads dumps from every older version.
	groups := map[string][]string{}
	var order []string
	for _, d := range dumps {
		images := []string{"postgres:17"}
		if spec.Drill.Image != "" {
			images = []string{spec.Drill.Image}
		} else if img := dumpContainerImage(dir, d); img != "" {
			images = uniqImages(img, "postgres:17")
		}
		key := strings.Join(images, " ")
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], d)
	}
	n := 0
	for _, key := range order {
		n = testDumps(ctx, r, dir, groups[key], strings.Fields(key), spec, n)
	}
}

// dumpContainerImage is the image of the container a Docker app's dump came
// from (docker/databases/<container>/x.dump), from the backed-up container
// settings, or "".
func dumpContainerImage(dir, dump string) string {
	rel, err := filepath.Rel(dir, dump)
	if err != nil {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 || parts[0] != "docker" || parts[1] != "databases" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, "docker", "containers", parts[2]+".json"))
	if err != nil {
		return ""
	}
	var c struct{ Config struct{ Image string } }
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	return c.Config.Image
}

// testDumps loads dumps into one sandbox started from the first of images
// that starts. n numbers the test databases across sandboxes.
func testDumps(ctx context.Context, r *runner, dir string, dumps, images []string, spec source.Spec, n int) int {
	var total int64
	for _, d := range dumps {
		total += fileSize(d)
	}
	var sb *Sandbox
	var err error
	if !r.check("sandbox-start", func() (string, error) {
		sb, _, err = startFirst(ctx, images, SandboxOptions{
			MountDir: dir, DataDir: pgData, DataBytes: total, Memory: spec.Drill.Memory,
			Env: map[string]string{"POSTGRES_HOST_AUTH_METHOD": "trust", "PGDATA": pgData},
		}, func(sb *Sandbox) error {
			return sb.WaitReady(ctx, 2*time.Minute, "psql", "-h", "127.0.0.1", "-U", "postgres", "-Atc", "select 1")
		})
		if err != nil {
			return "", err
		}
		r.res.Sandbox = sb.Describe()
		return sb.Describe(), nil
	}) {
		return n + len(dumps)
	}
	defer sb.Remove()
	for i, dump := range dumps {
		i += n
		rel, _ := filepath.Rel(dir, dump)
		rel = filepath.ToSlash(rel)
		db := fmt.Sprintf("dump%d", i+1)
		name := filepath.Base(dump)
		psql := func(q string) (string, error) {
			return sb.Exec(ctx, "psql", "-h", "127.0.0.1", "-U", "postgres", "-d", db, "-X", "-At", "-v", "ON_ERROR_STOP=1", "-c", q)
		}
		loaded := r.check("database-dump: "+name, func() (string, error) {
			if _, err := sb.Exec(ctx, "createdb", "-h", "127.0.0.1", "-U", "postgres", db); err != nil {
				return "", err
			}
			// Without --exit-on-error: dumps from managed services (Supabase,
			// RDS, …) reference extensions and roles a plain server lacks.
			// Those are counted and reported; the data itself must load.
			out, rerr := sb.Exec(ctx, "sh", "-c", "pg_restore -h 127.0.0.1 -U postgres -d "+db+" --no-owner --no-privileges '/restore/"+strings.ReplaceAll(rel, "'", "'\\''")+"' 2>&1; echo EXIT=$?")
			ignored := ""
			if m := ignoredRe.FindStringSubmatch(out); m != nil {
				ignored = m[1]
			}
			if rerr != nil {
				return "", sb.Explain(ctx, rerr)
			}
			counts, err := psql(`SELECT count(*)||' '||coalesce(sum((xpath('/row/c/text()', query_to_xml(format('select count(*) as c from %I.%I', table_schema, table_name), false, true, '')))[1]::text::bigint),0)
FROM information_schema.tables WHERE table_type='BASE TABLE' AND table_schema NOT IN ('pg_catalog','information_schema')`)
			if err != nil {
				return "", err
			}
			var tables, rows int64
			if _, err := fmt.Sscan(strings.TrimSpace(lastLine(counts)), &tables, &rows); err != nil {
				return "", fmt.Errorf("reading table counts from %q: %w", strings.TrimSpace(lastLine(counts)), err)
			}
			if tables == 0 {
				return "", fmt.Errorf("the dump loaded but contains no tables: %s", strings.TrimSpace(lastLine(strings.TrimSuffix(out, "\n"))))
			}
			detail := fmt.Sprintf("loaded into PostgreSQL: %d tables, %d rows", tables, rows)
			if ignored != "" && ignored != "0" {
				detail += fmt.Sprintf(" (%s statements skipped, usually extensions or roles that only exist on the original server)", ignored)
			}
			return detail, nil
		})
		if loaded {
			r.check("database-dump-integrity: "+name, func() (string, error) {
				// Only real indexes (relkind i): a partitioned table's index is a stub
				// that amcheck rejects; its partitions' indexes are checked instead.
				out, err := psql(`CREATE EXTENSION IF NOT EXISTS amcheck;
SELECT count(bt_index_check(index => c.oid, heapallindexed => true))
FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am am ON am.oid = c.relam
WHERE am.amname = 'btree' AND c.relkind = 'i' AND c.relpersistence <> 't' AND i.indisready AND i.indisvalid`)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("%s indexes verified against their tables", strings.TrimSpace(lastLine(out))), nil
			})
		}
	}
	return n + len(dumps)
}

var ignoredRe = regexp.MustCompile(`errors ignored on restore: (\d+)`)

func isPgCustomDump(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 5)
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return string(head) == "PGDMP"
}

// pgDumpArchiveMajor returns the oldest PostgreSQL major version whose
// pg_restore reads the custom-format dump at p, from the archive version in its
// header ("PGDMP", major, minor, revision), or 0 if it can't tell. Archive
// 1.15 came with PostgreSQL 16 and 1.16 with 17; each later minor is assumed to
// be one more major.
func pgDumpArchiveMajor(p string) int {
	f, err := os.Open(p)
	if err != nil {
		return 0
	}
	defer f.Close()
	head := make([]byte, 8)
	if _, err := io.ReadFull(f, head); err != nil || string(head[:5]) != "PGDMP" || head[5] != 1 {
		return 0
	}
	if minor := int(head[6]); minor >= 15 {
		return minor + 1
	}
	return 0
}

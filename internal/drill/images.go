package drill

import (
	"context"
	"fmt"
	"strings"

	"github.com/chmuzamil/backupproof/internal/snapshot"
	"github.com/chmuzamil/backupproof/internal/source"
)

// A restore test is only as good as the database server it loads into. A
// database using PostGIS, TimescaleDB or pgvector doesn't load into plain
// postgres, and a MongoDB dump wants a server of its own version. Each test
// therefore tries, in order: the image set for the item, the image the
// database ran in (for databases in a container), an image with the
// database's extensions, and the plain image for its version. The first that
// starts is used, and the result says which.

func uniqImages(in ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// pgExtensions reads the extensions a backup recorded: name → version.
func pgExtensions(meta map[string]any) map[string]string {
	out := map[string]string{}
	if m, ok := meta["extensions"].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

// PostgresImages lists the images to try for a PostgreSQL restore test.
func PostgresImages(spec source.Spec, major int, meta map[string]any) []string {
	if spec.Drill.Image != "" {
		return []string{spec.Drill.Image}
	}
	serverImage, _ := meta["serverImage"].(string)
	return uniqImages(append([]string{serverImage}, postgresExtensionImages(major, pgExtensions(meta))...)...)
}

// postgresExtensionImages are images that have the given extensions, for
// that major version, ending with plain postgres.
func postgresExtensionImages(major int, ext map[string]string) []string {
	_, gis := ext["postgis"]
	_, ts := ext["timescaledb"]
	_, vec := ext["vector"]
	var out []string
	n := 0
	for _, b := range []bool{gis, ts, vec} {
		if b {
			n++
		}
	}
	if n > 1 {
		// TimescaleDB's full image has all three.
		out = append(out, fmt.Sprintf("timescale/timescaledb-ha:pg%d", major))
	}
	if ts {
		out = append(out, fmt.Sprintf("timescale/timescaledb:latest-pg%d", major))
	}
	if gis {
		v := ext["postgis"]
		if parts := strings.SplitN(v, ".", 3); len(parts) >= 2 {
			out = append(out, fmt.Sprintf("postgis/postgis:%d-%s.%s", major, parts[0], parts[1]))
		}
		out = append(out, fmt.Sprintf("postgis/postgis:%d-3.5", major))
	}
	if vec {
		out = append(out, fmt.Sprintf("pgvector/pgvector:pg%d", major))
	}
	return append(out, fmt.Sprintf("postgres:%d", major))
}

// MySQLImages lists the images to try for a MySQL or MariaDB restore test.
func MySQLImages(spec source.Spec, meta map[string]any) []string {
	if spec.Drill.Image != "" {
		return []string{spec.Drill.Image}
	}
	serverImage, _ := meta["serverImage"].(string)
	version, _ := meta["serverVersion"].(string)
	return uniqImages(serverImage, MySQLImage(version))
}

// MongoImages lists the images to try for a MongoDB restore test.
func MongoImages(spec source.Spec, meta map[string]any) []string {
	if spec.Drill.Image != "" {
		return []string{spec.Drill.Image}
	}
	serverImage, _ := meta["serverImage"].(string)
	versioned := ""
	if v, _ := meta["serverVersion"].(string); v != "" {
		if m := mysqlVersionRe.FindStringSubmatch(v); m != nil {
			versioned = "mongo:" + m[1] + ".0"
		}
	}
	return uniqImages(serverImage, versioned, "mongo:7")
}

// startFirst starts a sandbox from the first image that starts and becomes
// ready. ready is called with each started sandbox; one that isn't ready is
// removed and the next image tried.
func startFirst(ctx context.Context, images []string, o SandboxOptions, ready func(*Sandbox) error) (*Sandbox, string, error) {
	var tried []string
	for _, img := range images {
		o.Image = img
		sb, err := StartSandbox(ctx, o)
		if err == nil {
			if err = ready(sb); err == nil {
				if len(tried) > 0 {
					sb.note = fmt.Sprintf(" (after %s didn't start)", strings.Join(tried, ", "))
				}
				return sb, img, nil
			}
			sb.Remove()
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		tried = append(tried, img)
		if len(images) == 1 {
			return nil, "", err
		}
		if len(tried) == len(images) {
			return nil, "", fmt.Errorf("none of these images started: %s (last: %v)", strings.Join(tried, ", "), err)
		}
	}
	return nil, "", fmt.Errorf("no image to start")
}

// metaOf is a snapshot's recorded database details.
func metaOf(s snapshot.WithID) map[string]any {
	if s.Snapshot == nil || s.SourceMeta == nil {
		return map[string]any{}
	}
	return s.SourceMeta
}

// explainExtension says what to do when a dump needs an extension the test
// image doesn't have.
func explainExtension(image string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "extension") && (strings.Contains(msg, "is not available") || strings.Contains(msg, "could not open extension control file")) {
		return fmt.Errorf("%w. The database uses an extension that %s doesn't have: set a restore-test image that has it under Edit (advanced) → Restore test image", err, image)
	}
	return err
}

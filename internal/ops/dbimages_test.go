package ops

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chmuzamil/backupproof/internal/source"
)

// Databases using extensions that plain postgres doesn't have (PostGIS,
// pgvector), and a MongoDB of an older version, pass their restore test:
// it runs in an image matching the original. Needs Docker with Linux
// containers; it pulls the images.
func TestRestoreTestMatchesDatabaseImage(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if out, err := exec.Command("docker", "info", "--format", "{{.OSType}}").Output(); err != nil || strings.TrimSpace(string(out)) != "linux" {
		t.Skip("needs Docker with Linux containers")
	}
	cases := []struct {
		name, image, kind string
		env               []string
		ready             []string
		setup             [][]string
		wantImage         string
	}{
		{"postgis", "postgis/postgis:16-3.4", "postgres", []string{"POSTGRES_PASSWORD=pw-for-test"},
			[]string{"psql", "-h", "127.0.0.1", "-U", "postgres", "-Atc", "select 1"},
			[][]string{{"psql", "-U", "postgres", "-c", "CREATE EXTENSION postgis; CREATE TABLE places(id int primary key, at geometry(Point,4326)); INSERT INTO places VALUES (1, ST_SetSRID(ST_MakePoint(74.3,31.5),4326)), (2, ST_SetSRID(ST_MakePoint(67.0,24.8),4326));"}},
			"postgis/postgis:16-3.4"},
		{"pgvector", "pgvector/pgvector:pg17", "postgres", []string{"POSTGRES_PASSWORD=pw-for-test"},
			[]string{"psql", "-h", "127.0.0.1", "-U", "postgres", "-Atc", "select 1"},
			[][]string{{"psql", "-U", "postgres", "-c", "CREATE EXTENSION vector; CREATE TABLE items(id int primary key, embedding vector(3)); INSERT INTO items VALUES (1,'[1,2,3]'),(2,'[4,5,6]');"}},
			"pgvector/pgvector:pg17"},
		{"mongo6", "mongo:6.0", "mongodb", nil,
			[]string{"mongosh", "--quiet", "--eval", "db.runCommand({ping:1}).ok"},
			[][]string{{"mongosh", "--quiet", "shop", "--eval", "db.orders.insertMany([{n:1},{n:2},{n:3}])"}},
			"mongo:6.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			ctr := fmt.Sprintf("bpimg-%s-%06d", c.name, rand.IntN(1e6))
			t.Cleanup(func() { exec.Command("docker", "rm", "-f", ctr).Run() })
			args := []string{"run", "-d", "--name", ctr}
			for _, e := range c.env {
				args = append(args, "-e", e)
			}
			if out, err := exec.Command("docker", append(args, c.image)...).CombinedOutput(); err != nil {
				t.Fatalf("docker run: %v\n%s", err, out)
			}
			deadline := time.Now().Add(2 * time.Minute)
			for {
				if exec.Command("docker", append([]string{"exec", ctr}, c.ready...)...).Run() == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the database didn't start")
				}
				time.Sleep(time.Second)
			}
			for _, cmd := range c.setup {
				if out, err := exec.Command("docker", append([]string{"exec", ctr}, cmd...)...).CombinedOutput(); err != nil {
					t.Fatalf("setup %v: %v\n%s", cmd, err, out)
				}
			}
			env, dir, _ := setup(t)
			spec := source.Spec{Name: c.name, Kind: c.kind, Container: ctr}
			if c.kind == "postgres" {
				spec.Database = "postgres"
			}
			snap, _, err := Backup(ctx, env, spec, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := snap.SourceMeta["serverImage"].(string); got != c.image {
				t.Errorf("recorded image %q, want %q", got, c.image)
			}
			res, _, err := Drill(ctx, env, spec, "", dir)
			for _, ch := range res.Checks {
				t.Logf("%v %s: %s", ch.Passed, ch.Name, ch.Detail)
			}
			if err != nil || !res.Passed {
				t.Fatalf("restore test failed: %v", err)
			}
			if !strings.Contains(res.Sandbox, c.wantImage) {
				t.Errorf("restore test ran in %s, want %s", res.Sandbox, c.wantImage)
			}
		})
	}
}

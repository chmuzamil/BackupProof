package drill

import (
	"reflect"
	"testing"

	"github.com/chmuzamil/backupproof/internal/source"
)

func TestRestoreTestImages(t *testing.T) {
	ext := func(kv ...string) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return map[string]any{"extensions": m}
	}
	cases := []struct {
		name string
		got  []string
		want []string
	}{
		{"plain", PostgresImages(source.Spec{}, 16, map[string]any{}), []string{"postgres:16"}},
		{"set by hand wins", PostgresImages(source.Spec{Drill: source.DrillSpec{Image: "my/pg:1"}}, 16, map[string]any{"serverImage": "x"}), []string{"my/pg:1"}},
		{"container image first", PostgresImages(source.Spec{}, 16, map[string]any{"serverImage": "postgis/postgis:16-3.4"}), []string{"postgis/postgis:16-3.4", "postgres:16"}},
		{"postgis", PostgresImages(source.Spec{}, 16, ext("postgis", "3.4.2")), []string{"postgis/postgis:16-3.4", "postgis/postgis:16-3.5", "postgres:16"}},
		{"timescale", PostgresImages(source.Spec{}, 15, ext("timescaledb", "2.14.2")), []string{"timescale/timescaledb:latest-pg15", "postgres:15"}},
		{"pgvector", PostgresImages(source.Spec{}, 17, ext("vector", "0.8.0")), []string{"pgvector/pgvector:pg17", "postgres:17"}},
		{"several", PostgresImages(source.Spec{}, 16, ext("postgis", "3.4.2", "vector", "0.7")), []string{"timescale/timescaledb-ha:pg16", "postgis/postgis:16-3.4", "postgis/postgis:16-3.5", "pgvector/pgvector:pg16", "postgres:16"}},
		{"mysql container", MySQLImages(source.Spec{}, map[string]any{"serverImage": "mariadb:10.11", "serverVersion": "10.11.6-MariaDB"}), []string{"mariadb:10.11"}},
		{"mysql version", MySQLImages(source.Spec{}, map[string]any{"serverVersion": "8.0.36"}), []string{"mysql:8.0"}},
		{"mongo version", MongoImages(source.Spec{}, map[string]any{"serverVersion": "6.0.14"}), []string{"mongo:6.0", "mongo:7"}},
		{"mongo unknown", MongoImages(source.Spec{}, map[string]any{}), []string{"mongo:7"}},
	}
	for _, c := range cases {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, c.got, c.want)
		}
	}
}

package server

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A database made by 0.8 (testdata/schema-0.8.0.sql is its schema) opens
// and has every column a new database has. The one it has extra,
// agents.sessions_only, is no longer used.
func TestDatabaseFrom08HasTheCurrentSchema(t *testing.T) {
	columns := func(db *sql.DB) map[string][]string {
		t.Helper()
		out := map[string][]string{}
		rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table'")
		if err != nil {
			t.Fatal(err)
		}
		var tables []string
		for rows.Next() {
			var n string
			_ = rows.Scan(&n)
			tables = append(tables, n)
		}
		rows.Close()
		for _, tbl := range tables {
			r, err := db.Query("SELECT name FROM pragma_table_info(?)", tbl)
			if err != nil {
				t.Fatal(err)
			}
			for r.Next() {
				var c string
				_ = r.Scan(&c)
				out[tbl] = append(out[tbl], c)
			}
			r.Close()
			slices.Sort(out[tbl])
		}
		return out
	}
	fresh, err := OpenStore(t.TempDir(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()

	dir := t.TempDir()
	old, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "backupproof.db")))
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile(filepath.Join("testdata", "schema-0.8.0.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	old.Close()
	st, err := OpenStore(dir, make([]byte, 32))
	if err != nil {
		t.Fatalf("opening a 0.8 database: %v", err)
	}
	defer st.Close()

	want, got := columns(fresh.db), columns(st.db)
	got["agents"] = slices.DeleteFunc(got["agents"], func(c string) bool { return c == "sessions_only" })
	for tbl, cols := range want {
		if !slices.Equal(cols, got[tbl]) {
			t.Errorf("%s: 0.8 has %v, a new database %v", tbl, got[tbl], cols)
		}
	}
	for tbl := range got {
		if _, ok := want[tbl]; !ok {
			t.Errorf("0.8 has table %s, a new database doesn't", tbl)
		}
	}
}

// A database from before 0.8, missing a column, is refused with a message
// saying what to do, instead of failing later.
func TestOlderDatabaseIsRefused(t *testing.T) {
	dir := t.TempDir()
	old, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "backupproof.db")))
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile(filepath.Join("testdata", "schema-0.8.0.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("ALTER TABLE alerts DROP COLUMN reminded"); err != nil {
		t.Fatal(err)
	}
	old.Close()
	st, err := OpenStore(dir, make([]byte, 32))
	if err == nil {
		st.Close()
		t.Fatal("opened a database without alerts.reminded")
	}
	if !strings.Contains(err.Error(), "alerts.reminded") || !strings.Contains(err.Error(), "0.8") {
		t.Errorf("error: %v", err)
	}
}

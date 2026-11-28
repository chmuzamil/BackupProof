package source

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SafetyKeep is how long saved copies of replaced databases are kept.
const SafetyKeep = 7 * 24 * time.Hour

// SafetyCopy saves the database a restore is about to replace into dir, with
// the same tools and options as a backup, and returns the file. If it can't,
// the restore must not go ahead: replacing is only safe when the current data
// can be got back. Copies older than SafetyKeep are removed first.
func SafetyCopy(ctx context.Context, s Spec, dir string, log func(string, ...any)) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	pruneSafety(dir, time.Now().Add(-SafetyKeep))
	name := s.Database
	if name == "" {
		name = "all"
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	var file string
	var cmd *exec.Cmd
	switch s.Kind {
	case "postgres":
		file = filepath.Join(dir, fmt.Sprintf("postgres-%s-%s.dump", safeFileName(name), stamp))
		cmd = toolCmd(ctx, s, pgEnv(s), "pg_dump", PostgresDumpArgs(s)...)
	case "mysql":
		file = filepath.Join(dir, fmt.Sprintf("mysql-%s-%s.sql", safeFileName(name), stamp))
		_, tool := mysqlTools(ctx, s)
		args := MySQLDumpArgs(s)
		if tool == "mariadb-dump" {
			args = removeArg(args, "--set-gtid-purged=OFF")
		}
		cmd = toolCmd(ctx, s, myEnv(s), tool, args...)
	case "mongodb":
		file = filepath.Join(dir, fmt.Sprintf("mongodb-%s-%s.archive", safeFileName(name), stamp))
		args := []string{"--archive"}
		if s.URI != "" {
			args = append(args, "--uri="+s.URI)
		} else if s.Host != "" {
			args = append(args, fmt.Sprintf("--host=%s", s.Host))
			if s.Port != 0 {
				args = append(args, fmt.Sprintf("--port=%d", s.Port))
			}
			if s.User != "" {
				args = append(args, "--username="+s.User, "--authenticationDatabase=admin")
			}
		}
		if s.Password != "" && s.URI == "" && s.Container == "" {
			cfg, err := os.CreateTemp("", "bp-mongo-*.yaml")
			if err != nil {
				return "", err
			}
			defer os.Remove(cfg.Name())
			if _, err := fmt.Fprintf(cfg, "password: %q\n", s.Password); err != nil {
				cfg.Close()
				return "", err
			}
			if err := cfg.Close(); err != nil {
				return "", err
			}
			args = append(args, "--config="+cfg.Name())
		}
		if s.Database != "" {
			args = append(args, "--db="+s.Database)
		}
		cmd = toolCmd(ctx, s, nil, "mongodump", args...)
	case "sqlite":
		if len(s.Paths) == 0 {
			return "", errors.New("the SQLite item has no file")
		}
		if _, err := os.Stat(s.Paths[0]); errors.Is(err, os.ErrNotExist) {
			log("there is no database file at %s yet, so there is nothing to save first", s.Paths[0])
			return "", nil
		}
		file = filepath.Join(dir, fmt.Sprintf("sqlite-%s-%s.db", safeFileName(filepath.Base(s.Paths[0])), stamp))
		db, err := sql.Open("sqlite", s.Paths[0])
		if err != nil {
			return "", err
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, "VACUUM INTO ?", file); err != nil {
			os.Remove(file)
			return "", fmt.Errorf("saving a copy of %s: %w", s.Paths[0], err)
		}
		log("saved a copy of the current database to %s", file)
		return file, nil
	default:
		return "", fmt.Errorf("%s items can't be restored as a database", s.Kind)
	}
	log("saving a copy of the current database before replacing it")
	if err := runToFile(cmd, file); err != nil {
		return "", fmt.Errorf("couldn't save a copy of the current database first, so nothing was changed: %w. To load the backup anyway, restore into a new database", err)
	}
	if fi, err := os.Stat(file); err == nil {
		log("saved a copy of the current database (%d bytes) to %s; it's kept for 7 days", fi.Size(), file)
	}
	return file, nil
}

// runToFile runs cmd with its output going to a new private file, removed again on failure.
func runToFile(cmd *exec.Cmd, file string) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stdout = f
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 16 << 10}
	err = cmd.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(file)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v: %s", err, msg)
		}
		return err
	}
	return nil
}

func pruneSafety(dir string, before time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && !e.IsDir() && fi.ModTime().Before(before) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func safeFileName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, s)
}

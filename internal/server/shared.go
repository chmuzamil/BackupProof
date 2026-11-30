package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/chmuzamil/backupproof/internal/retention"
)

// Shared settings: one schedule, retention, second copy and set of limits
// that many items follow, or every item of a client, new ones included. An
// item can keep its own value for any of them: an exception, shown on both
// the item and the shared settings.
//
// Following items hold the values themselves (the scheduler and the agents
// read items as before); saving shared settings writes them to every item
// that follows them, leaving out each item's exceptions.

const sharedSchema = `
CREATE TABLE IF NOT EXISTS shared_settings (
  id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL, client_id INTEGER UNIQUE,
  settings TEXT NOT NULL, created TEXT NOT NULL);
`

// sharedKeys are the settings shared settings hold, as named in exceptions.
var sharedKeys = []string{"backup", "drill", "retention", "copy", "proofAge", "rpo", "rto"}

var sharedWords = map[string]string{
	"backup": "backup schedule", "drill": "restore test schedule", "retention": "how long copies are kept",
	"copy": "second copy", "proofAge": "restore test warning", "rpo": "data-loss limit", "rto": "restore-time limit",
}

// SharedFields are the values shared settings give their items.
type SharedFields struct {
	BackupCron       string           `json:"backupCron"`
	DrillCron        string           `json:"drillCron"`
	Retention        retention.Policy `json:"retention"`
	CopyRepoID       *int64           `json:"copyRepoId,omitempty"`
	ProofMaxAgeHours int              `json:"proofMaxAgeHours"`
	RPOTargetHours   int              `json:"rpoTargetHours,omitempty"`
	RTOTargetMinutes int              `json:"rtoTargetMinutes,omitempty"`
}

type SharedSettings struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// ClientID: every item of this client follows them, new ones included.
	ClientID *int64 `json:"clientId,omitempty"`
	SharedFields
	Created string `json:"created"`
	// Items are the items following them, with their exceptions.
	Items []SharedItem `json:"items"`
}

type SharedItem struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Except []string `json:"except"`
}

func (f *SharedFields) check() error {
	if _, err := ParseSchedule(f.BackupCron); err != nil {
		return fmt.Errorf("backup schedule: %w", err)
	}
	if _, err := ParseSchedule(f.DrillCron); err != nil {
		return fmt.Errorf("restore test schedule: %w", err)
	}
	if f.ProofMaxAgeHours <= 0 {
		f.ProofMaxAgeHours = 192
	}
	return validateTargets(&Source{RPOTargetHours: f.RPOTargetHours, RTOTargetMinutes: f.RTOTargetMinutes})
}

func cleanExcept(except []string) []string {
	out := []string{}
	for _, k := range sharedKeys {
		if slices.Contains(except, k) {
			out = append(out, k)
		}
	}
	return out
}

// apply gives src the shared values, except those it keeps its own.
func (f SharedFields) apply(src *Source, except []string) {
	on := func(k string) bool { return !slices.Contains(except, k) }
	if on("backup") {
		src.BackupCron = f.BackupCron
	}
	if on("drill") {
		src.DrillCron = f.DrillCron
	}
	if on("retention") {
		src.Retention = f.Retention
	}
	if on("copy") {
		src.CopyRepoID = f.CopyRepoID
		// The backups' own storage can't also hold their second copy.
		if f.CopyRepoID != nil && *f.CopyRepoID == src.RepoID {
			src.CopyRepoID = nil
		}
	}
	if on("proofAge") {
		src.ProofMaxAgeHours = f.ProofMaxAgeHours
	}
	if on("rpo") {
		src.RPOTargetHours = f.RPOTargetHours
	}
	if on("rto") {
		src.RTOTargetMinutes = f.RTOTargetMinutes
	}
}

func scanShared(row interface{ Scan(...any) error }) (*SharedSettings, error) {
	var ss SharedSettings
	var client sql.NullInt64
	var settings string
	if err := row.Scan(&ss.ID, &ss.Name, &client, &settings, &ss.Created); err != nil {
		return nil, err
	}
	if client.Valid {
		ss.ClientID = &client.Int64
	}
	if err := json.Unmarshal([]byte(settings), &ss.SharedFields); err != nil {
		return nil, fmt.Errorf("shared settings %q: %w", ss.Name, err)
	}
	ss.Items = []SharedItem{}
	return &ss, nil
}

func (s *Store) SharedSettingsList() ([]SharedSettings, error) {
	rows, err := s.db.Query("SELECT id,name,client_id,settings,created FROM shared_settings ORDER BY name")
	if err != nil {
		return nil, err
	}
	var out []SharedSettings
	for rows.Next() {
		ss, err := scanShared(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, *ss)
	}
	rows.Close()
	srcs, err := s.Sources()
	if err != nil {
		return nil, err
	}
	for i := range out {
		for _, src := range srcs {
			if src.SharedID != nil && *src.SharedID == out[i].ID {
				out[i].Items = append(out[i].Items, SharedItem{ID: src.ID, Name: src.Name, Except: src.SharedExcept})
			}
		}
	}
	return out, nil
}

func (s *Store) SharedSetting(id int64) (*SharedSettings, error) {
	ss, err := scanShared(s.db.QueryRow("SELECT id,name,client_id,settings,created FROM shared_settings WHERE id=?", id))
	if err != nil {
		return nil, errors.New("no such shared settings")
	}
	return ss, nil
}

// clientShared is the shared settings every item of the client follows, if any.
func (s *Store) clientShared(clientID int64) *SharedSettings {
	ss, err := scanShared(s.db.QueryRow("SELECT id,name,client_id,settings,created FROM shared_settings WHERE client_id=?", clientID))
	if err != nil {
		return nil
	}
	return ss
}

func (s *Store) SaveShared(ss *SharedSettings) (int64, error) {
	ss.Name = strings.TrimSpace(ss.Name)
	if ss.Name == "" || len(ss.Name) > 100 {
		return 0, errors.New("give the shared settings a name of up to 100 characters")
	}
	if err := ss.check(); err != nil {
		return 0, err
	}
	if ss.CopyRepoID != nil {
		if _, _, err := s.Repository(*ss.CopyRepoID); err != nil {
			return 0, errors.New("the second copy's storage doesn't exist")
		}
	}
	if ss.ClientID != nil {
		if _, err := s.Client(*ss.ClientID); err != nil {
			return 0, errors.New("that client doesn't exist")
		}
		var other int64
		if err := s.db.QueryRow("SELECT id FROM shared_settings WHERE client_id=? AND id<>?", *ss.ClientID, ss.ID).Scan(&other); err == nil {
			return 0, errors.New("that client's items already follow other shared settings: change those instead")
		}
	}
	js, _ := json.Marshal(ss.SharedFields)
	if ss.ID == 0 {
		res, err := s.db.Exec("INSERT INTO shared_settings(name,client_id,settings,created) VALUES(?,?,?,?)", ss.Name, ss.ClientID, string(js), now())
		if err != nil {
			return 0, uniqueName(err)
		}
		return res.LastInsertId()
	}
	_, err := s.db.Exec("UPDATE shared_settings SET name=?,client_id=?,settings=? WHERE id=?", ss.Name, ss.ClientID, string(js), ss.ID)
	return ss.ID, uniqueName(err)
}

func uniqueName(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errors.New("other shared settings already have that name")
	}
	return err
}

// DeleteShared removes shared settings. Their items keep the values they
// have now, as their own.
func (s *Store) DeleteShared(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("UPDATE sources SET shared_id=NULL, shared_except='[]' WHERE shared_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM shared_settings WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}

// setItemShared makes an item follow shared settings (nil: none), keeping
// its own values for except, and gives it the shared values. It reports
// whether the item's second copy changed.
func (s *Store) setItemShared(src *Source, ss *SharedSettings, except []string) (bool, error) {
	except = cleanExcept(except)
	var id *int64
	before := *src
	if ss != nil {
		id = &ss.ID
		ss.apply(src, except)
	} else {
		except = []string{}
	}
	ex, _ := json.Marshal(except)
	ret, _ := json.Marshal(src.Retention)
	q := "UPDATE sources SET shared_id=?,shared_except=?,backup_cron=?,drill_cron=?,retention=?,copy_repo_id=?,proof_max_age_hours=?,rpo_target_hours=?,rto_target_minutes=?"
	if before.BackupCron != src.BackupCron || before.DrillCron != src.DrillCron {
		q += ",next_backup=NULL,next_drill=NULL" // the scheduler works them out again
	}
	if _, err := s.db.Exec(q+" WHERE id=?", id, string(ex), src.BackupCron, src.DrillCron, string(ret), src.CopyRepoID,
		src.ProofMaxAgeHours, src.RPOTargetHours, src.RTOTargetMinutes, src.ID); err != nil {
		return false, err
	}
	src.SharedID, src.SharedExcept = id, except
	same := (before.CopyRepoID == nil) == (src.CopyRepoID == nil) && (before.CopyRepoID == nil || *before.CopyRepoID == *src.CopyRepoID)
	return !same, nil
}

// --- server -----------------------------------------------------------------------

// followShared makes src follow ss (nil: none) and starts its new second
// copy, if that changed.
func (s *Server) followShared(src *Source, ss *SharedSettings, except []string) error {
	copyChanged, err := s.store.setItemShared(src, ss, except)
	if err != nil || !copyChanged {
		return err
	}
	if err := s.store.SetSetting(copyTestKey(src.ID), ""); err != nil {
		s.log.Printf("%s: resetting the copy test: %v", src.Name, err)
	}
	if src.CopyRepoID != nil {
		if last := s.store.LastProof(src.ID, "backup", true); last != nil && last.SnapshotID != "" {
			s.queueCopy(src.ID, map[string]string{"snapshotId": last.SnapshotID})
		}
	}
	return nil
}

// clientChanged moves an item that has just changed client onto the new
// client's shared settings, or off the old client's.
func (s *Server) clientChanged(src *Source) error {
	var cur *SharedSettings
	if src.SharedID != nil {
		cur, _ = s.store.SharedSetting(*src.SharedID)
	}
	if cur != nil && cur.ClientID == nil {
		return nil // shared settings chosen for the item itself
	}
	var next *SharedSettings
	if src.ClientID != nil {
		next = s.store.clientShared(*src.ClientID)
	}
	switch {
	case next != nil:
		return s.followShared(src, next, src.SharedExcept)
	case cur != nil:
		return s.followShared(src, nil, nil)
	}
	return nil
}

// itemShared gives an item's own form values the shared settings it follows,
// so an edit can't quietly drift from them; exceptions are changed on the
// item's page.
func (s *Server) itemShared(existing, src *Source) {
	if existing == nil || existing.SharedID == nil {
		return
	}
	ss, err := s.store.SharedSetting(*existing.SharedID)
	if err != nil {
		return
	}
	src.CopyRepoID = existing.CopyRepoID
	ss.apply(src, existing.SharedExcept)
}

func (s *Server) handleListShared(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.SharedSettingsList()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, nonNil(list))
}

func (s *Server) handleSaveShared(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SharedSettings
		// Items are made to follow them as well (their other items keep following).
		AddItems []int64 `json:"addItems"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	ss := req.SharedSettings
	ss.ID = 0
	if r.Method == http.MethodPut {
		id, err := pathID(r)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		if _, err := s.store.SharedSetting(id); err != nil {
			writeErr(w, 404, err)
			return
		}
		ss.ID = id
	}
	if ss.ClientID != nil && *ss.ClientID == 0 {
		ss.ClientID = nil
	}
	id, err := s.store.SaveShared(&ss)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	ss.ID = id
	// Every item of its client, and the items asked for.
	srcs, err := s.store.Sources()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	for i := range srcs {
		src := &srcs[i]
		mine := src.SharedID != nil && *src.SharedID == id
		join := slices.Contains(req.AddItems, src.ID)
		if !mine && ss.ClientID != nil && src.ClientID != nil && *src.ClientID == *ss.ClientID {
			// Items with shared settings of their own keep them.
			join = join || src.SharedID == nil || s.clientWide(*src.SharedID)
		}
		if mine || join {
			if err := s.followShared(src, &ss, src.SharedExcept); err != nil {
				writeErr(w, 500, fmt.Errorf("%s: %w", src.Name, err))
				return
			}
		}
	}
	s.audit(s.actor(r), "save-shared", fmt.Sprintf("shared settings %q (#%d): backup=%q drill=%q", ss.Name, id, ss.BackupCron, ss.DrillCron))
	writeJSON(w, 200, map[string]any{"id": id})
}

func (s *Server) clientWide(sharedID int64) bool {
	ss, err := s.store.SharedSetting(sharedID)
	return err == nil && ss.ClientID != nil
}

func (s *Server) handleDeleteShared(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	ss, err := s.store.SharedSetting(id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if err := s.store.DeleteShared(id); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.audit(s.actor(r), "delete-shared", fmt.Sprintf("shared settings %q (#%d); their items keep their values", ss.Name, id))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleSetItemShared makes an item follow shared settings (or none) and
// sets which of them it keeps its own values for.
func (s *Server) handleSetItemShared(w http.ResponseWriter, r *http.Request) {
	src, ok := s.itemFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		SharedID *int64   `json:"sharedId"`
		Except   []string `json:"except"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	var ss *SharedSettings
	what := "none"
	if req.SharedID != nil && *req.SharedID != 0 {
		var err error
		if ss, err = s.store.SharedSetting(*req.SharedID); err != nil {
			writeErr(w, 400, err)
			return
		}
		what = fmt.Sprintf("%q", ss.Name)
		if ex := cleanExcept(req.Except); len(ex) > 0 {
			words := make([]string, len(ex))
			for i, k := range ex {
				words[i] = sharedWords[k]
			}
			what += ", except " + strings.Join(words, ", ")
		}
	}
	if err := s.followShared(src, ss, req.Except); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.audit(s.actor(r), "set-shared", fmt.Sprintf("item %q follows shared settings %s", src.Name, what))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

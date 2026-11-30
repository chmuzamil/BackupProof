package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Restore requests: people who may not restore themselves (operators, and
// every account limited to a client) ask for one; an administrator approves
// or declines it. A client's restore can only go to a server running that
// client's own items. The request is checked when it's made and again when
// it's approved, the same way an administrator's own restore is.

const requestSchema = `
CREATE TABLE IF NOT EXISTS restore_requests (
  id INTEGER PRIMARY KEY, source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
  client_id INTEGER, username TEXT NOT NULL, kind TEXT NOT NULL, params TEXT NOT NULL,
  words TEXT NOT NULL, note TEXT NOT NULL DEFAULT '', state TEXT NOT NULL, created TEXT NOT NULL,
  decided TEXT, decided_by TEXT, reason TEXT NOT NULL DEFAULT '', job_id INTEGER);
CREATE INDEX IF NOT EXISTS restore_requests_state ON restore_requests(state, id);
`

type RestoreRequest struct {
	ID         int64  `json:"id"`
	SourceID   int64  `json:"sourceId"`
	SourceName string `json:"sourceName"`
	ClientID   *int64 `json:"clientId,omitempty"`
	ClientName string `json:"clientName,omitempty"`
	Username   string `json:"username"`
	Kind       string `json:"kind"`
	Words      string `json:"words"`
	Note       string `json:"note,omitempty"`
	// State: pending, approved, declined or cancelled.
	State     string `json:"state"`
	Created   string `json:"created"`
	Decided   string `json:"decided,omitempty"`
	DecidedBy string `json:"decidedBy,omitempty"`
	Reason    string `json:"reason,omitempty"`
	JobID     *int64 `json:"jobId,omitempty"`
	params    string
}

const requestCols = "r.id,r.source_id,s.name,r.client_id,IFNULL(c.name,''),r.username,r.kind,r.words,r.note,r.state,r.created,IFNULL(r.decided,''),IFNULL(r.decided_by,''),r.reason,r.job_id,r.params"
const requestFrom = " FROM restore_requests r JOIN sources s ON s.id=r.source_id LEFT JOIN clients c ON c.id=r.client_id"

func scanRequest(row interface{ Scan(...any) error }) (*RestoreRequest, error) {
	var q RestoreRequest
	var job sql.NullInt64
	if err := row.Scan(&q.ID, &q.SourceID, &q.SourceName, &q.ClientID, &q.ClientName, &q.Username, &q.Kind, &q.Words, &q.Note,
		&q.State, &q.Created, &q.Decided, &q.DecidedBy, &q.Reason, &job, &q.params); err != nil {
		return nil, err
	}
	if job.Valid {
		q.JobID = &job.Int64
	}
	return &q, nil
}

// RestoreRequests lists requests, newest first: a client's only, or all.
func (s *Store) RestoreRequests(clientID *int64, limit int) ([]RestoreRequest, error) {
	q, args := "SELECT "+requestCols+requestFrom, []any{}
	if clientID != nil {
		q += " WHERE r.client_id=?"
		args = append(args, *clientID)
	}
	rows, err := s.db.Query(q+" ORDER BY r.state='pending' DESC, r.id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RestoreRequest{}
	for rows.Next() {
		rq, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rq)
	}
	return out, rows.Err()
}

func (s *Store) RestoreRequest(id int64) (*RestoreRequest, error) {
	rq, err := scanRequest(s.db.QueryRow("SELECT "+requestCols+requestFrom+" WHERE r.id=?", id))
	if err != nil {
		return nil, errors.New("no such restore request")
	}
	return rq, nil
}

func (s *Store) PendingRequests() int {
	var n int
	_ = s.db.QueryRow("SELECT count(*) FROM restore_requests WHERE state='pending'").Scan(&n)
	return n
}

// decideRequest moves a pending request on; false if it isn't pending any more.
func (s *Store) decideRequest(id int64, state, by, reason string) (bool, error) {
	res, err := s.db.Exec("UPDATE restore_requests SET state=?, decided=?, decided_by=?, reason=? WHERE id=? AND state='pending'", state, now(), by, reason, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// clientServers are the servers running a client's items: where its restores may go.
func (s *Server) clientServers(clientID int64) (map[int64]bool, error) {
	srcs, err := s.store.Sources()
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for _, src := range srcs {
		if src.ClientID != nil && *src.ClientID == clientID {
			out[src.AgentID] = true
		}
	}
	return out, nil
}

// planRequest checks a requested restore, including where a client's may go.
func (s *Server) planRequest(src *Source, kind string, clientID *int64, body restoreBody) (*restorePlan, error) {
	p, err := s.planRestore(src, kind, body)
	if err != nil {
		return nil, err
	}
	if clientID != nil {
		ok, err := s.clientServers(*clientID)
		if err != nil {
			return nil, err
		}
		if !ok[p.AgentID] {
			return nil, errors.New("a restore can only go to a server that runs your own items")
		}
	}
	return p, nil
}

func (s *Server) handleListRequests(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.RestoreRequests(clientScope(r), 200)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, list)
}

// handleRequestRestore asks an administrator to restore an item.
func (s *Server) handleRequestRestore(w http.ResponseWriter, r *http.Request) {
	src := s.sourceFromPath(w, r)
	if src == nil {
		return
	}
	var req struct {
		restoreBody
		Kind string `json:"kind"`
		Note string `json:"note"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	if len(req.Note) > 1000 {
		writeErr(w, 400, errors.New("keep the note under 1000 characters"))
		return
	}
	// A client's people ask for their client; anyone else for the item's.
	clientID := clientScope(r)
	if clientID == nil {
		clientID = src.ClientID
	}
	p, err := s.planRequest(src, req.Kind, clientScope(r), req.restoreBody)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	u := currentUser(r)
	params, _ := json.Marshal(restoreBody{Restore: p.Req, AgentID: p.AgentID})
	res, err := s.store.db.Exec(`INSERT INTO restore_requests(source_id,client_id,username,kind,params,words,note,state,created) VALUES(?,?,?,?,?,?,?,'pending',?)`,
		src.ID, clientID, u.Username, p.Kind, string(params), p.Words, req.Note, now())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	id, _ := res.LastInsertId()
	s.audit(s.actor(r), "request-restore", fmt.Sprintf("request #%d: item %q, %s", id, src.Name, p.Words))
	who := u.Username
	if clientID != nil {
		if c, err := s.store.Client(*clientID); err == nil {
			who += " (" + c.Name + ")"
		}
	}
	body := fmt.Sprintf("%s asks to restore %s: %s.", who, src.Name, p.Words)
	if req.Note != "" {
		body += "\n\nTheir note: " + req.Note
	}
	body += "\n\nApprove or decline it on the Restore requests page." + s.dashboardLine()
	s.sendInBackground(event{Subject: "BackupProof: restore requested for " + src.Name, Body: body, Urgent: true})
	writeJSON(w, 200, map[string]any{"id": id})
}

// requestFromPath is the request named in the path, if the account may see it.
func (s *Server) requestFromPath(w http.ResponseWriter, r *http.Request) *RestoreRequest {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return nil
	}
	rq, err := s.store.RestoreRequest(id)
	if c := clientScope(r); err == nil && c != nil && (rq.ClientID == nil || *rq.ClientID != *c) {
		err = errors.New("no such restore request")
	}
	if err != nil {
		writeErr(w, 404, err)
		return nil
	}
	return rq
}

func (s *Server) handleCancelRequest(w http.ResponseWriter, r *http.Request) {
	rq := s.requestFromPath(w, r)
	if rq == nil {
		return
	}
	ok, err := s.store.decideRequest(rq.ID, "cancelled", currentUser(r).Username, "")
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ok {
		writeErr(w, 409, errors.New("this request was already decided"))
		return
	}
	s.audit(s.actor(r), "cancel-restore-request", fmt.Sprintf("request #%d: item %q", rq.ID, rq.SourceName))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleApproveRequest starts a requested restore, checked again as it is now.
func (s *Server) handleApproveRequest(w http.ResponseWriter, r *http.Request) {
	rq := s.requestFromPath(w, r)
	if rq == nil {
		return
	}
	if rq.State != "pending" {
		writeErr(w, 409, errors.New("this request was already decided"))
		return
	}
	src, err := s.store.SourceWithSecrets(rq.SourceID)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	var body restoreBody
	if err := json.Unmarshal([]byte(rq.params), &body); err != nil {
		writeErr(w, 500, err)
		return
	}
	// A client's restore still has to go to one of its own servers.
	p, err := s.planRequest(src, rq.Kind, rq.ClientID, body)
	if err != nil {
		writeErr(w, 400, fmt.Errorf("this restore can't run as asked any more: %w. Decline it and ask for a new one", err))
		return
	}
	by := currentUser(r).Username
	if ok, err := s.store.decideRequest(rq.ID, "approved", by, ""); err != nil || !ok {
		if err == nil {
			err = errors.New("this request was already decided")
		}
		writeErr(w, 409, err)
		return
	}
	jobID, err := s.startRestore(src, p, "request:"+rq.Username, s.actor(r))
	if err != nil {
		// Back to waiting, so it can be approved again or declined.
		_, _ = s.store.db.Exec("UPDATE restore_requests SET state='pending', decided=NULL, decided_by=NULL WHERE id=?", rq.ID)
		writeErr(w, 409, err)
		return
	}
	if _, err := s.store.db.Exec("UPDATE restore_requests SET job_id=? WHERE id=?", jobID, rq.ID); err != nil {
		s.log.Printf("restore request #%d: %v", rq.ID, err)
	}
	s.audit(s.actor(r), "approve-restore-request", fmt.Sprintf("request #%d from %s: item %q, job #%d", rq.ID, rq.Username, src.Name, jobID))
	s.tellRequester(rq, "approved", fmt.Sprintf("%s approved the restore of %s that %s asked for: %s. It's running now; the item's page shows how it goes.", by, src.Name, rq.Username, p.Words))
	writeJSON(w, 200, map[string]any{"jobId": jobID})
}

func (s *Server) handleDeclineRequest(w http.ResponseWriter, r *http.Request) {
	rq := s.requestFromPath(w, r)
	if rq == nil {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if len(req.Reason) > 1000 {
		writeErr(w, 400, errors.New("keep the reason under 1000 characters"))
		return
	}
	by := currentUser(r).Username
	ok, err := s.store.decideRequest(rq.ID, "declined", by, req.Reason)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if !ok {
		writeErr(w, 409, errors.New("this request was already decided"))
		return
	}
	s.audit(s.actor(r), "decline-restore-request", fmt.Sprintf("request #%d from %s: item %q", rq.ID, rq.Username, rq.SourceName))
	msg := fmt.Sprintf("%s declined the restore of %s that %s asked for: %s.", by, rq.SourceName, rq.Username, rq.Words)
	if req.Reason != "" {
		msg += "\n\nThe reason: " + req.Reason
	}
	s.tellRequester(rq, "declined", msg)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// tellRequester sends the decision to the client's own channels (and the
// dashboard's), so the people who asked hear about it.
func (s *Server) tellRequester(rq *RestoreRequest, what, msg string) {
	ev := event{Subject: "BackupProof: restore request " + what + " for " + rq.SourceName, Body: msg + s.dashboardLine()}
	if rq.ClientID != nil {
		ev.ClientID = *rq.ClientID
	}
	s.sendInBackground(ev)
}

// requestNotice tells administrators about requests waiting for them.
func (s *Server) requestNotice() []notice {
	n := s.store.PendingRequests()
	if n == 0 {
		return nil
	}
	text := "1 restore request is waiting for you to approve or decline it."
	if n > 1 {
		text = fmt.Sprintf("%d restore requests are waiting for you to approve or decline them.", n)
	}
	return []notice{{Text: text, Href: "#/requests", Link: "Open restore requests"}}
}

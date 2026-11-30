package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
)

// Clients, for an agency protecting other people's sites. An item can belong
// to a client. An account can be limited to one client: it then sees only
// that client's items, their jobs, proofs and alerts, and nothing else on the
// dashboard (servers, storage, settings, other people, the activity log).
// Alerts about a client's items also go to that client's own channels.
//
// Access is deny-by-default: an account limited to a client can use only the
// routes in clientRoutes, and each of those checks or filters by client.

// Client is one client and where their alerts go, besides the dashboard's
// own channels. Email goes through the dashboard's mail server.
type Client struct {
	ID      int64        `json:"id"`
	Name    string       `json:"name"`
	Notify  ClientNotify `json:"notify"`
	Created string       `json:"created"`
	Items   int          `json:"items"`
	Users   int          `json:"users"`
}

type ClientNotify struct {
	To         string `json:"to,omitempty"` // email addresses, comma separated
	WebhookURL string `json:"webhookUrl,omitempty"`
	TeamsURL   string `json:"teamsUrl,omitempty"`
	NtfyURL    string `json:"ntfyUrl,omitempty"`
}

func (n ClientNotify) check() error {
	for _, a := range strings.Split(n.To, ",") {
		if a = strings.TrimSpace(a); a != "" {
			if _, err := mail.ParseAddress(a); err != nil {
				return fmt.Errorf("%q isn't an email address", a)
			}
		}
	}
	for name, u := range map[string]string{"webhook": n.WebhookURL, "Teams": n.TeamsURL, "ntfy": n.NtfyURL} {
		if u == "" {
			continue
		}
		p, err := url.Parse(u)
		if err != nil || (p.Scheme != "https" && p.Scheme != "http") || p.Host == "" {
			return fmt.Errorf("the %s address must start with https://", name)
		}
	}
	return nil
}

func (s *Store) Clients() ([]Client, error) {
	rows, err := s.db.Query(`SELECT c.id,c.name,c.notify,c.created,
  (SELECT count(*) FROM sources WHERE client_id=c.id), (SELECT count(*) FROM users WHERE client_id=c.id)
  FROM clients c ORDER BY c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Client{}
	for rows.Next() {
		var c Client
		var notify string
		if err := rows.Scan(&c.ID, &c.Name, &notify, &c.Created, &c.Items, &c.Users); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(notify), &c.Notify)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) Client(id int64) (*Client, error) {
	var c Client
	var notify string
	err := s.db.QueryRow("SELECT id,name,notify,created FROM clients WHERE id=?", id).Scan(&c.ID, &c.Name, &notify, &c.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("no such client")
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(notify), &c.Notify)
	return &c, nil
}

func (s *Store) SaveClient(c *Client) (int64, error) {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" || len(c.Name) > 100 {
		return 0, errors.New("give the client a name of up to 100 characters")
	}
	if err := c.Notify.check(); err != nil {
		return 0, err
	}
	notify, _ := json.Marshal(c.Notify)
	if c.ID == 0 {
		res, err := s.db.Exec("INSERT INTO clients(name,notify,created) VALUES(?,?,?)", c.Name, string(notify), now())
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return 0, errors.New("there's already a client with that name")
			}
			return 0, err
		}
		return res.LastInsertId()
	}
	_, err := s.db.Exec("UPDATE clients SET name=?, notify=? WHERE id=?", c.Name, string(notify), c.ID)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return 0, errors.New("there's already a client with that name")
	}
	return c.ID, err
}

// DeleteClient removes a client that has no items and no accounts left.
func (s *Store) DeleteClient(id int64) error {
	var items, users int
	_ = s.db.QueryRow("SELECT count(*) FROM sources WHERE client_id=?", id).Scan(&items)
	_ = s.db.QueryRow("SELECT count(*) FROM users WHERE client_id=?", id).Scan(&users)
	if items > 0 || users > 0 {
		return fmt.Errorf("the client still has %d items and %d accounts: move the items to another client or none, and remove the accounts, first", items, users)
	}
	_, err := s.db.Exec("DELETE FROM clients WHERE id=?", id)
	return err
}

func (s *Store) SetSourceClient(sourceID int64, clientID *int64) error {
	_, err := s.db.Exec("UPDATE sources SET client_id=? WHERE id=?", clientID, sourceID)
	return err
}

// --- access --------------------------------------------------------------------

// clientRoutes are the only routes an account limited to a client can use.
// Each handler checks or filters what it returns by the account's client.
var clientRoutes = map[string]bool{
	"GET /api/dashboard":                      true,
	"GET /api/sources":                        true,
	"GET /api/sources/{id}":                   true,
	"GET /api/sources/{id}/recovery":          true,
	"POST /api/sources/{id}/run":              true,
	"GET /api/jobs":                           true,
	"GET /api/jobs/{id}":                      true,
	"GET /api/agents":                         true,
	"GET /api/proofs":                         true,
	"GET /api/proofs/{id}":                    true,
	"GET /api/evidence/report":                true,
	"GET /api/alerts":                         true,
	"GET /api/clients":                        true,
	"GET /api/sources/{id}/restore-points":    true,
	"GET /api/sources/{id}/files":             true,
	"POST /api/sources/{id}/restore-requests": true,
	"GET /api/restore-requests":               true,
	"POST /api/restore-requests/{id}/cancel":  true,
	"POST /api/users/password":                true,
	"POST /api/2fa/setup":                     true,
	"POST /api/2fa/enable":                    true,
	"POST /api/2fa/disable":                   true,
}

// clientScope is the client the request's account is limited to, or nil.
func clientScope(r *http.Request) *int64 {
	if u := currentUser(r); u != nil {
		return u.ClientID
	}
	return nil
}

// sees reports whether the request's account may see an item.
func sees(r *http.Request, src *Source) bool {
	c := clientScope(r)
	return c == nil || (src.ClientID != nil && *src.ClientID == *c)
}

// visibleSources is every item the request's account may see.
func (s *Server) visibleSources(r *http.Request) ([]Source, error) {
	all, err := s.store.Sources()
	if err != nil || clientScope(r) == nil {
		return all, err
	}
	var out []Source
	for i := range all {
		if sees(r, &all[i]) {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// visibleSourceIDs is the set of items the request's account may see, or nil
// when it sees everything.
func (s *Server) visibleSourceIDs(r *http.Request) (map[int64]bool, error) {
	if clientScope(r) == nil {
		return nil, nil
	}
	srcs, err := s.visibleSources(r)
	if err != nil {
		return nil, err
	}
	ids := map[int64]bool{}
	for _, src := range srcs {
		ids[src.ID] = true
	}
	return ids, nil
}

// --- handlers ---------------------------------------------------------------------

// handleListClients lists the clients; an account limited to one sees only it,
// without its alert channels.
func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	cs, err := s.store.Clients()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if c := clientScope(r); c != nil {
		mine := []Client{}
		for _, x := range cs {
			if x.ID == *c {
				mine = append(mine, Client{ID: x.ID, Name: x.Name})
			}
		}
		cs = mine
	} else if u := currentUser(r); u == nil || u.Role != "admin" {
		for i := range cs {
			cs[i].Notify = ClientNotify{}
		}
	}
	writeJSON(w, 200, cs)
}

func (s *Server) handleSaveClient(w http.ResponseWriter, r *http.Request) {
	var c Client
	if err := readJSON(r, &c); err != nil {
		writeErr(w, 400, err)
		return
	}
	c.ID = 0
	if r.Method == http.MethodPut {
		id, err := pathID(r)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		if _, err := s.store.Client(id); err != nil {
			writeErr(w, 404, err)
			return
		}
		c.ID = id
	}
	id, err := s.store.SaveClient(&c)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.audit(s.actor(r), "save-client", fmt.Sprintf("client %q (#%d)", c.Name, id))
	writeJSON(w, 200, map[string]int64{"id": id})
}

func (s *Server) handleDeleteClient(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	c, err := s.store.Client(id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if err := s.store.DeleteClient(id); err != nil {
		writeErr(w, 400, err)
		return
	}
	s.audit(s.actor(r), "delete-client", fmt.Sprintf("client %q (#%d)", c.Name, id))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleSetClient puts an item under a client, or under none.
func (s *Server) handleSetClient(w http.ResponseWriter, r *http.Request) {
	src, ok := s.itemFromPath(w, r)
	if !ok {
		return
	}
	var req struct {
		ClientID *int64 `json:"clientId"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err)
		return
	}
	name := "no client"
	if req.ClientID != nil && *req.ClientID == 0 {
		req.ClientID = nil
	}
	if req.ClientID != nil {
		c, err := s.store.Client(*req.ClientID)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		name = fmt.Sprintf("client %q", c.Name)
	}
	if err := s.store.SetSourceClient(src.ID, req.ClientID); err != nil {
		writeErr(w, 500, err)
		return
	}
	src.ClientID = req.ClientID
	if err := s.clientChanged(src); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.audit(s.actor(r), "set-client", fmt.Sprintf("item %q: %s", src.Name, name))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// agentsFor is the servers that run or test the given items, without what
// discovery found on them (other people's folders and apps).
func (s *Server) agentsFor(srcs []Source, agents []Agent) []Agent {
	used := map[int64]bool{}
	for _, src := range srcs {
		used[src.AgentID] = true
		if src.VerifierID != nil {
			used[*src.VerifierID] = true
		}
	}
	out := []Agent{}
	for _, a := range agents {
		if used[a.ID] {
			a.Inventory = nil
			out = append(out, a)
		}
	}
	return out
}

// storageAlerts are about a whole storage, which other clients' items may
// share, even though they're filed under one item: never client data.
// Keep in step with ClientAlerts in models.go.
var storageAlerts = map[string]bool{"check-failed": true, "storage-large": true}

// storageJob is a job about a whole storage (a health check), filed under
// one of the items using it: never client data.
func storageJob(j *Job) bool { return j != nil && j.Kind == "check" }

func (s *Server) seesProof(r *http.Request, p *ProofRow) bool {
	if clientScope(r) == nil {
		return true
	}
	if p.SourceID == nil {
		return false
	}
	src, err := s.store.Source(*p.SourceID)
	return err == nil && sees(r, src)
}

// forClient removes from an item's status what isn't its client's: a
// storage health check running under it.
func forClient(r *http.Request, st *SourceStatus) {
	if clientScope(r) != nil && storageJob(st.Running) {
		st.Running = nil
	}
}

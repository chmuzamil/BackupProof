package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/chmuzamil/backupproof/internal/discover"
	"github.com/chmuzamil/backupproof/internal/source"
)

// App tests on by default. When an item backs up a Docker app that a
// built-in template fits, and discovery on its server found everything the
// template needs, the item gets the app test as soon as it's made. For an
// item made before, or one that was missing something, the item page offers
// it (or says what's missing).

// suggestAppTest is the app test a template gives for this item, filled in
// from its server's discovery, or why there is none ("" when no template
// fits at all).
func (s *Server) suggestAppTest(src *Source) (*source.AppTest, string) {
	if src.Spec.Kind != "docker" || src.Spec.Docker == nil {
		return nil, ""
	}
	a, err := s.store.Agent(src.AgentID)
	if err != nil || len(a.Inventory) == 0 {
		return nil, ""
	}
	var inv discover.Inventory
	if json.Unmarshal(a.Inventory, &inv) != nil {
		return nil, ""
	}
	name := src.Spec.Docker.Project
	if name == "" && len(src.Spec.Docker.Containers) > 0 {
		name = src.Spec.Docker.Containers[0]
	}
	var hint *discover.TemplateHint
	for _, app := range inv.DockerApps {
		if app.Name == name && app.Template != nil {
			hint = app.Template
		}
	}
	if hint == nil {
		return nil, ""
	}
	tpl, ok := discover.FindTemplate(hint.Template)
	if !ok {
		return nil, ""
	}
	at, err := tpl.Apply(nil)
	if err != nil {
		return nil, ""
	}
	if hint.AppFrom == "" {
		return nil, fmt.Errorf("the %s app's data isn't in a Docker volume or a folder this backup keeps", tpl.Title).Error()
	}
	tester := src.AgentID
	if src.VerifierID != nil {
		tester = *src.VerifierID
	}
	switch hint.Template {
	case "n8n":
		at.App.Image = hint.AppImage
		at.App.Mounts[0].From = hint.AppFrom
	case "wordpress":
		switch {
		case hint.DatabaseImage == "" || hint.DatabaseFrom == "":
			return nil, "WordPress's database isn't in this app, or its files aren't in a Docker volume or a folder this backup keeps"
		case !src.Spec.Docker.Stop:
			return nil, "turn on Stop the containers while copying, so the database files in the backup are consistent"
		case !hint.DBPasswordSet || hint.AppContainer == "":
			return nil, "the WordPress container has no database password to read; set " + source.AppTestSecretPrefix + "WORDPRESS_DB_PASSWORD on the server and turn the app test on under Edit"
		case tester != src.AgentID:
			return nil, "the restore test runs on another server, which doesn't have the WordPress container to read the database password from; set " + source.AppTestSecretPrefix + "WORDPRESS_DB_PASSWORD there and turn the app test on under Edit"
		}
		at.App.Image = hint.AppImage
		at.App.Mounts[0].From = hint.AppFrom
		at.Database.Image = hint.DatabaseImage
		at.Database.Mounts[0].From = hint.DatabaseFrom
		for i, e := range at.App.Env {
			switch e.Name {
			case "WORDPRESS_DB_NAME":
				if hint.DBName != "" {
					at.App.Env[i].Value = hint.DBName
				}
			case "WORDPRESS_DB_USER":
				if hint.DBUser != "" {
					at.App.Env[i].Value = hint.DBUser
				}
			case "WORDPRESS_DB_PASSWORD":
				at.App.Env[i] = source.AppEnv{Name: e.Name, FromContainer: hint.AppContainer}
			}
		}
	default:
		return nil, "" // templates that need a person to fill them in
	}
	if err := at.Validate(src.Spec.Kind); err != nil {
		return nil, "the app test discovery suggests isn't usable: " + err.Error()
	}
	return &at, ""
}

// handleAppTestSuggestion tells the item page whether the app test can be
// turned on with one click, and if not, what's missing.
func (s *Server) handleAppTestSuggestion(w http.ResponseWriter, r *http.Request) {
	src, ok := s.itemFromPath(w, r)
	if !ok {
		return
	}
	resp := map[string]any{"on": src.Spec.Drill.AppTest != nil}
	if src.Spec.Drill.AppTest == nil {
		at, why := s.suggestAppTest(src)
		if at != nil {
			resp["template"] = at.Template
		}
		if why != "" {
			resp["missing"] = why
		}
	}
	writeJSON(w, 200, resp)
}

// handleTurnOnAppTest turns on the app test suggestAppTest gives.
func (s *Server) handleTurnOnAppTest(w http.ResponseWriter, r *http.Request) {
	src, ok := s.itemFromPath(w, r)
	if !ok {
		return
	}
	if src.Spec.Drill.AppTest != nil {
		writeErr(w, 409, errors.New("this item already has an app test"))
		return
	}
	at, why := s.suggestAppTest(src)
	if at == nil {
		if why == "" {
			why = "no built-in app test fits this item"
		}
		writeErr(w, 400, errors.New(why))
		return
	}
	src.Spec.Drill.AppTest = at
	if _, err := s.store.SaveSource(src, nil); err != nil {
		writeErr(w, 500, err)
		return
	}
	s.audit(s.actor(r), "app-test-on", fmt.Sprintf("item %q: app test from the %s template", src.Name, at.Template))
	writeJSON(w, 200, map[string]any{"ok": true, "template": at.Template})
}

func (s *Server) itemFromPath(w http.ResponseWriter, r *http.Request) (*Source, bool) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, err)
		return nil, false
	}
	src, err := s.store.Source(id)
	if err != nil {
		writeErr(w, 404, err)
		return nil, false
	}
	return src, true
}

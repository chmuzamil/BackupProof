package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/protocol"
)

// An agent only moves to an address that proves it holds the dashboard key
// the agent enrolled with, and never sends its login there first.
func TestSetServer(t *testing.T) {
	real, _ := proof.GenerateKey("server@real")
	fake, _ := proof.GenerateKey("server@real") // same name, other key
	dashboard := func(k *proof.Key, sawToken *bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				*sawToken = true
			}
			var req protocol.IdentifyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(protocol.IdentifyResponse{ServerKey: real.Public().String(), Signature: ed25519.Sign(k.Private, protocol.IdentifyMessage(req.Nonce))})
		}))
	}
	dir := t.TempDir()
	st := &State{Server: "https://old.example", AgentID: 3, Token: "bpa_secret", ServerKey: real.Public().String(), Name: "web"}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(statePath(dir), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var leaked bool
	imposter := dashboard(fake, &leaked)
	defer imposter.Close()
	if _, err := setServer(context.Background(), imposter.Client(), dir, imposter.URL); err == nil || !strings.Contains(err.Error(), "isn't the dashboard") {
		t.Fatalf("an address with another key was accepted: %v", err)
	}
	if got, _ := LoadState(dir); got.Server != "https://old.example" {
		t.Fatalf("the address changed anyway: %s", got.Server)
	}
	moved := dashboard(real, &leaked)
	defer moved.Close()
	if _, err := setServer(context.Background(), moved.Client(), dir, moved.URL+"/"); err != nil {
		t.Fatal(err)
	}
	got, _ := LoadState(dir)
	if got.Server != moved.URL || got.Token != "bpa_secret" || got.AgentID != 3 {
		t.Fatalf("state after the move: %+v", got)
	}
	if leaked {
		t.Fatal("the agent sent its login while checking the address")
	}
	if _, err := setServer(context.Background(), moved.Client(), dir, "ftp://x"); err == nil {
		t.Fatal("a non-web address was accepted")
	}
}

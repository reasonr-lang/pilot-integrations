package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The systems answer as their service accounts in the tenant's realm: the
// token comes from the realm's token endpoint by client credentials, is
// cached, and goes to the engine with the tenant.
func TestServiceAccounts(t *testing.T) {
	var mu sync.Mutex
	var grants []url.Values
	keycloak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		grants = append(grants, r.PostForm)
		mu.Unlock()
		if r.URL.Path != "/realms/default/protocol/openid-connect/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"token-of-`+r.PostForm.Get("client_id")+`","expires_in":300}`)
	}))
	defer keycloak.Close()
	var seen []string
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization")+" "+r.Header.Get("X-Reasonr-Tenant"))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"status":"accepted"}`)
	}))
	defer engine.Close()

	s := &Service{Engine: engine.URL, Roles: map[string]string{"Stripe": "stripe"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Keycloak: &clientCredentials{keycloak: keycloak.URL, master: []byte("master"), client: keycloak.Client()}}
	s.init()
	for range 2 {
		if status, out, err := s.send(context.Background(), "Stripe", "default", &Reply{Path: "/api/Payments.Payment/p1/Captured"}); err != nil || status != http.StatusOK {
			t.Fatalf("the answer: %d %s %v", status, out, err)
		}
	}
	if len(grants) != 1 {
		t.Fatalf("%d token requests, want one: the token is cached", len(grants))
	}
	// The secret reasonr-auth's realm gives system-stripe of realm default
	// for the master secret "master".
	g := grants[0]
	if g.Get("grant_type") != "client_credentials" || g.Get("client_id") != "system-stripe" || g.Get("client_secret") != "X9iEmBg5Xei_0TBivJoxFekVnI5WC3fFRfibvXf6Pek" {
		t.Fatalf("the grant: %v", g)
	}
	for _, h := range seen {
		if h != "Bearer token-of-system-stripe default" {
			t.Fatalf("the engine saw %q", h)
		}
	}

	// A realm without the system's account is an error of the answer, not
	// an answer without a token.
	if _, _, err := s.send(context.Background(), "Stripe", "acme", &Reply{Path: "/api/Payments.Payment/p1/Captured"}); err == nil || !strings.Contains(err.Error(), "system-stripe of realm acme") {
		t.Fatalf("an unknown realm: %v", err)
	}
}

// TestKeycloak reads the engine as the dispatch robot's service account
// through a real Keycloak: the realm made by reasonr-auth apply with
// REASONR_SYSTEMS_SECRET, the engine with auth: oidc and machine:
// client_id. It runs when FARELINE_KEYCLOAK and FARELINE_ENGINE are set:
//
//	FARELINE_KEYCLOAK=http://localhost:8180 FARELINE_ENGINE=http://localhost:8095 \
//	REASONR_SYSTEMS_SECRET=… go test -run TestKeycloak
func TestKeycloak(t *testing.T) {
	kc, engine := os.Getenv("FARELINE_KEYCLOAK"), os.Getenv("FARELINE_ENGINE")
	if kc == "" || engine == "" {
		t.Skip("FARELINE_KEYCLOAK and FARELINE_ENGINE are not set")
	}
	s := &Service{Engine: engine, Roles: map[string]string{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Keycloak: &clientCredentials{keycloak: kc, master: []byte(os.Getenv("REASONR_SYSTEMS_SECRET")), client: &http.Client{Timeout: 10 * time.Second}}}
	withRobot(s, "", time.UTC)
	b := &robot{s: s}
	var jobs []waitingJob
	ctx := context.Background()
	if err := b.read(ctx, "default", "/api/Dispatch.Job/Waiting", url.Values{"around": {"89489e3466fffff"}, "rings": {"6"}}, &jobs); err != nil {
		t.Fatalf("the robot's query: %v", err)
	}
	// A role the model does not give the query is refused: the engine
	// checks the account's role, not only its token.
	s.Roles["Matching"] = "geocoder"
	if err := b.read(ctx, "default", "/api/Dispatch.Job/Waiting", url.Values{"around": {"89489e3466fffff"}, "rings": {"6"}}, &jobs); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("the geocoder's account read the robot's query: %v", err)
	}
}

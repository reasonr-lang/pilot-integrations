package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Reply is a system's answer to the engine: a model API command from the system's role.
type Reply struct {
	Path string // for example /api/Trip/{id}/DriverFound
	Args any    // the command arguments; nil — no arguments
	// Trace is the traceparent the answer continues: the engine's request's
	// (compiler plan 0048, §4); "" — none.
	Trace string
}

// Handler runs an engine request: body is the request arguments in
// canonical JSON (RFC §31.3). nil — the system has nothing to answer.
type Handler func(ctx context.Context, body []byte) (*Reply, error)

// QueryHandler answers an engine's external query (compiler plan 0026):
// body is the arguments in canonical JSON, the result is the answer, which
// the engine decodes by the query's result type.
type QueryHandler func(ctx context.Context, body []byte) (any, error)

// Service is an integration service by the engine contract (RFC §18,
// reasonrd openapi --integrations), both with the engine's JWT:
//   - POST /requests/{System}/{request}: a request is accepted at once
//     (202) and runs in the background; the answer is a model API command
//     with the system's token;
//   - POST /queries/{System}/{query}: an external query, answered at once
//     in JSON (compiler plan 0026);
//
// and, with Stripe's signature, POST /stripe/webhook: Stripe's events.
type Service struct {
	Engine string // the engine API address
	Secret []byte // the shared secret of the engine's auth: jwt — signing system tokens
	// Keycloak: the systems answer with their service accounts' tokens in
	// the tenant's realm (client credentials) instead of the shared secret.
	Keycloak *clientCredentials
	// TestAuth: answer the engine in test mode (reasonrd dev):
	// Authorization: Test role=<role>, tenant=<tenant> instead of a token.
	TestAuth bool
	Roles    map[string]string       // system → its role in the model
	Handlers map[string]Handler      // "System/request" → handler
	Queries  map[string]QueryHandler // "System/query" → handler
	// WebhookSecret checks the Stripe events of POST /stripe/webhook (the
	// endpoint's signing secret); empty — the events are refused.
	WebhookSecret string
	Log           *slog.Logger

	once   sync.Once
	keys   *keys
	client *http.Client
	mux    *http.ServeMux

	mu   sync.Mutex
	seen map[string]bool // the Idempotency-Key of accepted requests: a repeat does not run
}

func (s *Service) init() {
	s.once.Do(func() {
		s.client = &http.Client{Timeout: 10 * time.Second}
		s.keys = &keys{url: strings.TrimRight(s.Engine, "/") + "/.well-known/jwks.json", client: s.client}
		s.seen = map[string]bool{}
		s.mux = http.NewServeMux()
		s.mux.HandleFunc("POST /requests/{system}/{request}", s.request)
		s.mux.HandleFunc("POST /queries/{system}/{query}", s.query)
		s.mux.HandleFunc("POST /stripe/webhook", s.webhook)
		s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	s.mux.ServeHTTP(w, r)
}

func (s *Service) request(w http.ResponseWriter, r *http.Request) {
	system, name := r.PathValue("system"), r.PathValue("request")
	h := s.Handlers[system+"/"+name]
	if h == nil {
		http.Error(w, "unknown request "+system+"/"+name, http.StatusNotFound)
		return
	}
	tenant, key := r.Header.Get("X-Reasonr-Tenant"), r.Header.Get("Idempotency-Key")
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims, err := s.keys.verify(r.Context(), token, system)
	if err == nil && (claims["tenant"] != tenant || claims["jti"] != key || key == "") {
		err = fmt.Errorf("the tenant %q and the key %q do not match the JWT", tenant, key)
	}
	if err != nil {
		s.Log.Warn("an engine request is rejected", "system", system, "request", name, "err", err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	dup := s.seen[key]
	s.seen[key] = true
	s.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
	if dup {
		return
	}
	go s.run(system, name, tenant, key, r.Header.Get("traceparent"), h, body)
}

// query answers an external query of the engine: its JWT is the engine's,
// for the system and the tenant of the call.
func (s *Service) query(w http.ResponseWriter, r *http.Request) {
	system, name := r.PathValue("system"), r.PathValue("query")
	h := s.Queries[system+"/"+name]
	if h == nil {
		http.Error(w, "unknown query "+system+"/"+name, http.StatusNotFound)
		return
	}
	tenant := r.Header.Get("X-Reasonr-Tenant")
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims, err := s.keys.verify(r.Context(), token, system)
	if err == nil && claims["tenant"] != tenant {
		err = fmt.Errorf("the tenant %q does not match the JWT", tenant)
	}
	if err != nil {
		s.Log.Warn("an engine query is rejected", "system", system, "query", name, "err", err)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, err := h(r.Context(), body)
	if err != nil {
		s.Log.Error("the query failed", "system", system, "query", name, "err", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// request is what a handler knows of the engine's request: the tenant the
// answer goes to and the request's key, the same for all attempts.
type request struct{ tenant, key string }

type requestKey struct{}

// requestOf is the engine request a handler runs.
func requestOf(ctx context.Context) request {
	r, _ := ctx.Value(requestKey{}).(request)
	return r
}

// run runs a request and sends the answer.
func (s *Service) run(system, name, tenant, key, trace string, h Handler, body []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	reply, err := h(context.WithValue(ctx, requestKey{}, request{tenant: tenant, key: key}), body)
	if err != nil {
		s.Log.Error("the request did not run", "system", system, "request", name, "err", err)
		return
	}
	if reply == nil {
		return
	}
	if reply.Trace == "" {
		reply.Trace = trace // the answer is in the engine's trace of the request
	}
	s.answer(system, tenant, reply)
}

// answer sends a system's answer to the model; an answer the engine did
// not accept because of a fault is repeated.
func (s *Service) answer(system, tenant string, reply *Reply) {
	s.init()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for attempt := 1; ; attempt++ {
		status, out, err := s.send(ctx, system, tenant, reply)
		switch {
		case err == nil && status == http.StatusOK:
			s.Log.Info("the answer is accepted", "system", system, "tenant", tenant, "command", reply.Path)
			return
		case err == nil && status < 500:
			// The model rejected the answer (the order is already cancelled, etc.): a repeat will not help.
			s.Log.Warn("the model rejected the answer", "system", system, "command", reply.Path, "status", status, "body", out)
			return
		case attempt == 5 || ctx.Err() != nil:
			s.Log.Error("the answer is not delivered", "system", system, "command", reply.Path, "status", status, "err", err)
			return
		}
		time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
	}
}

// authorize signs a request to the engine as the system's role.
func (s *Service) authorize(ctx context.Context, req *http.Request, system, tenant string) error {
	role := s.Roles[system]
	switch {
	case s.TestAuth:
		req.Header.Set("Authorization", "Test role="+role+", tenant="+tenant)
		return nil
	case s.Keycloak != nil:
		token, err := s.Keycloak.token(ctx, role, tenant)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	default:
		now := time.Now()
		token := signHS256(s.Secret, map[string]any{"tid": "*", "roles": []string{role}, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()})
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-Reasonr-Tenant", tenant)
	return nil
}

func (s *Service) send(ctx context.Context, system, tenant string, reply *Reply) (int, string, error) {
	args := reply.Args
	if args == nil {
		args = struct{}{}
	}
	b, _ := json.Marshal(args)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.Engine, "/")+reply.Path, bytes.NewReader(b))
	if err != nil {
		return 0, "", err
	}
	if err := s.authorize(ctx, req, system, tenant); err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if reply.Trace != "" {
		req.Header.Set("traceparent", reply.Trace)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out), nil
}

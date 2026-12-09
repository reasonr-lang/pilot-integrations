package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// clientCredentials is the systems' tokens from Keycloak (reasonr-auth
// plan 0035, K5): a system of role r answers in a tenant as the service
// account system-r of the tenant's realm. Its secret is derived from one
// master secret, as reasonr-auth's SystemSecret derives it, so the
// service keeps one secret for every tenant.
type clientCredentials struct {
	keycloak string // Keycloak's address
	master   []byte // REASONR_SYSTEMS_SECRET
	client   *http.Client

	mu     sync.Mutex
	tokens map[string]cachedToken // "tenant/role" → its token
}

type cachedToken struct {
	token string
	until time.Time
}

// systemSecret is the secret of the client system-<role> in a realm:
// base64url(HMAC-SHA256(master, realm/role)).
func systemSecret(master []byte, realm, role string) string {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(realm + "/" + role))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// token is the role's token in the tenant's realm, cached until near its end.
func (c *clientCredentials) token(ctx context.Context, role, tenant string) (string, error) {
	key := tenant + "/" + role
	c.mu.Lock()
	t, ok := c.tokens[key]
	c.mu.Unlock()
	if ok && time.Now().Before(t.until) {
		return t.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {"system-" + role},
		"client_secret": {systemSecret(c.master, tenant, role)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.keycloak, "/")+"/realms/"+url.PathEscape(tenant)+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: %w", err)
	}
	defer resp.Body.Close()
	var got struct {
		Access  string `json:"access_token"`
		Expires int    `json:"expires_in"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&got) != nil || got.Access == "" {
		return "", fmt.Errorf("keycloak: the service account system-%s of realm %s: HTTP %d", role, tenant, resp.StatusCode)
	}
	c.mu.Lock()
	if c.tokens == nil {
		c.tokens = map[string]cachedToken{}
	}
	c.tokens[key] = cachedToken{token: got.Access, until: time.Now().Add(time.Duration(max(got.Expires-30, 10)) * time.Second)}
	c.mu.Unlock()
	return got.Access, nil
}

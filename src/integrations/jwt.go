package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// keys are the engine's public keys from its JWKS (GET /.well-known/jwks.json):
// they sign the requests to the service (ES256). An unknown kid is a reason
// to reread the JWKS: the engine changed its key.
type keys struct {
	url    string
	client *http.Client

	mu   sync.Mutex
	byID map[string]*ecdsa.PublicKey
}

func (k *keys) get(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key := k.byID[kid]; key != nil {
		return key, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var set struct {
		Keys []struct{ Kty, Crv, Kid, X, Y string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("JWKS: %w", err)
	}
	k.byID = map[string]*ecdsa.PublicKey{}
	for _, j := range set.Keys {
		x, errX := base64.RawURLEncoding.DecodeString(j.X)
		y, errY := base64.RawURLEncoding.DecodeString(j.Y)
		if j.Kty != "EC" || j.Crv != "P-256" || errX != nil || errY != nil || len(x) > 32 || len(y) > 32 {
			continue
		}
		point := make([]byte, 65) // uncompressed: 0x04, x, y — 32 bytes each
		point[0] = 4
		copy(point[33-len(x):33], x)
		copy(point[65-len(y):], y)
		key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
		if err != nil {
			continue
		}
		k.byID[j.Kid] = key
	}
	if key := k.byID[kid]; key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("no key %q in the engine's JWKS", kid)
}

// verify checks the engine's JWT: the ES256 signature, the expiry, the
// audience is the system system. It returns the token claims.
func (k *keys) verify(ctx context.Context, token, system string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	var head struct{ Alg, Kid string }
	if err := decodePart(parts[0], &head); err != nil || head.Alg != "ES256" {
		return nil, fmt.Errorf("the JWT header: alg %q, %v", head.Alg, err)
	}
	key, err := k.get(ctx, head.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, errors.New("the JWT signature")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, errors.New("the JWT signature does not match")
	}
	var claims map[string]any
	if err := decodePart(parts[1], &claims); err != nil {
		return nil, err
	}
	if exp, _ := claims["exp"].(float64); time.Now().Unix() > int64(exp) {
		return nil, errors.New("the JWT has expired")
	}
	if claims["aud"] != system {
		return nil, fmt.Errorf("the JWT is for %v, not for %s", claims["aud"], system)
	}
	return claims, nil
}

func decodePart(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// signHS256 signs the service token for answers to the engine: in
// production the IdP issues it, here it is the secret shared with the
// engine's auth: jwt configuration. The tenant "*" is a token for every
// tenant; the tenant of an answer is the X-Reasonr-Tenant header.
func signHS256(secret []byte, claims map[string]any) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := enc(map[string]string{"alg": "HS256", "typ": "JWT"}) + "." + enc(claims)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(head))
	return head + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

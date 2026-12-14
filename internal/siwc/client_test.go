package siwc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixture(t *testing.T, serve func(*http.Request) (int, string)) *Client {
	t.Helper()
	c := New(t.TempDir())
	c.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		status, body := serve(r)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})
	return c
}

func TestAuthorizationAndCallback(t *testing.T) {
	const address = "127.0.0.1:23456"
	redirect := "http://" + address + callbackPath
	registration, _ := url.Parse(authorizeURL("urn:uuid:host", "", "", false, redirect, "state", "nonce", []byte("digest")))
	q := registration.Query()
	for name, want := range map[string]string{
		"client_id": dynamicClient, "agent_name_hint": "Kapell", "resource": resource, "redirect_uri": redirect,
		"response_type": "code", "scope": requestedScopes, "state": "state", "nonce": "nonce", "code_challenge_method": "S256", "code_challenge": "ZGlnZXN0", "ext_agent_host_id": "urn:uuid:host",
	} {
		if q.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, q.Get(name), want)
		}
	}
	returning, _ := url.Parse(authorizeURL("urn:uuid:host", "oaiapp_saved", "retained", true, redirect, "state", "nonce", nil))
	if q := returning.Query(); q.Get("client_id") != "oaiapp_saved" || q.Has("agent_name_hint") || q.Get("id_token_hint") != "retained" || q.Get("prompt") != "consent" {
		t.Fatal("incorrect reauthorization parameters")
	}
	for _, tc := range []struct{ name, id, query, want string }{
		{"new", "", "state=state&code=code&client_id=oaiapp_new", "oaiapp_new"},
		{"returning", "oaiapp_saved", "state=state&code=code", "oaiapp_saved"},
		{"substitution", "oaiapp_saved", "state=state&code=code&client_id=oaiapp_new", ""},
		{"missing registration", "", "state=state&code=code", ""},
		{"declined", "", "state=state&error=access_denied", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := make(chan authorization, 2)
			handler := callbackHandler(address, "state", tc.id, authorization{Verifier: "verifier", Redirect: redirect, Nonce: "nonce"}, replies)
			send := func(query string) int {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, redirect+"?"+query, nil))
				return w.Code
			}
			if send("state=state&state=state&code=bogus") != 400 || send("state=wrong&code=bogus") != 400 || len(replies) != 0 {
				t.Fatal("invalid state changed the pending authorization")
			}
			send(tc.query)
			select {
			case got := <-replies:
				if tc.want == "" {
					if got.err == nil {
						t.Fatal("accepted invalid callback")
					}
				} else if got.err != nil || got.Client != tc.want || got.Code != "code" || got.Verifier != "verifier" || got.Redirect != redirect || got.Nonce != "nonce" {
					t.Fatalf("unexpected callback: %+v", got)
				}
			default:
				t.Fatal("callback missing")
			}
			if send(tc.query) != 409 {
				t.Fatal("callback was replayed")
			}
		})
	}
}

func TestVerifyIdentity(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := fixture(t, func(r *http.Request) (int, string) {
		if r.URL.String() != issuer+"/.well-known/jwks.json" {
			t.Errorf("wrong JWKS URL: %s", r.URL)
		}
		return 200, fmt.Sprintf(`{"keys":[{"kid":"test","kty":"RSA","n":%q,"e":"AQAB"}]}`, base64.RawURLEncoding.EncodeToString(key.N.Bytes()))
	})
	now := time.Now()
	for _, tc := range []struct {
		name, aud, nonce, iss string
		expiry                time.Time
		alg                   jwt.SigningMethod
		ok                    bool
	}{
		{"valid", "client", "nonce", issuer, now.Add(time.Hour), jwt.SigningMethodRS256, true},
		{"wrong audience", "another", "nonce", issuer, now.Add(time.Hour), jwt.SigningMethodRS256, false},
		{"wrong nonce", "client", "other", issuer, now.Add(time.Hour), jwt.SigningMethodRS256, false},
		{"wrong issuer", "client", "nonce", resource, now.Add(time.Hour), jwt.SigningMethodRS256, false},
		{"expired", "client", "nonce", issuer, now.Add(-time.Hour), jwt.SigningMethodRS256, false},
		{"unsigned", "client", "nonce", issuer, now.Add(time.Hour), jwt.SigningMethodNone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := jwt.NewWithClaims(tc.alg, identity{RegisteredClaims: jwt.RegisteredClaims{
				Issuer: tc.iss, Subject: "subject", Audience: jwt.ClaimStrings{tc.aud}, IssuedAt: jwt.NewNumericDate(now),
				ExpiresAt: jwt.NewNumericDate(tc.expiry),
			}, Nonce: tc.nonce})
			token.Header["kid"] = "test"
			var signingKey any = key
			if tc.alg == jwt.SigningMethodNone {
				signingKey = jwt.UnsafeAllowNoneSignatureType
			}
			raw, err := token.SignedString(signingKey)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.verifyIdentity(t.Context(), raw, "client", "nonce", "access")
			if (err == nil) != tc.ok {
				t.Fatalf("identity validation: %v", err)
			}
		})
	}
}

func saveFixture(t *testing.T, c *Client, p profile) {
	t.Helper()
	if err := c.withRecord(t.Context(), func(r *record, path string) error {
		r.Host, r.Active = "urn:uuid:stable", "oaiapp_profile"
		r.Profiles[r.Active] = p
		return r.save(path)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshSerializesAndCatalogUsesNewToken(t *testing.T) {
	var refreshes atomic.Int32
	c := fixture(t, func(r *http.Request) (int, string) {
		switch r.URL.String() {
		case issuer + "/api/accounts/oauth/token":
			refreshes.Add(1)
			if r.ParseForm() != nil || r.Form.Get("refresh_token") != "refresh" || r.Form.Get("client_id") != "oaiapp_profile" || r.Form.Get("resource") != resource || r.Form.Has("scope") {
				t.Error("wrong refresh form")
			}
			return 200, `{"access_token":"new","refresh_token":"rotated","token_type":"Bearer","expires_in":3600}`
		case resource + "/models":
			if r.Header.Get("Authorization") != "Bearer new" {
				t.Error("catalog did not use refreshed token")
			}
			return 200, `{"models":[{"slug":"model-1","display_name":"One","visibility":"list"},{"slug":"internal","visibility":"hide"},{"slug":"model-2","visibility":"list"}]}`
		default:
			t.Errorf("unexpected request %s", r.URL)
			return 500, ""
		}
	})
	saveFixture(t, c, profile{Access: "old", Refresh: "refresh", Scopes: requestedScopes})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			models, err := c.Models(t.Context())
			if err == nil && (len(models) != 2 || models[0].ID != "model-1" || models[1].ID != "model-2") {
				err = fmt.Errorf("unexpected catalog: %v", models)
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes: %d", refreshes.Load())
	}
	if err := c.withRecord(t.Context(), func(r *record, _ string) error {
		if r.Profiles[r.Active].Refresh != "rotated" {
			t.Error("replacement token not persisted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshFailureAndMissingConsent(t *testing.T) {
	for _, tc := range []struct {
		name, scope, body, want string
		status                  int
		calls                   int
	}{
		{"denied", "openid", "", "signed_in", 0, 0},
		{"revoked", requestedScopes, `{"error":{"code":"refresh_token_invalidated"}}`, "reconnect_required", 400, 1},
		{"temporary", requestedScopes, `{"error":"server_error"}`, "signed_in", 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := fixture(t, func(*http.Request) (int, string) { calls++; return tc.status, tc.body })
			saveFixture(t, c, profile{Access: "old", Refresh: "refresh", Scopes: tc.scope})
			_, err := c.Models(t.Context())
			if err == nil || calls != tc.calls {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if tc.calls == 0 && !errors.Is(err, ErrConsent) {
				t.Fatal(err)
			}
			statuses, err := c.Status(t.Context())
			if err != nil || len(statuses) != 1 || statuses[0].State != tc.want {
				t.Fatalf("%v %v", statuses, err)
			}
		})
	}
}

func TestLogout(t *testing.T) {
	c := fixture(t, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			config, _ := json.Marshal(map[string]string{"issuer": issuer, "revocation_endpoint": issuer + "/revoke"})
			return 200, string(config)
		case "/revoke":
			if r.ParseForm() != nil || r.Form.Get("token") != "refresh" || r.Form.Get("client_id") != "oaiapp_profile" || r.Form.Get("token_type_hint") != "refresh_token" {
				t.Error("wrong revocation form")
			}
			return 200, ""
		default:
			t.Errorf("unexpected request %s", r.URL)
			return 500, ""
		}
	})
	saveFixture(t, c, profile{Subject: "verified", Access: "old", IDToken: "identity", Refresh: "refresh", Scopes: requestedScopes})
	if err := c.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := c.withRecord(context.Background(), func(r *record, _ string) error {
		p := r.Profiles[r.Active]
		if r.Host != "urn:uuid:stable" || r.Active != "oaiapp_profile" || p.Subject != "verified" || p.Access != "" || p.IDToken != "" || p.Refresh != "" {
			t.Fatalf("unexpected logout state: %+v", r)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

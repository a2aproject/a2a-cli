// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package googleoidc_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-cli/internal/googleoidc"
	"github.com/a2aproject/a2a-cli/internal/oauthstore"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient/oauth"
)

const (
	testClientID     = "test-google-client-id"
	testClientSecret = "test-google-client-secret"
)

type fakeGoogle struct {
	srv *httptest.Server

	mu             sync.Mutex
	lastAuthQuery  url.Values
	lastTokenForm  url.Values
	refreshCalls   int
	rejectRefresh  bool
	returnNonce    string
	tokenExpiry    time.Time
	issuedCodes    map[string]codeRecord
	nextRefreshSeq int
	rejectNoSecret bool
	omitIDToken    bool
	revokedTokens  []string
}

type codeRecord struct {
	nonce       string
	redirectURI string
	challenge   string
	offline     bool
	scope       string
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	fg := &fakeGoogle{
		tokenExpiry:    time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC),
		issuedCodes:    map[string]codeRecord{},
		rejectNoSecret: true,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"issuer":                           fg.srv.URL,
			"authorization_endpoint":           fg.srv.URL + "/auth",
			"token_endpoint":                   fg.srv.URL + "/token",
			"revocation_endpoint":              fg.srv.URL + "/revoke",
			"code_challenge_methods_supported": []string{"S256"},
			"authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("GET /auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		fg.mu.Lock()
		fg.lastAuthQuery = q
		code := fmt.Sprintf("code-%d", len(fg.issuedCodes)+1)
		fg.issuedCodes[code] = codeRecord{
			nonce:       q.Get("nonce"),
			redirectURI: q.Get("redirect_uri"),
			challenge:   q.Get("code_challenge"),
			offline:     q.Get("access_type") == "offline",
			scope:       q.Get("scope"),
		}
		fg.mu.Unlock()

		redir, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rq := redir.Query()
		rq.Set("code", code)
		rq.Set("state", q.Get("state"))
		rq.Set("iss", fg.srv.URL)
		redir.RawQuery = rq.Encode()
		http.Redirect(w, r, redir.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fg.mu.Lock()
		fg.lastTokenForm = r.PostForm
		rejectNoSecret := fg.rejectNoSecret
		omitIDToken := fg.omitIDToken
		overrideNonce := fg.returnNonce
		exp := fg.tokenExpiry
		fg.mu.Unlock()

		if rejectNoSecret && r.FormValue("client_secret") != testClientSecret {
			writeJSON(t, w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_request",
				"error_description": "client_secret is missing.",
			})
			return
		}
		if r.FormValue("client_id") != testClientID {
			writeJSON(t, w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
			return
		}
		switch r.FormValue("grant_type") {
		case "authorization_code":
			fg.mu.Lock()
			rec, ok := fg.issuedCodes[r.FormValue("code")]
			delete(fg.issuedCodes, r.FormValue("code"))
			fg.mu.Unlock()
			if !ok {
				writeJSON(t, w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
				return
			}
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != rec.challenge {
				writeJSON(t, w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "wrong verifier"})
				return
			}
			nonce := rec.nonce
			if overrideNonce != "" {
				nonce = overrideNonce
			}
			resp := map[string]any{
				"access_token": "test-google-access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        rec.scope,
			}
			if !omitIDToken {
				resp["id_token"] = makeFakeJWT(map[string]any{
					"iss":            fg.srv.URL,
					"aud":            testClientID,
					"sub":            "12345",
					"email":          "alice@gmail.com",
					"email_verified": true,
					"nonce":          nonce,
					"exp":            exp.Unix(),
				})
			}
			if rec.offline {
				resp["refresh_token"] = "1//google-refresh-token"
			}
			writeJSON(t, w, http.StatusOK, resp)
		case "refresh_token":
			fg.mu.Lock()
			fg.refreshCalls++
			seq := fg.refreshCalls
			reject := fg.rejectRefresh
			fg.nextRefreshSeq++
			fg.mu.Unlock()
			if reject {
				writeJSON(t, w, http.StatusBadRequest, map[string]string{
					"error":             "invalid_grant",
					"error_description": "Token has been expired or revoked.",
				})
				return
			}
			newExp := exp.Add(time.Duration(seq) * time.Hour)
			writeJSON(t, w, http.StatusOK, map[string]any{
				"access_token": fmt.Sprintf("test-refreshed-%d", seq),
				"token_type":   "Bearer",
				"expires_in":   3600,
				"id_token": makeFakeJWT(map[string]any{
					"iss":            fg.srv.URL,
					"aud":            testClientID,
					"sub":            "12345",
					"email":          "alice@gmail.com",
					"email_verified": true,
					"exp":            newExp.Unix(),
					"jti":            fmt.Sprintf("refreshed-id-token-%d", seq),
				}),
			})
		default:
			writeJSON(t, w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		}
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fg.mu.Lock()
		fg.revokedTokens = append(fg.revokedTokens, r.FormValue("token"))
		fg.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	fg.srv = httptest.NewServer(mux)
	t.Cleanup(fg.srv.Close)
	return fg
}

func (fg *fakeGoogle) config() googleoidc.Config {
	return googleoidc.Config{
		Issuer:       fg.srv.URL,
		DiscoveryURL: fg.srv.URL + "/.well-known/openid-configuration",
		ClientID:     testClientID,
		ClientSecret: testClientSecret,
	}
}

func (fg *fakeGoogle) endpoints() oauth.Endpoints {
	return oauth.Endpoints{
		Issuer:                   fg.srv.URL,
		Authorization:            fg.srv.URL + "/auth",
		Token:                    fg.srv.URL + "/token",
		Revocation:               fg.srv.URL + "/revoke",
		AuthorizationResponseIss: true,
	}
}

func openInTestBrowser(t *testing.T, hc *http.Client) func(string) {
	t.Helper()
	return func(rawURL string) {
		go func() {
			resp, err := hc.Get(rawURL)
			if err != nil {
				return
			}
			_ = resp.Body.Close()
		}()
	}
}

func makeFakeJWT(claims map[string]any) string {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig"))
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encoding JSON: %v", err)
	}
}

type fakeKeyring struct {
	mu      sync.Mutex
	entries map[string]string
}

func newFakeKeyring() *fakeKeyring {
	return &fakeKeyring{entries: map[string]string{}}
}

func (k *fakeKeyring) Get(service, user string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.entries[service+"\x00"+user]
	if !ok {
		return "", oauthstore.ErrSecretNotFound
	}
	return v, nil
}

func (k *fakeKeyring) Set(service, user, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.entries[service+"\x00"+user] = secret
	return nil
}

func (k *fakeKeyring) Delete(service, user string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.entries, service+"\x00"+user)
	return nil
}

func TestURLBinding(t *testing.T) {
	t.Parallel()
	const base = "https://coder.example.com"
	wantSum := sha256.Sum256([]byte(base))
	want := base64.RawURLEncoding.EncodeToString(wantSum[:])
	tests := []struct {
		name string
		url  string
		want string
	}{
		{name: "without trailing slash", url: base, want: want},
		{name: "with trailing slash", url: base + "/", want: want},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := googleoidc.URLBinding(tc.url); got != tc.want {
				t.Fatalf("URLBinding(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestMergeRegistrations(t *testing.T) {
	t.Parallel()
	configured := googleoidc.New(googleoidc.Config{
		Issuer:       googleoidc.Issuer,
		DiscoveryURL: googleoidc.DiscoveryURL,
		ClientID:     testClientID,
		ClientSecret: testClientSecret,
	}, nil, nil, nil)
	disabled := googleoidc.New(googleoidc.Config{
		Issuer:       googleoidc.Issuer,
		DiscoveryURL: googleoidc.DiscoveryURL,
	}, nil, nil, nil)
	if !configured.Enabled() {
		t.Fatalf("configured.Enabled() = false, want true")
	}
	if disabled.Enabled() {
		t.Fatalf("disabled.Enabled() = true, want false")
	}
	tests := []struct {
		name   string
		client *googleoidc.Client
		user   []oauth.Registration
		want   []oauth.Registration
	}{
		{
			name:   "adds default Google registration when absent",
			client: configured,
			user:   []oauth.Registration{{Authority: "https://auth.example.com", ClientID: "custom"}},
			want: []oauth.Registration{
				{Authority: "https://auth.example.com", ClientID: "custom"},
				{
					Authority:    googleoidc.Issuer,
					ClientID:     testClientID,
					Scopes:       []string{"openid", "email"},
					OmitResource: true,
				},
			},
		},
		{
			name:   "preserves explicit user Google registration",
			client: configured,
			user:   []oauth.Registration{{Authority: googleoidc.Issuer + "/", ClientID: "user-google-id"}},
			want:   []oauth.Registration{{Authority: googleoidc.Issuer + "/", ClientID: "user-google-id"}},
		},
		{
			name:   "disabled client adds no registration",
			client: disabled,
			user:   []oauth.Registration{{Authority: "https://auth.example.com", ClientID: "custom"}},
			want:   []oauth.Registration{{Authority: "https://auth.example.com", ClientID: "custom"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.client.MergeRegistrations(tc.user)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Client.MergeRegistrations() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestCardHasGoogleOIDC(t *testing.T) {
	t.Parallel()
	c := googleoidc.New(googleoidc.DefaultConfig(), nil, nil, nil)
	googleScheme := a2a.OpenIDConnectSecurityScheme{OpenIDConnectURL: googleoidc.DiscoveryURL}
	otherOIDC := a2a.OpenIDConnectSecurityScheme{OpenIDConnectURL: "https://other.example.com/.well-known/openid-configuration"}
	oauth2Scheme := a2a.OAuth2SecurityScheme{Oauth2MetadataURL: "https://agent.example.com/.well-known/oauth-authorization-server"}
	pairingScheme := a2a.HTTPAuthSecurityScheme{Scheme: "Bearer"}

	tests := []struct {
		name string
		card *a2a.AgentCard
		want bool
	}{
		{name: "nil card", card: nil, want: false},
		{
			name: "pairing and Google OIDC",
			card: &a2a.AgentCard{
				SecuritySchemes:      a2a.NamedSecuritySchemes{"pairing": pairingScheme, "google": googleScheme},
				SecurityRequirements: a2a.SecurityRequirementsOptions{{"pairing": {}}, {"google": {}}},
			},
			want: true,
		},
		{
			name: "Google OIDC pointer scheme",
			card: &a2a.AgentCard{
				SecuritySchemes:      a2a.NamedSecuritySchemes{"google": &googleScheme},
				SecurityRequirements: a2a.SecurityRequirementsOptions{{"google": {"openid", "email"}}},
			},
			want: true,
		},
		{
			name: "other OIDC provider",
			card: &a2a.AgentCard{
				SecuritySchemes:      a2a.NamedSecuritySchemes{"oidc": otherOIDC},
				SecurityRequirements: a2a.SecurityRequirementsOptions{{"oidc": {}}},
			},
			want: false,
		},
		{
			name: "OAuth2 scheme listed before Google OIDC",
			card: &a2a.AgentCard{
				SecuritySchemes:      a2a.NamedSecuritySchemes{"oauth2": oauth2Scheme, "google": googleScheme},
				SecurityRequirements: a2a.SecurityRequirementsOptions{{"oauth2": {}}, {"google": {}}},
			},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := c.CardHasGoogleOIDC(tc.card); got != tc.want {
				t.Fatalf("Client.CardHasGoogleOIDC() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSignInTokenExchange(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogle(t)

	var (
		mu             sync.Mutex
		gotExchangeReq url.Values
	)
	var agentSrv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"resource":              agentSrv.URL,
			"authorization_servers": []string{agentSrv.URL},
		})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"issuer":                agentSrv.URL,
			"token_endpoint":        agentSrv.URL + "/oauth/token",
			"grant_types_supported": []string{googleoidc.GrantTokenExchange},
		})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotExchangeReq = r.PostForm
		mu.Unlock()
		writeJSON(t, w, http.StatusOK, map[string]any{
			"access_token":      "a2p_agent-exchanged-token",
			"token_type":        "Bearer",
			"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		})
	})
	agentSrv = httptest.NewServer(mux)
	t.Cleanup(agentSrv.Close)

	store := &oauthstore.FileStore{Dir: t.TempDir()}
	c := googleoidc.New(fg.config(), fg.srv.Client(), store, store)
	req := &oauth.Requirement{Endpoints: fg.endpoints(), Resource: agentSrv.URL}

	grant, err := c.SignIn(context.Background(), req, googleoidc.SignInOptions{
		ShowURL: openInTestBrowser(t, fg.srv.Client()),
	})
	if err != nil {
		t.Fatalf("Client.SignIn() error = %v, want nil", err)
	}
	if grant.AccessToken != "a2p_agent-exchanged-token" {
		t.Fatalf("grant.AccessToken = %q, want %q", grant.AccessToken, "a2p_agent-exchanged-token")
	}
	if grant.RefreshToken != "" || grant.Refreshable {
		t.Fatalf("grant refresh = (%q, %v), want empty/false", grant.RefreshToken, grant.Refreshable)
	}
	if grant.Endpoints.Revocation != "" {
		t.Fatalf("grant.Endpoints.Revocation = %q, want empty so agent token is not revoked at Google", grant.Endpoints.Revocation)
	}

	fg.mu.Lock()
	authQ := fg.lastAuthQuery
	tokenForm := fg.lastTokenForm
	fg.mu.Unlock()

	if got, want := authQ.Get("nonce"), googleoidc.URLBinding(agentSrv.URL); got != want {
		t.Fatalf("auth query nonce = %q, want %q", got, want)
	}
	if authQ.Get("access_type") != "" {
		t.Fatalf("auth query access_type = %q, want empty for token exchange", authQ.Get("access_type"))
	}
	if authQ.Get("resource") != "" {
		t.Fatalf("auth query resource = %q, want empty for Google", authQ.Get("resource"))
	}
	if tokenForm.Get("client_secret") != testClientSecret {
		t.Fatalf("token form client_secret = %q, want %q", tokenForm.Get("client_secret"), testClientSecret)
	}

	mu.Lock()
	exReq := gotExchangeReq
	mu.Unlock()
	if got, want := exReq.Get("grant_type"), googleoidc.GrantTokenExchange; got != want {
		t.Fatalf("exchange grant_type = %q, want %q", got, want)
	}
	if got, want := exReq.Get("subject_token_type"), googleoidc.TokenTypeIDToken; got != want {
		t.Fatalf("exchange subject_token_type = %q, want %q", got, want)
	}
	if strings.Count(exReq.Get("subject_token"), ".") != 2 {
		t.Fatalf("exchange subject_token = %q, want JWT", exReq.Get("subject_token"))
	}

	stored, err := store.Get(context.Background(), grant.ID())
	if err != nil {
		t.Fatalf("FileStore.Get() error = %v, want nil", err)
	}
	if stored.AccessToken != "a2p_agent-exchanged-token" {
		t.Fatalf("stored.AccessToken = %q, want %q", stored.AccessToken, "a2p_agent-exchanged-token")
	}
}

func TestSignInTokenExchangeDenied(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogle(t)

	var agentSrv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"resource":              agentSrv.URL,
			"authorization_servers": []string{agentSrv.URL},
		})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"issuer":                agentSrv.URL,
			"token_endpoint":        agentSrv.URL + "/oauth/token",
			"grant_types_supported": []string{googleoidc.GrantTokenExchange},
		})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{
			"error":             "access_denied",
			"error_description": "alice@gmail.com may not call this agent",
		})
	})
	agentSrv = httptest.NewServer(mux)
	t.Cleanup(agentSrv.Close)

	store := &oauthstore.FileStore{Dir: t.TempDir()}
	c := googleoidc.New(fg.config(), fg.srv.Client(), store, store)
	req := &oauth.Requirement{Endpoints: fg.endpoints(), Resource: agentSrv.URL}

	_, err := c.SignIn(context.Background(), req, googleoidc.SignInOptions{
		ShowURL: openInTestBrowser(t, fg.srv.Client()),
	})
	var oe *oauth.Error
	if !errors.As(err, &oe) || oe.Code != "access_denied" {
		t.Fatalf("Client.SignIn() error = %v, want oauth.Error access_denied", err)
	}
}

func TestSignInDirectOIDCAndRefresh(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogle(t)
	baseTime := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	fg.tokenExpiry = baseTime.Add(time.Hour)

	agentSrv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(agentSrv.Close)

	store := &oauthstore.KeyringStore{
		Index:   &oauthstore.FileStore{Dir: t.TempDir(), Name: oauthstore.KeyringIndexName},
		Keyring: newFakeKeyring(),
	}
	now := baseTime
	c := googleoidc.New(fg.config(), fg.srv.Client(), store, store)
	c.Now = func() time.Time { return now }

	req := &oauth.Requirement{Endpoints: fg.endpoints(), Resource: agentSrv.URL}
	grant, err := c.SignIn(context.Background(), req, googleoidc.SignInOptions{
		ShowURL: openInTestBrowser(t, fg.srv.Client()),
	})
	if err != nil {
		t.Fatalf("Client.SignIn() error = %v, want nil", err)
	}
	if strings.Count(grant.AccessToken, ".") != 2 {
		t.Fatalf("grant.AccessToken = %q, want JWT ID token", grant.AccessToken)
	}
	if grant.RefreshToken != "1//google-refresh-token" || !grant.Refreshable {
		t.Fatalf("grant refresh = (%q, %v), want refresh token", grant.RefreshToken, grant.Refreshable)
	}
	if !grant.ExpiresAt.Equal(fg.tokenExpiry) {
		t.Fatalf("grant.ExpiresAt = %v, want %v", grant.ExpiresAt, fg.tokenExpiry)
	}
	if grant.Endpoints.Revocation != fg.srv.URL+"/revoke" {
		t.Fatalf("grant.Endpoints.Revocation = %q, want %q", grant.Endpoints.Revocation, fg.srv.URL+"/revoke")
	}

	fg.mu.Lock()
	authQ := fg.lastAuthQuery
	fg.mu.Unlock()
	if authQ.Get("access_type") != "offline" {
		t.Fatalf("auth query access_type = %q, want offline", authQ.Get("access_type"))
	}

	found, err := c.FindDirectRefreshGrant(context.Background(), agentSrv.URL)
	if err != nil || found == nil {
		t.Fatalf("Client.FindDirectRefreshGrant() = (%v, %v), want grant", found, err)
	}
	if found.RefreshToken != "1//google-refresh-token" {
		t.Fatalf("found.RefreshToken = %q, want %q", found.RefreshToken, "1//google-refresh-token")
	}

	now = baseTime.Add(59*time.Minute + 30*time.Second)
	refreshed, err := c.EnsureFresh(context.Background(), found)
	if err != nil {
		t.Fatalf("Client.EnsureFresh() error = %v, want nil", err)
	}
	if refreshed.AccessToken == grant.AccessToken {
		t.Fatalf("Client.EnsureFresh() kept old token, want refreshed ID token")
	}
	if !refreshed.ExpiresAt.Equal(fg.tokenExpiry.Add(time.Hour)) {
		t.Fatalf("refreshed.ExpiresAt = %v, want %v", refreshed.ExpiresAt, fg.tokenExpiry.Add(time.Hour))
	}

	fg.mu.Lock()
	fg.rejectRefresh = true
	fg.mu.Unlock()
	afterRevoke, err := c.RefreshRejected(context.Background(), refreshed.ID(), refreshed.AccessToken)
	if err != nil || afterRevoke != nil {
		t.Fatalf("Client.RefreshRejected() on invalid_grant = (%v, %v), want (nil, nil)", afterRevoke, err)
	}
	if _, err := store.Get(context.Background(), refreshed.ID()); !errors.Is(err, oauth.ErrGrantNotFound) {
		t.Fatalf("KeyringStore.Get() after invalid_grant error = %v, want ErrGrantNotFound", err)
	}
}

func TestSignInRejectsNonceMismatchAndDeviceFlow(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogle(t)
	fg.returnNonce = "wrong-nonce"

	agentSrv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(agentSrv.Close)

	store := &oauthstore.FileStore{Dir: t.TempDir()}
	c := googleoidc.New(fg.config(), fg.srv.Client(), store, store)
	req := &oauth.Requirement{Endpoints: fg.endpoints(), Resource: agentSrv.URL}

	if _, err := c.SignIn(context.Background(), req, googleoidc.SignInOptions{Device: true}); err == nil {
		t.Fatalf("Client.SignIn(Device: true) error = nil, want error")
	}
	if _, err := c.SignIn(context.Background(), req, googleoidc.SignInOptions{
		ShowURL: openInTestBrowser(t, fg.srv.Client()),
	}); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("Client.SignIn() with wrong nonce error = %v, want nonce mismatch", err)
	}
}

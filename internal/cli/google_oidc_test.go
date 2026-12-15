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

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-cli/internal/clicfg"
	"github.com/a2aproject/a2a-cli/internal/googleoidc"
	"github.com/a2aproject/a2a-cli/internal/polling"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	testGoogleClientID     = "test-google-client-id"
	testGoogleClientSecret = "test-google-client-secret"
)

type fakeGoogleOIDCServer struct {
	srv *httptest.Server

	mu            sync.Mutex
	codes         map[string]fakeGoogleCode
	authOpens     int
	refreshCalls  int
	revokedTokens []string
	tokenSeq      int
}

type fakeGoogleCode struct {
	nonce     string
	challenge string
	offline   bool
	scope     string
}

func newFakeGoogleOIDCServer(t *testing.T) *fakeGoogleOIDCServer {
	t.Helper()
	fg := &fakeGoogleOIDCServer{codes: map[string]fakeGoogleCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{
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
		fg.authOpens++
		code := fmt.Sprintf("gcode-%d", fg.authOpens)
		fg.codes[code] = fakeGoogleCode{
			nonce:     q.Get("nonce"),
			challenge: q.Get("code_challenge"),
			offline:   q.Get("access_type") == "offline",
			scope:     q.Get("scope"),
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
		if r.FormValue("client_id") != testGoogleClientID || r.FormValue("client_secret") != testGoogleClientSecret {
			writeTestJSON(t, w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_request",
				"error_description": "client_secret is missing.",
			})
			return
		}
		switch r.FormValue("grant_type") {
		case "authorization_code":
			fg.mu.Lock()
			rec, ok := fg.codes[r.FormValue("code")]
			delete(fg.codes, r.FormValue("code"))
			fg.tokenSeq++
			seq := fg.tokenSeq
			fg.mu.Unlock()
			if !ok {
				writeTestJSON(t, w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
				return
			}
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != rec.challenge {
				writeTestJSON(t, w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
				return
			}
			resp := map[string]any{
				"access_token": fmt.Sprintf("test-access-%d", seq),
				"token_type":   "Bearer",
				"expires_in":   3600,
				"scope":        rec.scope,
				"id_token": encodeTestJWT(map[string]any{
					"iss":            fg.srv.URL,
					"aud":            testGoogleClientID,
					"email":          "alice@gmail.com",
					"email_verified": true,
					"nonce":          rec.nonce,
					"exp":            time.Now().Add(time.Hour).Unix(),
					"jti":            fmt.Sprintf("id-%d", seq),
				}),
			}
			if rec.offline {
				resp["refresh_token"] = fmt.Sprintf("1//refresh-%d", seq)
			}
			writeTestJSON(t, w, http.StatusOK, resp)
		case "refresh_token":
			fg.mu.Lock()
			fg.refreshCalls++
			fg.tokenSeq++
			seq := fg.tokenSeq
			fg.mu.Unlock()
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"access_token": fmt.Sprintf("test-access-%d", seq),
				"token_type":   "Bearer",
				"expires_in":   3600,
				"id_token": encodeTestJWT(map[string]any{
					"iss":            fg.srv.URL,
					"aud":            testGoogleClientID,
					"email":          "alice@gmail.com",
					"email_verified": true,
					"exp":            time.Now().Add(time.Hour).Unix(),
					"jti":            fmt.Sprintf("id-%d", seq),
				}),
			})
		default:
			writeTestJSON(t, w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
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

func (fg *fakeGoogleOIDCServer) config() *googleoidc.Config {
	return &googleoidc.Config{
		Issuer:       fg.srv.URL,
		DiscoveryURL: fg.srv.URL + "/.well-known/openid-configuration",
		ClientID:     testGoogleClientID,
		ClientSecret: testGoogleClientSecret,
	}
}

func (fg *fakeGoogleOIDCServer) browser(t *testing.T) func(string) {
	t.Helper()
	hc := fg.srv.Client()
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

type simpleEchoExecutor struct{}

func (simpleEchoExecutor) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("ok from google oidc agent")), nil)
	}
}

func (simpleEchoExecutor) Cancel(_ context.Context, _ *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
}

type fakeExchangeAgent struct {
	srv *httptest.Server

	mu            sync.Mutex
	validTokens   map[string]bool
	exchangeCount int
	pairingToken  string
}

func newFakeExchangeAgent(t *testing.T, fg *fakeGoogleOIDCServer) *fakeExchangeAgent {
	t.Helper()
	agent := &fakeExchangeAgent{
		validTokens:  map[string]bool{},
		pairingToken: "pairing-tok",
	}
	handler := a2asrv.NewHandler(simpleEchoExecutor{})
	rpcHandler := a2asrv.NewJSONRPCHandler(handler)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/agent-card.json", func(w http.ResponseWriter, _ *http.Request) {
		card := &a2a.AgentCard{
			Name:               "Shared Google Agent",
			Description:        "Agent using shared Google OIDC + RFC 8693 exchange",
			Version:            "1.0.0",
			DefaultInputModes:  []string{"text/plain"},
			DefaultOutputModes: []string{"text/plain"},
			SupportedInterfaces: []*a2a.AgentInterface{
				a2a.NewAgentInterface(agent.srv.URL, a2a.TransportProtocolJSONRPC),
			},
			SecuritySchemes: a2a.NamedSecuritySchemes{
				"pairing": a2a.HTTPAuthSecurityScheme{Scheme: "Bearer"},
				"google": a2a.OpenIDConnectSecurityScheme{
					OpenIDConnectURL: fg.srv.URL + "/.well-known/openid-configuration",
				},
			},
			SecurityRequirements: a2a.SecurityRequirementsOptions{
				{"pairing": {}},
				{"google": {}},
			},
		}
		writeTestJSON(t, w, http.StatusOK, card)
	})
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"resource":                 agent.srv.URL,
			"authorization_servers":    []string{agent.srv.URL},
			"bearer_methods_supported": []string{"header"},
		})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"issuer":                agent.srv.URL,
			"token_endpoint":        agent.srv.URL + "/oauth/token",
			"grant_types_supported": []string{googleoidc.GrantTokenExchange},
		})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.FormValue("grant_type") != googleoidc.GrantTokenExchange || r.FormValue("subject_token_type") != googleoidc.TokenTypeIDToken {
			writeTestJSON(t, w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
			return
		}
		claims := decodeTestJWT(t, r.FormValue("subject_token"))
		if claims["aud"] != testGoogleClientID || claims["nonce"] != googleoidc.URLBinding(agent.srv.URL) {
			writeTestJSON(t, w, http.StatusBadRequest, map[string]string{
				"error":             "invalid_grant",
				"error_description": "the Google token was requested for another agent",
			})
			return
		}
		agent.mu.Lock()
		agent.exchangeCount++
		tok := fmt.Sprintf("a2p_exchanged-%d", agent.exchangeCount)
		agent.validTokens[tok] = true
		agent.mu.Unlock()
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"access_token":      tok,
			"token_type":        "Bearer",
			"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		agent.mu.Lock()
		allowed := ok && (tok == agent.pairingToken || agent.validTokens[tok])
		agent.mu.Unlock()
		if !allowed {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="a2a", resource_metadata="%s/.well-known/oauth-protected-resource"`, agent.srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rpcHandler.ServeHTTP(w, r)
	})
	agent.srv = httptest.NewServer(mux)
	t.Cleanup(agent.srv.Close)
	return agent
}

func (a *fakeExchangeAgent) revokeAll() {
	a.mu.Lock()
	clear(a.validTokens)
	a.mu.Unlock()
}

func encodeTestJWT(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	p, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(h) + "." +
		base64.RawURLEncoding.EncodeToString(p) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig"))
}

func decodeTestJWT(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q is not a JWT", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decoding JWT payload: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("unmarshaling JWT payload: %v", err)
	}
	return claims
}

func writeTestJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encoding JSON: %v", err)
	}
}

func TestGoogleOIDCTokenExchangeAutoSignIn(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogleOIDCServer(t)
	agent := newFakeExchangeAgent(t, fg)
	d := deps{
		poller:          polling.Stream,
		cfgLoader:       clicfg.LoadEmpty,
		authInteractive: func() bool { return true },
		openURL:         fg.browser(t),
		oauthDir:        t.TempDir(),
		googleOIDC:      fg.config(),
	}

	stdout, stderr, err := runCMDCapturingStderrWithConfig(t, d, "--oauth=auto", "send", "-a", agent.srv.URL, "hello")
	if err != nil {
		t.Fatalf("a2a send (--oauth=auto) error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("stdout = %q, want reply from agent", stdout)
	}
	if !strings.Contains(stderr, "Authorized. Grant saved for "+agent.srv.URL) {
		t.Fatalf("stderr = %q, want authorization confirmation", stderr)
	}

	stdout, stderr, err = runCMDCapturingStderrWithConfig(t, d, "--oauth=cached", "send", "-a", agent.srv.URL, "hello again")
	if err != nil {
		t.Fatalf("a2a send (--oauth=cached) error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("cached stdout = %q, want reply from agent", stdout)
	}
	fg.mu.Lock()
	opensAfterCached := fg.authOpens
	fg.mu.Unlock()
	if opensAfterCached != 1 {
		t.Fatalf("Google auth opens after cached call = %d, want 1", opensAfterCached)
	}

	agent.revokeAll()
	stdout, stderr, err = runCMDCapturingStderrWithConfig(t, d, "--oauth=auto", "send", "-a", agent.srv.URL, "after revoke")
	if err != nil {
		t.Fatalf("a2a send after revoke error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("stdout after revoke = %q, want reply from agent", stdout)
	}
	fg.mu.Lock()
	opensAfterRevoke := fg.authOpens
	fg.mu.Unlock()
	if opensAfterRevoke != 2 {
		t.Fatalf("Google auth opens after revoke = %d, want 2", opensAfterRevoke)
	}

	stdout, stderr, err = runCMDCapturingStderrWithConfig(t, d, "auth", "logout", agent.srv.URL)
	if err != nil {
		t.Fatalf("a2a auth logout error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "Logged out of "+agent.srv.URL) {
		t.Fatalf("logout stdout = %q, want logged out message", stdout)
	}
	fg.mu.Lock()
	revokedAtGoogle := append([]string(nil), fg.revokedTokens...)
	fg.mu.Unlock()
	if len(revokedAtGoogle) != 0 {
		t.Fatalf("tokens sent to Google revocation = %v, want none for exchanged agent token", revokedAtGoogle)
	}
}

func TestGoogleOIDCTokenExchangeAuthLogin(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogleOIDCServer(t)
	agent := newFakeExchangeAgent(t, fg)
	d := deps{
		poller:          polling.Stream,
		cfgLoader:       clicfg.LoadEmpty,
		authInteractive: func() bool { return true },
		openURL:         fg.browser(t),
		oauthDir:        t.TempDir(),
		googleOIDC:      fg.config(),
	}

	_, stderr, err := runCMDCapturingStderrWithConfig(t, d, "auth", "login", agent.srv.URL)
	if err != nil {
		t.Fatalf("a2a auth login error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "Authorized. Grant saved for "+agent.srv.URL) {
		t.Fatalf("stderr = %q, want authorization confirmation", stderr)
	}

	stdout, stderr, err := runCMDCapturingStderrWithConfig(t, d, "--oauth=cached", "send", "-a", agent.srv.URL, "hello")
	if err != nil {
		t.Fatalf("a2a send (--oauth=cached) error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("stdout = %q, want reply from agent", stdout)
	}

	_, stderr, err = runCMDCapturingStderrWithConfig(t, d, "auth", "login", agent.srv.URL)
	if err != nil {
		t.Fatalf("second a2a auth login error = %v\nstderr:\n%s", err, stderr)
	}
	fg.mu.Lock()
	opens := fg.authOpens
	fg.mu.Unlock()
	if opens != 2 {
		t.Fatalf("Google auth opens after second login = %d, want 2", opens)
	}
}

func TestGoogleOIDCDirectIDTokenAndRefresh(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogleOIDCServer(t)
	var rejectFirst atomic.Bool
	var firstToken atomic.Value

	handler := a2asrv.NewHandler(simpleEchoExecutor{})
	rpcHandler := a2asrv.NewJSONRPCHandler(handler)

	var agentSrv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/agent-card.json", func(w http.ResponseWriter, _ *http.Request) {
		card := &a2a.AgentCard{
			Name:               "Direct Google OIDC Agent",
			Description:        "Agent accepting Google ID tokens directly",
			Version:            "1.0.0",
			DefaultInputModes:  []string{"text/plain"},
			DefaultOutputModes: []string{"text/plain"},
			SupportedInterfaces: []*a2a.AgentInterface{
				a2a.NewAgentInterface(agentSrv.URL, a2a.TransportProtocolJSONRPC),
			},
			SecuritySchemes: a2a.NamedSecuritySchemes{
				"google": a2a.OpenIDConnectSecurityScheme{
					OpenIDConnectURL: fg.srv.URL + "/.well-known/openid-configuration",
				},
			},
			SecurityRequirements: a2a.SecurityRequirementsOptions{{"google": {}}},
		}
		writeTestJSON(t, w, http.StatusOK, card)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || strings.Count(tok, ".") != 2 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="a2a"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if prev, _ := firstToken.Load().(string); prev == "" {
			firstToken.Store(tok)
		} else if rejectFirst.Load() && tok == prev {
			w.Header().Set("WWW-Authenticate", `Bearer realm="a2a", error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rpcHandler.ServeHTTP(w, r)
	})
	agentSrv = httptest.NewServer(mux)
	t.Cleanup(agentSrv.Close)

	d := deps{
		poller:          polling.Stream,
		cfgLoader:       clicfg.LoadEmpty,
		authInteractive: func() bool { return true },
		openURL:         fg.browser(t),
		oauthDir:        t.TempDir(),
		googleOIDC:      fg.config(),
	}

	stdout, stderr, err := runCMDCapturingStderrWithConfig(t, d, "--oauth=auto", "send", "-a", agentSrv.URL, "hello")
	if err != nil {
		t.Fatalf("a2a send (--oauth=auto) error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("stdout = %q, want reply from agent", stdout)
	}

	rejectFirst.Store(true)
	stdout, stderr, err = runCMDCapturingStderrWithConfig(t, d, "--oauth=cached", "send", "-a", agentSrv.URL, "after expiry")
	if err != nil {
		t.Fatalf("a2a send (--oauth=cached) after 401 refresh error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("stdout after refresh = %q, want reply from agent", stdout)
	}
	fg.mu.Lock()
	refreshes, opens := fg.refreshCalls, fg.authOpens
	fg.mu.Unlock()
	if refreshes != 1 || opens != 1 {
		t.Fatalf("Google (refreshes, opens) = (%d, %d), want (1, 1)", refreshes, opens)
	}

	if _, stderr, err = runCMDCapturingStderrWithConfig(t, d, "auth", "logout", agentSrv.URL); err != nil {
		t.Fatalf("a2a auth logout error = %v\nstderr:\n%s", err, stderr)
	}
	fg.mu.Lock()
	revoked := append([]string(nil), fg.revokedTokens...)
	fg.mu.Unlock()
	if len(revoked) != 1 || !strings.HasPrefix(revoked[0], "1//refresh-") {
		t.Fatalf("revoked tokens at Google = %v, want refresh token", revoked)
	}
}

func TestGoogleOIDCExplicitAuthWins(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogleOIDCServer(t)
	agent := newFakeExchangeAgent(t, fg)
	d := deps{
		poller:          polling.Stream,
		cfgLoader:       clicfg.LoadEmpty,
		authInteractive: func() bool { return true },
		openURL:         fg.browser(t),
		oauthDir:        t.TempDir(),
		googleOIDC:      fg.config(),
	}

	stdout, stderr, err := runCMDCapturingStderrWithConfig(t, d, "--oauth=auto", "--auth", "Bearer pairing-tok", "send", "-a", agent.srv.URL, "hello")
	if err != nil {
		t.Fatalf("a2a send with --auth error = %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "ok from google oidc agent") {
		t.Fatalf("stdout = %q, want reply from agent", stdout)
	}

	if _, _, err = runCMDCapturingStderrWithConfig(t, d, "--oauth=auto", "--auth", "Bearer wrong-tok", "send", "-a", agent.srv.URL, "hello"); err == nil {
		t.Fatalf("a2a send with wrong --auth error = nil, want 401 without Google sign-in")
	}
	fg.mu.Lock()
	opens := fg.authOpens
	fg.mu.Unlock()
	if opens != 0 {
		t.Fatalf("Google auth opens with explicit --auth = %d, want 0", opens)
	}
}

func TestGoogleOIDCUserClientsOverride(t *testing.T) {
	t.Parallel()
	fg := newFakeGoogleOIDCServer(t)
	agent := newFakeExchangeAgent(t, fg)
	d := deps{
		poller:          polling.Stream,
		cfgLoader:       clicfg.LoadEmpty,
		authInteractive: func() bool { return true },
		openURL:         fg.browser(t),
		oauthDir:        t.TempDir(),
		googleOIDC:      fg.config(),
	}

	custom := fmt.Sprintf(`{"authority":%q,"client_id":"custom-user-client"}`, fg.srv.URL)
	_, _, err := runCMDCapturingStderrWithConfig(t, d, "--oauth-clients", custom, "auth", "login", agent.srv.URL)
	if err == nil {
		t.Fatalf("a2a auth login with custom --oauth-clients error = nil, want error from fake Google rejecting custom client")
	}
	fg.mu.Lock()
	opens := fg.authOpens
	fg.mu.Unlock()
	if opens != 1 {
		t.Fatalf("Google auth opens = %d, want 1 using standard a2a-go OAuth path", opens)
	}
}

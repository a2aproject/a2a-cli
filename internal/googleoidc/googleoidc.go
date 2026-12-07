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

// Package googleoidc implements Google OpenID Connect sign-in, ID token
// refresh, and RFC 8693 token exchange using a2a-cli's built-in Google Desktop
// OAuth client.
package googleoidc

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient/oauth"
)

const (
	// Issuer is Google's OpenID Connect issuer identifier.
	Issuer = "https://accounts.google.com"
	// DiscoveryURL is Google's OpenID Connect discovery document URL.
	DiscoveryURL = "https://accounts.google.com/.well-known/openid-configuration"

	// GrantTokenExchange is the RFC 8693 token exchange grant type.
	GrantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	// TokenTypeIDToken is the RFC 8693 token type identifier for an OIDC ID token.
	TokenTypeIDToken = "urn:ietf:params:oauth:token-type:id_token"

	wellKnownResourceMetadata = "/.well-known/oauth-protected-resource"
	wellKnownServerMetadata   = "/.well-known/oauth-authorization-server"
	defaultRedirectPath       = "/oauth/callback"

	refreshSkew            = time.Minute
	maxMetadataBytes       = 1 << 20
	maxTokenResponseBytes  = 1 << 20
	maxLifetime            = 365 * 24 * time.Hour
	maxResourceSegments    = 4
	maxAuthServers         = 5
	detachedRefreshTimeout = 30 * time.Second
	storeTimeout           = 5 * time.Second
)

// ClientID and ClientSecret are the Google OAuth Desktop client credentials
// injected at release build time via -ldflags (see .goreleaser.yaml). When
// empty (for example in a local source build), built-in Google OIDC sign-in is
// disabled unless --oauth-clients configures a client.
var (
	ClientID     = ""
	ClientSecret = ""
)

// DefaultScopes are requested from Google when neither the agent card nor
// --scope specifies scopes.
var DefaultScopes = []string{"openid", "email"}

// Config identifies the Google OIDC provider and Desktop client credentials.
type Config struct {
	Issuer       string
	DiscoveryURL string
	ClientID     string
	ClientSecret string
}

// DefaultConfig returns the built-in Google OAuth Desktop client configuration.
func DefaultConfig() Config {
	return Config{
		Issuer:       Issuer,
		DiscoveryURL: DiscoveryURL,
		ClientID:     ClientID,
		ClientSecret: ClientSecret,
	}
}

// Client handles Google OpenID Connect sign-in, RFC 8693 token exchange, and
// ID token refresh against an [oauth.Store].
type Client struct {
	// Now returns the current time; defaults to [time.Now].
	Now func() time.Time

	cfg        Config
	httpClient *http.Client
	store      oauth.Store
	locker     oauth.Locker

	mu         sync.Mutex
	googleMeta *oidcMetadata
}

// New constructs a Client using cfg. If cfg is zero, [DefaultConfig] is used.
func New(cfg Config, hc *http.Client, store oauth.Store, locker oauth.Locker) *Client {
	if cfg.Issuer == "" && cfg.ClientID == "" {
		cfg = DefaultConfig()
	}
	if cfg.DiscoveryURL == "" && cfg.Issuer != "" {
		cfg.DiscoveryURL = strings.TrimSuffix(cfg.Issuer, "/") + "/.well-known/openid-configuration"
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{
		Now:        time.Now,
		cfg:        cfg,
		httpClient: hc,
		store:      store,
		locker:     locker,
	}
}

// WithStore returns a copy of c backed by store and locker, sharing its
// configuration and HTTP client.
func (c *Client) WithStore(store oauth.Store, locker oauth.Locker) *Client {
	return &Client{
		Now:        c.Now,
		cfg:        c.cfg,
		httpClient: c.httpClient,
		store:      store,
		locker:     locker,
	}
}

// CanSendToken reports whether sending a Bearer token to target over binding is
// permitted (HTTPS or loopback HTTP for HTTP bindings; always true for gRPC).
func CanSendToken(target string, binding a2a.TransportProtocol) bool {
	if binding == a2a.TransportProtocolGRPC {
		return true
	}
	scheme, _, ok := strings.Cut(target, "://")
	if !ok {
		return true
	}
	scheme = strings.ToLower(scheme)
	if scheme != "http" && scheme != "https" {
		return true
	}
	return checkSecureURL(target) == nil
}

// Config returns the client's Google OIDC configuration.
func (c *Client) Config() Config { return c.cfg }

// Enabled reports whether the client is configured with an issuer and client ID.
func (c *Client) Enabled() bool {
	return c.cfg.Issuer != "" && c.cfg.ClientID != ""
}

// DefaultRegistration returns the [oauth.Registration] for the built-in Google
// client.
func (c *Client) DefaultRegistration() oauth.Registration {
	return oauth.Registration{
		Authority:    c.cfg.Issuer,
		ClientID:     c.cfg.ClientID,
		Scopes:       slices.Clone(DefaultScopes),
		OmitResource: true,
	}
}

// UserConfigured reports whether user contains a registration for Google's
// issuer.
func (c *Client) UserConfigured(user []oauth.Registration) bool {
	for _, r := range user {
		if sameIssuer(r.Authority, c.cfg.Issuer) {
			return true
		}
	}
	return false
}

// MergeRegistrations appends [Client.DefaultRegistration] unless user already
// configures a client for Google's issuer.
func (c *Client) MergeRegistrations(user []oauth.Registration) []oauth.Registration {
	out := slices.Clone(user)
	if c.UserConfigured(user) || c.cfg.Issuer == "" || c.cfg.ClientID == "" {
		return out
	}
	return append(out, c.DefaultRegistration())
}

// HandlesIssuer reports whether issuer matches this client's Google issuer.
func (c *Client) HandlesIssuer(issuer string) bool {
	return c.cfg.Issuer != "" && sameIssuer(issuer, c.cfg.Issuer)
}

// CardHasGoogleOIDC reports whether card's first single-scheme OAuth2/OIDC
// security requirement is an OpenID Connect scheme pointing at this client's
// discovery URL.
func (c *Client) CardHasGoogleOIDC(card *a2a.AgentCard) bool {
	if card == nil || c.cfg.DiscoveryURL == "" {
		return false
	}
	want := strings.TrimSuffix(c.cfg.DiscoveryURL, "/")
	for _, opt := range card.SecurityRequirements {
		if len(opt) != 1 {
			continue
		}
		for name := range opt {
			scheme, ok := card.SecuritySchemes[name]
			if !ok {
				continue
			}
			switch s := scheme.(type) {
			case a2a.OpenIDConnectSecurityScheme:
				return strings.TrimSuffix(s.OpenIDConnectURL, "/") == want
			case *a2a.OpenIDConnectSecurityScheme:
				if s != nil {
					return strings.TrimSuffix(s.OpenIDConnectURL, "/") == want
				}
			case a2a.OAuth2SecurityScheme, *a2a.OAuth2SecurityScheme:
				return false
			}
		}
	}
	return false
}

// URLBinding returns the nonce that binds a shared-app Google ID token to
// agentURL so one agent cannot replay the caller's token at another.
func URLBinding(agentURL string) string {
	return pkceChallenge(strings.TrimSuffix(agentURL, "/"))
}

// SignInOptions control an interactive Google OIDC sign-in.
type SignInOptions struct {
	Scopes       []string
	RedirectPath string
	Device       bool
	ShowURL      func(authURL string)
}

// SignIn completes a Google OIDC browser sign-in for req. When req.Resource
// advertises RFC 8693 token exchange, the Google ID token is bound to the agent
// URL via nonce and exchanged for the agent's own access token; otherwise the
// Google ID token and offline refresh token are stored directly.
func (c *Client) SignIn(ctx context.Context, req *oauth.Requirement, opts SignInOptions) (*oauth.Grant, error) {
	if req == nil {
		return nil, errors.New("missing requirement for Google sign-in")
	}
	if opts.Device {
		return nil, errors.New("device flow is not supported for Google OpenID Connect sign-in; use a browser")
	}
	if opts.ShowURL == nil {
		return nil, errors.New("missing ShowURL callback for Google sign-in")
	}
	if err := checkSecureURL(req.Resource); err != nil {
		return nil, err
	}

	resource := oauth.NormalizeResource(req.Resource)
	scopes := resolveScopes(opts.Scopes, req.Scopes)
	exchange := c.discoverTokenExchange(ctx, resource)

	endpoints := req.Endpoints
	if exchange != nil && sameEndpoint(endpoints.Token, exchange.TokenEndpoint) {
		meta, err := c.fetchGoogleMetadata(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetching Google OpenID Connect metadata: %w", err)
		}
		endpoints = meta.endpoints()
	}

	offline := exchange == nil
	nonce := rand.Text()
	if exchange != nil {
		nonce = URLBinding(resource)
	}

	tok, err := c.signInBrowser(ctx, endpoints, scopes, nonce, offline, opts)
	if err != nil {
		return nil, err
	}
	if tok.IDToken == "" {
		return nil, errors.New("token endpoint returned no id_token")
	}
	claims, err := parseJWTClaims(tok.IDToken)
	if err != nil {
		return nil, fmt.Errorf("parsing Google ID token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1 {
		return nil, errors.New("returned Google ID token nonce does not match the sign-in request")
	}

	now := c.clock().UTC()
	var grant oauth.Grant
	if exchange != nil {
		ex, err := c.exchangeIDToken(ctx, exchange.TokenEndpoint, tok.IDToken)
		if err != nil {
			return nil, err
		}
		grantEndpoints := endpoints
		grantEndpoints.Revocation = exchange.RevocationEndpoint
		if ex.RefreshToken != "" {
			grantEndpoints.Token = exchange.TokenEndpoint
		}
		grant = oauth.Grant{
			Issuer:        strings.TrimSuffix(endpoints.Issuer, "/"),
			ClientID:      c.cfg.ClientID,
			Resource:      resource,
			Scopes:        scopes,
			GrantedScopes: parseScopeField(ex.Scope),
			AccessToken:   ex.AccessToken,
			RefreshToken:  ex.RefreshToken,
			Refreshable:   ex.RefreshToken != "",
			TokenType:     cmp.Or(ex.TokenType, "Bearer"),
			ExpiresAt:     expiryFromSeconds(now, ex.ExpiresIn),
			Endpoints:     grantEndpoints,
			CreatedAt:     now,
			ClientSource:  oauth.ClientSourceConfig,
			OmitResource:  true,
		}
	} else {
		expiresAt := claims.Expiry
		if expiresAt.IsZero() {
			expiresAt = expiryFromSeconds(now, tok.ExpiresIn)
		}
		grant = oauth.Grant{
			Issuer:        strings.TrimSuffix(endpoints.Issuer, "/"),
			ClientID:      c.cfg.ClientID,
			Resource:      resource,
			Scopes:        scopes,
			GrantedScopes: parseScopeField(tok.Scope),
			AccessToken:   tok.IDToken,
			RefreshToken:  tok.RefreshToken,
			Refreshable:   tok.RefreshToken != "",
			TokenType:     "Bearer",
			ExpiresAt:     expiresAt,
			Endpoints:     endpoints,
			CreatedAt:     now,
			ClientSource:  oauth.ClientSourceConfig,
			OmitResource:  true,
		}
	}

	if err := c.saveGrant(ctx, grant); err != nil {
		return nil, err
	}
	return &grant, nil
}

// FindDirectRefreshGrant returns the stored refreshable direct Google OIDC
// grant covering target, loaded with its tokens, or (nil, nil) when none
// applies. Exchanged grants (such as a2a-serve's) are excluded because they
// do not refresh against Google's token endpoint.
func (c *Client) FindDirectRefreshGrant(ctx context.Context, target string) (*oauth.Grant, error) {
	if c.store == nil {
		return nil, nil
	}
	grants, err := c.store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing grants: %w", err)
	}
	var best *oauth.Grant
	for i := range grants {
		g := &grants[i]
		if !g.Covers(target) || !sameIssuer(g.Issuer, c.cfg.Issuer) || g.ClientID != c.cfg.ClientID || !g.Refreshable {
			continue
		}
		if best == nil || len(oauth.NormalizeResource(g.Resource)) > len(oauth.NormalizeResource(best.Resource)) {
			best = g
		}
	}
	if best == nil {
		return nil, nil
	}
	if !c.isGoogleTokenEndpoint(ctx, best.Endpoints.Token) {
		return nil, nil
	}
	full, err := c.store.Get(ctx, best.ID())
	if errors.Is(err, oauth.ErrGrantNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading grant: %w", err)
	}
	if full.RefreshToken == "" {
		return nil, nil
	}
	return full, nil
}

// EnsureFresh returns g with a fresh ID token, refreshing against Google under
// the store lock when the token is missing or within one minute of expiry. It
// returns (nil, nil) if Google rejects the refresh token with invalid_grant and
// deletes the stale grant.
func (c *Client) EnsureFresh(ctx context.Context, g *oauth.Grant) (*oauth.Grant, error) {
	if g == nil {
		return nil, nil
	}
	if !needsRefresh(g, c.clock()) {
		return g, nil
	}
	return c.refresh(ctx, g.ID(), false, "")
}

// RefreshRejected refreshes a direct Google OIDC grant after the agent rejected
// rejectedToken. It returns (nil, nil) when a new sign-in is required.
func (c *Client) RefreshRejected(ctx context.Context, id, rejectedToken string) (*oauth.Grant, error) {
	return c.refresh(ctx, id, true, rejectedToken)
}

// RefreshIfNeeded proactively refreshes any direct Google OIDC grant covering
// target when it is about to expire.
func (c *Client) RefreshIfNeeded(ctx context.Context, target string) error {
	g, err := c.FindDirectRefreshGrant(ctx, target)
	if err != nil || g == nil {
		return err
	}
	_, err = c.EnsureFresh(ctx, g)
	return err
}

func (c *Client) refresh(ctx context.Context, id string, rejected bool, rejectedToken string) (*oauth.Grant, error) {
	unlock, err := c.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("locking grants: %w", err)
	}
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedRefreshTimeout)
	defer cancel()

	g, err := c.store.Get(runCtx, id)
	if errors.Is(err, oauth.ErrGrantNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading grant: %w", err)
	}
	now := c.clock()
	if g.AccessToken == "" && g.RefreshToken == "" {
		return nil, nil
	}
	if !rejected && !needsRefresh(g, now) {
		return g, nil
	}
	if rejected && g.AccessToken != rejectedToken && !needsRefresh(g, now) {
		return g, nil
	}
	usable := g.AccessToken != "" && !expired(g, now)
	if g.RefreshToken == "" {
		if rejected && g.AccessToken == rejectedToken {
			if err := c.store.Delete(runCtx, id); err != nil {
				return nil, fmt.Errorf("deleting rejected grant: %w", err)
			}
			return nil, nil
		}
		if !rejected && usable {
			return g, nil
		}
		return nil, nil
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {g.RefreshToken},
		"client_id":     {c.cfg.ClientID},
	}
	if c.cfg.ClientSecret != "" {
		form.Set("client_secret", c.cfg.ClientSecret)
	}
	tok, err := c.postToken(runCtx, g.Endpoints.Token, form)
	var oe *oauth.Error
	if errors.As(err, &oe) && oe.Code == "invalid_grant" {
		if derr := c.store.Delete(runCtx, id); derr != nil {
			return nil, fmt.Errorf("deleting rejected grant: %w", derr)
		}
		return nil, nil
	}
	if err != nil {
		if !rejected && usable {
			return g, nil
		}
		return nil, fmt.Errorf("refreshing Google ID token for %s: %w", g.Resource, err)
	}
	if tok.IDToken == "" {
		return nil, fmt.Errorf("refreshing Google ID token for %s: token endpoint returned no id_token", g.Resource)
	}
	claims, err := parseJWTClaims(tok.IDToken)
	if err != nil {
		return nil, fmt.Errorf("parsing refreshed Google ID token: %w", err)
	}
	refreshedNow := c.clock().UTC()
	expiresAt := claims.Expiry
	if expiresAt.IsZero() {
		expiresAt = expiryFromSeconds(refreshedNow, tok.ExpiresIn)
	}
	g.AccessToken = tok.IDToken
	if tok.RefreshToken != "" {
		g.RefreshToken = tok.RefreshToken
	}
	g.Refreshable = g.RefreshToken != ""
	g.ExpiresAt = expiresAt
	if tok.Scope != "" {
		g.GrantedScopes = parseScopeField(tok.Scope)
	}

	putCtx, cancelPut := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancelPut()
	if err := c.store.Put(putCtx, *g); err != nil {
		return nil, fmt.Errorf("storing refreshed grant: %w", err)
	}
	return g, nil
}

func (c *Client) signInBrowser(ctx context.Context, endpoints oauth.Endpoints, scopes []string, nonce string, offline bool, opts SignInOptions) (*tokenResponse, error) {
	if endpoints.Authorization == "" {
		return nil, fmt.Errorf("%w: %s", oauth.ErrNoAuthorizationEndpoint, endpoints.Issuer)
	}
	if err := checkSecureURL(endpoints.Authorization); err != nil {
		return nil, err
	}
	if err := checkSecureURL(endpoints.Token); err != nil {
		return nil, err
	}
	redirectPath := cmp.Or(opts.RedirectPath, defaultRedirectPath)
	if !strings.HasPrefix(redirectPath, "/") {
		return nil, fmt.Errorf("invalid redirect path %q", redirectPath)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("starting loopback listener: %w", err)
	}
	redirectURI := fmt.Sprintf("http://%s%s", lis.Addr(), redirectPath)
	state := rand.Text()
	verifier := rand.Text() + rand.Text()

	authURL, err := url.Parse(endpoints.Authorization)
	if err != nil {
		closeAndLog(ctx, lis, "loopback listener")
		return nil, fmt.Errorf("invalid authorization endpoint: %w", err)
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", strings.Join(scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", pkceChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	if offline {
		q.Set("access_type", "offline")
		q.Set("prompt", "consent select_account")
	} else {
		q.Set("prompt", "select_account")
	}
	authURL.RawQuery = q.Encode()

	type redirectResult struct {
		code string
		err  error
	}
	results := make(chan redirectResult, 1)
	var once sync.Once
	deliver := func(r redirectResult) { once.Do(func() { results <- r }) }

	mux := http.NewServeMux()
	mux.HandleFunc(redirectPath, func(w http.ResponseWriter, r *http.Request) {
		code, err := parseRedirect(r.URL.Query(), state, endpoints)
		var oe *oauth.Error
		switch {
		case errors.As(err, &oe):
			deliver(redirectResult{err: err})
			http.Error(w, "Authorization was not granted. You can close this tab.", http.StatusForbidden)
		case err != nil:
			http.Error(w, fmt.Sprintf("Authorization failed: %v. You can close this tab.", err), http.StatusBadRequest)
		default:
			deliver(redirectResult{code: code})
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if _, werr := io.WriteString(w, "Authorized. You can close this tab.\n"); werr != nil {
				slog.DebugContext(ctx, "writing loopback redirect response", "error", werr)
			}
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if serr := srv.Serve(lis); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			deliver(redirectResult{err: serr})
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutdownCtx); serr != nil {
			slog.DebugContext(ctx, "shutting down loopback server", "error", serr)
		}
	}()

	opts.ShowURL(authURL.String())
	var res redirectResult
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for authorization: %w", ctx.Err())
	case res = <-results:
	}
	if res.err != nil {
		return nil, res.err
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"client_id":     {c.cfg.ClientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	if c.cfg.ClientSecret != "" {
		form.Set("client_secret", c.cfg.ClientSecret)
	}
	return c.postToken(ctx, endpoints.Token, form)
}

func parseRedirect(query url.Values, expectedState string, endpoints oauth.Endpoints) (string, error) {
	if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(expectedState)) != 1 {
		return "", errors.New("authorization response has an unexpected state")
	}
	iss, hasIss := query["iss"]
	switch {
	case hasIss && (len(iss) != 1 || !sameIssuer(iss[0], endpoints.Issuer)):
		return "", fmt.Errorf("authorization response is from issuer %q, want %q", strings.Join(iss, ", "), endpoints.Issuer)
	case !hasIss && endpoints.AuthorizationResponseIss:
		return "", fmt.Errorf("authorization response from %s has no iss parameter", endpoints.Issuer)
	}
	if code := query.Get("error"); code != "" {
		return "", &oauth.Error{Code: code, Description: query.Get("error_description")}
	}
	code := query.Get("code")
	if code == "" {
		return "", errors.New("authorization response has no code")
	}
	return code, nil
}

func (c *Client) exchangeIDToken(ctx context.Context, tokenEndpoint, idToken string) (*tokenResponse, error) {
	form := url.Values{
		"grant_type":         {GrantTokenExchange},
		"subject_token":      {idToken},
		"subject_token_type": {TokenTypeIDToken},
	}
	tok, err := c.postToken(ctx, tokenEndpoint, form)
	if err != nil {
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("token exchange endpoint %s returned no access_token", tokenEndpoint)
	}
	if tok.TokenType != "" && !strings.EqualFold(tok.TokenType, "bearer") {
		return nil, fmt.Errorf("token exchange endpoint %s returned unsupported token_type %q", tokenEndpoint, tok.TokenType)
	}
	return tok, nil
}

type tokenResponse struct {
	AccessToken  string  `json:"access_token"`
	IDToken      string  `json:"id_token"`
	RefreshToken string  `json:"refresh_token"`
	TokenType    string  `json:"token_type"`
	ExpiresIn    float64 `json:"expires_in"`
	Scope        string  `json:"scope"`
	Error        string  `json:"error"`
	Description  string  `json:"error_description"`
}

func (c *Client) postToken(ctx context.Context, endpoint string, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer closeAndLog(ctx, resp.Body, "token response body")

	var out tokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenResponseBytes)).Decode(&out); err != nil {
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("POST %s: HTTP %d", endpoint, resp.StatusCode)
		}
		return nil, fmt.Errorf("decoding token response from %s: %w", endpoint, err)
	}
	if out.Error != "" {
		return nil, &oauth.Error{Code: out.Error, Description: out.Description}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST %s: HTTP %d", endpoint, resp.StatusCode)
	}
	return &out, nil
}

type exchangeMetadata struct {
	TokenEndpoint      string
	RevocationEndpoint string
}

type protectedResourceDoc struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
}

type authServerDoc struct {
	Issuer              string   `json:"issuer"`
	TokenEndpoint       string   `json:"token_endpoint"`
	RevocationEndpoint  string   `json:"revocation_endpoint"`
	GrantTypesSupported []string `json:"grant_types_supported"`
}

// discoverTokenExchange probes resource's RFC 9728 protected resource metadata
// and RFC 8414 authorization server metadata for RFC 8693 token exchange
// support. Any absence or failure returns nil so direct Google OIDC sign-in
// proceeds.
func (c *Client) discoverTokenExchange(ctx context.Context, resource string) *exchangeMetadata {
	u, err := url.Parse(resource)
	if err != nil || u.Host == "" {
		return nil
	}
	noLoopback := !isLoopbackURL(resource)
	var prm *protectedResourceDoc
	for _, candidate := range resourceMetadataURLs(u) {
		var doc protectedResourceDoc
		if err := c.getJSON(ctx, candidate, true, noLoopback, &doc); err != nil {
			continue
		}
		if doc.Resource == "" || len(doc.AuthorizationServers) == 0 {
			continue
		}
		if !(oauth.Grant{Resource: doc.Resource}).Covers(resource) {
			continue
		}
		prm = &doc
		break
	}
	if prm == nil {
		return nil
	}
	tried := 0
	for _, issuer := range prm.AuthorizationServers {
		if tried >= maxAuthServers {
			break
		}
		tried++
		for _, metaURL := range serverMetadataURLs(issuer) {
			var doc authServerDoc
			if err := c.getJSON(ctx, metaURL, false, noLoopback, &doc); err != nil {
				continue
			}
			if !sameIssuer(doc.Issuer, issuer) {
				continue
			}
			if !slices.Contains(doc.GrantTypesSupported, GrantTokenExchange) || doc.TokenEndpoint == "" {
				break
			}
			if err := checkEndpointURL(doc.TokenEndpoint, noLoopback); err != nil {
				break
			}
			if doc.RevocationEndpoint != "" && checkEndpointURL(doc.RevocationEndpoint, noLoopback) != nil {
				doc.RevocationEndpoint = ""
			}
			return &exchangeMetadata{
				TokenEndpoint:      doc.TokenEndpoint,
				RevocationEndpoint: doc.RevocationEndpoint,
			}
		}
	}
	return nil
}

type oidcMetadata struct {
	Issuer                   string `json:"issuer"`
	AuthorizationEndpoint    string `json:"authorization_endpoint"`
	TokenEndpoint            string `json:"token_endpoint"`
	RevocationEndpoint       string `json:"revocation_endpoint"`
	AuthorizationResponseIss bool   `json:"authorization_response_iss_parameter_supported"`
}

func (m *oidcMetadata) endpoints() oauth.Endpoints {
	return oauth.Endpoints{
		Issuer:                   m.Issuer,
		Authorization:            m.AuthorizationEndpoint,
		Token:                    m.TokenEndpoint,
		Revocation:               m.RevocationEndpoint,
		AuthorizationResponseIss: m.AuthorizationResponseIss,
	}
}

func (c *Client) fetchGoogleMetadata(ctx context.Context) (*oidcMetadata, error) {
	c.mu.Lock()
	if c.googleMeta != nil {
		m := c.googleMeta
		c.mu.Unlock()
		return m, nil
	}
	c.mu.Unlock()

	var m oidcMetadata
	if err := c.getJSON(ctx, c.cfg.DiscoveryURL, false, false, &m); err != nil {
		return nil, err
	}
	if !sameIssuer(m.Issuer, c.cfg.Issuer) {
		return nil, fmt.Errorf("metadata at %s names issuer %q, want %q", c.cfg.DiscoveryURL, m.Issuer, c.cfg.Issuer)
	}
	c.mu.Lock()
	c.googleMeta = &m
	c.mu.Unlock()
	return &m, nil
}

func (c *Client) isGoogleTokenEndpoint(ctx context.Context, endpoint string) bool {
	if endpoint == "" {
		return false
	}
	meta, err := c.fetchGoogleMetadata(ctx)
	if err != nil {
		return false
	}
	return sameEndpoint(endpoint, meta.TokenEndpoint)
}

func (c *Client) getJSON(ctx context.Context, rawURL string, sameOrigin, noLoopback bool, out any) error {
	if err := checkEndpointURL(rawURL, noLoopback); err != nil {
		return err
	}
	hc := *c.httpClient
	start := originOf(rawURL)
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if sameOrigin && originOf(req.URL.String()) != start {
			return fmt.Errorf("cross-origin redirect from %s to %s refused", rawURL, req.URL)
		}
		return checkEndpointURL(req.URL.String(), noLoopback)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer closeAndLog(ctx, resp.Body, "metadata response body")
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBytes)).Decode(out)
}

func (c *Client) saveGrant(ctx context.Context, grant oauth.Grant) error {
	if c.store == nil {
		return nil
	}
	unlock, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	putCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()

	// Remove narrower grants for the same issuer, client, and resource so
	// subsequent lookups pick the new grant unambiguously.
	if existing, err := c.store.List(putCtx); err == nil {
		for _, g := range existing {
			if g.ID() != grant.ID() &&
				sameIssuer(g.Issuer, grant.Issuer) &&
				g.ClientID == grant.ClientID &&
				oauth.NormalizeResource(g.Resource) == grant.Resource &&
				containsAll(grant.Scopes, g.Scopes) {
				if derr := c.store.Delete(putCtx, g.ID()); derr != nil {
					slog.DebugContext(ctx, "deleting superseded grant", "error", derr)
				}
			}
		}
	}
	return c.store.Put(putCtx, grant)
}

func (c *Client) lock(ctx context.Context) (func(), error) {
	if c.locker == nil {
		return func() {}, nil
	}
	return c.locker.Lock(ctx)
}

func (c *Client) clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

type jwtClaims struct {
	Nonce  string
	Expiry time.Time
}

func parseJWTClaims(token string) (jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return jwtClaims{}, errors.New("not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtClaims{}, fmt.Errorf("decoding JWT payload: %w", err)
	}
	var payload struct {
		Nonce string  `json:"nonce"`
		Exp   float64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return jwtClaims{}, fmt.Errorf("unmarshaling JWT payload: %w", err)
	}
	var expiry time.Time
	if payload.Exp > 0 && !math.IsNaN(payload.Exp) && !math.IsInf(payload.Exp, 0) {
		expiry = time.Unix(int64(payload.Exp), 0).UTC()
	}
	return jwtClaims{Nonce: payload.Nonce, Expiry: expiry}, nil
}

func expiryFromSeconds(now time.Time, seconds float64) time.Time {
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return time.Time{}
	}
	d := time.Duration(min(seconds, maxLifetime.Seconds())) * time.Second
	return now.Add(d).UTC()
}

func resolveScopes(override, required []string) []string {
	switch {
	case len(override) > 0:
		return normalizeScopes(override)
	case len(required) > 0:
		return normalizeScopes(required)
	default:
		return normalizeScopes(DefaultScopes)
	}
}

func normalizeScopes(scopes []string) []string {
	var out []string
	for _, s := range scopes {
		out = append(out, strings.Fields(s)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func parseScopeField(raw string) []string {
	if raw == "" {
		return nil
	}
	return normalizeScopes([]string{raw})
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func needsRefresh(g *oauth.Grant, now time.Time) bool {
	return g.AccessToken == "" || (!g.ExpiresAt.IsZero() && !now.Add(refreshSkew).Before(g.ExpiresAt))
}

func expired(g *oauth.Grant, now time.Time) bool {
	return !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt)
}

func pkceChallenge(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func sameIssuer(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

func sameEndpoint(a, b string) bool {
	return oauth.NormalizeResource(a) == oauth.NormalizeResource(b)
}

func originOf(raw string) string {
	u, err := url.Parse(oauth.NormalizeResource(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func checkSecureURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" && isLoopbackURL(raw) {
		return nil
	}
	return fmt.Errorf("refusing non-HTTPS URL %q", raw)
}

func checkEndpointURL(raw string, noLoopback bool) error {
	if err := checkSecureURL(raw); err != nil {
		return err
	}
	if noLoopback && isLoopbackURL(raw) {
		return fmt.Errorf("refusing loopback URL %q for a non-loopback agent", raw)
	}
	return nil
}

func resourceMetadataURLs(target *url.URL) []string {
	origin := target.Scheme + "://" + target.Host
	p := strings.TrimSuffix(target.EscapedPath(), "/")
	var urls []string
	segments := 0
	for p != "" && p != "/" && segments < maxResourceSegments {
		urls = append(urls, origin+wellKnownResourceMetadata+p)
		segments++
		i := strings.LastIndex(p, "/")
		if i <= 0 {
			break
		}
		p = p[:i]
	}
	urls = append(urls, origin+wellKnownResourceMetadata)
	return urls
}

func serverMetadataURLs(issuer string) []string {
	u, err := url.Parse(strings.TrimSuffix(issuer, "/"))
	if err != nil || u.Host == "" {
		return nil
	}
	origin := u.Scheme + "://" + u.Host
	p := strings.TrimSuffix(u.EscapedPath(), "/")
	if p == "" {
		return []string{origin + wellKnownServerMetadata}
	}
	return []string{
		origin + wellKnownServerMetadata + p,
		origin + p + wellKnownServerMetadata,
	}
}

func closeAndLog(ctx context.Context, c io.Closer, what string) {
	if err := c.Close(); err != nil {
		slog.DebugContext(ctx, "closing "+what, "error", err)
	}
}

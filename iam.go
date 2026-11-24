// Copyright 2026 Hanzo AI, Inc.
// SPDX-License-Identifier: MIT OR Apache-2.0

package zip

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	fiber "github.com/zap-proto/fiber/v3"
)

// Default Hanzo IAM endpoints (verified against https://hanzo.id/.well-known/openid-configuration).
const (
	DefaultIAMIssuer       = "https://hanzo.id"
	DefaultIAMCookieName   = "hanzo_iam_session"
	DefaultIAMLoginPath    = "/auth/login"
	DefaultIAMCallbackPath = "/callback"
	DefaultIAMLogoutPath   = "/auth/logout"
)

// IAMConfig configures first-class Hanzo IAM OIDC PKCE + JWKS authentication
// for any zip service via [IAM] or [UseIAM].
//
// Zero external dependencies: RS256/RS512 and ES256/ES384/ES512 verification
// uses Go's standard crypto packages directly. Verified claims populate the
// canonical HIP-0026 identity headers (X-User-Id, X-Org-Id, X-User-Owner,
// X-User-IsAdmin, etc.) after stripping any client-supplied copies, so
// [Ctx.User], [Ctx.Org], [Ctx.IsAdmin], and [CallerOf] work automatically.
type IAMConfig struct {
	// Issuer is the OIDC issuer URL (default "https://hanzo.id").
	Issuer string
	// JWKSURL overrides the JWKS endpoint (default "<Issuer>/v1/iam/.well-known/jwks").
	JWKSURL string
	// AuthorizeURL overrides the authorization endpoint (default "<Issuer>/v1/iam/oauth/authorize").
	AuthorizeURL string
	// TokenURL overrides the token endpoint (default "<Issuer>/v1/iam/oauth/token").
	TokenURL string
	// ClientID is the OAuth2 client ID registered in Hanzo IAM.
	ClientID string
	// ClientSecret is optional; PKCE S256 works for public and confidential clients.
	ClientSecret string
	// RedirectURI overrides the callback URL sent to AuthorizeURL. When empty,
	// derived from the incoming request scheme + Host + CallbackPath.
	RedirectURI string
	// Audience, when non-empty, requires the JWT `aud` claim to contain it.
	Audience string
	// Scopes defaults to "openid profile email".
	Scopes string
	// CookieName is the HttpOnly session cookie name (default "hanzo_iam_session").
	CookieName string
	// CookieDomain optionally sets the Domain attribute on session cookies.
	CookieDomain string
	// LoginPath starts the OIDC PKCE redirect flow (default "/auth/login").
	LoginPath string
	// CallbackPath redeems the authorization code (default "/callback").
	CallbackPath string
	// LogoutPath clears the session cookie (default "/auth/logout").
	LogoutPath string
	// SkipPaths are paths or prefixes (trailing "/") bypassed without auth.
	// SpecPath, DocsPath, LoginPath, CallbackPath, LogoutPath are always skipped.
	SkipPaths []string
	// Optional allows unauthenticated requests through after stripping untrusted
	// identity headers (handlers can inspect [IAMFrom] or [Ctx.User]).
	Optional bool
	// BrowserRedirect controls whether unauthenticated HTML browser requests
	// receive a 302 redirect to LoginPath (default true when nil). API/JSON
	// requests always receive 401 RFC 9457 Problem Details + WWW-Authenticate.
	BrowserRedirect *bool
	// HTTPClient is used for JWKS and token redemption (default 10s timeout).
	HTTPClient *http.Client
	// KeyFunc optionally resolves JWT signing keys directly (useful in tests or
	// offline verification). When nil, keys are fetched and cached from JWKSURL.
	KeyFunc func(kid string) (crypto.PublicKey, error)
}

// IAMPrincipal is the verified identity attached to a request by [IAM].
type IAMPrincipal struct {
	Sub        string
	Org        string
	Owner      string
	Username   string
	Email      string
	Project    string
	SuperAdmin bool // true iff Owner == "admin" (never derived from org isAdmin)
	OrgAdmin   bool // true iff org-level isAdmin claim is true
	Token      string
}

type iamLocalKey struct{}

// IAMFrom returns the verified [IAMPrincipal] attached by [IAM], if present.
func IAMFrom(c *Ctx) (*IAMPrincipal, bool) {
	if c == nil || c.fc == nil {
		return nil, false
	}
	p, ok := c.fc.Locals(iamLocalKey{}).(*IAMPrincipal)
	return p, ok && p != nil
}

// UseIAM installs [IAM] as top-level middleware on app.
func UseIAM(app *App, cfg IAMConfig) {
	app.Use(IAM(cfg))
}

// IAM returns a zero-dependency zip middleware that verifies Hanzo IAM Bearer
// JWTs and HttpOnly session cookies, handles OIDC PKCE login/callback/logout,
// strips spoofed incoming identity headers, and injects verified HIP-0026
// identity headers for downstream handlers.
func IAM(cfg IAMConfig) Handler {
	a := newIAMAuth(cfg)
	return a.handle
}

type iamAuth struct {
	cfg             IAMConfig
	browserRedirect bool
	client          *http.Client
	jwks            *jwksCache
}

func newIAMAuth(cfg IAMConfig) *iamAuth {
	if cfg.Issuer == "" {
		cfg.Issuer = DefaultIAMIssuer
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.JWKSURL == "" {
		cfg.JWKSURL = cfg.Issuer + "/v1/iam/.well-known/jwks"
	}
	if cfg.AuthorizeURL == "" {
		cfg.AuthorizeURL = cfg.Issuer + "/v1/iam/oauth/authorize"
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = cfg.Issuer + "/v1/iam/oauth/token"
	}
	if cfg.Scopes == "" {
		cfg.Scopes = "openid profile email"
	}
	if cfg.CookieName == "" {
		cfg.CookieName = DefaultIAMCookieName
	}
	if cfg.LoginPath == "" {
		cfg.LoginPath = DefaultIAMLoginPath
	}
	if cfg.CallbackPath == "" {
		cfg.CallbackPath = DefaultIAMCallbackPath
	}
	if cfg.LogoutPath == "" {
		cfg.LogoutPath = DefaultIAMLogoutPath
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	redir := true
	if cfg.BrowserRedirect != nil {
		redir = *cfg.BrowserRedirect
	}
	return &iamAuth{
		cfg:             cfg,
		browserRedirect: redir,
		client:          client,
		jwks:            newJWKSCache(cfg.JWKSURL, client, 10*time.Minute),
	}
}

func (a *iamAuth) handle(c *Ctx) error {
	// ALWAYS strip spoofable incoming identity headers before any branch runs.
	stripIdentityHeaders(c)

	path := c.Path()
	switch path {
	case a.cfg.LoginPath:
		return a.handleLogin(c)
	case a.cfg.CallbackPath:
		return a.handleCallback(c)
	case a.cfg.LogoutPath:
		return a.handleLogout(c)
	}

	// Extract token from Authorization: Bearer or session cookie.
	token := bearerToken(c.Header("Authorization"))
	if token == "" {
		token = c.fc.Cookies(a.cfg.CookieName)
	}

	if token != "" {
		if principal, err := a.verifyToken(c.Context(), token); err == nil {
			attachPrincipal(c, principal)
			return c.Continue()
		}
		// Invalid cookie on an optional/skipped route should not block, but on a
		// protected route it fails auth below.
	}

	if a.isSkipped(path) || a.cfg.Optional {
		return c.Continue()
	}

	if a.browserRedirect && wantsHTML(c) && a.cfg.ClientID != "" {
		next := c.fc.OriginalURL()
		if next == "" {
			next = path
		}
		target := a.cfg.LoginPath + "?next=" + url.QueryEscape(sanitizeLocalRedirect(next))
		return c.fc.Redirect().Status(http.StatusFound).To(target)
	}

	c.SetHeader("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s"`, a.cfg.Issuer))
	return ErrUnauthorized("authentication required")
}

func (a *iamAuth) handleLogin(c *Ctx) error {
	if a.cfg.ClientID == "" {
		return ErrInternal("IAM client_id is not configured")
	}
	state, err := randomURLToken(24)
	if err != nil {
		return ErrInternal("failed to generate state")
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		return ErrInternal("failed to generate pkce verifier")
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	next := sanitizeLocalRedirect(c.Query("next"))
	if next == "/" {
		if r := c.Query("redirect"); r != "" {
			next = sanitizeLocalRedirect(r)
		}
	}

	txVal := base64.RawURLEncoding.EncodeToString([]byte(state + "|" + verifier + "|" + next))
	c.fc.Cookie(&fiber.Cookie{
		Name:     a.cfg.CookieName + "_tx",
		Value:    txVal,
		Path:     "/",
		Domain:   a.cfg.CookieDomain,
		MaxAge:   600,
		HTTPOnly: true,
		Secure:   isSecureRequest(c),
		SameSite: fiber.CookieSameSiteLaxMode,
	})

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", a.cfg.ClientID)
	q.Set("redirect_uri", a.redirectURI(c))
	q.Set("scope", a.cfg.Scopes)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	return c.fc.Redirect().Status(http.StatusFound).To(a.cfg.AuthorizeURL + "?" + q.Encode())
}

func (a *iamAuth) handleCallback(c *Ctx) error {
	if errCode := c.Query("error"); errCode != "" {
		desc := c.Query("error_description")
		if desc == "" {
			desc = errCode
		}
		return ErrUnauthorized("IAM login failed: " + desc)
	}
	code := c.Query("code")
	state := c.Query("state")
	if code == "" || state == "" {
		return ErrBadRequest("missing code or state")
	}

	txCookie := c.fc.Cookies(a.cfg.CookieName + "_tx")
	// Always clear the transaction cookie after reading it.
	c.fc.Cookie(&fiber.Cookie{
		Name:     a.cfg.CookieName + "_tx",
		Value:    "",
		Path:     "/",
		Domain:   a.cfg.CookieDomain,
		MaxAge:   -1,
		HTTPOnly: true,
		Secure:   isSecureRequest(c),
		SameSite: fiber.CookieSameSiteLaxMode,
	})

	rawTx, err := base64.RawURLEncoding.DecodeString(txCookie)
	if err != nil {
		return ErrUnauthorized("invalid login transaction")
	}
	parts := strings.SplitN(string(rawTx), "|", 3)
	if len(parts) != 3 || !hmac.Equal([]byte(parts[0]), []byte(state)) {
		return ErrUnauthorized("invalid OAuth state")
	}
	verifier := parts[1]
	next := sanitizeLocalRedirect(parts[2])

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", a.cfg.ClientID)
	form.Set("redirect_uri", a.redirectURI(c))
	form.Set("code_verifier", verifier)
	if a.cfg.ClientSecret != "" {
		form.Set("client_secret", a.cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(c.Context(), http.MethodPost, a.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return ErrInternal("failed to build token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return Errorf(http.StatusBadGateway, "IAM token exchange failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ErrUnauthorized("IAM token exchange rejected")
	}

	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return ErrUnauthorized("invalid IAM token response")
	}
	jwtStr := tok.AccessToken
	if jwtStr == "" {
		jwtStr = tok.IDToken
	}
	if jwtStr == "" {
		return ErrUnauthorized("IAM returned empty token")
	}
	if _, err := a.verifyToken(c.Context(), jwtStr); err != nil {
		return ErrUnauthorized("IAM token verification failed")
	}

	maxAge := tok.ExpiresIn
	if maxAge <= 0 {
		maxAge = 3600
	}
	c.fc.Cookie(&fiber.Cookie{
		Name:     a.cfg.CookieName,
		Value:    jwtStr,
		Path:     "/",
		Domain:   a.cfg.CookieDomain,
		MaxAge:   maxAge,
		HTTPOnly: true,
		Secure:   isSecureRequest(c),
		SameSite: fiber.CookieSameSiteLaxMode,
	})
	return c.fc.Redirect().Status(http.StatusFound).To(next)
}

func (a *iamAuth) handleLogout(c *Ctx) error {
	for _, name := range []string{a.cfg.CookieName, a.cfg.CookieName + "_tx"} {
		c.fc.Cookie(&fiber.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			Domain:   a.cfg.CookieDomain,
			MaxAge:   -1,
			HTTPOnly: true,
			Secure:   isSecureRequest(c),
			SameSite: fiber.CookieSameSiteLaxMode,
		})
	}
	if next := c.Query("next"); next != "" {
		return c.fc.Redirect().Status(http.StatusFound).To(sanitizeLocalRedirect(next))
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

func (a *iamAuth) redirectURI(c *Ctx) string {
	if a.cfg.RedirectURI != "" {
		return a.cfg.RedirectURI
	}
	scheme := "http"
	if isSecureRequest(c) {
		scheme = "https"
	}
	return scheme + "://" + c.Host() + a.cfg.CallbackPath
}

func (a *iamAuth) isSkipped(path string) bool {
	if path == SpecPath || path == DocsPath || path == PluginPath {
		return true
	}
	for _, s := range a.cfg.SkipPaths {
		if s == "" {
			continue
		}
		if strings.HasSuffix(s, "/") {
			if strings.HasPrefix(path, s) {
				return true
			}
		} else if path == s {
			return true
		}
	}
	return false
}

func stripIdentityHeaders(c *Ctx) {
	h := &c.fc.Request().Header
	for _, name := range identityHeaders {
		if name == HeaderRequestID {
			continue
		}
		h.Del(name)
	}
}

func attachPrincipal(c *Ctx, p *IAMPrincipal) {
	c.fc.Locals(iamLocalKey{}, p)
	h := &c.fc.Request().Header
	if p.Sub != "" {
		h.Set(HeaderUser, p.Sub)
	}
	if p.Username != "" {
		h.Set(HeaderUserName, p.Username)
	}
	if p.Email != "" {
		h.Set(HeaderUserEmail, p.Email)
	}
	if p.Org != "" {
		h.Set(HeaderOrg, p.Org)
	}
	if p.Owner != "" {
		h.Set(HeaderUserOwner, p.Owner)
	}
	if p.Project != "" {
		h.Set(HeaderProject, p.Project)
	}
	if p.SuperAdmin {
		h.Set(HeaderUserAdmin, "true")
	} else {
		h.Set(HeaderUserAdmin, "false")
	}
	if p.OrgAdmin {
		h.Set(HeaderUserOrgAdmin, "true")
	} else {
		h.Set(HeaderUserOrgAdmin, "false")
	}
}

func bearerToken(authHeader string) string {
	if len(authHeader) < 7 || !strings.EqualFold(authHeader[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(authHeader[7:])
}

func wantsHTML(c *Ctx) bool {
	if c.Method() != http.MethodGet && c.Method() != http.MethodHead {
		return false
	}
	accept := c.Header("Accept")
	return strings.Contains(accept, "text/html")
}

func isSecureRequest(c *Ctx) bool {
	if strings.EqualFold(c.Header("X-Forwarded-Proto"), "https") {
		return true
	}
	return c.fc.Protocol() == "https"
}

func sanitizeLocalRedirect(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, `/\`) {
		return "/"
	}
	return raw
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ----- Zero-dependency JWT + JWKS verification (RS256/RS512, ES256/ES384/ES512) -----

func (a *iamAuth) verifyToken(ctx context.Context, raw string) (*IAMPrincipal, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed jwt")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid jwt header")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, errors.New("invalid jwt header json")
	}
	if !isAllowedJWTAlg(hdr.Alg) {
		return nil, fmt.Errorf("unsupported jwt alg %q", hdr.Alg)
	}

	var pub crypto.PublicKey
	if a.cfg.KeyFunc != nil {
		pub, err = a.cfg.KeyFunc(hdr.Kid)
	} else {
		pub, err = a.jwks.key(ctx, hdr.Kid)
	}
	if err != nil || pub == nil {
		return nil, errors.New("signing key not found")
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("invalid jwt signature encoding")
	}
	signingInput := []byte(parts[0] + "." + parts[1])
	if err := verifyJWTSignature(hdr.Alg, pub, signingInput, sig); err != nil {
		return nil, err
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid jwt payload")
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, errors.New("invalid jwt payload json")
	}

	now := time.Now().Unix()
	const leeway = int64(30)
	if exp, ok := claimInt64(claims, "exp"); !ok || now > exp+leeway {
		return nil, errors.New("jwt expired")
	}
	if nbf, ok := claimInt64(claims, "nbf"); ok && now+leeway < nbf {
		return nil, errors.New("jwt not yet valid")
	}
	if a.cfg.Issuer != "" {
		iss := strings.TrimRight(claimString(claims, "iss"), "/")
		if iss != a.cfg.Issuer {
			return nil, errors.New("jwt issuer mismatch")
		}
	}
	if a.cfg.Audience != "" && !claimHasAudience(claims, a.cfg.Audience) {
		return nil, errors.New("jwt audience mismatch")
	}

	owner := claimString(claims, "owner")
	org := claimString(claims, "org")
	if org == "" {
		org = claimString(claims, "organization")
	}
	if org == "" {
		org = owner
	}
	username := claimString(claims, "preferred_username")
	if username == "" {
		username = claimString(claims, "name")
	}
	project := claimString(claims, "project")
	if project == "" {
		project = claimString(claims, "project_id")
	}

	return &IAMPrincipal{
		Sub:        claimString(claims, "sub"),
		Org:        org,
		Owner:      owner,
		Username:   username,
		Email:      claimString(claims, "email"),
		Project:    project,
		SuperAdmin: owner == "admin",
		OrgAdmin:   claimBool(claims, "isAdmin"),
		Token:      raw,
	}, nil
}

func isAllowedJWTAlg(alg string) bool {
	switch alg {
	case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512":
		return true
	}
	return false
}

func verifyJWTSignature(alg string, pub crypto.PublicKey, input, sig []byte) error {
	var h hash.Hash
	var ch crypto.Hash
	switch alg {
	case "RS256", "ES256":
		h, ch = sha256.New(), crypto.SHA256
	case "RS384", "ES384":
		h, ch = sha512.New384(), crypto.SHA384
	case "RS512", "ES512":
		h, ch = sha512.New(), crypto.SHA512
	default:
		return errors.New("unsupported alg")
	}
	_, _ = h.Write(input)
	digest := h.Sum(nil)

	if strings.HasPrefix(alg, "RS") {
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return errors.New("key type mismatch for RSA")
		}
		return rsa.VerifyPKCS1v15(rsaPub, ch, digest, sig)
	}

	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("key type mismatch for ECDSA")
	}
	keySize := (ecPub.Curve.Params().BitSize + 7) / 8
	if len(sig) != 2*keySize {
		return errors.New("invalid ECDSA signature length")
	}
	r := new(big.Int).SetBytes(sig[:keySize])
	s := new(big.Int).SetBytes(sig[keySize:])
	if !ecdsa.Verify(ecPub, digest, r, s) {
		return errors.New("invalid ECDSA signature")
	}
	return nil
}

func claimString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func claimBool(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func claimInt64(m map[string]any, key string) (int64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func claimHasAudience(m map[string]any, want string) bool {
	switch v := m["aud"].(type) {
	case string:
		return v == want
	case []any:
		for _, elem := range v {
			if s, ok := elem.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

type jwksCache struct {
	url    string
	client *http.Client
	ttl    time.Duration

	mu        sync.RWMutex
	keys      map[string]crypto.PublicKey
	single    crypto.PublicKey
	fetchedAt time.Time
}

func newJWKSCache(jwksURL string, client *http.Client, ttl time.Duration) *jwksCache {
	return &jwksCache{
		url:    jwksURL,
		client: client,
		ttl:    ttl,
		keys:   map[string]crypto.PublicKey{},
	}
}

func (c *jwksCache) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	c.mu.RLock()
	fresh := time.Since(c.fetchedAt) < c.ttl
	var found crypto.PublicKey
	if fresh {
		if kid != "" {
			found = c.keys[kid]
		} else {
			found = c.single
		}
	}
	c.mu.RUnlock()
	if found != nil {
		return found, nil
	}

	if err := c.refresh(ctx); err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if kid != "" {
		if k, ok := c.keys[kid]; ok {
			return k, nil
		}
		if len(c.keys) == 1 && c.single != nil {
			return c.single, nil
		}
		return nil, fmt.Errorf("kid %q not found in JWKS", kid)
	}
	if c.single != nil {
		return c.single, nil
	}
	return nil, errors.New("no usable key in JWKS")
}

func (c *jwksCache) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return err
	}
	parsed := make(map[string]crypto.PublicKey, len(doc.Keys))
	var first crypto.PublicKey
	for _, k := range doc.Keys {
		var pub crypto.PublicKey
		switch k.Kty {
		case "RSA":
			nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
			eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
			if err1 != nil || err2 != nil || len(nb) == 0 || len(eb) == 0 {
				continue
			}
			eVal := int(new(big.Int).SetBytes(eb).Int64())
			if eVal <= 0 {
				continue
			}
			pub = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eVal}
		case "EC":
			var curve elliptic.Curve
			switch k.Crv {
			case "P-256":
				curve = elliptic.P256()
			case "P-384":
				curve = elliptic.P384()
			case "P-521":
				curve = elliptic.P521()
			default:
				continue
			}
			xb, err1 := base64.RawURLEncoding.DecodeString(k.X)
			yb, err2 := base64.RawURLEncoding.DecodeString(k.Y)
			if err1 != nil || err2 != nil {
				continue
			}
			pub = &ecdsa.PublicKey{
				Curve: curve,
				X:     new(big.Int).SetBytes(xb),
				Y:     new(big.Int).SetBytes(yb),
			}
		default:
			continue
		}
		if first == nil {
			first = pub
		}
		if k.Kid != "" {
			parsed[k.Kid] = pub
		}
	}
	c.mu.Lock()
	c.keys = parsed
	if len(parsed) == 1 {
		for _, k := range parsed {
			c.single = k
		}
	} else {
		c.single = first
	}
	c.fetchedAt = time.Now()
	c.mu.Unlock()
	return nil
}

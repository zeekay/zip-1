// Copyright 2026 Hanzo AI, Inc.
// SPDX-License-Identifier: MIT OR Apache-2.0

package zip_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zap-proto/zip"
)

func signRS256(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	pay, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func signES256(t *testing.T, priv *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT", "kid": kid})
	pay, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func mockIdP(t *testing.T, rsaPriv *rsa.PrivateKey, ecPriv *ecdsa.PrivateKey) (*httptest.Server, *string) {
	t.Helper()
	var capturedChallenge string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/iam/.well-known/jwks":
			w.Header().Set("Content-Type", "application/json")
			n := base64.RawURLEncoding.EncodeToString(rsaPriv.PublicKey.N.Bytes())
			e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaPriv.PublicKey.E)).Bytes())
			x := base64.RawURLEncoding.EncodeToString(ecPriv.PublicKey.X.Bytes())
			y := base64.RawURLEncoding.EncodeToString(ecPriv.PublicKey.Y.Bytes())
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{"kty": "RSA", "kid": "rsa-1", "use": "sig", "alg": "RS256", "n": n, "e": e},
					{"kty": "EC", "kid": "ec-1", "use": "sig", "alg": "ES256", "crv": "P-256", "x": x, "y": y},
				},
			})
		case "/v1/iam/oauth/token":
			_ = r.ParseForm()
			verifier := r.FormValue("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
			if capturedChallenge != "" && gotChallenge != capturedChallenge {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			tok := signRS256(t, rsaPriv, "rsa-1", map[string]any{
				"iss":                srv.URL,
				"sub":                "u-42",
				"preferred_username": "alice",
				"email":              "alice@hanzo.ai",
				"owner":              "hanzo",
				"organization":       "hanzo",
				"isAdmin":            true, // org admin, NOT platform SuperAdmin
				"exp":                time.Now().Add(time.Hour).Unix(),
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": tok,
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &capturedChallenge
}

func TestIAM_OIDCPKCE_JWKS_HeaderStripping_And_SuperAdmin(t *testing.T) {
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	idp, capturedChallenge := mockIdP(t, rsaPriv, ecPriv)

	app := zip.New(zip.Config{AppName: "iam-test", DisableStartupMessage: true})
	zip.UseIAM(app, zip.IAMConfig{
		Issuer:     idp.URL,
		ClientID:   "hanzo-app",
		SkipPaths:  []string{"/healthz"},
		HTTPClient: idp.Client(),
	})
	app.Raw("GET", "/healthz", func(c *zip.Ctx) error {
		return c.JSON(200, map[string]any{
			"ok":      true,
			"spoofed": c.User(),
			"admin":   c.IsAdmin(),
		})
	})
	app.Raw("GET", "/v1/me", func(c *zip.Ctx) error {
		p, _ := zip.IAMFrom(c)
		return c.JSON(200, map[string]any{
			"user":       c.User(),
			"username":   c.UserName(),
			"email":      c.UserEmail(),
			"org":        c.Org(),
			"owner":      c.UserOwner(),
			"isAdmin":    c.IsAdmin(),
			"isOrgAdmin": c.IsOrgAdmin(),
			"superAdmin": p.SuperAdmin,
		})
	})

	// 1. Spoofed headers are stripped even on skipped paths.
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.Header.Set("X-User-Id", "evil")
	req.Header.Set("X-User-IsAdmin", "true")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	if res.StatusCode != 200 || body["spoofed"] != "" || body["admin"] != false {
		t.Fatalf("spoofed headers survived on skipped path: %v", body)
	}

	// 2. Unauthenticated API request returns 401 RFC 9457 Problem Details + WWW-Authenticate.
	req = httptest.NewRequest("GET", "/v1/me", nil)
	req.Header.Set("Accept", "application/json")
	res, err = app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 401 {
		t.Fatalf("API unauth status = %d, want 401", res.StatusCode)
	}
	if !strings.HasPrefix(res.Header.Get("WWW-Authenticate"), "Bearer ") {
		t.Errorf("missing WWW-Authenticate Bearer header: %q", res.Header.Get("WWW-Authenticate"))
	}

	// 3. Unauthenticated browser request 302-redirects to /auth/login?next=/v1/me.
	req = httptest.NewRequest("GET", "/v1/me", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	res, err = app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 302 || res.Header.Get("Location") != "/auth/login?next=%2Fv1%2Fme" {
		t.Fatalf("browser unauth = %d %q", res.StatusCode, res.Header.Get("Location"))
	}

	// 4. Full PKCE login -> callback -> session cookie -> authenticated /v1/me.
	req = httptest.NewRequest("GET", "http://app.hanzo.ai/auth/login?next=/v1/me", nil)
	res, err = app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 302 {
		t.Fatalf("/auth/login status = %d, want 302", res.StatusCode)
	}
	authURL, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if authURL.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("expected PKCE S256, got %v", authURL.Query())
	}
	*capturedChallenge = authURL.Query().Get("code_challenge")
	state := authURL.Query().Get("state")
	txCookies := res.Cookies()
	if len(txCookies) == 0 {
		t.Fatal("expected tx cookie from /auth/login")
	}

	cbReq := httptest.NewRequest("GET", "http://app.hanzo.ai/callback?code=abc123&state="+url.QueryEscape(state), nil)
	for _, ck := range txCookies {
		cbReq.AddCookie(ck)
	}
	cbRes, err := app.Test(cbReq)
	if err != nil {
		t.Fatal(err)
	}
	if cbRes.StatusCode != 302 || cbRes.Header.Get("Location") != "/v1/me" {
		b, _ := io.ReadAll(cbRes.Body)
		t.Fatalf("/callback failed: %d loc=%q body=%s", cbRes.StatusCode, cbRes.Header.Get("Location"), b)
	}
	var sessionCookie *http.Cookie
	for _, ck := range cbRes.Cookies() {
		if ck.Name == zip.DefaultIAMCookieName && ck.Value != "" {
			sessionCookie = ck
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly {
		t.Fatalf("missing HttpOnly session cookie: %v", cbRes.Cookies())
	}

	// Call /v1/me with session cookie + spoofed X-User-IsAdmin: true.
	meReq := httptest.NewRequest("GET", "/v1/me", nil)
	meReq.AddCookie(sessionCookie)
	meReq.Header.Set("X-User-IsAdmin", "true")
	meRes, err := app.Test(meReq)
	if err != nil {
		t.Fatal(err)
	}
	body = nil
	_ = json.NewDecoder(meRes.Body).Decode(&body)
	if meRes.StatusCode != 200 {
		t.Fatalf("/v1/me status = %d: %v", meRes.StatusCode, body)
	}
	if body["user"] != "u-42" || body["org"] != "hanzo" || body["isOrgAdmin"] != true {
		t.Errorf("unexpected claims: %v", body)
	}
	// CRITICAL: org isAdmin MUST NOT grant platform SuperAdmin!
	if body["isAdmin"] != false || body["superAdmin"] != false {
		t.Errorf("org isAdmin escalated to SuperAdmin! %v", body)
	}

	// 5. ES256 Bearer token with owner == "admin" grants SuperAdmin.
	adminJWT := signES256(t, ecPriv, "ec-1", map[string]any{
		"iss":                idp.URL,
		"sub":                "u-root",
		"preferred_username": "z",
		"owner":              "admin",
		"organization":       "admin",
		"exp":                time.Now().Add(time.Hour).Unix(),
	})
	adminReq := httptest.NewRequest("GET", "/v1/me", nil)
	adminReq.Header.Set("Authorization", "Bearer "+adminJWT)
	adminRes, err := app.Test(adminReq)
	if err != nil {
		t.Fatal(err)
	}
	body = nil
	_ = json.NewDecoder(adminRes.Body).Decode(&body)
	if adminRes.StatusCode != 200 || body["isAdmin"] != true || body["superAdmin"] != true {
		t.Fatalf("owner==admin did not grant SuperAdmin: status=%d body=%v", adminRes.StatusCode, body)
	}

	// 6. Expired & alg=none JWTs are rejected with 401.
	expJWT := signRS256(t, rsaPriv, "rsa-1", map[string]any{
		"iss": idp.URL,
		"sub": "u-old",
		"exp": time.Now().Add(-time.Hour).Unix(),
	})
	expReq := httptest.NewRequest("GET", "/v1/me", nil)
	expReq.Header.Set("Authorization", "Bearer "+expJWT)
	expRes, _ := app.Test(expReq)
	if expRes.StatusCode != 401 {
		t.Errorf("expired token status = %d, want 401", expRes.StatusCode)
	}

	noneHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	nonePay := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + idp.URL + `","sub":"evil","owner":"admin","exp":9999999999}`))
	noneReq := httptest.NewRequest("GET", "/v1/me", nil)
	noneReq.Header.Set("Authorization", "Bearer "+noneHdr+"."+nonePay+".")
	noneRes, _ := app.Test(noneReq)
	if noneRes.StatusCode != 401 {
		t.Errorf("alg=none token status = %d, want 401", noneRes.StatusCode)
	}

	// 7. Logout clears session cookie.
	outReq := httptest.NewRequest("POST", "/auth/logout", nil)
	outReq.AddCookie(sessionCookie)
	outRes, err := app.Test(outReq)
	if err != nil {
		t.Fatal(err)
	}
	if outRes.StatusCode != 200 {
		t.Fatalf("logout status = %d, want 200", outRes.StatusCode)
	}
	cleared := false
	for _, ck := range outRes.Cookies() {
		if ck.Name == zip.DefaultIAMCookieName && ck.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Errorf("logout did not clear session cookie: %v", outRes.Cookies())
	}
}

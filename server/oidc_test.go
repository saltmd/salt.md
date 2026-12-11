package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// oidcStub is an identity provider: discovery, keys, and a token endpoint
// that signs whatever claims the test sets, nonce and PKCE checked.
type oidcStub struct {
	issuer  string
	claims  map[string]any
	badSig  bool
	nonce   string
	chal    string
	sigKey  *rsa.PrivateKey
	testSrv *httptest.Server
}

func newOIDCStub(t *testing.T) *oidcStub {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	st := &oidcStub{sigKey: key}
	st.testSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeJSON(w, map[string]any{
				"issuer": st.issuer, "authorization_endpoint": st.issuer + "/authorize",
				"token_endpoint": st.issuer + "/token", "jwks_uri": st.issuer + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/keys":
			writeJSON(w, map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "use": "sig", "kid": "k", "alg": "RS256",
				"n": b64url(key.N.Bytes()), "e": b64url(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/token":
			r.ParseForm()
			if r.Form.Get("client_secret") != "secret" || sha256Sum(r.Form.Get("code_verifier")) != st.chal {
				http.Error(w, "bad request", 400)
				return
			}
			c := map[string]any{"iss": st.issuer, "aud": "salt", "nonce": st.nonce,
				"exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix()}
			for k, v := range st.claims {
				c[k] = v
			}
			body, _ := json.Marshal(c)
			data := b64url([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + b64url(body)
			sum := sha256.Sum256([]byte(data))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
			if st.badSig {
				sig[0] ^= 1
			}
			writeJSON(w, map[string]string{"access_token": "a", "token_type": "Bearer", "id_token": data + "." + b64url(sig)})
		}
	}))
	t.Cleanup(st.testSrv.Close)
	st.issuer = st.testSrv.URL
	return st
}

// signIn walks start and callback and returns the error code ("" when a
// session was created) and the signed-in account.
func (st *oidcStub) signIn(t *testing.T, s *Server, claims map[string]any) (code, uid string) {
	t.Helper()
	st.claims = claims
	start := httptest.NewRecorder()
	s.ServeHTTP(start, httptest.NewRequest("GET", "https://salt.example.test/api/oauth/oidc/start", nil))
	loc, err := url.Parse(start.Header().Get("Location"))
	if err != nil || loc.Query().Get("state") == "" {
		t.Fatalf("start: %d %s", start.Code, start.Header().Get("Location"))
	}
	st.nonce, st.chal = loc.Query().Get("nonce"), loc.Query().Get("code_challenge")
	req := httptest.NewRequest("GET", "https://salt.example.test/api/oauth/oidc/callback?code=c&state="+loc.Query().Get("state"), nil)
	for _, c := range start.Result().Cookies() {
		req.AddCookie(c)
	}
	cb := httptest.NewRecorder()
	s.ServeHTTP(cb, req)
	back, _ := url.Parse(cb.Header().Get("Location"))
	return back.Query().Get("oauthError"), sessionUser(s, cb)
}

func oidcServer(t *testing.T) (*Server, *oidcStub, string) {
	t.Helper()
	s := testServer(t)
	adminID, _ := signedIn(t, s, "admin@example.com")
	st := newOIDCStub(t)
	s.oidcHTTP = st.testSrv.Client()
	for k, v := range map[string]string{"public_base_url": "https://salt.example.test", settingOIDCName: "Pocket ID",
		settingOIDCIssuer: st.issuer, settingOIDCID: "salt", settingOIDCSecret: "secret", settingOIDCLink: "1"} {
		s.setSetting(k, v)
	}
	return s, st, adminID
}

func TestOIDCSignIn(t *testing.T) {
	s, st, adminID := oidcServer(t)
	who := func(sub, email string, verified any) map[string]any {
		return map[string]any{"sub": sub, "email": email, "email_verified": verified}
	}
	if code, uid := st.signIn(t, s, who("a", "admin@example.com", true)); code != "" || uid != adminID {
		t.Fatalf("linking by a confirmed address: %q, signed in as %q", code, uid)
	}
	if code, uid := st.signIn(t, s, who("a", "renamed@example.com", false)); code != "" || uid != adminID {
		t.Errorf("the known subject with a new address: %q, signed in as %q", code, uid)
	}
	if code, uid := st.signIn(t, s, map[string]any{"sub": "a"}); code != "" || uid != adminID {
		t.Errorf("the known subject without an address: %q, signed in as %q", code, uid)
	}
	if code, _ := st.signIn(t, s, map[string]any{"sub": "x", "email_verified": true}); code != "oidc_email_unverified" {
		t.Errorf("a new subject without an address: %q", code)
	}
	if code, _ := st.signIn(t, s, who("b", "admin@example.com", true)); code != "oidc_not_linked" {
		t.Errorf("a second subject with the linked address: %q", code)
	}
	if code, _ := st.signIn(t, s, who("c", "new@example.com", false)); code != "oidc_email_unverified" {
		t.Errorf("an unconfirmed address: %q", code)
	}
	if code, _ := st.signIn(t, s, who("c", "new@example.com", true)); code != "oauth_signup_blocked" {
		t.Errorf("a stranger under invitation only: %q", code)
	}
	s.setSetting("signup_mode", "open")
	// Some providers send email_verified as a string.
	code, newID := st.signIn(t, s, who("c", "new@example.com", "true"))
	if code != "" || newID == "" || newID == adminID {
		t.Fatalf("a new account under open registration: %q, signed in as %q", code, newID)
	}
	s.db.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, newID)
	if code, _ := st.signIn(t, s, who("c", "new@example.com", true)); code != "account_disabled" {
		t.Errorf("a deactivated account: %q", code)
	}

	// A second audience is fine when the token says it was issued to salt.md.
	ok := who("a", "admin@example.com", true)
	ok["aud"], ok["azp"] = []string{"salt", "other"}, "salt"
	if code, uid := st.signIn(t, s, ok); code != "" || uid != adminID {
		t.Errorf("two audiences with azp: %q", code)
	}
	for name, extra := range map[string]map[string]any{
		"wrong nonce":           {"nonce": "x"},
		"wrong issuer":          {"iss": "https://other.example.test"},
		"wrong audience":        {"aud": "other"},
		"two audiences, no azp": {"aud": []string{"salt", "other"}},
		"expired":               {"exp": time.Now().Add(-time.Hour).Unix()},
	} {
		c := who("a", "admin@example.com", true)
		for k, v := range extra {
			c[k] = v
		}
		if code, uid := st.signIn(t, s, c); code != "oauth_failed" || uid != "" {
			t.Errorf("%s: %q, signed in as %q", name, code, uid)
		}
	}
	st.badSig = true
	if code, _ := st.signIn(t, s, who("a", "admin@example.com", true)); code != "oauth_failed" {
		t.Errorf("a broken signature: %q", code)
	}
}

// Whoever configures the provider vouches for every address it sends, and with
// linking on that opens any account. So it is the owner's alone (roles.go),
// and a new issuer or client keeps neither the old secret nor the linking.
func TestOIDCSettingsAreTheOwners(t *testing.T) {
	s := testServer(t)
	_, owner := signedIn(t, s, "owner@example.com")
	adminID, admin := signedIn(t, s, "admin@example.com")
	s.db.Exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, adminID)
	s.db.Exec(`UPDATE org_members SET role = 'admin' WHERE user_id = ?`, adminID)

	const setup = `{"oidcName":"Pocket ID","oidcIssuer":"https://id.example.test","oidcClientId":"salt","oidcClientSecret":"s1","oidcLink":true}`
	if rec := putSettings(t, s, admin, setup); rec.Code != http.StatusForbidden {
		t.Fatalf("an admin who is not the owner set up a provider: %d", rec.Code)
	}
	if s.setting(settingOIDCIssuer, "") != "" {
		t.Fatal("the refused request left a provider behind")
	}
	if rec := putSettings(t, s, owner, setup); rec.Code != http.StatusOK || s.oidcName() != "Pocket ID" || s.setting(settingOIDCLink, "") != "1" {
		t.Fatalf("the owner's first setup: %d %s", rec.Code, rec.Body.String())
	}
	if rec := putSettings(t, s, owner, `{"oidcIssuer":"http://id.example.test"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("an issuer without HTTPS: %d", rec.Code)
	}
	putSettings(t, s, owner, `{"oidcIssuer":"https://new.example.test","oidcLink":true}`)
	if s.setting(settingOIDCSecret, "") != "" || s.setting(settingOIDCLink, "") != "" || s.oidcName() != "" {
		t.Error("a new issuer kept the old secret or the linking")
	}
}

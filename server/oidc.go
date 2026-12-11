package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// One OpenID Connect provider of the owner's choosing (Pocket ID, Keycloak,
// Authentik), signing in through the same flow as Google and Microsoft
// (oauth.go) under the provider name "oidc". What it adds: the endpoints come
// from the issuer's discovery document, the ID token is verified against the
// issuer's keys, and a person is known by issuer and subject from the first
// sign-in on (oidc_identities).
//
// Whoever configures the provider vouches for every address it sends, so the
// settings are the owner's alone (PUT /api/settings is ownerOnly).

const (
	settingOIDCName   = "oauth_oidc_name"
	settingOIDCIssuer = "oauth_oidc_issuer"
	settingOIDCID     = "oauth_oidc_id"
	settingOIDCSecret = "oauth_oidc_secret"
	// "1": an existing account with the same confirmed address is linked on the
	// first sign-in. Off unless the owner turns it on.
	settingOIDCLink = "oauth_oidc_link"
)

// oidcName is the button's label, "" while the provider is not configured.
func (s *Server) oidcName() string {
	id, secret := s.oauthClient("oidc")
	if id == "" || secret == "" || s.setting(settingOIDCIssuer, "") == "" {
		return ""
	}
	return s.setting(settingOIDCName, "OpenID Connect")
}

// validOIDCIssuer: an HTTPS address without query or fragment, or "" for none.
func validOIDCIssuer(v string) bool {
	u, err := url.Parse(v)
	return v == "" || (err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "")
}

// oidcHTTPClient reaches the provider. Like the URL importer it refuses
// private addresses, except for the hosts the operator lists in
// SALT_OIDC_PRIVATE_HOSTS for a provider inside their own network.
func (s *Server) oidcHTTPClient() *http.Client {
	s.oidcOnce.Do(func() {
		if s.oidcHTTP != nil {
			return
		}
		var allowed []string
		for _, h := range strings.Split(Env("OIDC_PRIVATE_HOSTS"), ",") {
			allowed = append(allowed, strings.ToLower(strings.TrimSpace(h)))
		}
		d := &net.Dialer{Timeout: 10 * time.Second}
		s.oidcHTTP = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				if host != "" && slices.Contains(allowed, strings.ToLower(host)) {
					return d.DialContext(ctx, network, addr)
				}
				return safeDial(ctx, network, addr)
			},
		}}
	})
	return s.oidcHTTP
}

// oidcProvider is the issuer's discovery document and keys, fetched once per
// issuer and kept until the issuer changes, so a sign-in does not cost the
// provider a discovery and a key fetch each time. A failed discovery is kept
// for a minute, so sign-in attempts cannot turn into a stream of requests to
// an issuer that does not answer.
func (s *Server) oidcProvider() (*oidc.Provider, error) {
	issuer := s.setting(settingOIDCIssuer, "")
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.oidcIssuer == issuer && (s.oidcProv != nil || time.Since(s.oidcFailed) < time.Minute) {
		if s.oidcProv == nil {
			return nil, errors.New("discovery failed recently")
		}
		return s.oidcProv, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, s.oidcHTTPClient()), issuer)
	s.oidcProv, s.oidcIssuer, s.oidcFailed = p, issuer, time.Now()
	if err != nil {
		log.Printf("oidc: discovery for %s failed: %v", issuer, err)
		return nil, err
	}
	return p, nil
}

// signInEndpoints is oauthEndpoints plus the owner's provider. Kept apart so
// the mailbox connection (mail_oauth.go) never accepts "oidc".
func (s *Server) signInEndpoints(pname string) (oauthProvider, bool) {
	if pname != "oidc" {
		return s.oauthEndpoints(pname)
	}
	prov := oauthProvider{key: "oidc"}
	if s.oidcName() == "" {
		return prov, true
	}
	if p, err := s.oidcProvider(); err == nil {
		prov.authURL, prov.tokenURL = p.Endpoint().AuthURL, p.Endpoint().TokenURL
	}
	return prov, true
}

// verifyOIDC checks the ID token's signature, issuer, audience, expiry and
// nonce, and returns the subject and the claims the account is matched on.
func (s *Server) verifyOIDC(ctx context.Context, raw, nonce string) (sub, email, name string, verified bool, err error) {
	p, err := s.oidcProvider()
	if err != nil {
		return "", "", "", false, err
	}
	clientID, _ := s.oauthClient("oidc")
	ctx = oidc.ClientContext(ctx, s.oidcHTTPClient())
	tok, err := p.Verifier(&oidc.Config{ClientID: clientID}).Verify(ctx, raw)
	if err != nil {
		return "", "", "", false, err
	}
	var c struct {
		AZP           string `json:"azp"`
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"`
		Name          string `json:"name"`
		Username      string `json:"preferred_username"`
	}
	if err := tok.Claims(&c); err != nil {
		return "", "", "", false, err
	}
	// More than one audience: the token must say it was issued to us.
	if tok.Subject == "" || tok.Nonce != nonce || (len(tok.Audience) > 1 && c.AZP != clientID) {
		return "", "", "", false, errors.New("id token not meant for this sign-in")
	}
	// Here the address has to be confirmed in so many words: a missing claim
	// does not count, unlike for Google and Microsoft.
	verified = c.Email != "" && (c.EmailVerified == true || c.EmailVerified == "true")
	if c.Name == "" {
		c.Name = c.Username
	}
	return tok.Subject, c.Email, c.Name, verified, nil
}

// oidcAccount decides which account an OIDC sign-in opens. A known subject
// opens its own account and nothing else (known). A new one may take the
// account its address found (uid) only when the address is confirmed on both
// sides and the owner has turned linking on. An empty id without a code means
// nobody yet: the registration policy decides. code is the error to show.
func (s *Server) oidcAccount(sub, uid string, verified bool) (id string, disabled bool, disabledBy string, known bool, code string) {
	issuer := s.setting(settingOIDCIssuer, "")
	err := s.db.QueryRow(`SELECT u.id, u.disabled, u.disabled_by FROM oidc_identities i JOIN users u ON u.id = i.user_id
		WHERE i.issuer = ? AND i.subject = ?`, issuer, sub).Scan(&id, &disabled, &disabledBy)
	switch {
	case err == nil:
		return id, disabled, disabledBy, true, ""
	case !errors.Is(err, sql.ErrNoRows):
		return "", false, "", false, "oauth_failed"
	case !verified:
		return "", false, "", false, "oidc_email_unverified"
	case uid == "":
		return "", false, "", false, ""
	}
	var linked int
	s.db.QueryRow(`SELECT COUNT(*) FROM oidc_identities WHERE issuer = ? AND user_id = ?`, issuer, uid).Scan(&linked)
	if s.setting(settingOIDCLink, "") != "1" || linked > 0 {
		return "", false, "", false, "oidc_not_linked"
	}
	s.db.QueryRow(`SELECT disabled, disabled_by FROM users WHERE id = ?`, uid).Scan(&disabled, &disabledBy)
	return uid, disabled, disabledBy, false, ""
}

// linkOIDCAccount records the subject for the account it first signed in to.
// The same link written by a second sign-in at the same moment is fine; a
// subject or an account taken by another link fails the sign-in.
func (s *Server) linkOIDCAccount(uid, sub string) error {
	issuer := s.setting(settingOIDCIssuer, "")
	_, err := s.db.Exec(`INSERT INTO oidc_identities (issuer, subject, user_id) VALUES (?, ?, ?)`, issuer, sub, uid)
	if err != nil {
		var owner string
		if s.db.QueryRow(`SELECT user_id FROM oidc_identities WHERE issuer = ? AND subject = ?`, issuer, sub).Scan(&owner) == nil && owner == uid {
			return nil
		}
		log.Printf("oidc: linking account %s to %s failed: %v", uid, sub, err)
	}
	return err
}

// oidcErrors are the sentences behind the codes oidcAccount returns.
var oidcErrors = map[string]string{
	"oauth_failed":          "Sign-in failed.",
	"oidc_email_unverified": "The provider must confirm your email address before it can sign you in here the first time.",
	"oidc_not_linked":       "An account with this address exists, but it is not linked to this provider. Sign in with your password, or ask the owner of this instance.",
}

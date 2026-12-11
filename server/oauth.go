package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// OAuth login (wave 41): "sign in with Google/Microsoft" as a product
// feature. A plain OIDC authorization-code flow with PKCE, no external
// library — the admin stores client id/secret in the instance settings and the
// login page shows the buttons automatically.
//
// New accounts follow the same registration policy as password signup (invite
// = only existing accounts may sign in via OAuth, domain = email allowlist,
// open = anybody). The ID-token claims come straight from the token endpoint
// over TLS — which is why parsing them without verifying the signature
// ourselves is acceptable here.

type oauthProvider struct {
	key         string
	authURL     string
	tokenURL    string
	userinfoURL string
	extraAuth   url.Values
}

var oauthProviders = map[string]oauthProvider{
	"google": {
		key:         "google",
		authURL:     "https://accounts.google.com/o/oauth2/v2/auth",
		tokenURL:    "https://oauth2.googleapis.com/token",
		userinfoURL: "https://openidconnect.googleapis.com/v1/userinfo",
		extraAuth:   url.Values{"access_type": {"online"}, "prompt": {"select_account"}},
	},
	"microsoft": {
		key: "microsoft",
		// No authURL or tokenURL: both name the tenant, which is a setting of
		// the instance. oauthEndpoints fills them in.
		userinfoURL: "https://graph.microsoft.com/oidc/userinfo",
	},
}

// settingMSTenant holds the Microsoft tenant: a directory ID or a verified
// domain, "" for none.
const settingMSTenant = "oauth_ms_tenant"

// oauthEndpoints returns a provider with the addresses THIS instance talks to.
// Every flow asks here instead of reading oauthProviders, so the sign-in, the
// mailbox connection and its token refresh follow one tenant together. A copy
// that kept "common" would fail exactly where a tenant is needed: a
// single-tenant app registration refuses common outright (AADSTS50194).
func (s *Server) oauthEndpoints(pname string) (oauthProvider, bool) {
	prov, ok := oauthProviders[pname]
	if ok && pname == "microsoft" {
		tenant := s.setting(settingMSTenant, "")
		prov.authURL = microsoftEndpoint(tenant, "authorize")
		prov.tokenURL = microsoftEndpoint(tenant, "token")
	}
	return prov, ok
}

// microsoftEndpoint is the address of one of Microsoft's OAuth endpoints. With
// no tenant configured that is "common", which takes work, school and personal
// accounts from anywhere: what every instance did before the setting existed.
// A tenant in its place lets only that directory's accounts through, on the
// sign-in page and again at the token exchange.
func microsoftEndpoint(tenant, endpoint string) string {
	if tenant == "" {
		tenant = "common"
	}
	return "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/oauth2/v2.0/" + endpoint
}

// msTenantGUID is a directory (tenant) ID, the form Microsoft writes into tid.
var msTenantGUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// msTenantDomain is a domain name such as contoso.onmicrosoft.com: labels of
// letters, digits and inner hyphens, at least two of them, the last starting
// with a letter so that an IP address is not one.
var msTenantDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// normalizeMSTenant checks what an admin typed as the tenant and returns it the
// way it is stored: trimmed, lower-cased, "" for none. The value becomes part
// of the PATH of Microsoft's endpoints, so its shape is the whole defence: a
// slash, a question mark or another host must never get that far, and a
// directory ID or a domain name cannot carry one.
func normalizeMSTenant(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || msTenantGUID.MatchString(v) || (len(v) <= 253 && msTenantDomain.MatchString(v)) {
		return v, true
	}
	return "", false
}

// msTenantAdmits is our own check of what the tenant in the endpoint already
// promises: that a Microsoft account comes from the configured directory. tid
// is always the directory's ID, so only an ID can be compared with it. A
// domain would have to be looked up at Microsoft first, and for a second line
// of defence that is a round trip too many: the endpoint holds the line there
// on its own, and with no tenant there is nothing to hold.
func (s *Server) msTenantAdmits(tid string) bool {
	want := s.setting(settingMSTenant, "")
	if !msTenantGUID.MatchString(want) {
		return true
	}
	return strings.EqualFold(tid, want)
}

func (s *Server) oauthClient(p string) (id, secret string) {
	switch p {
	case "google":
		return s.setting("oauth_google_id", ""), s.setting("oauth_google_secret", "")
	case "microsoft":
		return s.setting("oauth_ms_id", ""), s.setting("oauth_ms_secret", "")
	case "oidc":
		return s.setting(settingOIDCID, ""), s.setting(settingOIDCSecret, "")
	}
	return "", ""
}

// oauthEnabled reports which providers are fully configured — the login page
// only shows buttons for these.
func (s *Server) oauthEnabled() (google, microsoft bool) {
	gid, gsec := s.oauthClient("google")
	mid, msec := s.oauthClient("microsoft")
	return gid != "" && gsec != "", mid != "" && msec != ""
}

const oauthCookie = "salt_oauth"

type oauthTx struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Verifier string `json:"v"`
	Exp      int64  `json:"e"`
	// Where to land afterwards. Rides in the state cookie rather than in the
	// query, so nothing a provider echoes back can steer it — and it is checked
	// again on the way out, because a value that survived a round trip through
	// somebody else's service is not trusted just because we sent it.
	Next string `json:"n,omitempty"`
	// OpenID Connect only: the nonce the ID token has to carry back (oidc.go).
	Nonce string `json:"o,omitempty"`
}

// safeNext accepts only a same-origin PATH. Anything else — an absolute URL, a
// protocol-relative "//evil.example", a backslash Windows treats as a slash —
// is dropped. This value ends up in a redirect after a successful sign-in,
// which makes it exactly the shape an open redirect is built from.
func safeNext(v string) string {
	if v == "" || !strings.HasPrefix(v, "/") {
		return ""
	}
	if strings.HasPrefix(v, "//") || strings.HasPrefix(v, "/\\") {
		return ""
	}
	if strings.ContainsAny(v, "\r\n") {
		return ""
	}
	return v
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// sha256Sum returns the base64url-encoded SHA-256 sum (PKCE challenge).
func sha256Sum(v string) string {
	sum := sha256.Sum256([]byte(v))
	return b64url(sum[:])
}

func randB64(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return b64url(b)
}

// loginErrorRedirect sends the browser back to the login screen with a
// human-readable message (the SPA shows it above the form).
// loginErrorRedirect sends the browser back to the login page with a machine
// readable code plus its English sentence, the same bargain the JSON API makes
// (see httpErrorCode). The browser renders the reader's own language from the
// code and falls back to the English if it does not know it.
//
// `detail` carries text the PROVIDER produced — an OAuth error description, a
// rejected signup reason. That cannot be translated by anybody, so it travels
// beside the sentence instead of being baked into it.
func loginErrorRedirect(w http.ResponseWriter, r *http.Request, code, msg string, detail ...string) {
	q := url.Values{"oauthError": {code}, "oauthErrorText": {msg}}
	if len(detail) > 0 && detail[0] != "" {
		q.Set("oauthErrorDetail", detail[0])
	}
	http.Redirect(w, r, "/?"+q.Encode(), http.StatusFound)
}

func (s *Server) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	pname := r.PathValue("provider")
	prov, ok := s.signInEndpoints(pname)
	if !ok {
		httpError(w, 404, "unknown provider")
		return
	}
	clientID, clientSecret := s.oauthClient(pname)
	if clientID == "" || clientSecret == "" || (pname == "oidc" && s.oidcName() == "") {
		loginErrorRedirect(w, r, "oauth_not_configured", "This sign-in method is not configured.")
		return
	}
	if prov.authURL == "" {
		// The owner's provider could not be reached for its discovery document.
		loginErrorRedirect(w, r, "oauth_failed", "Sign-in failed.", "provider unreachable")
		return
	}

	// The whole flow must run on ONE origin (the state cookie is host-scoped
	// and the registered redirect URI must match). If a public base URL is
	// configured and the user is browsing via LAN IP / tunnel alias, hop to
	// the canonical origin first.
	if base := s.setting("public_base_url", ""); base != "" {
		if u, err := url.Parse(base); err == nil && u.Host != "" && u.Host != r.Host {
			http.Redirect(w, r, strings.TrimRight(base, "/")+"/api/oauth/"+pname+"/start", http.StatusFound)
			return
		}
	}

	state := randB64(16)
	verifier := randB64(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := b64url(sum[:])

	var nonce string
	if pname == "oidc" {
		nonce = randB64(16)
	}
	tx, _ := json.Marshal(oauthTx{
		Provider: pname, State: state, Verifier: verifier,
		Exp:   time.Now().Add(10 * time.Minute).Unix(),
		Next:  safeNext(r.URL.Query().Get("next")),
		Nonce: nonce,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     oauthCookie,
		Value:    b64url(tx),
		Path:     "/api/oauth/",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})

	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", s.baseURL(r)+"/api/oauth/"+pname+"/callback")
	q.Set("response_type", "code")
	q.Set("scope", "openid email profile")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if nonce != "" {
		q.Set("nonce", nonce)
	}
	for k, vs := range prov.extraAuth {
		for _, v := range vs {
			q.Set(k, v)
		}
	}
	http.Redirect(w, r, prov.authURL+"?"+q.Encode(), http.StatusFound)
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	pname := r.PathValue("provider")
	prov, ok := s.signInEndpoints(pname)
	if !ok {
		httpError(w, 404, "unknown provider")
		return
	}

	// Clear the transaction cookie in any case.
	defer http.SetCookie(w, &http.Cookie{Name: oauthCookie, Path: "/api/oauth/", MaxAge: -1})

	if e := r.URL.Query().Get("error"); e != "" {
		loginErrorRedirect(w, r, "oauth_cancelled", "Sign-in was cancelled.", e)
		return
	}

	c, err := r.Cookie(oauthCookie)
	if err != nil {
		loginErrorRedirect(w, r, "oauth_expired", "Sign-in expired. Please try again.")
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	var tx oauthTx
	if err != nil || json.Unmarshal(raw, &tx) != nil || tx.Provider != pname ||
		tx.Exp < time.Now().Unix() || tx.State == "" || tx.State != r.URL.Query().Get("state") {
		loginErrorRedirect(w, r, "oauth_bad_state", "Sign-in could not be verified. Please try again.")
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		loginErrorRedirect(w, r, "oauth_no_code", "No authorization code received.")
		return
	}

	clientID, clientSecret := s.oauthClient(pname)
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", s.baseURL(r)+"/api/oauth/"+pname+"/callback")
	form.Set("code_verifier", tx.Verifier)

	client := &http.Client{Timeout: 15 * time.Second}
	if pname == "oidc" {
		client = s.oidcHTTPClient()
	}
	resp, err := client.PostForm(prov.tokenURL, form)
	if err != nil {
		loginErrorRedirect(w, r, "oauth_token_exchange", "Token exchange failed.")
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if json.Unmarshal(body, &tok) != nil || tok.Error != "" || tok.IDToken == "" {
		msg := tok.ErrorDesc
		if msg == "" {
			msg = tok.Error
		}
		if msg == "" {
			msg = "token response unreadable"
		}
		loginErrorRedirect(w, r, "oauth_failed", "Sign-in failed.", msg)
		return
	}

	email, name, verified, tid, oid := parseIDToken(tok.IDToken)
	if pname != "microsoft" {
		tid, oid = "", ""
	}
	var sub string
	if pname == "oidc" {
		if sub, email, name, verified, err = s.verifyOIDC(r.Context(), tok.IDToken, tx.Nonce); err != nil {
			loginErrorRedirect(w, r, "oauth_failed", "Sign-in failed.", err.Error())
			return
		}
	}
	if pname == "microsoft" && !s.msTenantAdmits(tid) {
		loginErrorRedirect(w, r, "oauth_wrong_tenant", "This Microsoft account belongs to a different organisation than the one this instance is set up for.")
		return
	}
	if email == "" && prov.userinfoURL != "" && tok.AccessToken != "" {
		email, name = s.fetchUserinfo(prov.userinfoURL, tok.AccessToken, name)
	}
	email = strings.ToLower(strings.TrimSpace(email))
	// A known OIDC subject needs no address (oidcAccount); a new one is refused
	// there without a confirmed one.
	if email == "" && pname != "oidc" {
		loginErrorRedirect(w, r, "oauth_no_email", "The provider did not supply an email address.")
		return
	}
	if pname == "google" && !verified {
		loginErrorRedirect(w, r, "oauth_email_unverified", "This Google address is not verified.")
		return
	}

	// The group sync speaks for this sign-in when it is on and the account comes
	// from the directory it reads (groupsync.go). Its groups are asked for
	// before anything else, because they decide whether an account may be
	// created at all.
	syncDir := ""
	var memberOf map[string]bool
	var groupErr error
	if oid != "" && s.groupSyncOn() && tid == s.groupSyncTenant() && tid != "" {
		syncDir = tid
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		memberOf, groupErr = s.signInGroups(ctx, oid)
		cancel()
	}

	// Sign in only over a CONFIRMED email. An address set by the account
	// itself (and therefore unconfirmed) must not establish an OAuth identity —
	// otherwise somebody could hijack a colleague's future SSO sign-in.
	//
	// A Microsoft account linked before is found by its directory ID first:
	// renamed in the directory, it would otherwise arrive as a stranger and,
	// with the group sync on, be given a second account.
	uid, disabled, disabledBy, byOID := s.oauthAccount(email, tid, oid)
	knownSub := false
	if pname == "oidc" {
		var code string
		if uid, disabled, disabledBy, knownSub, code = s.oidcAccount(sub, uid, verified); code != "" {
			loginErrorRedirect(w, r, code, oidcErrors[code])
			return
		}
	}
	if pname == "microsoft" && !byOID {
		// Everything below stands on the address, so it has to be the account's
		// own. When Microsoft says it is not (the organisation set it in a
		// domain it does not own), it names nobody here: no account to sign in
		// to, none to create. An account this very directory account signed in
		// to before was found by its ID above and is not asked.
		if !verified {
			loginErrorRedirect(w, r, "oauth_ms_email_unverified", "Microsoft does not confirm this address for your account, so it cannot sign you in here.")
			return
		}
		// With no tenant set, any organisation signs in here, and an
		// organisation can give an account of its own any address at all, a
		// colleague's at another company or the owner's of this instance. An
		// account that has signed in from one directory is therefore not handed
		// to a sign-in from another one on the strength of the address. Its own
		// directory still decides who holds it (linkMicrosoftAccount). Once the
		// owner names a directory, that one decides, which is also the way
		// through when an organisation moves to a new directory.
		if uid != "" && s.setting(settingMSTenant, "") == "" {
			var linked string
			s.db.QueryRow(`SELECT ms_tid FROM users WHERE id = ?`, uid).Scan(&linked)
			if linked != "" && linked != tid {
				log.Printf("sign-in refused: account %s is linked to Microsoft directory %s, the sign-in came from %q", uid, linked, tid)
				loginErrorRedirect(w, r, "oauth_linked_elsewhere", "This account is linked to a Microsoft account of another organisation. Sign in with that one, or ask the owner of this instance.")
				return
			}
		}
	}
	if uid != "" && disabled {
		// A deactivated account does not fetch itself a fresh session over the
		// SSO route, although the old one ended on deactivation. One exception:
		// the sync switched it off because the directory had blocked it, and the
		// directory has just let this very account sign in. Blocked no longer.
		//
		// The very account: found by its directory ID, not by its address. An
		// address is handed on when somebody leaves, and the newcomer who gets it
		// must not wake up the account of the person who had it.
		if syncDir == "" || !byOID || disabledBy != disabledByGroup || !s.reenableFromDirectory(uid) {
			loginErrorRedirect(w, r, "account_disabled", "This account has been deactivated. Talk to an admin.")
			return
		}
	}
	if uid == "" {
		// If an UNconfirmed account holds this address, that is a squatter: do
		// not create (email is UNIQUE) and do not quietly sign in.
		var squat int
		s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email = ?`, email).Scan(&squat)
		if squat > 0 {
			loginErrorRedirect(w, r, "oauth_email_squatter", "This address belongs to an account that has not confirmed it. Please sign in with a password or contact your administrator.")
			return
		}
		if syncDir != "" {
			// The groups decide, in place of the registration policy: an account
			// for a member of a mapped group, none for anybody else.
			if groupErr != nil {
				_, _, detail := groupSyncFailure(groupErr)
				loginErrorRedirect(w, r, "oauth_group_check_failed", "Your group memberships could not be checked, so no account was created. Please try again later.", detail)
				return
			}
			if len(memberOf) == 0 {
				loginErrorRedirect(w, r, "oauth_no_group", "Your Microsoft account is in none of the groups that have access here. Ask your administrator.")
				return
			}
			uid, err = s.provisionOAuthAccount(email, name)
			if u := s.userByID(uid); err == nil && u != nil {
				s.auditGroupChange(syncChange{Kind: "create", UserID: uid, UserName: u.Name, Email: email})
			}
		} else {
			uid, err = s.oauthCreateUser(email, name)
		}
		if err != nil {
			loginErrorRedirect(w, r, "oauth_signup_blocked", "This address cannot create an account here.", err.Error())
			return
		}
	}
	if oid != "" {
		s.linkMicrosoftAccount(uid, tid, oid)
	}
	if pname == "oidc" && !knownSub && s.linkOIDCAccount(uid, sub) != nil {
		loginErrorRedirect(w, r, "oidc_not_linked", oidcErrors["oidc_not_linked"])
		return
	}
	if syncDir != "" && groupErr == nil {
		s.groupSyncSignIn(uid, memberOf)
	} else if groupErr != nil {
		// The person signs in with what they had; the next run catches up.
		s.saveGroupSyncState(nil, groupErr)
	}

	sessTok, err := s.createSession(uid)
	if err != nil {
		loginErrorRedirect(w, r, "oauth_session_failed", "The session could not be created.")
		return
	}
	setSessionCookie(w, r, sessTok, s.sessionDays()*24*3600)
	// Back where the sign-in started, when it started somewhere specific — the
	// desktop app sends people through here and needs them to come back to
	// /desktop/login rather than land in the workspace, which is where the
	// round trip used to end.
	dest := safeNext(tx.Next)
	if dest == "" {
		dest = "/"
	}
	http.Redirect(w, r, dest, http.StatusFound)
}

// parseIDToken extracts the claims we need from a JWT delivered directly by
// the token endpoint (no signature check needed on this trust path). tid and
// oid are Microsoft's: the directory the account signed in through and the
// account's ID in it. Google sends neither.
func parseIDToken(jwt string) (email, name string, verified bool, tid, oid string) {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return "", "", false, "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", false, "", ""
	}
	var claims struct {
		Email             string `json:"email"`
		EmailVerified     any    `json:"email_verified"` // a bool from Google, a string from some IdPs
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
		Tid               string `json:"tid"`
		// Microsoft's ID of the account inside its directory. Unlike the
		// address it survives a rename, and it is what the directory's own
		// member lists are written in (groupsync.go).
		Oid string `json:"oid"`
		// Microsoft's "email domain owner verified", sent when the app
		// registration asks for it. False: the organisation gave its account an
		// address in a domain it does not own.
		Edov any `json:"xms_edov"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", "", false, "", ""
	}
	email = claims.Email
	if email == "" && strings.Contains(claims.PreferredUsername, "@") {
		email = claims.PreferredUsername
	}
	verified = !claimSaysNo(claims.EmailVerified) && !claimSaysNo(claims.Edov)
	return email, claims.Name, verified, strings.ToLower(claims.Tid), strings.ToLower(claims.Oid)
}

// claimSaysNo reads a yes-or-no claim that is present and says no, in
// whichever form a provider writes it: a bool from Google, a string or a
// number from others. A claim that is missing says nothing.
func claimSaysNo(v any) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case string:
		return x == "false" || x == "0"
	case float64:
		return x == 0
	}
	return false
}

func (s *Server) fetchUserinfo(uiURL, accessToken, fallbackName string) (email, name string) {
	req, _ := http.NewRequest("GET", uiURL, nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fallbackName
	}
	defer resp.Body.Close()
	var ui struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ui)
	if ui.Name == "" {
		ui.Name = fallbackName
	}
	return ui.Email, ui.Name
}

// oauthAccount finds the account a sign-in belongs to: by the Microsoft
// directory ID when one was recorded (byOID), otherwise by the confirmed
// address. disabled is reported rather than filtered, so a deactivated account
// is told so instead of being mistaken for a stranger.
func (s *Server) oauthAccount(email, tid, oid string) (id string, disabled bool, disabledBy string, byOID bool) {
	var off int
	if tid != "" && oid != "" {
		if s.db.QueryRow(`SELECT id, disabled, disabled_by FROM users WHERE ms_tid = ? AND ms_oid = ?`, tid, oid).
			Scan(&id, &off, &disabledBy) == nil {
			return id, off != 0, disabledBy, true
		}
	}
	if s.db.QueryRow(`SELECT id, disabled, disabled_by FROM users WHERE email = ? AND email_verified = 1`, email).
		Scan(&id, &off, &disabledBy) == nil {
		return id, off != 0, disabledBy, false
	}
	return "", false, "", false
}

// oauthCreateUser applies the instance signup policy and provisions the
// account with an unusable random password (login happens via OAuth).
func (s *Server) oauthCreateUser(email, name string) (string, error) {
	switch s.setting("signup_mode", "invite") {
	case "open":
		// allowed
	case "domain":
		if !s.domainAllowsSelfSignup(email) {
			return "", fmt.Errorf("this email address may not register here. Ask an admin for an invitation")
		}
	default:
		return "", fmt.Errorf("no account for %s: registration here is by invitation", email)
	}
	return s.provisionOAuthAccount(email, name)
}

// provisionOAuthAccount creates the account once whoever decides has said yes:
// the registration policy, or the groups of the directory (groupsync.go).
func (s *Server) provisionOAuthAccount(email, name string) (string, error) {
	if name = strings.TrimSpace(name); name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	if len([]rune(name)) > 80 {
		name = string([]rune(name)[:80])
	}
	randPw := make([]byte, 32)
	rand.Read(randPw)
	uid := newID()
	if _, err := s.db.Exec(`INSERT INTO users (id, email, name, color, password_hash, is_admin, created_at) VALUES (?, ?, ?, ?, ?, 0, ?)`,
		uid, email, name, s.nextColor(), hashPassword(hex.EncodeToString(randPw)), now()); err != nil {
		return "", fmt.Errorf("the account could not be created")
	}
	s.addOrgMember(uid, false)
	s.onboardUser(uid, name)
	return uid, nil
}

package server

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// Instance administration (W21): SMTP config, signup policy (open /
// invite-only / domain-allowlist), deployment info — plus the invite flow and
// domain auto-join that build on them. All settings live in app_settings as
// individual key/value rows so adding one needs no migration.

// ---- settings store ----

func (s *Server) setting(key, fallback string) string {
	var v string
	if s.db.QueryRow(`SELECT value FROM app_settings WHERE key = ?`, key).Scan(&v) == nil {
		return v
	}
	return fallback
}

func (s *Server) setSetting(key, value string) {
	s.db.Exec(`INSERT INTO app_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
}

// boolSetting reads a stored flag ("1" = on).
func (s *Server) boolSetting(key string) bool {
	return s.setting(key, "") == "1"
}

// intSetting reads a numeric setting clamped to [min, max]; anything unset or
// unparsable yields the fallback.
func (s *Server) intSetting(key string, fallback, min, max int) int {
	v := s.setting(key, "")
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		return fallback
	}
	return n
}

// auditRetentionDays is how long the activity log is kept. 0 means forever, and
// that is the default: an audit log that quietly forgets is worse than none,
// because people trust it. Shortening it is a deliberate act by an admin —
// usually for data protection, sometimes for disk.
//
// The cost of keeping everything is small (a few hundred bytes per change), so
// nobody has to choose this to keep an instance healthy.
func (s *Server) auditRetentionDays() int {
	return s.intSetting("audit_days", 0, 0, 3650)
}

// pruneAuditLog drops entries past the retention period and reports how many
// went. Zero days means the feature is off — never read that as "delete
// everything", which is the reading that would empty every existing instance
// the moment this shipped.
func (s *Server) pruneAuditLog() int64 {
	days := s.auditRetentionDays()
	if days <= 0 {
		return 0
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339Nano)

	// In batches, and this is not tidiness. The server holds ONE database
	// connection, so a single DELETE across a million rows stops every request
	// until it finishes. Short statements let other work through in between.
	//
	// The cap bounds one sweep rather than the job: whatever is left goes on the
	// next run. An instance switching from "forever" to 30 days has years to
	// remove, and it must not spend that in one blocking go.
	var total int64
	for i := 0; i < 200; i++ {
		res, err := s.db.Exec(
			`DELETE FROM audit_log WHERE id IN (SELECT id FROM audit_log WHERE created_at < ? LIMIT 5000)`, cutoff)
		if err != nil {
			return total
		}
		n, _ := res.RowsAffected()
		total += n
		if n == 0 {
			break
		}
	}
	return total
}

// sessionDays is how long login sessions live (cookie + DB row).
func (s *Server) sessionDays() int {
	return s.intSetting("session_days", 90, 1, 365)
}

// maxUploadBytes is the per-file upload cap.
func (s *Server) maxUploadBytes() int64 {
	return int64(s.intSetting("max_upload_mb", defaultMaxUploadMB, 1, maxMaxUploadMB)) << 20
}

// appSettings is the admin-facing view. The SMTP password is never sent back —
// only whether one is set.
type appSettings struct {
	InstanceName    string `json:"instanceName"`
	SignupMode      string `json:"signupMode"`     // invite | open | domain
	AllowedDomains  string `json:"allowedDomains"` // comma-separated, for domain mode
	SMTPHost        string `json:"smtpHost"`
	SMTPPort        string `json:"smtpPort"`
	SMTPUser        string `json:"smtpUser"`
	SMTPFrom        string `json:"smtpFrom"`
	SMTPPassSet     bool   `json:"smtpPassSet"`
	PublicBaseURL   string `json:"publicBaseUrl"`
	TrustProxy      bool   `json:"trustProxy"`
	MaxUploadMB     int    `json:"maxUploadMb"`
	TrashDays       int    `json:"trashDays"`
	AuditDays       int    `json:"auditDays"`
	PdfCover        bool   `json:"pdfCover"`
	PdfIcon         bool   `json:"pdfIcon"`
	PdfFooter       bool   `json:"pdfFooter"`
	PdfWorkspace    bool   `json:"pdfWorkspace"`
	PdfPageNums     bool   `json:"pdfPageNums"`
	PdfComments     bool   `json:"pdfComments"`
	PdfLinks        bool   `json:"pdfLinks"`
	PdfLandscape    bool   `json:"pdfLandscape"`
	SessionDays     int    `json:"sessionDays"`
	HTTPSDomain     string `json:"httpsDomain"`
	HTTPSEnabled    bool   `json:"httpsEnabled"`
	GoogleClientID  string `json:"googleClientId"`
	GoogleSecretSet bool   `json:"googleSecretSet"`
	MSClientID      string `json:"msClientId"`
	MSSecretSet     bool   `json:"msSecretSet"`
	MSTenant        string `json:"msTenant"` // "" = common, see oauthEndpoints
	MailProvider    string `json:"mailProvider"`
	MailAddress     string `json:"mailAddress"`
	MailFrom        string `json:"mailFrom"`
	// W97: may non-admins create workspaces of their own (and become their
	// admin)? Default yes — that is how it was; the switch gives control.
	AllowUserWorkspaces bool `json:"allowUserWorkspaces"`
	// Create personal workspace for new users upon onboarding? Default yes.
	CreatePersonalWorkspaces bool `json:"createPersonalWorkspaces"`
	// Agent keys from listed addresses only (agent_addresses.go). The
	// Anthropic range travels with it so the dialog's button has one source.
	AgentAddressesOn   bool   `json:"agentAddressesOn"`
	AgentAddresses     string `json:"agentAddresses"`
	AnthropicAddresses string `json:"anthropicAddresses"`

	// The owner's OpenID Connect provider (oidc.go).
	OIDCName      string `json:"oidcName"`
	OIDCIssuer    string `json:"oidcIssuer"`
	OIDCClientID  string `json:"oidcClientId"`
	OIDCSecretSet bool   `json:"oidcSecretSet"`
	OIDCLink      bool   `json:"oidcLink"`
}

func (s *Server) loadSettings() appSettings {
	res := appSettings{
		InstanceName:             s.setting("instance_name", ""),
		SignupMode:               s.setting("signup_mode", "invite"),
		AllowedDomains:           s.setting("allowed_domains", ""),
		AllowUserWorkspaces:      s.setting("allow_user_workspaces", "1") != "0",
		CreatePersonalWorkspaces: s.setting("create_personal_workspaces", "1") != "0",
		SMTPHost:                 s.setting("smtp_host", ""),
		SMTPPort:                 s.setting("smtp_port", "587"),
		SMTPUser:                 s.setting("smtp_user", ""),
		SMTPFrom:                 s.setting("smtp_from", ""),
		SMTPPassSet:              s.setting("smtp_pass", "") != "",
		PublicBaseURL:            s.setting("public_base_url", ""),
		TrustProxy:               s.boolSetting("trust_proxy"),
		MaxUploadMB:              s.intSetting("max_upload_mb", defaultMaxUploadMB, 1, maxMaxUploadMB),
		TrashDays:                s.trashRetentionDays(),
		AuditDays:                s.auditRetentionDays(),
		PdfCover:                 s.boolSetting("pdf_cover"),
		PdfIcon:                  s.setting("pdf_icon", "1") == "1",
		PdfFooter:                s.setting("pdf_footer", "1") == "1",
		PdfWorkspace:             s.setting("pdf_workspace", "1") == "1",
		PdfPageNums:              s.setting("pdf_pagenums", "1") == "1",
		PdfComments:              s.boolSetting("pdf_comments"),
		PdfLinks:                 s.setting("pdf_links", "1") == "1",
		PdfLandscape:             s.boolSetting("pdf_landscape"),
		SessionDays:              s.sessionDays(),
		HTTPSDomain:              s.setting("https_domain", ""),
		HTTPSEnabled:             s.boolSetting("https_enabled"),
		GoogleClientID:           s.setting("oauth_google_id", ""),
		GoogleSecretSet:          s.setting("oauth_google_secret", "") != "",
		MSClientID:               s.setting("oauth_ms_id", ""),
		MSSecretSet:              s.setting("oauth_ms_secret", "") != "",
		MSTenant:                 s.setting(settingMSTenant, ""),
		AgentAddressesOn:         s.boolSetting(settingAgentAddressesOn),
		AgentAddresses:           s.setting(settingAgentAddresses, ""),
		AnthropicAddresses:       anthropicOutbound,
		OIDCName:                 s.setting(settingOIDCName, ""),
		OIDCIssuer:               s.setting(settingOIDCIssuer, ""),
		OIDCClientID:             s.setting(settingOIDCID, ""),
		OIDCSecretSet:            s.setting(settingOIDCSecret, "") != "",
		OIDCLink:                 s.setting(settingOIDCLink, "") == "1",
	}
	res.MailProvider, res.MailAddress = s.mailProviderConfigured()
	res.MailFrom = s.setting("mail_from_override", "")
	return res
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	if !requestUser(r).IsAdmin {
		httpError(w, 403, "admin only")
		return
	}
	writeJSON(w, s.loadSettings())
}

// handlePutSettings is the owner's alone (ownerOnly in server.go).
func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		InstanceName             *string `json:"instanceName"`
		SignupMode               *string `json:"signupMode"`
		AllowedDomains           *string `json:"allowedDomains"`
		SMTPHost                 *string `json:"smtpHost"`
		SMTPPort                 *string `json:"smtpPort"`
		SMTPUser                 *string `json:"smtpUser"`
		SMTPFrom                 *string `json:"smtpFrom"`
		SMTPPass                 *string `json:"smtpPass"` // "" leaves unchanged; sentinel clears
		PublicBaseURL            *string `json:"publicBaseUrl"`
		TrustProxy               *bool   `json:"trustProxy"`
		MaxUploadMB              *int    `json:"maxUploadMb"`
		TrashDays                *int    `json:"trashDays"`
		AuditDays                *int    `json:"auditDays"`
		PdfCover                 *bool   `json:"pdfCover"`
		PdfIcon                  *bool   `json:"pdfIcon"`
		PdfFooter                *bool   `json:"pdfFooter"`
		PdfWorkspace             *bool   `json:"pdfWorkspace"`
		PdfPageNums              *bool   `json:"pdfPageNums"`
		PdfComments              *bool   `json:"pdfComments"`
		PdfLinks                 *bool   `json:"pdfLinks"`
		PdfLandscape             *bool   `json:"pdfLandscape"`
		SessionDays              *int    `json:"sessionDays"`
		HTTPSDomain              *string `json:"httpsDomain"`
		HTTPSEnabled             *bool   `json:"httpsEnabled"`
		MailFrom                 *string `json:"mailFrom"`
		GoogleClientID           *string `json:"googleClientId"`
		GoogleSecret             *string `json:"googleClientSecret"`
		MSClientID               *string `json:"msClientId"`
		MSSecret                 *string `json:"msClientSecret"`
		MSTenant                 *string `json:"msTenant"`
		AllowUserWorkspaces      *bool   `json:"allowUserWorkspaces"`
		CreatePersonalWorkspaces *bool   `json:"createPersonalWorkspaces"`
		AgentAddressesOn         *bool   `json:"agentAddressesOn"`
		AgentAddresses           *string `json:"agentAddresses"`

		OIDCName     *string `json:"oidcName"`
		OIDCIssuer   *string `json:"oidcIssuer"`
		OIDCClientID *string `json:"oidcClientId"`
		OIDCSecret   *string `json:"oidcClientSecret"`
		OIDCLink     *bool   `json:"oidcLink"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	// The address list is checked before anything is stored, so a typo in it
	// does not leave half the dialog saved.
	if !s.validAgentAddresses(w, body.AgentAddressesOn, body.AgentAddresses) {
		return
	}
	// The tenant is checked up front for the same reason, and for one more: it
	// becomes part of the path of Microsoft's endpoints (normalizeMSTenant).
	var msTenant string
	if body.MSTenant != nil {
		v, ok := normalizeMSTenant(*body.MSTenant)
		if !ok {
			httpErrorCode(w, 400, "oauth_tenant_invalid",
				"The Microsoft tenant must be a directory (tenant) ID or a verified domain name, such as contoso.onmicrosoft.com.")
			return
		}
		msTenant = v
	}
	if body.OIDCIssuer != nil && !validOIDCIssuer(strings.TrimSpace(*body.OIDCIssuer)) {
		httpErrorCode(w, 400, "oidc_issuer_invalid", "The issuer must be an HTTPS address.")
		return
	}
	if body.AgentAddresses != nil {
		s.setSetting(settingAgentAddresses, strings.TrimSpace(*body.AgentAddresses))
	}
	if body.AgentAddressesOn != nil {
		v := ""
		if *body.AgentAddressesOn {
			v = "1"
		}
		s.setSetting(settingAgentAddressesOn, v)
	}
	set := func(key string, v *string) {
		if v != nil {
			s.setSetting(key, strings.TrimSpace(*v))
		}
	}
	if body.SignupMode != nil {
		mode := *body.SignupMode
		if mode != "open" && mode != "domain" {
			mode = "invite"
		}
		s.setSetting("signup_mode", mode)
	}
	set("instance_name", body.InstanceName)
	set("allowed_domains", body.AllowedDomains)
	set("smtp_host", body.SMTPHost)
	set("smtp_port", body.SMTPPort)
	set("smtp_user", body.SMTPUser)
	set("smtp_from", body.SMTPFrom)
	set("public_base_url", body.PublicBaseURL)
	if body.TrustProxy != nil {
		v := ""
		if *body.TrustProxy {
			v = "1"
		}
		s.setSetting("trust_proxy", v)
	}
	if body.AllowUserWorkspaces != nil {
		// "0" = explicitly off; anything else allowed (the default). Do not write
		// "", or the value falls back to the default "1".
		v := "1"
		if !*body.AllowUserWorkspaces {
			v = "0"
		}
		s.setSetting("allow_user_workspaces", v)
	}
	if body.CreatePersonalWorkspaces != nil {
		v := "1"
		if !*body.CreatePersonalWorkspaces {
			v = "0"
		}
		s.setSetting("create_personal_workspaces", v)
	}
	set("https_domain", body.HTTPSDomain)
	set("mail_from_override", body.MailFrom)
	set("oauth_google_id", body.GoogleClientID)
	set("oauth_ms_id", body.MSClientID)
	if body.MSTenant != nil {
		s.setSetting(settingMSTenant, msTenant)
	}
	setSecret := func(key string, v *string) {
		if v != nil && *v != "" {
			if *v == "\x00clear" {
				s.setSetting(key, "")
			} else {
				s.setSetting(key, strings.TrimSpace(*v))
			}
		}
	}
	setSecret("oauth_google_secret", body.GoogleSecret)
	setSecret("oauth_ms_secret", body.MSSecret)
	// A new issuer or client gets neither the old secret nor the trust given to
	// the old provider to link accounts by address. Both are given again, the
	// trust in a save of its own once the new provider is in place.
	if (body.OIDCIssuer != nil && strings.TrimSpace(*body.OIDCIssuer) != s.setting(settingOIDCIssuer, "")) ||
		(body.OIDCClientID != nil && strings.TrimSpace(*body.OIDCClientID) != s.setting(settingOIDCID, "")) {
		if s.setting(settingOIDCIssuer, "") != "" {
			body.OIDCLink = nil
		}
		s.setSetting(settingOIDCSecret, "")
		s.setSetting(settingOIDCLink, "")
	}
	set(settingOIDCName, body.OIDCName)
	set(settingOIDCIssuer, body.OIDCIssuer)
	set(settingOIDCID, body.OIDCClientID)
	setSecret(settingOIDCSecret, body.OIDCSecret)
	if body.OIDCLink != nil {
		v := ""
		if *body.OIDCLink {
			v = "1"
		}
		s.setSetting(settingOIDCLink, v)
	}
	if body.HTTPSEnabled != nil {
		v := ""
		if *body.HTTPSEnabled {
			v = "1"
		}
		s.setSetting("https_enabled", v)
	}
	setInt := func(key string, v *int, min, max int) error {
		if v == nil {
			return nil
		}
		if *v < min || *v > max {
			return fmt.Errorf("%s must be between %d and %d", key, min, max)
		}
		s.setSetting(key, strconv.Itoa(*v))
		return nil
	}
	if err := setInt("max_upload_mb", body.MaxUploadMB, 1, maxMaxUploadMB); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if err := setInt("trash_days", body.TrashDays, 0, 3650); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	// The print options. setFlag writes "1" or "" — the same shape every other
	// flag here uses, so boolSetting reads them without a special case.
	setFlag := func(key string, v *bool) {
		if v == nil {
			return
		}
		if *v {
			s.setSetting(key, "1")
		} else {
			s.setSetting(key, "")
		}
	}
	setFlag("pdf_cover", body.PdfCover)
	setFlag("pdf_icon", body.PdfIcon)
	setFlag("pdf_footer", body.PdfFooter)
	setFlag("pdf_workspace", body.PdfWorkspace)
	setFlag("pdf_pagenums", body.PdfPageNums)
	setFlag("pdf_comments", body.PdfComments)
	setFlag("pdf_links", body.PdfLinks)
	setFlag("pdf_landscape", body.PdfLandscape)
	if err := setInt("audit_days", body.AuditDays, 0, 3650); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if err := setInt("session_days", body.SessionDays, 1, 365); err != nil {
		httpError(w, 400, err.Error())
		return
	}
	if body.SMTPPass != nil && *body.SMTPPass != "" {
		if *body.SMTPPass == "\x00clear" {
			s.setSetting("smtp_pass", "")
		} else {
			s.setSetting("smtp_pass", *body.SMTPPass)
		}
	}
	writeJSON(w, s.loadSettings())
}

// ---- email ----

func (s *Server) baseURL(r *http.Request) string {
	if u := s.setting("public_base_url", ""); u != "" {
		return strings.TrimRight(u, "/")
	}
	proto := "http"
	if isHTTPS(r) {
		proto = "https"
	}
	return proto + "://" + r.Host
}

// publicShareBase returns the best EXTERNAL base URL for user-facing share links
// (public forms, shared pages): an explicit public_base_url wins, else the
// built-in HTTPS domain, else an active Cloudflare tunnel URL, else the
// request's own host. So a share link automatically carries whatever external
// domain is configured — no matter the form (CF tunnel, HTTPS domain, or a
// manually-set base URL) — without the admin pasting it by hand.
// handlePublicBase exposes the resolved external base URL to the frontend so
// user-facing links (MCP connect, …) are built on the public domain instead of
// whatever address the browser happens to use.
func (s *Server) handlePublicBase(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"base": s.publicShareBase(r)})
}

func (s *Server) publicShareBase(r *http.Request) string {
	if u := s.setting("public_base_url", ""); u != "" {
		return strings.TrimRight(u, "/")
	}
	if domain, enabled := s.PublicHTTPSConfig(); enabled && domain != "" {
		return "https://" + strings.TrimRight(domain, "/")
	}
	s.tunnel.mu.Lock()
	turl := s.tunnel.url
	s.tunnel.mu.Unlock()
	if turl != "" {
		return strings.TrimRight(turl, "/")
	}
	proto := "http"
	if isHTTPS(r) {
		proto = "https"
	}
	return proto + "://" + r.Host
}

// sendMail delivers a plain-text message via the configured SMTP server. Returns
// an error if SMTP isn't configured or delivery fails; callers surface the
// invite link regardless so email is a convenience, not a hard dependency.
func (s *Server) sendMail(to, subject, body string) error {
	// Headers may not contain line breaks: a subject holding "\r\nBcc: ..."
	// would otherwise smuggle in an extra recipient or, with a blank line,
	// replace the whole body. Affects every subject that carries user input (a
	// workspace name, say). Cleaned here, before the providers: the Gmail path
	// writes its own raw message too, and it used to get the values before this
	// cleaning, which only the SMTP path below had.
	subject = headerSafe(subject)
	to = headerSafe(to)
	// A connected Google or Microsoft account takes precedence over SMTP.
	if provider, _ := s.mailProviderConfigured(); provider == "google" {
		return s.sendViaGoogle(to, subject, body)
	} else if provider == "microsoft" {
		return s.sendViaMicrosoft(to, subject, body)
	}
	host := s.setting("smtp_host", "")
	if host == "" {
		return coded("mail_not_configured", "No mail delivery is configured. Set up SMTP, or connect Google or Microsoft.")
	}
	port := s.setting("smtp_port", "587")
	user := s.setting("smtp_user", "")
	pass := s.setting("smtp_pass", "")
	from := s.setting("smtp_from", user)
	if from == "" {
		from = "salt@" + host
	}
	addr := host + ":" + port
	// subject and to were cleaned on the way in; the sender is a setting.
	from = headerSafe(from)
	msg := "From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + body

	var auth smtp.Auth
	if user != "" {
		auth = smtp.PlainAuth("", user, pass, host)
	}
	// Port 465 = implicit TLS; others use STARTTLS via net/smtp.SendMail.
	if port == "465" {
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: host})
		if err != nil {
			return err
		}
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			return err
		}
		defer c.Close()
		if auth != nil {
			if err := c.Auth(auth); err != nil {
				return err
			}
		}
		if err := c.Mail(from); err != nil {
			return err
		}
		if err := c.Rcpt(to); err != nil {
			return err
		}
		wc, err := c.Data()
		if err != nil {
			return err
		}
		if _, err := wc.Write([]byte(msg)); err != nil {
			return err
		}
		wc.Close()
		return c.Quit()
	}
	return smtp.SendMail(addr, auth, from, []string{to}, []byte(msg))
}

// ---- invites ----

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	u := requestUser(r)
	var body struct {
		Email       string `json:"email"`
		Role        string `json:"role"`
		WorkspaceID string `json:"workspaceId"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	ws := body.WorkspaceID
	if ws == "" {
		ws = s.defaultWorkspaceFor(u)
	}
	if !s.isWorkspaceAdmin(u.ID, ws) {
		httpError(w, 403, "workspace admin only")
		return
	}
	b := make([]byte, 18)
	rand.Read(b)
	token := hex.EncodeToString(b)
	expires := time.Now().UTC().AddDate(0, 0, 14).Format(time.RFC3339Nano)
	if _, err := s.db.Exec(`INSERT INTO invites (token_hash, email, role, workspace_id, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		tokenHash(token), strings.ToLower(strings.TrimSpace(body.Email)), normalizeRole(body.Role), ws, now(), expires); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	// Invitees sit outside the LAN more often than not — public base, not host.
	link := s.publicShareBase(r) + "/invite/" + token
	emailed := false
	if body.Email != "" {
		// English, like every other source string: an invitation goes to
		// somebody who has no account yet, so the server has no way of knowing
		// what language they read.
		if err := s.sendMail(body.Email, "You have been invited to salt.md",
			"You have been invited to a salt.md workspace.\n\nOpen this link to join:\n"+link+"\n\nThe link is valid for 14 days."); err == nil {
			emailed = true
		}
	}
	writeJSON(w, map[string]any{"link": link, "emailed": emailed})
}

// inviteInfo is the public (unauthenticated) preview of an invite.
func (s *Server) handleInviteInfo(w http.ResponseWriter, r *http.Request) {
	var email, ws, expires string
	if s.db.QueryRow(`SELECT email, workspace_id, expires_at FROM invites WHERE token_hash = ?`, tokenHash(r.PathValue("token"))).Scan(&email, &ws, &expires) != nil {
		httpError(w, 404, "invite not found")
		return
	}
	if exp, err := time.Parse(time.RFC3339Nano, expires); err == nil && time.Now().After(exp) {
		httpError(w, 404, "invite expired")
		return
	}
	var wsName string
	s.db.QueryRow(`SELECT name FROM workspaces WHERE id = ?`, ws).Scan(&wsName)
	writeJSON(w, map[string]string{"email": email, "workspace": wsName})
}

// handleAcceptInvite registers a new user (or, if the email already exists and
// matches, just joins them) into the invite's workspace, then logs them in.
func (s *Server) handleAcceptInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	var email, role, ws, expires string
	if s.db.QueryRow(`SELECT email, role, workspace_id, expires_at FROM invites WHERE token_hash = ?`, tokenHash(token)).Scan(&email, &role, &ws, &expires) != nil {
		httpError(w, 404, "invite not found")
		return
	}
	if exp, err := time.Parse(time.RFC3339Nano, expires); err == nil && time.Now().After(exp) {
		httpError(w, 404, "invite expired")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Password string `json:"password"`
		Code     string `json:"code"` // TOTP, when the existing account has 2FA
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}

	// Already signed in? Then the invite just adds the *current* account to the
	// workspace — the session already proves identity, so no password is asked.
	// A bound invite must still match the signed-in account's address.
	if cur := s.currentUser(r); cur != nil {
		// Here too: a deactivated session joins no workspace any more. Hard to reach
		// (deactivating clears the sessions), but this is the one mutating
		// currentUser site without that check.
		if cur.Disabled {
			httpErrorCode(w, http.StatusForbidden, "account_disabled", "This account has been deactivated. Talk to an admin.")
			return
		}
		if email != "" && !strings.EqualFold(email, cur.Email) {
			httpError(w, 403, "this invite is for a different account. Sign out to accept it")
			return
		}
		s.joinWorkspace(ws, cur.ID, role)
		s.db.Exec(`DELETE FROM invites WHERE token_hash = ?`, tokenHash(token))
		writeJSON(w, s.userByID(cur.ID))
		return
	}

	useEmail := strings.ToLower(strings.TrimSpace(body.Email))
	if email != "" {
		useEmail = email // invite bound to a specific address
	}

	// Does an account already exist for this address?
	var uid, hash, totpSecret string
	var totpEnabled, disabled int
	err := s.db.QueryRow(`SELECT id, password_hash, totp_secret, totp_enabled, disabled FROM users WHERE email = ?`,
		useEmail).Scan(&uid, &hash, &totpSecret, &totpEnabled, &disabled)
	if err == nil {
		// The account already exists. Joining it and minting a session for it is
		// an AUTHENTICATION event — otherwise anyone with the (shareable, possibly
		// leaked) invite link could log in as an existing user. Require the real
		// password and, if enabled, a valid TOTP code — exactly like handleLogin.
		if !s.loginRate.allow(s.clientIP(r)) {
			httpError(w, http.StatusTooManyRequests, "too many attempts, please wait")
			return
		}
		s.loginSem <- struct{}{}
		defer func() { <-s.loginSem }()
		if !verifyPassword(body.Password, hash) {
			httpErrorCode(w, http.StatusUnauthorized, "bad_credentials", "Wrong email or wrong password.")
			return
		}
		// As in handleLogin: refuse only after the password check, so the answer does
		// not give away whether the address exists. Without this a deactivated account
		// could get itself a fresh session through an open invitation link.
		if disabled != 0 {
			httpErrorCode(w, http.StatusForbidden, "account_disabled", "This account has been deactivated. Talk to an admin.")
			return
		}
		if totpEnabled != 0 {
			if body.Code == "" {
				httpErrorCode(w, http.StatusUnauthorized, "2fa_required", "Please enter the 6-digit code from your authenticator app.")
				return
			}
			if !verifyTOTP(totpSecret, body.Code) {
				httpErrorCode(w, http.StatusUnauthorized, "2fa_invalid", "Wrong code. Try again.")
				return
			}
		}
	} else {
		// New account: create it with the supplied credentials.
		if msg := validateAccount(body.Name, useEmail, body.Password); msg != "" {
			httpError(w, 400, msg)
			return
		}
		uid = newID()
		if _, err := s.db.Exec(`INSERT INTO users (id, email, name, color, password_hash, is_admin, created_at) VALUES (?, ?, ?, ?, ?, 0, ?)`,
			uid, useEmail, strings.TrimSpace(body.Name), s.nextColor(), hashPassword(body.Password), now()); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		s.addOrgMember(uid, false)
		// Somebody who was invited gets their own area too — otherwise their account
		// hangs entirely on the goodwill of the inviting team. Only for a NEW account:
		// whoever is already here has had their area for a long time.
		s.onboardUser(uid, body.Name)
	}

	s.joinWorkspace(ws, uid, role)
	s.db.Exec(`DELETE FROM invites WHERE token_hash = ?`, tokenHash(token))

	sessTok, err := s.createSession(uid)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	setSessionCookie(w, r, sessTok, s.sessionDays()*24*3600)
	writeJSON(w, s.userByID(uid))
}

// joinWorkspace adds a user to a workspace with the invite's role. If they are
// already a member their existing role is left untouched — accepting an invite
// must never CHANGE (least of all downgrade) an existing member's privileges,
// which also closes the invite-role-rewrite vector from the review.
func (s *Server) joinWorkspace(ws, uid, role string) {
	s.db.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES (?, ?, ?)
		ON CONFLICT(workspace_id, user_id) DO NOTHING`, ws, uid, normalizeRole(role))
	// Invited by a person: theirs, whatever a group gave before (groupsync.go).
	s.noteHandMembership(ws, uid)
}

// domainAllowsSelfSignup reports whether an email may self-register given the
// current signup policy.
//
// Where the new account lands is no longer this function's decision: it used
// to return the OLDEST workspace on the instance, so whoever self-registered
// sat in the main area with all its content straight away. Since W102 every
// account gets an area of its own, and shared workspaces only if the owner has
// deliberately opened them to everybody (see onboardUser).
func (s *Server) domainAllowsSelfSignup(email string) bool {
	if s.setting("signup_mode", "invite") != "domain" {
		return false
	}
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	for _, d := range strings.Split(s.setting("allowed_domains", ""), ",") {
		if strings.ToLower(strings.TrimSpace(d)) == domain && domain != "" {
			return true
		}
	}
	return false
}

// handleSelfSignup registers a user when the instance is open or their email
// domain is allow-listed — no invite needed.
func (s *Server) handleSelfSignup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name, Email, Password string
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	email := strings.ToLower(strings.TrimSpace(body.Email))
	switch s.setting("signup_mode", "invite") {
	case "open":
		// allowed
	case "domain":
		if !s.domainAllowsSelfSignup(email) {
			// Without naming the domain: the error text would otherwise be the same
			// disclosure that was taken out of the policy — just one login screen
			// later.
			httpErrorCode(w, 403, "signup_not_allowed", "This email address cannot register on its own. Ask for an invitation.")
			return
		}
	default:
		httpError(w, 403, "self-registration is disabled. Ask an admin for an invite")
		return
	}
	if msg := validateAccount(body.Name, email, body.Password); msg != "" {
		httpError(w, 400, msg)
		return
	}
	var exists int
	if s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email = ?`, email).Scan(&exists); exists > 0 {
		httpError(w, 409, "an account with this email already exists")
		return
	}
	uid := newID()
	if _, err := s.db.Exec(`INSERT INTO users (id, email, name, color, password_hash, is_admin, created_at) VALUES (?, ?, ?, ?, ?, 0, ?)`,
		uid, email, strings.TrimSpace(body.Name), s.nextColor(), hashPassword(body.Password), now()); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	s.addOrgMember(uid, false)
	s.onboardUser(uid, body.Name)
	sessTok, err := s.createSession(uid)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	setSessionCookie(w, r, sessTok, s.sessionDays()*24*3600)
	writeJSON(w, s.userByID(uid))
}

// signupPolicy is unauthenticated: tells the login screen whether to show a
// "create account" option.
//
// The allowed domains are DELIBERATELY not in here. They tell a stranger
// which sender addresses this house holds trustworthy — half the groundwork
// for a phone call in the name of IT, or a mail from a lookalike address. The
// screen does not need them: whether somebody may register on their own is
// decided by the server when they try.
func (s *Server) handleSignupPolicy(w http.ResponseWriter, r *http.Request) {
	mode := s.setting("signup_mode", "invite")
	g, m := s.oauthEnabled()
	writeJSON(w, map[string]any{
		"mode":           mode,
		"instanceName":   s.setting("instance_name", ""),
		"oauthGoogle":    g,
		"oauthMicrosoft": m,
		"oidcName":       s.oidcName(),
	})
}

// ---- two-factor (TOTP) ----

// handle2FASetup generates a fresh secret (not yet active) and returns the
// otpauth URL for a QR code plus the raw secret for manual entry.
func (s *Server) handle2FASetup(w http.ResponseWriter, r *http.Request) {
	u := requestUser(r)
	// Refuse to overwrite an already-active second factor: re-opening the setup
	// screen must not silently flip totp_enabled to 0 and invalidate the working
	// authenticator. The user has to disable it first (which re-verifies a code).
	var enabled int
	s.db.QueryRow(`SELECT totp_enabled FROM users WHERE id = ?`, u.ID).Scan(&enabled)
	if enabled != 0 {
		httpError(w, 409, "2FA is already enabled. Disable it first to set up a new device")
		return
	}
	secret := newTOTPSecret()
	if _, err := s.db.Exec(`UPDATE users SET totp_secret = ?, totp_enabled = 0 WHERE id = ?`, secret, u.ID); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	otpauth := otpauthURL(secret, u.Email, "salt.md")
	// Scannable QR as an inline data URI: authenticator apps expect to scan,
	// and typing a 32-char secret by hand is the step people get wrong.
	// Rendered locally — the secret never leaves the instance.
	qr := ""
	if png, err := qrcode.Encode(otpauth, qrcode.Medium, 320); err == nil {
		qr = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	}
	writeJSON(w, map[string]string{
		"secret":     secret,
		"otpauthUrl": otpauth,
		"qr":         qr,
	})
}

// handle2FAEnable confirms the user can generate a valid code, then activates.
func (s *Server) handle2FAEnable(w http.ResponseWriter, r *http.Request) {
	u := requestUser(r)
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	var secret string
	s.db.QueryRow(`SELECT totp_secret FROM users WHERE id = ?`, u.ID).Scan(&secret)
	if !verifyTOTP(secret, body.Code) {
		httpError(w, 400, "invalid code")
		return
	}
	s.db.Exec(`UPDATE users SET totp_enabled = 1 WHERE id = ?`, u.ID)
	writeJSON(w, map[string]bool{"enabled": true})
}

// handle2FADisable turns 2FA off after re-verifying a current code.
func (s *Server) handle2FADisable(w http.ResponseWriter, r *http.Request) {
	u := requestUser(r)
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	var secret string
	s.db.QueryRow(`SELECT totp_secret FROM users WHERE id = ?`, u.ID).Scan(&secret)
	if !verifyTOTP(secret, body.Code) {
		httpError(w, 400, "invalid code")
		return
	}
	s.db.Exec(`UPDATE users SET totp_secret = '', totp_enabled = 0 WHERE id = ?`, u.ID)
	writeJSON(w, map[string]bool{"enabled": false})
}

// handle2FAStatus reports whether 2FA is active for the current user.
func (s *Server) handle2FAStatus(w http.ResponseWriter, r *http.Request) {
	var enabled int
	s.db.QueryRow(`SELECT totp_enabled FROM users WHERE id = ?`, requestUser(r).ID).Scan(&enabled)
	writeJSON(w, map[string]bool{"enabled": enabled != 0})
}

// SetNotices hands the binary its third-party licence notices. Kept as a plain
// string rather than read from disk: the file has to be present in the thing
// people actually receive, and a self-hosted install is one binary.
func (s *Server) SetNotices(md string) { s.notices = md }

// handleLicenses serves them. Open to anyone who can reach the instance,
// deliberately — a licence notice that needs a login is not a notice.
func (s *Server) handleLicenses(w http.ResponseWriter, r *http.Request) {
	if s.notices == "" {
		httpError(w, 404, "no notices were built into this binary")
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("X-Robots-Tag", "noindex")
	w.Write([]byte(s.notices))
}

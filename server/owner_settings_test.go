package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The instance's configuration is the owner's (roles.go). An admin manages
// people; the sign-in apps, the mail that carries invitations, the public
// address, the tunnel, the webhooks and the activity log decide who can get in
// as whom and what leaves the instance, so an admin sees them and changes none.
func TestInstanceSettingsAreTheOwners(t *testing.T) {
	s := testServer(t)
	_, owner := signedIn(t, s, "owner@example.com")
	adminID, admin := signedIn(t, s, "admin@example.com")
	s.db.Exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, adminID)
	s.db.Exec(`UPDATE org_members SET role = 'admin' WHERE user_id = ?`, adminID)
	s.setSetting("oauth_ms_id", "owners-app")
	s.setSetting("oauth_ms_secret", "owners-secret")
	s.setSetting("mail_provider", "microsoft")
	s.setSetting("mail_oauth_address", "noreply@example.com")
	s.setSetting("audit_days", "30")
	s.db.Exec(`INSERT INTO webhooks (id, url, secret, events, created_at) VALUES ('hook', 'https://hooks.example.com/salt', 'x', 'page.created', ?)`, now())

	call := func(method, path, cookie, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", cookie)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}

	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/settings", `{"msClientId":"admins-app","msClientSecret":"admins-secret"}`},
		{"PUT", "/api/settings", `{"publicBaseUrl":"https://elsewhere.example.com"}`},
		{"PUT", "/api/settings", `{"instanceName":"Renamed"}`},
		{"POST", "/api/admin/tunnel", `{"action":"stop"}`},
		{"GET", "/api/admin/mail-oauth/microsoft/start", ""},
		{"GET", "/api/admin/mail-oauth/microsoft/callback?code=probe&state=probe", ""},
		{"POST", "/api/admin/mail-oauth/disconnect", ""},
		{"POST", "/api/admin/mail-test", ""},
		{"POST", "/api/webhooks", `{"url":"https://hooks.example.com/admin","events":["page.created"]}`},
		{"DELETE", "/api/webhooks/hook", ""},
		{"POST", "/api/admin/audit-prune", ""},
	} {
		if rec := call(c.method, c.path, admin, c.body); rec.Code != http.StatusForbidden {
			t.Errorf("an admin who is not the owner: %s %s %s answered %d", c.method, c.path, c.body, rec.Code)
		}
	}
	for key, want := range map[string]string{
		"oauth_ms_id":        "owners-app",
		"oauth_ms_secret":    "owners-secret",
		"public_base_url":    "",
		"instance_name":      "",
		"mail_provider":      "microsoft",
		"mail_oauth_address": "noreply@example.com",
	} {
		if got := s.setting(key, ""); got != want {
			t.Errorf("after the admin's attempts %s is %q, want %q", key, got, want)
		}
	}
	var hooks int
	s.db.QueryRow(`SELECT COUNT(*) FROM webhooks`).Scan(&hooks)
	if hooks != 1 {
		t.Errorf("after the admin's attempts there are %d webhooks, want the owner's one", hooks)
	}

	// Seeing stays open: the dialog shows an admin how the instance is set up.
	for _, path := range []string{"/api/settings", "/api/webhooks", "/api/admin/public-access", "/api/admin/info"} {
		if rec := call("GET", path, admin, ""); rec.Code != http.StatusOK {
			t.Errorf("an admin reading %s: got %d", path, rec.Code)
		}
	}

	if rec := call("PUT", "/api/settings", owner, `{"msClientId":"new-app","instanceName":"Acme Notes"}`); rec.Code != http.StatusOK {
		t.Fatalf("the owner saving the settings: got %d %s", rec.Code, rec.Body)
	}
	if got := s.setting("oauth_ms_id", ""); got != "new-app" {
		t.Errorf("the owner's save left the Microsoft app at %q", got)
	}
	if rec := call("DELETE", "/api/webhooks/hook", owner, ""); rec.Code != http.StatusOK {
		t.Errorf("the owner removing a webhook: got %d %s", rec.Code, rec.Body)
	}
}

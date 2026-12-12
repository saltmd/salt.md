package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// Where a sign-in lands afterwards may only ever be a path on this site.
//
// Reported on 2026-12-11: a tab in ?next= passed every prefix test, and the
// browser, which deletes tab, CR and LF from a URL before reading it, then
// followed "/<tab>/evil.example" as "//evil.example" to another site, straight
// after a real Google or Microsoft sign-in. A convincing phishing link: the
// address in it is the instance's own.

func TestSafeNextKeepsTheSignInOnThisSite(t *testing.T) {
	for _, v := range []string{
		"/\t/evil.example",
		"/\n/evil.example",
		"/\r/evil.example",
		"/\t\\evil.example", // the tab goes, and a backslash counts as a slash
		"/\x00/evil.example",
		"/\x0b/evil.example",
		"/\x7f/evil.example",
		"/\u0085/evil.example",
		"//evil.example",
		"/\\evil.example",
		"https://evil.example",
		"evil.example",
		"",
	} {
		if got := safeNext(v); got != "" {
			t.Errorf("safeNext(%q) = %q, want it refused", v, got)
		}
	}
	for _, v := range []string{
		"/",
		"/p/0123456789abcdef0123456789abcdef",
		"/desktop/login?challenge=abc",
		"/oauth/consent?client_id=salt-x&redirect_uri=https%3A%2F%2Fclaude.ai%2Fcb",
	} {
		if got := safeNext(v); got != v {
			t.Errorf("safeNext(%q) = %q, want it kept", v, got)
		}
	}
}

// The same attack through the real routes: start with a poisoned next, come
// back from the provider with a code, and look at where the browser is sent.
func TestASignInNeverEndsOnAnotherSite(t *testing.T) {
	s, _ := withMicrosoftClient(t)
	stubMicrosoft(t, tenantID)

	signIn := func(next string) *httptest.ResponseRecorder {
		t.Helper()
		start := httptest.NewRecorder()
		s.ServeHTTP(start, httptest.NewRequest("GET", "/api/oauth/microsoft/start?next="+url.QueryEscape(next), nil))
		if start.Code != http.StatusFound {
			t.Fatalf("next=%q: start answered %d", next, start.Code)
		}
		authorize, err := url.Parse(start.Header().Get("Location"))
		if err != nil {
			t.Fatalf("next=%q: unreadable redirect: %v", next, err)
		}
		req := httptest.NewRequest("GET", "/api/oauth/microsoft/callback?code=probe&state="+url.QueryEscape(authorize.Query().Get("state")), nil)
		for _, c := range start.Result().Cookies() {
			req.AddCookie(c)
		}
		cb := httptest.NewRecorder()
		s.ServeHTTP(cb, req)
		if !hasSession(cb) {
			t.Fatalf("next=%q: the sign-in itself failed (%d, %s), so this would prove nothing", next, cb.Code, cb.Header().Get("Location"))
		}
		return cb
	}

	for _, next := range []string{"/\t/evil.example", "/\n/evil.example", "/\t\\evil.example", "//evil.example", "https://evil.example"} {
		if loc := signIn(next).Header().Get("Location"); loc != "/" {
			t.Errorf("next=%q: the sign-in ended on %q, want /", next, loc)
		}
	}
	// A destination on this site still works: the desktop app depends on it.
	if loc := signIn("/desktop/login?challenge=abc").Header().Get("Location"); loc != "/desktop/login?challenge=abc" {
		t.Errorf("a path on this site was not kept: ended on %q", loc)
	}
}

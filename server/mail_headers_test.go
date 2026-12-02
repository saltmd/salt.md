package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// gmailStub stands in for Google's token endpoint and the Gmail API, and keeps
// the raw message the server sent.
type gmailStub struct {
	next http.RoundTripper
	raw  string
}

func (g *gmailStub) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Host {
	case "oauth2.googleapis.com":
		return jsonResp(r, 200, map[string]any{"access_token": "mail-token", "expires_in": 3600}), nil
	case "gmail.googleapis.com":
		var body struct {
			Raw string `json:"raw"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		b, _ := base64.RawURLEncoding.DecodeString(body.Raw)
		g.raw = string(b)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewReader([]byte(`{"id":"1"}`))), Request: r}, nil
	}
	return g.next.RoundTrip(r)
}

// A line break in a subject must not become a header of its own, on every
// way a mail can leave, not only over SMTP. A workspace name travels in the
// subject of the emergency-access notice, and a workspace is named by whoever
// made it.
func TestMailHeadersCannotBeInjectedThroughGmail(t *testing.T) {
	s := testServer(t)
	s.setSetting("oauth_google_id", "client")
	s.setSetting("oauth_google_secret", "secret")
	s.setSetting("mail_provider", "google")
	s.setSetting("mail_oauth_refresh", "refresh")
	s.setSetting("mail_oauth_address", "sender@example.com")
	stub := &gmailStub{next: http.DefaultTransport}
	http.DefaultTransport = stub
	t.Cleanup(func() { http.DefaultTransport = stub.next })

	if err := s.sendMail("ada@example.com\r\nCc: cc@example.net", "Emergency access to Ops\r\nBcc: spy@example.net", "body"); err != nil {
		t.Fatalf("send: %v", err)
	}
	head, _, _ := strings.Cut(stub.raw, "\r\n\r\n")
	for _, line := range strings.Split(head, "\r\n") {
		name, _, _ := strings.Cut(line, ":")
		switch strings.ToLower(name) {
		case "from", "to", "subject", "mime-version", "content-type":
		default:
			t.Errorf("an injected header reached Gmail: %q\n%s", line, head)
		}
	}
}

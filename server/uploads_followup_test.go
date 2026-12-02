package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// Follow-ups to #149, each a test that failed on the merged PR.

// An upload address dies with the key it was given to. Deleting a token and
// signing out a connection are how a leaked key is stopped, and an address
// handed out a minute earlier must stop with it.
func TestUploadAddressDiesWithItsKey(t *testing.T) {
	f := newUploadFixture(t)
	url := f.issueTicket(t, "a.txt", f.page)
	f.s.db.Exec(`DELETE FROM api_tokens WHERE id = ?`, f.u.TokenID)
	if rec := f.send("PUT", url, []byte("x"), nil); rec.Code != 403 {
		t.Errorf("token deleted, address still took a file: %d %s", rec.Code, rec.Body)
	}

	// The same for a signed-in connection.
	grant := newID()
	f.s.db.Exec(`INSERT INTO oauth_grants (id, user_id, client_id, scope, workspaces, created_at) VALUES (?, ?, 'c', 'write', '', ?)`, grant, f.uid, now())
	f.u = &user{ID: f.uid, Name: "Test", TokenKind: tokenKindOAuth, TokenScope: "write", TokenID: grant}
	url = f.issueTicket(t, "b.txt", f.page)
	f.s.endSignIns(f.uid)
	if rec := f.send("PUT", url, []byte("x"), nil); rec.Code != 403 {
		t.Errorf("connection signed out, address still took a file: %d %s", rec.Code, rec.Body)
	}
}

// A browser session has no key to tie an address to, and no need for one.
func TestUploadAddressNeedsAKey(t *testing.T) {
	f := newUploadFixture(t)
	if _, err := callTool(t, f.s, &user{ID: f.uid, Name: "Test"}, "upload_file", `{"file_name":"a.txt"}`); err == nil {
		t.Errorf("a keyless session was given an upload address")
	}
}

// A file uploaded through an address without a page belongs to no workspace,
// and its log entry must not be filed under one: the entry carries the file's
// address, and every member of that workspace reads the log.
func TestPagelessAddressUploadIsLoggedOutsideWorkspaces(t *testing.T) {
	f := newUploadFixture(t)
	url := f.issueTicket(t, "salary-review.pdf", "")
	if rec := f.send("PUT", url, []byte("%PDF-1.4 x"), nil); rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	var ws *string
	f.s.db.QueryRow(`SELECT workspace_id FROM audit_log WHERE action = 'upload_file' ORDER BY id DESC LIMIT 1`).Scan(&ws)
	if ws != nil {
		t.Errorf("a page-less upload was logged in workspace %s", *ws)
	}
}

func TestUploadAddressesAreCappedPerAccount(t *testing.T) {
	f := newUploadFixture(t)
	for i := 0; i < maxOpenTickets; i++ {
		f.issueTicket(t, "a.txt", f.page)
	}
	if _, err := callTool(t, f.s, f.u, "upload_file", `{"file_name":"one-too-many.txt"}`); err == nil {
		t.Errorf("address %d was issued, past the cap", maxOpenTickets+1)
	}
}

// A retry with the same idempotency key must not get the spent address back.
func TestIdempotencyKeyDoesNotRepeatAnUploadAddress(t *testing.T) {
	f := newUploadFixture(t)
	args := `{"file_name":"a.txt","page_id":"` + f.page + `","idempotency_key":"retry-1"}`
	first, err := callTool(t, f.s, f.u, "upload_file", args)
	if err != nil {
		t.Fatal(err)
	}
	second, err := callTool(t, f.s, f.u, "upload_file", args)
	if err != nil {
		t.Fatal(err)
	}
	if ticketURLPattern.FindString(first) == ticketURLPattern.FindString(second) {
		t.Errorf("the retry got the same, spent, address")
	}
}

// A file inside a tool call has its own small cap, whatever the instance
// limit: that path holds the file in memory several times over.
func TestInlineUploadHasItsOwnCap(t *testing.T) {
	f := newUploadFixture(t)
	f.s.setSetting("max_upload_mb", "100")
	big := strings.Repeat("A", (maxInlineUploadBytes+1<<20)/3*4)
	args, _ := json.Marshal(map[string]string{"file_name": "big.bin", "page_id": f.page, "data_base64": big})
	_, err := callTool(t, f.s, f.u, "upload_file", string(args))
	if err == nil || !strings.Contains(err.Error(), "upload address") {
		t.Errorf("a file past the inline cap: %v", err)
	}
}

type failingReader struct{ sent bool }

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "partial"), nil
	}
	return 0, io.ErrUnexpectedEOF
}

// A broken upload is the sender's mistake, a 400 with a code; our own failure
// is a 500 that does not echo the server's paths.
func TestBrokenUploadsAreTheSendersError(t *testing.T) {
	f := newUploadFixture(t)
	req := httptest.NewRequest("POST", "/api/upload", strings.NewReader("--x\r\nnot a part"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	req.Header.Set("Cookie", f.cookie)
	rec := httptest.NewRecorder()
	f.s.ServeHTTP(rec, req)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "upload_malformed") {
		t.Errorf("a malformed form: %d %s", rec.Code, rec.Body)
	}

	req = httptest.NewRequest("PUT", "/api/pages/"+f.page+"/files/a.txt", io.NopCloser(&failingReader{}))
	req.Header.Set("Cookie", f.cookie)
	rec = httptest.NewRecorder()
	f.s.ServeHTTP(rec, req)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "upload_malformed") {
		t.Errorf("a body cut off half way: %d %s", rec.Code, rec.Body)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(f.s.dataDir)) {
		t.Errorf("an error answer names the data directory")
	}
}

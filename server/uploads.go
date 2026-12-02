package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Uploads are streamed to disk, never held in memory: the body is copied into
// a temporary file beside the files folder and renamed into place once it is
// complete and within the limit. Three entry points share it:
//
//   - POST /api/upload: the browser's multipart form, nothing attached;
//   - PUT /api/pages/{id}/files/{name}: a raw body with a session or token,
//     attached to the page as a block (curl -T);
//   - PUT /api/upload/{ticket}: the one-time address upload_file hands an agent
//     that cannot put a file's bytes into a tool call.

const (
	defaultMaxUploadMB = 100
	maxMaxUploadMB     = 2048
	// multipartSlack is the room the multipart envelope gets beyond the file.
	multipartSlack = 1 << 20
	// uploadTempDir holds uploads in flight, relative to the data directory.
	uploadTempDir = "files-incoming"
	// uploadTicketTTL is how long a one-time upload address stays valid.
	uploadTicketTTL = 15 * time.Minute
	// maxExtLen is the longest extension kept on a stored name, dot included.
	maxExtLen = 12
	// maxOpenTickets is how many unused upload addresses one account may hold.
	// Each is harmless alone; thousands minted by a leaked key in the minutes
	// before it is revoked are not.
	maxOpenTickets = 20
	// maxInlineUploadBytes caps a file sent INSIDE a tool call as base64. That
	// path holds the whole file in memory several times over (the request, the
	// decoded bytes), so it gets a small fixed cap of its own, and the instance
	// limit applies to the streaming paths, where it costs no memory.
	maxInlineUploadBytes = 16 << 20
)

var (
	errUploadTooLarge = errors.New("file too large")
	errUploadEmpty    = errors.New("no file content")
	errTooManyTickets = errors.New("too many open upload addresses")
)

// bodyReadError marks a failure to READ the upload (a cut-off or malformed
// body), as opposed to failing to store it: the first is the sender's, a 400,
// the second ours, a 500 that is logged and not echoed.
type bodyReadError struct{ err error }

func (e bodyReadError) Error() string { return e.err.Error() }
func (e bodyReadError) Unwrap() error { return e.err }

type bodyReader struct{ r io.Reader }

func (b bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		err = bodyReadError{err}
	}
	return n, err
}

// uploadRequest is one file about to be stored.
type uploadRequest struct {
	FileName string // the name a person calls it; only its extension reaches the disk
	PageID   string // the page it belongs to, or empty
	Attach   bool   // append a file or image block to the page
}

// storedUpload is what an upload became.
type storedUpload struct {
	Name   string `json:"name"` // the stored name, the /files/ path segment
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	PageID string `json:"page_id,omitempty"`
}

// summary is the one line an agent and the activity log get.
func (u storedUpload) summary(fileName string) string {
	return fmt.Sprintf("Uploaded %s → %s", fileName, u.URL)
}

// cleanExt is the extension a stored name keeps: lower case, letters, digits
// and the dot, dropped entirely when longer than maxExtLen.
func cleanExt(fileName string) string {
	var clean strings.Builder
	for _, c := range strings.ToLower(filepath.Ext(fileName)) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' {
			clean.WriteRune(c)
		}
	}
	ext := clean.String()
	if len(ext) > maxExtLen || ext == "." {
		return ""
	}
	return ext
}

// fileBlockJSON is the block an attached upload appends to its page.
func fileBlockJSON(url, fileName string) string {
	blockType := "file"
	switch cleanExt(fileName) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		blockType = "image"
	}
	b, _ := json.Marshal(map[string]any{
		"type":  blockType,
		"props": map[string]string{"url": url, "name": fileName},
	})
	return string(b)
}

// storeUpload streams src to disk, refuses it past the upload limit or when
// empty, and then attaches, indexes and records it.
func (s *Server) storeUpload(src io.Reader, req uploadRequest) (storedUpload, error) {
	limit := s.maxUploadBytes()
	tmpDir := filepath.Join(s.dataDir, uploadTempDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return storedUpload{}, err
	}
	tmp, err := os.CreateTemp(tmpDir, "upload-*")
	if err != nil {
		return storedUpload{}, err
	}
	defer os.Remove(tmp.Name())
	size, err := io.Copy(tmp, io.LimitReader(bodyReader{src}, limit+1))
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	switch {
	case err != nil:
		return storedUpload{}, err
	case size > limit:
		return storedUpload{}, errUploadTooLarge
	case size == 0:
		return storedUpload{}, errUploadEmpty
	}

	name := newID() + cleanExt(req.FileName)
	path := filepath.Join(s.dataDir, "files", name)
	if err := moveFile(tmp.Name(), path); err != nil {
		return storedUpload{}, err
	}
	out := storedUpload{Name: name, URL: "/files/" + name, Size: size, PageID: req.PageID}
	if req.PageID != "" {
		if req.Attach {
			if err := s.appendBlockJSON(req.PageID, fileBlockJSON(out.URL, req.FileName)); err != nil {
				return storedUpload{}, err
			}
		}
		if strings.HasSuffix(name, ".pdf") {
			s.indexFileText(name, req.PageID, extractPDFText(path))
		}
	}
	s.recordFile(name, req.PageID, filepath.Base(req.FileName))
	return out, nil
}

// writeUploadError answers a failed upload: 413 for the limit, 400 for an
// empty, cut-off or malformed body, and a 500 that names nothing for the rest.
// What went wrong on our side goes to the log: echoed, it handed the client
// the absolute paths of the data directory.
func (s *Server) writeUploadError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	var readErr bodyReadError
	switch {
	case errors.Is(err, errUploadTooLarge) || errors.As(err, &tooLarge):
		s.writeTooLarge(w)
	case errors.Is(err, errUploadEmpty):
		httpErrorCode(w, http.StatusBadRequest, "upload_empty", "no file content: the request body is empty")
	case errors.As(err, &readErr):
		httpErrorCode(w, http.StatusBadRequest, "upload_malformed", "the upload was cut off or malformed")
	default:
		log.Printf("upload: %v", err)
		httpErrorCode(w, http.StatusInternalServerError, "upload_failed", "the file could not be stored")
	}
}

func (s *Server) writeTooLarge(w http.ResponseWriter) {
	httpErrorData(w, http.StatusRequestEntityTooLarge, "upload_too_large", s.tooLargeMessage(),
		map[string]any{"limit": s.maxUploadBytes() >> 20})
}

func (s *Server) tooLargeMessage() string {
	return fmt.Sprintf("file too large: max %d MB", s.maxUploadBytes()>>20)
}

// moveFile puts a finished upload into place. A rename is the normal way and
// costs nothing, but it cannot cross file systems: with files/ mounted from
// another disk it fails, and every upload with it. Then the bytes are copied.
func moveFile(from, to string) error {
	if err := os.Rename(from, to); err == nil {
		return nil
	}
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(to)
		return err
	}
	if err := dst.Close(); err != nil {
		os.Remove(to)
		return err
	}
	return nil
}

// receiveRawUpload stores a raw request body (curl -T) and answers with the
// stored upload.
func (s *Server) receiveRawUpload(w http.ResponseWriter, r *http.Request, req uploadRequest) (storedUpload, bool) {
	limit := s.maxUploadBytes()
	if r.ContentLength > limit {
		s.writeTooLarge(w)
		return storedUpload{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit+1)
	out, err := s.storeUpload(r.Body, req)
	if err != nil {
		s.writeUploadError(w, err)
		return storedUpload{}, false
	}
	writeJSON(w, out)
	return out, true
}

// handleUploadLimit tells the browser the per-file cap before it sends a file.
func (s *Server) handleUploadLimit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]int64{"maxBytes": s.maxUploadBytes()})
}

// handleUpload is the browser's upload: one multipart field named "file",
// optionally under ?page=, streamed part by part.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	limit := s.maxUploadBytes()
	pageID := r.URL.Query().Get("page")
	if pageID != "" && !s.canWriteReq(r, pageID) {
		httpError(w, 403, "forbidden")
		return
	}
	if r.ContentLength > limit+multipartSlack {
		s.writeTooLarge(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit+multipartSlack)
	mr, err := r.MultipartReader()
	if err != nil {
		httpError(w, 400, "upload malformed")
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			httpError(w, 400, "missing file field")
			return
		}
		if err != nil {
			// The envelope is the sender's: a broken one is a 400, never a 500
			// with the parser's words in it. Past the limit is still a 413.
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				s.writeTooLarge(w)
			} else {
				httpErrorCode(w, http.StatusBadRequest, "upload_malformed", "upload malformed")
			}
			return
		}
		if part.FormName() != "file" {
			continue
		}
		out, err := s.storeUpload(part, uploadRequest{FileName: part.FileName(), PageID: pageID})
		if err != nil {
			s.writeUploadError(w, err)
			return
		}
		writeJSON(w, map[string]string{"url": out.URL})
		return
	}
}

// handlePutPageFile attaches a raw request body to a page as a file block:
// curl -T report.pdf -H "Authorization: Bearer …" …/api/pages/{id}/files/
func (s *Server) handlePutPageFile(w http.ResponseWriter, r *http.Request) {
	pageID := r.PathValue("id")
	if !s.canWriteReq(r, pageID) {
		httpError(w, 404, "page not found")
		return
	}
	fileName := r.PathValue("name")
	out, ok := s.receiveRawUpload(w, r, uploadRequest{FileName: fileName, PageID: pageID, Attach: true})
	if !ok {
		return
	}
	u := requestUser(r)
	actorType := "human"
	if u.TokenKind != "" {
		actorType = "agent"
	}
	s.audit(actorType, u.ID, u.Name, "upload_file", pageID, s.pageWorkspace(pageID), out.summary(fileName))
}

// uploadTicket is a one-time upload address issued by upload_file.
type uploadTicket struct {
	User     user // the credential as it called upload_file, scope and kind included
	FileName string
	PageID   string
	Expires  time.Time
}

// uploadTicketStore keeps the tickets in memory; a restart voids them.
type uploadTicketStore struct {
	mu      sync.Mutex
	tickets map[string]uploadTicket
}

func newUploadTicketStore() *uploadTicketStore {
	return &uploadTicketStore{tickets: map[string]uploadTicket{}}
}

// issue stores a ticket and returns its token, or refuses when the account
// already holds maxOpenTickets unused ones.
func (st *uploadTicketStore) issue(t uploadTicket) (string, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	open := 0
	for tok, old := range st.tickets {
		if now.After(old.Expires) {
			delete(st.tickets, tok)
		} else if old.User.ID == t.User.ID {
			open++
		}
	}
	if open >= maxOpenTickets {
		return "", errTooManyTickets
	}
	tok := randomToken(24)
	st.tickets[tok] = t
	return tok, nil
}

// take removes a ticket and returns it while it is still valid.
func (st *uploadTicketStore) take(tok string) (uploadTicket, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	t, ok := st.tickets[tok]
	delete(st.tickets, tok)
	return t, ok && time.Now().Before(t.Expires)
}

// mcpUploadTicket answers upload_file without data: a one-time address the
// agent sends the file to.
//
// Only for a key or a signed-in connection. The address is checked against
// that key when the file arrives (credentialAlive), and a browser session has
// none to check; it has the editor, which takes files directly.
func (s *Server) mcpUploadTicket(u *user, fileName, pageID, publicBase string) (string, error) {
	if u.TokenKind == "" || u.TokenID == "" {
		return "", fmt.Errorf("upload addresses are for agents with a key or a signed-in connection; in the browser, drop the file onto the page")
	}
	tok, err := s.uploadTickets.issue(uploadTicket{
		User:     *u,
		FileName: fileName,
		PageID:   pageID,
		Expires:  time.Now().Add(uploadTicketTTL),
	})
	if err != nil {
		return "", fmt.Errorf("%d upload addresses are already open and unused; use them, or wait until they expire (%d minutes)",
			maxOpenTickets, int(uploadTicketTTL/time.Minute))
	}
	url := publicBase + "/api/upload/" + tok
	target := "stored without a page"
	if pageID != "" {
		target = "attached to page " + pageID
	}
	return fmt.Sprintf("Upload address for %s, valid for %d minutes and one upload:\n%s\n\n"+
		"Send the file's bytes as the request body, no other headers needed:\n"+
		"curl -sS --fail-with-body -T '<path to %s>' '%s'\n\n"+
		"The answer is JSON with the stored file's url; the file is %s. Limit: %d MB.",
		fileName, int(uploadTicketTTL/time.Minute), url, fileName, url, target, s.maxUploadBytes()>>20), nil
}

// credentialAlive reports whether the key a ticket was issued to still exists.
// A key deleted, a connection signed out, a password changed: each ends the
// key, and with it every address it was given. Checked on arrival, because the
// address outlives the call that made it by up to a quarter of an hour.
func (s *Server) credentialAlive(u *user) bool {
	var n int
	switch u.TokenKind {
	case tokenKindAPI:
		s.db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE id = ? AND user_id = ?`, u.TokenID, u.ID).Scan(&n)
	case tokenKindOAuth:
		s.db.QueryRow(`SELECT COUNT(*) FROM oauth_grants WHERE id = ? AND user_id = ?`, u.TokenID, u.ID).Scan(&n)
	}
	return n > 0
}

// handlePutTicketUpload receives the body for a ticket. The ticket is spent on
// the first attempt, and the page is checked again against the credential that
// asked for it.
func (s *Server) handlePutTicketUpload(w http.ResponseWriter, r *http.Request) {
	if !s.agentAddressAllowed(r) {
		s.refuseAgentAddress(w, r)
		return
	}
	t, ok := s.uploadTickets.take(r.PathValue("ticket"))
	if !ok {
		httpError(w, 404, "upload address unknown, used or expired: call upload_file again for a new one")
		return
	}
	current := s.userByID(t.User.ID)
	if current == nil || current.Disabled {
		httpError(w, 403, "this account has been deactivated")
		return
	}
	if !s.credentialAlive(&t.User) {
		httpError(w, 403, "the key this address was issued to no longer exists")
		return
	}
	if t.PageID != "" && (!s.canWrite(t.User.ID, t.PageID) || !s.credentialMayEnter(&t.User, s.pageWorkspace(t.PageID))) {
		httpError(w, 404, "page not found")
		return
	}
	out, ok := s.receiveRawUpload(w, r, uploadRequest{FileName: t.FileName, PageID: t.PageID, Attach: t.PageID != ""})
	if !ok {
		return
	}
	// No workspace without a page, as the inline path does (mcpAuditWorkspace):
	// the entry carries the file's address, and filed under the account's
	// default workspace it handed every member of it a file that belongs to
	// nobody's page.
	s.audit("agent", t.User.ID, t.User.Name+" (MCP)", "upload_file", t.PageID, s.pageWorkspace(t.PageID), out.summary(t.FileName))
}

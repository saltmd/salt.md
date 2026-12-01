package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Microsoft Graph, read only, as the app itself (groupsync.go is the only
// caller).
//
// The sync has to run when nobody is signed in: a person leaves a group in the
// directory and the workspace has to go without them signing in again, which is
// precisely what they will not do. So it cannot borrow anybody's sign-in. It
// signs in as an app registration of its own (client credentials) and needs two
// APPLICATION permissions with admin consent:
//
//	GroupMember.Read.All  who is in a group, nested groups included
//	User.Read.All         whether an account is blocked. accountEnabled is not
//	                      among the basic properties User.ReadBasic.All covers.
//
// Neither needs Entra ID P1. A groups claim in the token would have, the
// moment it is filtered to the groups assigned to the app, and it says nothing
// at all between two sign-ins.
//
// Its own app rather than the one behind "Sign in with Microsoft", although
// that one is taken when no other is set: the sign-in app is often open to
// every directory and carries a mail permission too. With the directory
// permissions on it, whoever learns that one secret reads the whole directory.
// Kept apart, a leaked sign-in secret signs nobody in without their password.

const (
	graphBase  = "https://graph.microsoft.com/v1.0"
	graphScope = "https://graph.microsoft.com/.default"
	// checkMemberGroups takes at most 20 group IDs per call.
	graphCheckBatch = 20
)

// graphUser is the part of a directory account the sync reads.
type graphUser struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Mail        string `json:"mail"`
	UPN         string `json:"userPrincipalName"`
	// A pointer, because ABSENT is an answer of its own: Graph returns members
	// it may not describe with nothing but their ID. Read as false it would
	// switch off every account in the directory; read as true it would let a
	// blocked one stay. Neither is acceptable, so the run stops instead.
	AccountEnabled *bool `json:"accountEnabled"`
}

// graphError is what Microsoft said when it refused. Code and Message are
// Microsoft's own words and reach the owner as they came, beside a sentence of
// ours (see groupSyncFailure).
type graphError struct {
	Status  int
	Code    string
	Message string
}

func (e *graphError) Error() string {
	if e.Code == "" && e.Message == "" {
		return fmt.Sprintf("Microsoft answered %d", e.Status)
	}
	return fmt.Sprintf("Microsoft answered %d: %s %s", e.Status, e.Code, e.Message)
}

// graphTokenCache holds the app token between runs. It is keyed by what the
// token was minted for, so a changed secret or tenant fetches a new one rather
// than going on with the old.
type graphTokenCache struct {
	mu    sync.Mutex
	key   string
	token string
	exp   time.Time
}

type graphClient struct {
	s       *Server
	tenant  string
	id      string
	secret  string
	http    *http.Client
	retries int
}

// newGraphClient is a client for the sync's directory, or nil when the
// instance lacks what the sync needs: an app, and the directory as an ID. A
// domain will not do, because tid is always the ID and every account the sync
// touches is compared with it.
func (s *Server) newGraphClient() *graphClient {
	tenant := s.groupSyncTenant()
	id, secret := s.groupSyncApp()
	if tenant == "" || id == "" || secret == "" {
		return nil
	}
	// No Transport: http.DefaultTransport, the same as the sign-in. The tests
	// stand in for Microsoft there.
	return &graphClient{s: s, tenant: tenant, id: id, secret: secret,
		http: &http.Client{Timeout: 20 * time.Second}, retries: 2}
}

// token returns an app token for Graph, from the cache while it has five
// minutes left.
func (g *graphClient) token(ctx context.Context) (string, error) {
	sum := sha256.Sum256([]byte(g.tenant + "\x00" + g.id + "\x00" + g.secret))
	key := hex.EncodeToString(sum[:])
	c := &g.s.graphTok
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == key && c.token != "" && time.Until(c.exp) > 5*time.Minute {
		return c.token, nil
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", g.id)
	form.Set("client_secret", g.secret)
	form.Set("scope", graphScope)
	req, err := http.NewRequestWithContext(ctx, "POST", microsoftEndpoint(g.tenant, "token"), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string          `json:"access_token"`
		ExpiresIn   json.RawMessage `json:"expires_in"` // a number, or a number in a string
		Error       string          `json:"error"`
		ErrorDesc   string          `json:"error_description"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok)
	if resp.StatusCode != http.StatusOK || tok.AccessToken == "" {
		return "", &graphError{Status: resp.StatusCode, Code: tok.Error, Message: firstLine(tok.ErrorDesc)}
	}
	secs, _ := strconv.Atoi(strings.Trim(string(tok.ExpiresIn), `"`))
	if secs <= 0 {
		secs = 3600
	}
	c.key, c.token, c.exp = key, tok.AccessToken, time.Now().Add(time.Duration(secs)*time.Second)
	return c.token, nil
}

// firstLine keeps what a provider message says and drops what it files: the
// first line, and nothing from "Trace ID:" on. Microsoft appends a trace ID, a
// correlation ID and a timestamp, sometimes on lines of their own and
// sometimes on the same one, and to whoever reads the settings they are noise.
func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if i := strings.Index(s, "Trace ID:"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// do sends one request to Graph. A 429 or 503 is waited out and retried
// briefly; Microsoft throttles by the app, and a run should not fail on the
// first sign of it.
func (g *graphClient) do(ctx context.Context, method, path string, body any, eventual bool) (int, []byte, error) {
	tok, err := g.token(ctx)
	if err != nil {
		return 0, nil, err
	}
	target := path
	if !strings.HasPrefix(target, "https://") {
		target = graphBase + path
	}
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, rd)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if eventual {
			// Required by Graph for the OData cast on member lists.
			req.Header.Set("ConsistencyLevel", "eventual")
		}
		resp, err := g.http.Do(req)
		if err != nil {
			return 0, nil, err
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && attempt < g.retries {
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if wait <= 0 || wait > 10 {
				wait = 2
			}
			select {
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			case <-time.After(time.Duration(wait) * time.Second):
			}
			continue
		}
		return resp.StatusCode, data, nil
	}
}

// graphFail turns an answer that is not a success into a graphError.
func graphFail(status int, data []byte) error {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(data, &e)
	return &graphError{Status: status, Code: e.Error.Code, Message: firstLine(e.Error.Message)}
}

// groupMembers lists every USER in a group, nested groups included, following
// Graph's pages to the end. A list that stopped halfway would read as "these
// people left", so any failure on any page fails the whole list.
func (g *graphClient) groupMembers(ctx context.Context, groupID string) ([]graphUser, error) {
	next := "/groups/" + url.PathEscape(groupID) + "/transitiveMembers/microsoft.graph.user" +
		"?$select=id,displayName,mail,userPrincipalName,accountEnabled&$top=999&$count=true"
	var out []graphUser
	for pages := 0; next != ""; pages++ {
		if pages >= 200 {
			return nil, fmt.Errorf("group %s: more than 200 pages of members", groupID)
		}
		// A next link is followed only into Graph itself. It is Microsoft's
		// value, but it is a URL the server would otherwise send its token to.
		if strings.HasPrefix(next, "https://") && !strings.HasPrefix(next, graphBase+"/") {
			return nil, fmt.Errorf("group %s: unexpected next link", groupID)
		}
		status, data, err := g.do(ctx, "GET", next, nil, true)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, graphFail(status, data)
		}
		var page struct {
			Value    []graphUser `json:"value"`
			NextLink string      `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("group %s: unreadable member list", groupID)
		}
		out = append(out, page.Value...)
		next = page.NextLink
	}
	return out, nil
}

// groupName is the group's display name, for the settings and the log.
func (g *graphClient) groupName(ctx context.Context, groupID string) (string, error) {
	status, data, err := g.do(ctx, "GET", "/groups/"+url.PathEscape(groupID)+"?$select=id,displayName", nil, false)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", graphFail(status, data)
	}
	var grp struct {
		DisplayName string `json:"displayName"`
	}
	json.Unmarshal(data, &grp)
	return grp.DisplayName, nil
}

const graphUserSelect = "$select=id,displayName,mail,userPrincipalName,accountEnabled"

// user reads one account by its ID or its user principal name. found is false
// when the directory does not know it: deleted, or never there.
func (g *graphClient) user(ctx context.Context, idOrUPN string) (graphUser, bool, error) {
	status, data, err := g.do(ctx, "GET", "/users/"+url.PathEscape(idOrUPN)+"?"+graphUserSelect, nil, false)
	if err != nil {
		return graphUser{}, false, err
	}
	if status == http.StatusNotFound {
		return graphUser{}, false, nil
	}
	if status != http.StatusOK {
		return graphUser{}, false, graphFail(status, data)
	}
	var u graphUser
	if err := json.Unmarshal(data, &u); err != nil || u.ID == "" {
		return graphUser{}, false, fmt.Errorf("unreadable account")
	}
	return u, true, nil
}

// userByEmail finds an account by its address: as the user principal name
// first, which is what a Microsoft 365 address usually is, then as its mail.
func (g *graphClient) userByEmail(ctx context.Context, email string) (graphUser, bool, error) {
	if u, ok, err := g.user(ctx, email); err != nil || ok {
		return u, ok, err
	}
	// OData quotes a quote by doubling it.
	filter := "mail eq '" + strings.ReplaceAll(email, "'", "''") + "'"
	status, data, err := g.do(ctx, "GET", "/users?$filter="+url.QueryEscape(filter)+"&"+graphUserSelect, nil, false)
	if err != nil {
		return graphUser{}, false, err
	}
	if status != http.StatusOK {
		return graphUser{}, false, graphFail(status, data)
	}
	var list struct {
		Value []graphUser `json:"value"`
	}
	json.Unmarshal(data, &list)
	if len(list.Value) != 1 {
		// None, or an address two accounts claim: neither identifies anybody.
		return graphUser{}, false, nil
	}
	return list.Value[0], true, nil
}

// memberOf reports which of the given groups an account is in, nested
// membership included.
func (g *graphClient) memberOf(ctx context.Context, oid string, groupIDs []string) (map[string]bool, error) {
	in := map[string]bool{}
	for start := 0; start < len(groupIDs); start += graphCheckBatch {
		end := start + graphCheckBatch
		if end > len(groupIDs) {
			end = len(groupIDs)
		}
		status, data, err := g.do(ctx, "POST", "/users/"+url.PathEscape(oid)+"/checkMemberGroups",
			map[string]any{"groupIds": groupIDs[start:end]}, false)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, graphFail(status, data)
		}
		var res struct {
			Value []string `json:"value"`
		}
		if err := json.Unmarshal(data, &res); err != nil {
			return nil, fmt.Errorf("unreadable group check")
		}
		for _, id := range res.Value {
			in[strings.ToLower(id)] = true
		}
	}
	return in, nil
}

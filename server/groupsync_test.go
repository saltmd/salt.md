package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// Workspaces from Microsoft groups (groupsync.go), against a directory that
// lives in this file.
//
// Every rule of the sync is a decision somebody asked for, and each one is held
// here by a test that fails when it breaks: what a group gives, what a person
// set by hand, what a blocked account means, what the safety stop holds, and
// who may change any of it.

const (
	groupTech = "11111111-1111-4111-8111-111111111111"
	groupLead = "22222222-2222-4222-8222-222222222222"
	groupNone = "33333333-3333-4333-8333-333333333333"
)

type dirUser struct {
	id, name, mail, upn string
	enabled             bool
	hideEnabled         bool // answered without accountEnabled, as Graph does without User.Read.All
}

// dirStub stands in for login.microsoftonline.com and graph.microsoft.com.
type dirStub struct {
	next http.RoundTripper
	mu   sync.Mutex

	users       map[string]*dirUser
	groups      map[string][]string // group → member IDs
	groupNames  map[string]string
	pageSize    int
	fail        int  // status every Graph call answers with, 0 for none
	badSecret   bool // the token endpoint refuses the app
	foreignNext bool // the next link points somewhere else

	// The account the authorization-code exchange signs in as.
	signIn struct{ email, name, tid, oid string }

	graphCalls int
	noEventual int // member lists requested without ConsistencyLevel: eventual
}

func stubDirectory(t *testing.T) *dirStub {
	t.Helper()
	d := &dirStub{next: http.DefaultTransport, users: map[string]*dirUser{}, groups: map[string][]string{},
		groupNames: map[string]string{groupTech: "Technik", groupLead: "Leitung", groupNone: "Leer"}, pageSize: 100}
	http.DefaultTransport = d
	t.Cleanup(func() { http.DefaultTransport = d.next })
	return d
}

func (d *dirStub) person(id, name, upn string) *dirUser {
	d.mu.Lock()
	defer d.mu.Unlock()
	u := &dirUser{id: id, name: name, mail: upn, upn: upn, enabled: true}
	d.users[id] = u
	return u
}

func (d *dirStub) join(group string, ids ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.groups[group] = append(d.groups[group], ids...)
}

func (d *dirStub) leave(group, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var keep []string
	for _, x := range d.groups[group] {
		if x != id {
			keep = append(keep, x)
		}
	}
	d.groups[group] = keep
}

func (d *dirStub) setEnabled(id string, on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.users[id].enabled = on
}

func jsonResp(r *http.Request, status int, v any) *http.Response {
	b, _ := json.Marshal(v)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(b)), Request: r}
}

func (u *dirUser) json() map[string]any {
	m := map[string]any{"id": u.id, "displayName": u.name, "mail": u.mail, "userPrincipalName": u.upn}
	if !u.hideEnabled {
		m["accountEnabled"] = u.enabled
	}
	return m
}

func (d *dirStub) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Host {
	case "login.microsoftonline.com":
		return d.token(r), nil
	case "graph.microsoft.com":
		d.mu.Lock()
		defer d.mu.Unlock()
		d.graphCalls++
		return d.graph(r), nil
	}
	return d.next.RoundTrip(r)
}

func (d *dirStub) token(r *http.Request) *http.Response {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	if form.Get("grant_type") == "client_credentials" {
		if d.badSecret {
			return jsonResp(r, 401, map[string]string{"error": "invalid_client",
				"error_description": "AADSTS7000215: Invalid client secret provided.\r\nTrace ID: 0000"})
		}
		return jsonResp(r, 200, map[string]any{"access_token": "app-token", "expires_in": 3599, "token_type": "Bearer"})
	}
	claims, _ := json.Marshal(map[string]string{"email": d.signIn.email, "name": d.signIn.name, "tid": d.signIn.tid, "oid": d.signIn.oid})
	return jsonResp(r, 200, map[string]string{"access_token": "access",
		"id_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".unsigned"})
}

func (d *dirStub) graph(r *http.Request) *http.Response {
	if r.Header.Get("Authorization") != "Bearer app-token" {
		return jsonResp(r, 401, map[string]any{"error": map[string]string{"code": "InvalidAuthenticationToken"}})
	}
	if d.fail != 0 {
		return jsonResp(r, d.fail, map[string]any{"error": map[string]string{
			"code": "Authorization_RequestDenied", "message": "Insufficient privileges to complete the operation."}})
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1.0")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(parts) == 4 && parts[0] == "groups" && parts[2] == "transitiveMembers" && parts[3] == "microsoft.graph.user":
		if r.Header.Get("ConsistencyLevel") != "eventual" {
			d.noEventual++
		}
		ids, ok := d.groups[parts[1]]
		if _, named := d.groupNames[parts[1]]; !ok && !named {
			return jsonResp(r, 404, map[string]any{"error": map[string]string{"code": "Request_ResourceNotFound"}})
		}
		start := 0
		fmt.Sscan(r.URL.Query().Get("$skiptoken"), &start)
		var page []map[string]any
		end := start + d.pageSize
		if end > len(ids) {
			end = len(ids)
		}
		for _, id := range ids[start:end] {
			page = append(page, d.users[id].json())
		}
		out := map[string]any{"value": page}
		if end < len(ids) {
			host := "https://graph.microsoft.com"
			if d.foreignNext {
				host = "https://graph.example.net"
			}
			out["@odata.nextLink"] = fmt.Sprintf("%s/v1.0/groups/%s/transitiveMembers/microsoft.graph.user?$skiptoken=%d", host, parts[1], end)
		}
		return jsonResp(r, 200, out)
	case len(parts) == 2 && parts[0] == "groups":
		name, ok := d.groupNames[parts[1]]
		if !ok {
			return jsonResp(r, 404, map[string]any{"error": map[string]string{"code": "Request_ResourceNotFound"}})
		}
		return jsonResp(r, 200, map[string]string{"id": parts[1], "displayName": name})
	case len(parts) == 1 && parts[0] == "users":
		filter := r.URL.Query().Get("$filter")
		var list []map[string]any
		for _, u := range d.users {
			if filter == "mail eq '"+u.mail+"'" {
				list = append(list, u.json())
			}
		}
		return jsonResp(r, 200, map[string]any{"value": list})
	case len(parts) == 2 && parts[0] == "users":
		for _, u := range d.users {
			if u.id == parts[1] || strings.EqualFold(u.upn, parts[1]) {
				return jsonResp(r, 200, u.json())
			}
		}
		return jsonResp(r, 404, map[string]any{"error": map[string]string{"code": "Request_ResourceNotFound"}})
	case len(parts) == 3 && parts[0] == "users" && parts[2] == "checkMemberGroups" && r.Method == "POST":
		var body struct {
			GroupIDs []string `json:"groupIds"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		in := []string{}
		for _, g := range body.GroupIDs {
			for _, id := range d.groups[g] {
				if id == parts[1] {
					in = append(in, g)
				}
			}
		}
		return jsonResp(r, 200, map[string]any{"value": in})
	}
	return jsonResp(r, 400, map[string]any{"error": map[string]string{"code": "BadRequest", "message": "stub: " + r.URL.String()}})
}

// ---- the instance ----

type gsFixture struct {
	s      *Server
	dir    *dirStub
	owner  string // user ID
	cookie string // the owner's session
	docs   string // a workspace the Technik group gives
	sales  string // one nobody maps
}

func newGroupSyncFixture(t *testing.T) *gsFixture {
	t.Helper()
	f := &gsFixture{s: testServer(t)}
	f.owner, f.cookie = signedIn(t, f.s, "owner@example.com")
	f.s.setSetting("oauth_ms_id", "client")
	f.s.setSetting("oauth_ms_secret", "secret")
	f.s.setSetting(settingGroupSyncTenant, tenantID)
	f.dir = stubDirectory(t)
	f.docs = f.workspace(t, "Documentation")
	f.sales = f.workspace(t, "Sales")
	f.mapGroup(t, groupTech, f.docs, "member")
	f.s.setSetting(settingGroupSync, "1")
	return f
}

func (f *gsFixture) workspace(t *testing.T, name string) string {
	t.Helper()
	id := newID()
	if _, err := f.s.db.Exec(`INSERT INTO workspaces (id, name, created_at, owner_id) VALUES (?, ?, ?, ?)`, id, name, now(), f.owner); err != nil {
		t.Fatal(err)
	}
	f.s.db.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES (?, ?, 'admin')`, id, f.owner)
	return id
}

func (f *gsFixture) mapGroup(t *testing.T, group, ws, role string) {
	t.Helper()
	if _, err := f.s.db.Exec(`INSERT INTO group_mappings (group_id, workspace_id, role) VALUES (?, ?, ?)
		ON CONFLICT(group_id, workspace_id) DO UPDATE SET role = excluded.role`, group, ws, role); err != nil {
		t.Fatal(err)
	}
}

// account is a salt account for a directory person, not linked yet: the way
// every account looks on the day the sync is switched on.
func (f *gsFixture) account(t *testing.T, email, name string) string {
	t.Helper()
	id := newID()
	if _, err := f.s.db.Exec(`INSERT INTO users (id, email, name, color, password_hash, is_admin, created_at)
		VALUES (?, ?, ?, '#2f7d4f', 'x', 0, ?)`, id, email, name, now()); err != nil {
		t.Fatal(err)
	}
	f.s.addOrgMember(id, false)
	return id
}

func (f *gsFixture) run(t *testing.T) *groupSyncResult {
	t.Helper()
	for i := 0; ; i++ {
		res, err := f.s.runGroupSync(context.Background(), true, false)
		// The loop may be running one of its own, nudged by a settings change.
		if errors.Is(err, errGroupSyncBusy) && i < 200 {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		return res
	}
}

// member returns role and source, "" when there is no row.
func (f *gsFixture) member(ws, uid string) (role, source string) {
	f.s.db.QueryRow(`SELECT role, source FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, ws, uid).Scan(&role, &source)
	return role, source
}

func (f *gsFixture) call(t *testing.T, method, path, cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	rec := httptest.NewRecorder()
	f.s.ServeHTTP(rec, req)
	return rec
}

func (f *gsFixture) auditActions(t *testing.T) []string {
	t.Helper()
	rows, err := f.s.db.Query(`SELECT action FROM audit_log WHERE actor_type = 'system' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		rows.Scan(&a)
		out = append(out, a)
	}
	return out
}

// ---- what a group gives ----

func TestGroupSyncGivesAndTakesAway(t *testing.T) {
	f := newGroupSyncFixture(t)
	ada := f.account(t, "ada@example.com", "Ada")
	bob := f.account(t, "bob@example.com", "Bob")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.person("b0000000-0000-4000-8000-000000000002", "Bob", "bob@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")

	f.run(t)
	if role, src := f.member(f.docs, ada); role != "member" || src != sourceGroup {
		t.Fatalf("Ada in Documentation: got %q/%q, want member given by the group", role, src)
	}
	if role, _ := f.member(f.docs, bob); role != "" {
		t.Errorf("Bob is in no group and was given Documentation (%s)", role)
	}
	if role, _ := f.member(f.sales, ada); role != "" {
		t.Errorf("Sales is mapped to nothing and Ada landed in it")
	}
	var oid string
	f.s.db.QueryRow(`SELECT ms_oid FROM users WHERE id = ?`, ada).Scan(&oid)
	if oid != "a0000000-0000-4000-8000-000000000001" {
		t.Errorf("Ada was matched by her address and not linked to her directory account (%q)", oid)
	}
	var detail string
	f.s.db.QueryRow(`SELECT detail FROM audit_log WHERE action = 'group_member_added' AND workspace_id = ?`, f.docs).Scan(&detail)
	if !strings.Contains(detail, `"Technik"`) || !strings.Contains(detail, `"Documentation"`) || !strings.Contains(detail, `"Ada"`) {
		t.Errorf("the log does not say who, where and why: %s", detail)
	}

	// A second run with nothing changed changes nothing.
	if res := f.run(t); len(res.Counts) != 0 {
		t.Errorf("an idle run did something: %v", res.Counts)
	}

	f.dir.leave(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	if role, _ := f.member(f.docs, ada); role != "" {
		t.Errorf("Ada left the group and kept Documentation (%s)", role)
	}
	f.s.db.QueryRow(`SELECT detail FROM audit_log WHERE action = 'group_member_removed'`).Scan(&detail)
	if !strings.Contains(detail, `"Technik"`) {
		t.Errorf("the removal does not name the group that gave it: %s", detail)
	}
}

func TestGroupSyncHighestRoleWins(t *testing.T) {
	f := newGroupSyncFixture(t)
	f.mapGroup(t, groupLead, f.docs, "admin")
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.dir.join(groupLead, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	if role, _ := f.member(f.docs, ada); role != "admin" {
		t.Fatalf("two groups give admin and member: got %q, want admin", role)
	}
	f.dir.leave(groupLead, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	if role, src := f.member(f.docs, ada); role != "member" || src != sourceGroup {
		t.Errorf("after leaving the admin group: got %q/%q, want member from the group", role, src)
	}
}

// ---- what a person set by hand ----

func TestGroupSyncLeavesHandMadeMemberships(t *testing.T) {
	f := newGroupSyncFixture(t)
	const (
		adaID  = "a0000000-0000-4000-8000-000000000001"
		carlID = "c0000000-0000-4000-8000-000000000003"
		doraID = "d0000000-0000-4000-8000-000000000004"
		erikID = "e0000000-0000-4000-8000-000000000005"
	)
	ada := f.account(t, "ada@example.com", "Ada")
	carl := f.account(t, "carl@example.com", "Carl")
	dora := f.account(t, "dora@example.com", "Dora")
	erik := f.account(t, "erik@example.com", "Erik")
	for id, who := range map[string]string{adaID: "ada", carlID: "carl", doraID: "dora", erikID: "erik"} {
		f.dir.person(id, who, who+"@example.com")
	}
	// Carl is in Documentation by hand and in no group. Dora is admin there by
	// hand and also in the group. Both existed before the sync was switched on.
	f.s.db.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES (?, ?, 'member')`, f.docs, carl)
	f.s.db.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES (?, ?, 'admin')`, f.docs, dora)
	f.dir.join(groupTech, adaID, doraID, erikID)
	f.run(t)
	if role, src := f.member(f.docs, carl); role != "member" || src != "" {
		t.Errorf("Carl, set by hand: got %q/%q", role, src)
	}
	if role, src := f.member(f.docs, dora); role != "admin" || src != "" {
		t.Errorf("Dora, admin by hand and in the group: got %q/%q, want admin as set by hand", role, src)
	}

	// The owner changes Ada's role by hand: hers from now on.
	if rec := f.call(t, "PATCH", "/api/workspaces/"+f.docs+"/members/"+ada, f.cookie, `{"role":"viewer"}`); rec.Code != 200 {
		t.Fatalf("role change: %d %s", rec.Code, rec.Body)
	}
	// And takes Documentation away from Erik although the group gives it.
	if rec := f.call(t, "DELETE", "/api/workspaces/"+f.docs+"/members/"+erik+"?confirmPrivate=1", f.cookie, ""); rec.Code != 200 {
		t.Fatalf("removal: %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 2; i++ {
		f.run(t)
		if role, _ := f.member(f.docs, ada); role != "viewer" {
			t.Errorf("run %d: Ada's role set by hand became %q", i, role)
		}
		if role, _ := f.member(f.docs, erik); role != "" {
			t.Errorf("run %d: Erik, taken away by hand, was given Documentation back", i)
		}
	}

	// Leaving the group takes nothing a person changed.
	f.dir.leave(groupTech, adaID)
	f.dir.leave(groupTech, doraID)
	f.run(t)
	if role, _ := f.member(f.docs, ada); role != "viewer" {
		t.Errorf("Ada left the group: her role set by hand went (%q)", role)
	}
	if role, _ := f.member(f.docs, dora); role != "admin" {
		t.Errorf("Dora left the group: her membership set by hand went (%q)", role)
	}

	// Erik leaves and joins again: a new join, and the group gives again.
	f.dir.leave(groupTech, erikID)
	f.run(t)
	f.dir.join(groupTech, erikID)
	f.run(t)
	if role, src := f.member(f.docs, erik); role != "member" || src != sourceGroup {
		t.Errorf("Erik joined again: got %q/%q, want member from the group", role, src)
	}
}

func TestGroupSyncHandAdditionIsKeptAfterLeaving(t *testing.T) {
	f := newGroupSyncFixture(t)
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	// Added again by hand (as an admin would through the member dialog): from
	// now on it is a person's decision.
	if rec := f.call(t, "POST", "/api/workspaces/"+f.docs+"/members", f.cookie, `{"email":"ada@example.com","role":"member"}`); rec.Code != 200 {
		t.Fatalf("add by hand: %d %s", rec.Code, rec.Body)
	}
	f.dir.leave(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	if role, src := f.member(f.docs, ada); role != "member" || src != "" {
		t.Errorf("added by hand, then left the group: got %q/%q, want the hand-made row", role, src)
	}
}

// ---- blocked accounts ----

func TestGroupSyncSwitchesOffBlockedAccounts(t *testing.T) {
	f := newGroupSyncFixture(t)
	const adaID = "a0000000-0000-4000-8000-000000000001"
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person(adaID, "Ada", "ada@example.com")
	f.dir.join(groupTech, adaID)
	f.run(t)
	tok, _ := f.s.createSession(ada)

	f.dir.setEnabled(adaID, false)
	f.run(t)
	var disabled int
	var by string
	f.s.db.QueryRow(`SELECT disabled, disabled_by FROM users WHERE id = ?`, ada).Scan(&disabled, &by)
	if disabled != 1 || by != disabledByGroup {
		t.Fatalf("blocked in the directory: disabled=%d by %q", disabled, by)
	}
	var sessions int
	f.s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`, ada).Scan(&sessions)
	if rec := f.call(t, "GET", "/api/workspaces", sessionCookie+"="+tok, ""); rec.Code == 200 || sessions != 0 {
		t.Errorf("the session of a blocked account still works (%d, %d sessions)", rec.Code, sessions)
	}
	if role, _ := f.member(f.docs, ada); role != "" {
		t.Errorf("a blocked account kept what the group gave")
	}

	// Unblocked: switched back on, because the sync switched it off.
	f.dir.setEnabled(adaID, true)
	f.run(t)
	f.s.db.QueryRow(`SELECT disabled FROM users WHERE id = ?`, ada).Scan(&disabled)
	if role, _ := f.member(f.docs, ada); disabled != 0 || role != "member" {
		t.Errorf("unblocked: disabled=%d, Documentation %q", disabled, role)
	}

	// Blocked again, and an admin switches the account back on by hand. That
	// stands: nothing changed in the directory since.
	f.dir.setEnabled(adaID, false)
	f.run(t)
	if rec := f.call(t, "PUT", "/api/users/"+ada+"/disabled", f.cookie, `{"disabled":false}`); rec.Code != 200 {
		t.Fatalf("reactivate by hand: %d %s", rec.Code, rec.Body)
	}
	f.run(t)
	f.s.db.QueryRow(`SELECT disabled FROM users WHERE id = ?`, ada).Scan(&disabled)
	if disabled != 0 {
		t.Errorf("switched on by hand, switched off again by the next run")
	}

	// Switched off by hand: the sync never switches that back on.
	f.call(t, "PUT", "/api/users/"+ada+"/disabled", f.cookie, `{"disabled":true}`)
	f.dir.setEnabled(adaID, true)
	f.run(t)
	f.s.db.QueryRow(`SELECT disabled FROM users WHERE id = ?`, ada).Scan(&disabled)
	if disabled != 1 {
		t.Errorf("an account switched off by hand was switched on by the sync")
	}
}

func TestGroupSyncFindsPeopleOutsideTheGroups(t *testing.T) {
	f := newGroupSyncFixture(t)
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.account(t, "ada@example.com", "Ada")
	// Fred left: blocked, in no group any more, never signed in since the
	// sync was switched on. Gina is gone from the directory altogether and
	// was linked before.
	fred := f.account(t, "fred@example.com", "Fred")
	u := f.dir.person("f0000000-0000-4000-8000-000000000006", "Fred", "fred@example.com")
	u.enabled = false
	gina := f.account(t, "gina@example.com", "Gina")
	f.s.db.Exec(`UPDATE users SET ms_tid = ?, ms_oid = ? WHERE id = ?`, tenantID, "90000000-0000-4000-8000-000000000007", gina)
	// An outside account at another address is nobody the directory knows.
	outsider := f.account(t, "peter@elsewhere.example", "Peter")

	f.run(t)
	off := func(id string) bool {
		var d int
		f.s.db.QueryRow(`SELECT disabled FROM users WHERE id = ?`, id).Scan(&d)
		return d == 1
	}
	if !off(fred) {
		t.Errorf("Fred is blocked in the directory and his account stayed on")
	}
	if !off(gina) {
		t.Errorf("Gina is deleted in the directory and her account stayed on")
	}
	if off(outsider) {
		t.Errorf("an outside account was switched off")
	}
	var oid string
	f.s.db.QueryRow(`SELECT ms_oid FROM users WHERE id = ?`, outsider).Scan(&oid)
	if oid != "" {
		t.Errorf("an outside account was linked to %q", oid)
	}
}

func TestGroupSyncNeverTouchesTheOwner(t *testing.T) {
	f := newGroupSyncFixture(t)
	const ownerOID = "00000000-0000-4000-8000-0000000000aa"
	f.dir.person(ownerOID, "Owner", "owner@example.com")
	f.dir.join(groupTech, ownerOID)
	f.s.db.Exec(`DELETE FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, f.docs, f.owner)
	// Somebody else has to be in charge of the workspace, or the test proves
	// the last-admin guard instead.
	f.run(t)
	if role, _ := f.member(f.docs, f.owner); role != "" {
		t.Errorf("a group gave the owner a workspace (%s): emergency access is the logged way in", role)
	}
	f.dir.setEnabled(ownerOID, false)
	f.run(t)
	var d int
	f.s.db.QueryRow(`SELECT disabled FROM users WHERE id = ?`, f.owner).Scan(&d)
	if d != 0 {
		t.Errorf("the owner was switched off")
	}
}

// ---- when something goes wrong ----

func TestGroupSyncChangesNothingOnError(t *testing.T) {
	f := newGroupSyncFixture(t)
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.run(t)

	f.dir.leave(groupTech, "a0000000-0000-4000-8000-000000000001")
	for name, breakIt := range map[string]func(){
		"refused":      func() { f.dir.fail = 403 },
		"wrong secret": func() { f.dir.badSecret = true; f.s.graphTok = graphTokenCache{} },
		"no accountEnabled": func() {
			f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
			f.dir.users["a0000000-0000-4000-8000-000000000001"].hideEnabled = true
		},
		"group missing": func() { f.mapGroup(t, "44444444-4444-4444-8444-444444444444", f.sales, "member") },
	} {
		breakIt()
		if _, err := f.s.runGroupSync(context.Background(), true, false); err == nil {
			t.Errorf("%s: the run reported success", name)
		}
		if role, _ := f.member(f.docs, ada); role != "member" {
			t.Errorf("%s: a failed run took Documentation away", name)
		}
		f.dir.fail, f.dir.badSecret = 0, false
		f.dir.users["a0000000-0000-4000-8000-000000000001"].hideEnabled = false
		f.dir.leave(groupTech, "a0000000-0000-4000-8000-000000000001")
		f.s.db.Exec(`DELETE FROM group_mappings WHERE group_id = '44444444-4444-4444-8444-444444444444'`)
	}
	code, _, detail := groupSyncFailure(&graphError{Status: 403, Code: "Authorization_RequestDenied", Message: "Insufficient privileges"})
	if code != "group_sync_denied" || !strings.Contains(detail, "Authorization_RequestDenied") {
		t.Errorf("a refusal reads as %q (%s)", code, detail)
	}
	// Microsoft files a trace ID, a correlation ID and a timestamp after what
	// it says, on a line of their own or on the same one. Neither belongs in the
	// settings.
	for _, raw := range []string{
		"AADSTS90002: Tenant 'x' not found. Trace ID: 1 Correlation ID: 2 Timestamp: 3",
		"AADSTS90002: Tenant 'x' not found.\r\nTrace ID: 1",
	} {
		if got := firstLine(raw); got != "AADSTS90002: Tenant 'x' not found." {
			t.Errorf("firstLine(%q) = %q", raw, got)
		}
	}
}

func TestGroupSyncFollowsPagesAndOnlyIntoGraph(t *testing.T) {
	f := newGroupSyncFixture(t)
	f.dir.pageSize = 2
	var ids []string
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("a0000000-0000-4000-8000-00000000000%d", i)
		f.dir.person(id, fmt.Sprint("P", i), fmt.Sprintf("p%d@example.com", i))
		ids = append(ids, f.account(t, fmt.Sprintf("p%d@example.com", i), fmt.Sprint("P", i)))
		f.dir.join(groupTech, id)
	}
	f.run(t)
	for _, id := range ids {
		if role, _ := f.member(f.docs, id); role != "member" {
			t.Errorf("a member on a later page was missed")
		}
	}
	if f.dir.noEventual != 0 {
		t.Errorf("member lists asked for without ConsistencyLevel: eventual, which Graph requires for the cast")
	}
	f.dir.foreignNext = true
	if _, err := f.s.runGroupSync(context.Background(), true, false); err == nil {
		t.Errorf("a next link to another host was followed")
	}
}

func TestGroupSyncHoldsAMassRemoval(t *testing.T) {
	f := newGroupSyncFixture(t)
	var ids []string
	for i := 0; i < 6; i++ {
		oid := fmt.Sprintf("a0000000-0000-4000-8000-00000000001%d", i)
		f.dir.person(oid, fmt.Sprint("P", i), fmt.Sprintf("p%d@example.com", i))
		ids = append(ids, f.account(t, fmt.Sprintf("p%d@example.com", i), fmt.Sprint("P", i)))
		f.dir.join(groupTech, oid)
	}
	f.run(t)
	f.dir.mu.Lock()
	f.dir.groups[groupTech] = nil
	f.dir.mu.Unlock()

	res := f.run(t)
	if !res.Held || res.Losing != 6 {
		t.Fatalf("six of six people losing access: held=%v losing=%d", res.Held, res.Losing)
	}
	for _, id := range ids {
		if role, _ := f.member(f.docs, id); role != "member" {
			t.Fatalf("a held run removed somebody")
		}
	}
	if acts := f.auditActions(t); acts[len(acts)-1] != "group_sync_held" {
		t.Errorf("the hold is not in the log: %v", acts)
	}
	// "Sync now" after looking at the list: past the stop.
	if res, err := f.s.runGroupSync(context.Background(), true, true); err != nil || res.Counts["remove"] != 6 {
		t.Errorf("forced run: %v %v", res, err)
	}
}

func TestGroupSyncKeepsTheLastAdmin(t *testing.T) {
	f := newGroupSyncFixture(t)
	other := f.workspace(t, "Board")
	f.s.db.Exec(`DELETE FROM workspace_members WHERE workspace_id = ?`, other)
	f.mapGroup(t, groupLead, other, "admin")
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupLead, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	f.dir.leave(groupLead, "a0000000-0000-4000-8000-000000000001")
	res := f.run(t)
	if role, _ := f.member(other, ada); role != "admin" {
		t.Errorf("the only admin of a workspace was removed by the sync")
	}
	if res.Counts["keep"] != 1 {
		t.Errorf("the kept admin is not reported: %v", res.Counts)
	}
}

// ---- signing in ----

func (f *gsFixture) signIn(t *testing.T, email, oid string) *httptest.ResponseRecorder {
	t.Helper()
	f.dir.signIn.email, f.dir.signIn.name, f.dir.signIn.tid, f.dir.signIn.oid = email, strings.Split(email, "@")[0], tenantID, oid
	_, cb := microsoftRoundTrip(t, f.s, "/api/oauth/microsoft", "")
	return cb
}

func oauthErrorOf(rec *httptest.ResponseRecorder) string {
	loc, _ := url.Parse(rec.Header().Get("Location"))
	return loc.Query().Get("oauthError")
}

func TestGroupSyncSignIn(t *testing.T) {
	f := newGroupSyncFixture(t)
	f.s.setSetting("signup_mode", "invite")
	const (
		newOID  = "a0000000-0000-4000-8000-000000000001"
		lostOID = "b0000000-0000-4000-8000-000000000002"
	)
	f.dir.person(newOID, "Nora", "nora@example.com")
	f.dir.person(lostOID, "Otto", "otto@example.com")
	f.dir.join(groupTech, newOID)

	// A member of a mapped group gets an account at the first sign-in, under
	// "by invitation only", and lands in the workspace straight away.
	cb := f.signIn(t, "nora@example.com", newOID)
	if !hasSession(cb) {
		t.Fatalf("a group member was refused: %s", cb.Header().Get("Location"))
	}
	var nora string
	f.s.db.QueryRow(`SELECT id FROM users WHERE email = 'nora@example.com'`).Scan(&nora)
	if role, src := f.member(f.docs, nora); role != "member" || src != sourceGroup {
		t.Errorf("first sign-in: Documentation %q/%q", role, src)
	}

	// Somebody in no mapped group gets nothing.
	if cb := f.signIn(t, "otto@example.com", lostOID); oauthErrorOf(cb) != "oauth_no_group" || hasSession(cb) {
		t.Errorf("no group: got %q", cb.Header().Get("Location"))
	}
	var n int
	f.s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email = 'otto@example.com'`).Scan(&n)
	if n != 0 {
		t.Errorf("an account was created for somebody in no group")
	}

	// The directory cannot be asked: no account, and it says why.
	f.dir.fail = 503
	f.dir.join(groupTech, lostOID)
	if cb := f.signIn(t, "otto@example.com", lostOID); oauthErrorOf(cb) != "oauth_group_check_failed" {
		t.Errorf("directory down: got %q", cb.Header().Get("Location"))
	}
	f.dir.fail = 0

	// An existing account signs in and is linked; leaving the group is
	// noticed at the next sign-in, without waiting for a run.
	f.dir.leave(groupTech, newOID)
	f.signIn(t, "nora@example.com", newOID)
	if role, _ := f.member(f.docs, nora); role != "" {
		t.Errorf("left the group, signed in, kept Documentation")
	}

	// Renamed in the directory: the same account, found by its ID.
	f.dir.join(groupTech, newOID)
	if cb := f.signIn(t, "nora.new@example.com", newOID); !hasSession(cb) {
		t.Fatalf("renamed: %s", cb.Header().Get("Location"))
	}
	f.s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email LIKE 'nora%'`).Scan(&n)
	if n != 1 {
		t.Errorf("a renamed address made %d accounts", n)
	}
}

func TestGroupSyncSignInOfDeactivatedAccounts(t *testing.T) {
	f := newGroupSyncFixture(t)
	const adaOID = "a0000000-0000-4000-8000-000000000001"
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person(adaOID, "Ada", "ada@example.com")
	f.dir.join(groupTech, adaOID)
	f.run(t)

	// Switched off by the sync while blocked; the directory lets her in again
	// before the next run: she is back.
	f.s.db.Exec(`UPDATE users SET disabled = 1, disabled_by = ?, ms_state = ? WHERE id = ?`, disabledByGroup, msBlocked, ada)
	if cb := f.signIn(t, "ada@example.com", adaOID); !hasSession(cb) {
		t.Errorf("unblocked and signing in: %s", cb.Header().Get("Location"))
	}

	// Switched off by a person: stays off, and says so.
	f.s.db.Exec(`UPDATE users SET disabled = 1, disabled_by = '' WHERE id = ?`, ada)
	if cb := f.signIn(t, "ada@example.com", adaOID); oauthErrorOf(cb) != "account_disabled" {
		t.Errorf("deactivated by hand: got %q", cb.Header().Get("Location"))
	}

	// Ada's address goes to somebody new. Her account was switched off by the
	// sync; the newcomer must not wake it up.
	f.s.db.Exec(`UPDATE users SET disabled = 1, disabled_by = ? WHERE id = ?`, disabledByGroup, ada)
	f.dir.person("c0000000-0000-4000-8000-000000000009", "Ada Two", "ada@example.com")
	f.dir.join(groupTech, "c0000000-0000-4000-8000-000000000009")
	if cb := f.signIn(t, "ada@example.com", "c0000000-0000-4000-8000-000000000009"); hasSession(cb) {
		t.Errorf("a newcomer with a former colleague's address woke up the old account")
	}
}

func TestGroupSyncOffKeepsTheRegistrationPolicy(t *testing.T) {
	f := newGroupSyncFixture(t)
	f.s.setSetting(settingGroupSync, "")
	f.s.setSetting("signup_mode", "invite")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Nora", "nora@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	if cb := f.signIn(t, "nora@example.com", "a0000000-0000-4000-8000-000000000001"); oauthErrorOf(cb) != "oauth_signup_blocked" {
		t.Errorf("sync off, invitation only: got %q", cb.Header().Get("Location"))
	}
	if f.dir.graphCalls != 0 {
		t.Errorf("the sign-in asked the directory with the sync off")
	}
}

// ---- the settings ----

func TestGroupSyncSettingsAreTheOwners(t *testing.T) {
	f := newGroupSyncFixture(t)
	adminID, adminCookie := signedIn(t, f.s, "admin@example.com")
	f.s.db.Exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, adminID)
	f.s.db.Exec(`UPDATE org_members SET role = 'admin' WHERE user_id = ?`, adminID)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/admin/group-sync", ""},
		{"PUT", "/api/admin/group-sync", `{"enabled":false,"mappings":[]}`},
		{"POST", "/api/admin/group-sync/run", `{"apply":false}`},
	} {
		if rec := f.call(t, c.method, c.path, adminCookie, c.body); rec.Code != 403 {
			t.Errorf("an admin who is not the owner: %s %s answered %d", c.method, c.path, rec.Code)
		}
	}

	put := func(body string) *httptest.ResponseRecorder {
		return f.call(t, "PUT", "/api/admin/group-sync", f.cookie, body)
	}
	personal := f.s.createPersonalWorkspace(f.owner, "Owner")
	for name, c := range map[string]struct{ body, code string }{
		"a personal space":  {`{"mappings":[{"groupId":"` + groupTech + `","workspaceId":"` + personal + `","role":"member"}]}`, "group_sync_workspace_personal"},
		"a group as a name": {`{"mappings":[{"groupId":"Technik","workspaceId":"` + f.docs + `","role":"member"}]}`, "group_sync_group_invalid"},
		"an unknown role":   {`{"mappings":[{"groupId":"` + groupTech + `","workspaceId":"` + f.docs + `","role":"boss"}]}`, "group_sync_role_invalid"},
		"a domain":          {`{"tenant":"contoso.onmicrosoft.com","mappings":[]}`, "group_sync_tenant_invalid"},
	} {
		rec := put(c.body)
		var e struct{ Code string }
		json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != 400 || e.Code != c.code {
			t.Errorf("%s: %d %s, want 400 %s", name, rec.Code, rec.Body, c.code)
		}
	}

	rec := put(`{"enabled":true,"tenant":"` + strings.ToUpper(tenantID) + `","clientId":"sync-app","secret":"sync-secret",
		"mappings":[{"groupId":"` + strings.ToUpper(groupLead) + `","workspaceId":"` + f.sales + `","role":"viewer"},
		{"groupId":"` + groupTech + `","workspaceId":"` + f.docs + `","role":"member"}]}`)
	if rec.Code != 200 {
		t.Fatalf("a valid mapping: %d %s", rec.Code, rec.Body)
	}
	var cfg groupSyncConfig
	json.Unmarshal(rec.Body.Bytes(), &cfg)
	if !cfg.Enabled || len(cfg.Mappings) != 2 || cfg.Tenant != tenantID || !cfg.SecretSet || strings.Contains(rec.Body.String(), "sync-secret") {
		t.Errorf("stored: %s", rec.Body)
	}
	if id, secret := f.s.groupSyncApp(); id != "sync-app" || secret != "sync-secret" {
		t.Errorf("the sync's own app is not used: %q", id)
	}
	var roles []string
	for _, m := range cfg.Mappings {
		roles = append(roles, m.GroupID+"="+m.Role)
	}
	sort.Strings(roles)
	if roles[0] != groupTech+"=member" || roles[1] != groupLead+"=viewer" {
		t.Errorf("mappings: %v", roles)
	}

	// An API token is no key to this, even the owner's.
	tok := f.call(t, "POST", "/api/tokens", f.cookie, `{"name":"t","scope":"write"}`)
	var created struct{ Token string }
	json.Unmarshal(tok.Body.Bytes(), &created)
	req := httptest.NewRequest("GET", "/api/admin/group-sync", nil)
	req.Header.Set("Authorization", "Bearer "+created.Token)
	r2 := httptest.NewRecorder()
	f.s.ServeHTTP(r2, req)
	if r2.Code != 403 {
		t.Errorf("the owner's API token read the group sync settings: %d", r2.Code)
	}

	// "Check now" changes nothing.
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	check := f.call(t, "POST", "/api/admin/group-sync/run", f.cookie, `{"apply":false}`)
	if check.Code != 200 || !strings.Contains(check.Body.String(), `"kind":"add"`) {
		t.Fatalf("check: %d %s", check.Code, check.Body)
	}
	if role, _ := f.member(f.docs, ada); role != "" {
		t.Errorf("checking changed something")
	}
	if run := f.call(t, "POST", "/api/admin/group-sync/run", f.cookie, `{"apply":true}`); run.Code != 200 {
		t.Fatalf("run: %d %s", run.Code, run.Body)
	}
	if role, _ := f.member(f.docs, ada); role != "member" {
		t.Errorf("Sync now did not apply")
	}

	// A workspace taken away by hand is listed, and can be handed back to the
	// group.
	f.call(t, "DELETE", "/api/workspaces/"+f.docs+"/members/"+ada+"?confirmPrivate=1", f.cookie, "")
	got := f.call(t, "GET", "/api/admin/group-sync", f.cookie, "")
	json.Unmarshal(got.Body.Bytes(), &cfg)
	if len(cfg.Revoked) != 1 || cfg.Revoked[0].UserID != ada {
		t.Fatalf("taken away by hand, not listed: %s", got.Body)
	}
	if rec := f.call(t, "DELETE", "/api/admin/group-sync/revoked/"+f.docs+"/"+ada, f.cookie, ""); rec.Code != 200 {
		t.Fatalf("lift: %d %s", rec.Code, rec.Body)
	}
	f.run(t)
	if role, _ := f.member(f.docs, ada); role != "member" {
		t.Errorf("handed back to the group, not given again")
	}
}

func TestMemberListShowsWhatAGroupGave(t *testing.T) {
	f := newGroupSyncFixture(t)
	ada := f.account(t, "ada@example.com", "Ada")
	f.dir.person("a0000000-0000-4000-8000-000000000001", "Ada", "ada@example.com")
	f.dir.join(groupTech, "a0000000-0000-4000-8000-000000000001")
	f.run(t)
	rec := f.call(t, "GET", "/api/workspaces/"+f.docs+"/members", f.cookie, "")
	var list []memberJSON
	json.Unmarshal(rec.Body.Bytes(), &list)
	for _, m := range list {
		if (m.UserID == ada) != m.FromGroup {
			t.Errorf("%s: fromGroup=%v", m.Name, m.FromGroup)
		}
	}
}

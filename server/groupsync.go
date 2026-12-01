package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// Workspaces from Microsoft groups.
//
// The groups in the directory give people their basic set of workspaces, and a
// person's own decisions sit on top of that. Five rules carry all of it, and
// each was asked for rather than defaulted into:
//
//  1. Being in a mapped group gives its workspace with its role. Several groups
//     giving one workspace: the highest role.
//  2. What a person set by hand is never touched. A row the sync gave and
//     somebody then changed is a row set by hand. A workspace somebody took
//     away by hand stays away as long as a group would give it.
//  3. Leaving a group takes away only what a group gave and nobody changed.
//  4. A blocked or deleted Microsoft account switches the salt account off, the
//     way an admin would. Back on in the directory, the sync switches back on
//     only what it switched off itself.
//  5. An account is created at the first Microsoft sign-in, and only for a
//     member of a mapped group.
//
// Everything that existed before the sync was turned on counts as set by hand,
// so the first run takes nothing away from anybody.
//
// The instance owner is outside all of it: never given anything, never
// switched off. The owner reaches every workspace through emergency access,
// which is logged; a group mapping must not become a quieter way in.

const (
	settingGroupSync       = "group_sync_enabled"
	settingGroupSyncTenant = "group_sync_tenant"
	settingGroupSyncID     = "group_sync_client_id"
	settingGroupSyncSecret = "group_sync_client_secret"
	settingGroupSyncState  = "group_sync_state"

	sourceGroup     = "group"
	disabledByGroup = "group_sync"

	msEnabled = "enabled"
	msBlocked = "blocked"

	groupSyncEvery = 15 * time.Minute
	// How long an account that the directory does not know is left alone before
	// it is looked up by its address again.
	groupSyncLookupPause = 24 * time.Hour
)

// workspaceRoles are the roles a workspace knows, highest first. The settings
// offer exactly these, so a role added here appears there without a change to
// the interface. normalizeRole must know every one of them.
var workspaceRoles = []string{"admin", "member", "viewer"}

func roleRank(r string) int {
	for i, x := range workspaceRoles {
		if x == r {
			return len(workspaceRoles) - i
		}
	}
	return 0
}

func (s *Server) groupSyncOn() bool { return s.boolSetting(settingGroupSync) }

// groupSyncTenant is the directory the sync reads: its own setting, or the
// sign-in's tenant when that is an ID.
func (s *Server) groupSyncTenant() string {
	if t := strings.ToLower(strings.TrimSpace(s.setting(settingGroupSyncTenant, ""))); msTenantGUID.MatchString(t) {
		return t
	}
	if t := s.setting(settingMSTenant, ""); msTenantGUID.MatchString(t) {
		return t
	}
	return ""
}

// groupSyncApp is the app the sync reads the directory as: its own when one is
// set, the sign-in app otherwise (see graph.go for why its own is better).
func (s *Server) groupSyncApp() (id, secret string) {
	id, secret = s.setting(settingGroupSyncID, ""), s.setting(settingGroupSyncSecret, "")
	if id != "" && secret != "" {
		return id, secret
	}
	return s.oauthClient("microsoft")
}

type groupMapping struct {
	GroupID     string `json:"groupId"`
	GroupName   string `json:"groupName"`
	WorkspaceID string `json:"workspaceId"`
	Role        string `json:"role"`
}

func (s *Server) groupMappings() []groupMapping {
	rows, err := s.db.Query(`SELECT m.group_id, m.group_name, m.workspace_id, m.role
		FROM group_mappings m JOIN workspaces w ON w.id = m.workspace_id
		WHERE w.is_personal = 0 ORDER BY w.name, m.group_name, m.group_id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []groupMapping
	for rows.Next() {
		var m groupMapping
		if rows.Scan(&m.GroupID, &m.GroupName, &m.WorkspaceID, &m.Role) == nil {
			out = append(out, m)
		}
	}
	return out
}

// ---- the plan ----

type wsUser struct{ ws, user string }

type syncAccount struct {
	ID, Email, Name   string
	Verified          bool
	Disabled          bool
	DisabledBy        string
	Tid, Oid, MSState string
}

type memberRow struct{ role, source string }

type groupGrant struct {
	role   string
	groups []string // group IDs
}

// syncChange is one thing a run does, or would do. The browser shows the list
// before anything happens ("Check now"), so it names people and workspaces,
// not just IDs.
type syncChange struct {
	Kind          string   `json:"kind"` // add | role | remove | keep | disable | enable | link | create
	UserID        string   `json:"userId"`
	UserName      string   `json:"userName"`
	Email         string   `json:"email"`
	WorkspaceID   string   `json:"workspaceId,omitempty"`
	WorkspaceName string   `json:"workspaceName,omitempty"`
	Role          string   `json:"role,omitempty"`
	FromRole      string   `json:"fromRole,omitempty"`
	Groups        []string `json:"groups,omitempty"` // names, for people
	// Why an account goes off: "blocked" or "deleted". Why a workspace goes:
	// the groups that gave it.
	Reason string `json:"reason,omitempty"`

	oid string // link: the directory ID to record
}

// syncPlan is a run's outcome before it is applied.
type syncPlan struct {
	changes []syncChange
	// Directory state to record without anything a person would notice.
	states map[string]string // account ID → enabled | blocked
	// Workspaces taken away by hand that no group gives any more: the hand
	// decision has nothing left to overrule, and a later join counts as new.
	clear []wsUser
	// What the groups give, to store for the next manual removal to consult.
	grants map[wsUser]groupGrant
	// How many people the sync looks after, and how many would lose access.
	managed, losing int
}

// planMemberships compares what the groups give with what is there, for the
// workspaces in scope. onlyUser narrows it to one account (a sign-in).
func planMemberships(scope map[string]bool, rows map[wsUser]memberRow, revoked map[wsUser]bool,
	grants map[wsUser]groupGrant, accounts map[string]*syncAccount, owner, onlyUser string) (out []syncChange, clear []wsUser) {
	keys := map[wsUser]bool{}
	for k, r := range rows {
		if r.source == sourceGroup {
			keys[k] = true
		}
	}
	for k := range revoked {
		keys[k] = true
	}
	for k := range grants {
		keys[k] = true
	}
	for k := range keys {
		if !scope[k.ws] || k.user == owner || (onlyUser != "" && k.user != onlyUser) {
			continue
		}
		a := accounts[k.user]
		if a == nil {
			continue
		}
		row, hasRow := rows[k]
		g, hasGrant := grants[k]
		ch := syncChange{UserID: a.ID, UserName: a.Name, Email: a.Email, WorkspaceID: k.ws}
		switch {
		case hasRow && row.source != sourceGroup:
			// Set by hand: never touched. A leftover hand removal has nothing to
			// guard any more.
			if revoked[k] {
				clear = append(clear, k)
			}
		case hasRow && hasGrant:
			if row.role != g.role {
				ch.Kind, ch.Role, ch.FromRole, ch.Groups = "role", g.role, row.role, g.groups
				out = append(out, ch)
			}
		case hasRow:
			ch.Kind, ch.FromRole = "remove", row.role
			out = append(out, ch)
		case revoked[k]:
			if !hasGrant {
				clear = append(clear, k)
			}
		case hasGrant && !a.Disabled:
			ch.Kind, ch.Role, ch.Groups = "add", g.role, g.groups
			out = append(out, ch)
		}
	}
	return out, clear
}

// sortChanges puts a plan in a stable order a person can read: by kind, then
// workspace, then name.
func sortChanges(cs []syncChange) {
	order := map[string]int{"create": 0, "link": 1, "disable": 2, "enable": 3, "add": 4, "role": 5, "remove": 6, "keep": 7}
	sort.SliceStable(cs, func(i, j int) bool {
		if order[cs[i].Kind] != order[cs[j].Kind] {
			return order[cs[i].Kind] < order[cs[j].Kind]
		}
		if cs[i].WorkspaceName != cs[j].WorkspaceName {
			return cs[i].WorkspaceName < cs[j].WorkspaceName
		}
		return cs[i].UserName < cs[j].UserName
	})
}

// ---- reading the instance ----

type syncSnapshot struct {
	owner    string
	accounts map[string]*syncAccount
	rows     map[wsUser]memberRow
	revoked  map[wsUser]bool
	oldGrant map[wsUser]groupGrant
	wsNames  map[string]string
	scope    map[string]bool // mapped workspaces plus every one holding a row the sync gave
}

func (s *Server) instanceOwner() string {
	var id string
	s.db.QueryRow(`SELECT user_id FROM org_members WHERE org_id = ? AND role = ?`, s.defaultOrg(), roleOwner).Scan(&id)
	return id
}

// snapshot reads what the plan compares against. Each query is drained before
// the next: the server has one connection, and a cursor left open blocks it.
func (s *Server) syncSnapshot(mappings []groupMapping, onlyUser string) (*syncSnapshot, error) {
	snap := &syncSnapshot{
		owner:    s.instanceOwner(),
		accounts: map[string]*syncAccount{},
		rows:     map[wsUser]memberRow{},
		revoked:  map[wsUser]bool{},
		oldGrant: map[wsUser]groupGrant{},
		wsNames:  map[string]string{},
		scope:    map[string]bool{},
	}
	q := `SELECT id, email, name, email_verified, disabled, disabled_by, ms_tid, ms_oid, ms_state FROM users`
	args := []any{}
	if onlyUser != "" {
		q += ` WHERE id = ?`
		args = append(args, onlyUser)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a syncAccount
		var verified, disabled int
		if rows.Scan(&a.ID, &a.Email, &a.Name, &verified, &disabled, &a.DisabledBy, &a.Tid, &a.Oid, &a.MSState) == nil {
			a.Verified, a.Disabled = verified != 0, disabled != 0
			a.Email = strings.ToLower(a.Email)
			snap.accounts[a.ID] = &a
		}
	}
	rows.Close()

	for _, m := range mappings {
		snap.scope[m.WorkspaceID] = true
	}
	if rows, err = s.db.Query(`SELECT DISTINCT workspace_id FROM workspace_members WHERE source = ?`, sourceGroup); err != nil {
		return nil, err
	}
	for rows.Next() {
		var ws string
		if rows.Scan(&ws) == nil {
			snap.scope[ws] = true
		}
	}
	rows.Close()

	if rows, err = s.db.Query(`SELECT id, name FROM workspaces`); err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			snap.wsNames[id] = name
		}
	}
	rows.Close()

	if rows, err = s.db.Query(`SELECT workspace_id, user_id, role, source FROM workspace_members`); err != nil {
		return nil, err
	}
	for rows.Next() {
		var k wsUser
		var r memberRow
		if rows.Scan(&k.ws, &k.user, &r.role, &r.source) == nil && snap.scope[k.ws] && (onlyUser == "" || k.user == onlyUser) {
			snap.rows[k] = r
		}
	}
	rows.Close()

	if rows, err = s.db.Query(`SELECT workspace_id, user_id FROM group_revoked`); err != nil {
		return nil, err
	}
	for rows.Next() {
		var k wsUser
		if rows.Scan(&k.ws, &k.user) == nil && (onlyUser == "" || k.user == onlyUser) {
			snap.revoked[k] = true
		}
	}
	rows.Close()

	if rows, err = s.db.Query(`SELECT workspace_id, user_id, role, groups FROM group_grants`); err != nil {
		return nil, err
	}
	for rows.Next() {
		var k wsUser
		var g groupGrant
		var groups string
		if rows.Scan(&k.ws, &k.user, &g.role, &groups) == nil && (onlyUser == "" || k.user == onlyUser) {
			if groups != "" {
				g.groups = strings.Split(groups, ",")
			}
			snap.oldGrant[k] = g
		}
	}
	rows.Close()
	return snap, nil
}

// ---- a full run ----

type groupSyncResult struct {
	At      string       `json:"at"`
	Applied bool         `json:"applied"`
	Held    bool         `json:"held"`
	Code    string       `json:"code,omitempty"`
	Error   string       `json:"error,omitempty"`
	Detail  string       `json:"detail,omitempty"`
	Changes []syncChange `json:"changes"`
	Managed int          `json:"managed"`
	Losing  int          `json:"losing"`
	// What the last APPLIED run did, kept in the stored state so a check that
	// changed nothing does not erase it.
	Counts map[string]int `json:"counts,omitempty"`
}

// errGroupSyncBusy: another run holds the lock.
var errGroupSyncBusy = errors.New("a sync is already running")

// groupSyncFailure turns an error into the code the browser translates, the
// English for everybody else and Microsoft's own words beside them.
func groupSyncFailure(err error) (code, msg, detail string) {
	var ge *graphError
	if errors.As(err, &ge) {
		detail = strings.TrimSpace(ge.Code + " " + ge.Message)
		switch {
		case ge.Status == 400 || ge.Status == 401:
			return "group_sync_app", "Microsoft did not accept the app for the group sync. Check the directory ID, the app ID and the secret.", detail
		case ge.Status == 403:
			return "group_sync_denied", "Microsoft refused: the app lacks the permissions GroupMember.Read.All and User.Read.All, or the admin consent for them.", detail
		case ge.Status == 404:
			return "group_sync_group_missing", "A mapped group does not exist in the directory.", detail
		}
		return "group_sync_failed", "The group sync failed. Nothing was changed.", detail
	}
	if errors.Is(err, errGroupSyncBusy) {
		return "group_sync_busy", "A sync is already running. Try again in a moment.", ""
	}
	return "group_sync_failed", "The group sync failed. Nothing was changed.", err.Error()
}

// runGroupSync reads the directory, plans and (when apply) applies. force
// applies a plan that the safety stop would otherwise hold.
//
// Any error before applying changes nothing at all. A member list that broke
// off halfway reads exactly like a list of people who left.
func (s *Server) runGroupSync(ctx context.Context, apply, force bool) (*groupSyncResult, error) {
	if !s.groupSyncMu.TryLock() {
		return nil, errGroupSyncBusy
	}
	defer s.groupSyncMu.Unlock()

	g := s.newGraphClient()
	if g == nil {
		return nil, fmt.Errorf("not configured")
	}
	mappings := s.groupMappings()
	if len(mappings) == 0 {
		return nil, fmt.Errorf("no mappings")
	}
	tenant := g.tenant

	// 1. The directory: every mapped group, complete, and its name.
	members := map[string][]graphUser{}
	names := map[string]string{}
	for _, m := range mappings {
		if _, done := members[m.GroupID]; done {
			continue
		}
		list, err := g.groupMembers(ctx, m.GroupID)
		if err != nil {
			return nil, err
		}
		members[m.GroupID] = list
		if name, err := g.groupName(ctx, m.GroupID); err == nil && name != "" {
			names[m.GroupID] = name
		}
	}

	// 2. The instance.
	snap, err := s.syncSnapshot(mappings, "")
	if err != nil {
		return nil, err
	}

	// 3. Who is who. By the directory ID first; an account not yet linked by its
	// confirmed address, which is the same trust the sign-in has always placed
	// in it.
	byOid := map[string]*syncAccount{}
	byEmail := map[string]*syncAccount{}
	for _, a := range snap.accounts {
		if a.Oid != "" && a.Tid == tenant {
			byOid[a.Oid] = a
		}
		if a.Verified && a.Email != "" {
			byEmail[a.Email] = a
		}
	}
	dir := map[string]graphUser{}
	inGroup := map[string]map[string]bool{}
	for gid, list := range members {
		inGroup[gid] = map[string]bool{}
		for _, u := range list {
			oid := strings.ToLower(u.ID)
			if oid == "" {
				continue
			}
			if u.AccountEnabled == nil {
				// Graph leaves out what the app may not read. Without it nobody
				// can be told apart from a blocked account.
				return nil, &graphError{Status: 403, Code: "accountEnabled missing", Message: "User.Read.All is needed to see whether an account is blocked."}
			}
			dir[oid] = u
			inGroup[gid][oid] = true
		}
	}
	oids := make([]string, 0, len(dir))
	for oid := range dir {
		oids = append(oids, oid)
	}
	sort.Strings(oids)

	plan := &syncPlan{states: map[string]string{}, grants: map[wsUser]groupGrant{}}
	acctOf := map[string]*syncAccount{}
	claimed := map[string]bool{}
	link := func(a *syncAccount, oid string) {
		plan.changes = append(plan.changes, syncChange{Kind: "link", UserID: a.ID, UserName: a.Name, Email: a.Email, oid: oid})
		acctOf[oid], claimed[a.ID] = a, true
	}
	for _, oid := range oids {
		if a := byOid[oid]; a != nil {
			acctOf[oid], claimed[a.ID] = a, true
		}
	}
	for _, oid := range oids {
		if acctOf[oid] != nil {
			continue
		}
		u := dir[oid]
		for _, e := range []string{strings.ToLower(u.Mail), strings.ToLower(u.UPN)} {
			a := byEmail[e]
			if e == "" || a == nil || claimed[a.ID] || (a.Oid != "" && a.Tid == tenant) {
				continue
			}
			link(a, oid)
			break
		}
	}
	observed := map[string]string{} // account ID → enabled | blocked
	for oid, a := range acctOf {
		observed[a.ID] = msBlocked
		if *dir[oid].AccountEnabled {
			observed[a.ID] = msEnabled
		}
	}

	// 4. Accounts the groups did not mention still have to be asked about:
	// somebody who left the company is usually in no group any more, and that
	// is exactly whose sessions have to end.
	domains := map[string]bool{}
	for _, u := range dir {
		for _, e := range []string{u.Mail, u.UPN} {
			if i := strings.LastIndex(e, "@"); i > 0 {
				domains[strings.ToLower(e[i+1:])] = true
			}
		}
	}
	ids := make([]string, 0, len(snap.accounts))
	for id := range snap.accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		a := snap.accounts[id]
		if claimed[a.ID] || a.Oid == "" || a.Tid != tenant {
			continue
		}
		if i := strings.LastIndex(a.Email, "@"); i > 0 {
			domains[a.Email[i+1:]] = true
		}
		u, found, err := g.user(ctx, a.Oid)
		if err != nil {
			return nil, err
		}
		claimed[a.ID] = true
		switch {
		case !found:
			observed[a.ID] = "deleted"
		case u.AccountEnabled == nil:
			return nil, &graphError{Status: 403, Code: "accountEnabled missing", Message: "User.Read.All is needed to see whether an account is blocked."}
		case *u.AccountEnabled:
			observed[a.ID] = msEnabled
		default:
			observed[a.ID] = msBlocked
		}
	}
	for _, id := range ids {
		a := snap.accounts[id]
		if claimed[a.ID] || a.Disabled || !a.Verified || a.ID == snap.owner {
			continue
		}
		i := strings.LastIndex(a.Email, "@")
		if i <= 0 || !domains[a.Email[i+1:]] {
			continue // not an address of this directory: an outside account
		}
		if t, ok := s.groupSyncLooked[a.ID]; ok && time.Since(t) < groupSyncLookupPause {
			continue
		}
		u, found, err := g.userByEmail(ctx, a.Email)
		if err != nil {
			return nil, err
		}
		oid := strings.ToLower(u.ID)
		if !found || acctOf[oid] != nil || byOid[oid] != nil || u.AccountEnabled == nil {
			s.groupSyncLooked[a.ID] = time.Now()
			continue
		}
		link(a, oid)
		observed[a.ID] = msBlocked
		if *u.AccountEnabled {
			observed[a.ID] = msEnabled
		}
	}

	// 5. What the groups give.
	groupNames := func(ids []string) []string {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			if n := names[id]; n != "" {
				out = append(out, n)
			} else {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return out
	}
	for _, m := range mappings {
		for oid := range inGroup[m.GroupID] {
			a := acctOf[oid]
			if a == nil || a.ID == snap.owner || observed[a.ID] != msEnabled {
				continue
			}
			k := wsUser{m.WorkspaceID, a.ID}
			gr := plan.grants[k]
			if roleRank(m.Role) > roleRank(gr.role) {
				gr.role = m.Role
			}
			gr.groups = append(gr.groups, m.GroupID)
			plan.grants[k] = gr
		}
	}

	// 6. Accounts switched off or back on, on a CHANGE of what the directory
	// says. A person who switched an account back on by hand is not overruled
	// at the next run, because nothing changed in the directory since.
	for _, id := range ids {
		a := snap.accounts[id]
		st, seen := observed[a.ID]
		if !seen {
			continue
		}
		state := st
		if st == "deleted" {
			state = msBlocked
		}
		if state != a.MSState {
			plan.states[a.ID] = state
		}
		ch := syncChange{UserID: a.ID, UserName: a.Name, Email: a.Email}
		switch {
		case state == msBlocked && a.MSState != msBlocked && !a.Disabled && a.ID != snap.owner:
			ch.Kind, ch.Reason = "disable", st
			plan.changes = append(plan.changes, ch)
		case state == msEnabled && a.MSState == msBlocked && a.Disabled && a.DisabledBy == disabledByGroup:
			ch.Kind = "enable"
			plan.changes = append(plan.changes, ch)
		}
	}

	// 7. Memberships. An account switched on in this run is given what its
	// groups give in the same run, and one switched off is given nothing new.
	for _, c := range plan.changes {
		if a := snap.accounts[c.UserID]; a != nil && (c.Kind == "enable" || c.Kind == "disable") {
			a.Disabled = c.Kind == "disable"
		}
	}
	ms, clear := planMemberships(snap.scope, snap.rows, snap.revoked, plan.grants, snap.accounts, snap.owner, "")
	for i := range ms {
		ms[i].WorkspaceName = snap.wsNames[ms[i].WorkspaceID]
		if ms[i].Kind == "remove" {
			ms[i].Groups = groupNames(snap.oldGrant[wsUser{ms[i].WorkspaceID, ms[i].UserID}].groups)
		} else {
			ms[i].Groups = groupNames(ms[i].Groups)
		}
	}
	plan.changes = append(plan.changes, ms...)
	plan.clear = clear

	// 8. The safety stop: count the people who would lose something.
	managedSet, losingSet := map[string]bool{}, map[string]bool{}
	for k, r := range snap.rows {
		if r.source == sourceGroup {
			managedSet[k.user] = true
		}
	}
	for _, a := range snap.accounts {
		if a.Oid != "" && a.Tid == tenant {
			managedSet[a.ID] = true
		}
	}
	for _, c := range plan.changes {
		if c.Kind == "link" {
			managedSet[c.UserID] = true
		}
		if c.Kind == "remove" || c.Kind == "disable" {
			losingSet[c.UserID] = true
		}
	}
	plan.managed, plan.losing = len(managedSet), len(losingSet)
	sortChanges(plan.changes)

	res := &groupSyncResult{At: now(), Changes: plan.changes, Managed: plan.managed, Losing: plan.losing}
	if res.Changes == nil {
		res.Changes = []syncChange{}
	}
	held := plan.losing > 3 && plan.losing*4 > plan.managed
	if !apply {
		res.Held = held
		return res, nil
	}
	if held && !force {
		res.Held = true
		s.audit("system", "", "", "group_sync_held", "", "", auditDetail(map[string]any{"count": plan.losing}))
		return res, nil
	}

	// Names before the plan is applied: a run that read them should keep them.
	for gid, n := range names {
		s.db.Exec(`UPDATE group_mappings SET group_name = ? WHERE group_id = ?`, n, gid)
	}
	res.Counts = s.applyGroupPlan(plan, tenant, "")
	res.Applied = true
	return res, nil
}

// ---- applying ----

// applyGroupPlan carries a plan out, statement by statement and each one
// conditional on what the plan saw: a row somebody changed in between is
// theirs, and the statement finds nothing to do. A run that stops halfway
// leaves nothing the next one cannot finish.
func (s *Server) applyGroupPlan(plan *syncPlan, tenant, onlyUser string) map[string]int {
	counts := map[string]int{}
	touched := map[string]bool{} // workspaces whose member list moved
	people := map[string]bool{}  // accounts whose workspace list moved
	for _, c := range plan.changes {
		done := false
		switch c.Kind {
		case "link":
			res, err := s.db.Exec(`UPDATE users SET ms_tid = ?, ms_oid = ? WHERE id = ? AND (ms_oid = '' OR ms_tid != ?)`,
				tenant, c.oid, c.UserID, tenant)
			done = err == nil && rowsHit(res)
		case "disable":
			res, err := s.db.Exec(`UPDATE users SET disabled = 1, disabled_by = ? WHERE id = ? AND disabled = 0`, disabledByGroup, c.UserID)
			if done = err == nil && rowsHit(res); done {
				s.endAccountAccess(c.UserID)
			}
		case "enable":
			res, err := s.db.Exec(`UPDATE users SET disabled = 0, disabled_by = '' WHERE id = ? AND disabled = 1 AND disabled_by = ?`, c.UserID, disabledByGroup)
			done = err == nil && rowsHit(res)
		case "add":
			res, err := s.db.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role, source) VALUES (?, ?, ?, ?)
				ON CONFLICT(workspace_id, user_id) DO NOTHING`, c.WorkspaceID, c.UserID, c.Role, sourceGroup)
			done = err == nil && rowsHit(res)
		case "role":
			if c.FromRole == "admin" && s.otherActiveAdmins(c.WorkspaceID, c.UserID) == 0 {
				counts["keep"]++
				break
			}
			res, err := s.db.Exec(`UPDATE workspace_members SET role = ? WHERE workspace_id = ? AND user_id = ? AND source = ? AND role = ?`,
				c.Role, c.WorkspaceID, c.UserID, sourceGroup, c.FromRole)
			done = err == nil && rowsHit(res)
		case "remove":
			// The same guard as every other removal: a workspace is never left
			// without an active admin.
			if c.FromRole == "admin" && s.otherActiveAdmins(c.WorkspaceID, c.UserID) == 0 {
				counts["keep"]++
				break
			}
			res, err := s.db.Exec(`DELETE FROM workspace_members WHERE workspace_id = ? AND user_id = ? AND source = ?`,
				c.WorkspaceID, c.UserID, sourceGroup)
			done = err == nil && rowsHit(res)
		}
		if !done {
			continue
		}
		counts[c.Kind]++
		if c.WorkspaceID != "" {
			touched[c.WorkspaceID] = true
		}
		people[c.UserID] = true
		s.auditGroupChange(c)
	}
	for id, st := range plan.states {
		s.db.Exec(`UPDATE users SET ms_state = ? WHERE id = ?`, st, id)
	}
	for _, k := range plan.clear {
		s.db.Exec(`DELETE FROM group_revoked WHERE workspace_id = ? AND user_id = ?`, k.ws, k.user)
	}
	// What the groups give, for the next manual removal to consult.
	if onlyUser == "" {
		s.db.Exec(`DELETE FROM group_grants`)
	} else {
		s.db.Exec(`DELETE FROM group_grants WHERE user_id = ?`, onlyUser)
	}
	for k, gr := range plan.grants {
		s.db.Exec(`INSERT INTO group_grants (workspace_id, user_id, role, groups) VALUES (?, ?, ?, ?)
			ON CONFLICT(workspace_id, user_id) DO UPDATE SET role = excluded.role, groups = excluded.groups`,
			k.ws, k.user, gr.role, strings.Join(gr.groups, ","))
	}
	// Open browsers fetch their workspace list again: the members of every
	// workspace that moved, and the people who moved, who are no longer members
	// of a workspace they just lost.
	for ws := range touched {
		s.workspaceChanged(ws)
	}
	if len(people) > 0 {
		s.events.broadcastTo(`{"type":"workspaces"}`, func(u *user) bool { return people[u.ID] })
	}
	return counts
}

func rowsHit(res interface{ RowsAffected() (int64, error) }) bool {
	n, _ := res.RowsAffected()
	return n > 0
}

// auditDetail is the detail of an automatic entry: JSON the activity log
// renders in the reader's language. A sentence written here would be English
// for everybody.
func auditDetail(v map[string]any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (s *Server) auditGroupChange(c syncChange) {
	action := map[string]string{
		"add": "group_member_added", "role": "group_member_role", "remove": "group_member_removed",
		"disable": "group_account_disabled", "enable": "group_account_enabled",
		"link": "group_account_linked", "create": "group_account_created",
	}[c.Kind]
	if action == "" {
		return
	}
	d := map[string]any{"user": c.UserName}
	if c.WorkspaceName != "" {
		d["workspace"] = c.WorkspaceName
	}
	if c.Role != "" {
		d["role"] = c.Role
	}
	if c.FromRole != "" {
		d["from"] = c.FromRole
	}
	if len(c.Groups) > 0 {
		d["groups"] = c.Groups
	}
	if c.Reason != "" {
		d["reason"] = c.Reason
	}
	s.audit("system", "", "", action, "", c.WorkspaceID, auditDetail(d))
}

// ---- hand changes ----

// noteHandMembership records that a person set this membership: it is theirs
// from now on, and a workspace they took away earlier is given back by their
// own hand.
func (s *Server) noteHandMembership(ws, userID string) {
	s.db.Exec(`UPDATE workspace_members SET source = '' WHERE workspace_id = ? AND user_id = ?`, ws, userID)
	s.db.Exec(`DELETE FROM group_revoked WHERE workspace_id = ? AND user_id = ?`, ws, userID)
}

// noteHandRemoval is called BEFORE a person removes a membership. When a group
// gave it, or gives it now, the removal is remembered so the next run does not
// undo it.
func (s *Server) noteHandRemoval(ws, userID, byID string) {
	var source string
	s.db.QueryRow(`SELECT source FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, ws, userID).Scan(&source)
	var granted int
	s.db.QueryRow(`SELECT COUNT(*) FROM group_grants WHERE workspace_id = ? AND user_id = ?`, ws, userID).Scan(&granted)
	if source != sourceGroup && granted == 0 {
		return
	}
	s.db.Exec(`INSERT INTO group_revoked (workspace_id, user_id, revoked_at, revoked_by) VALUES (?, ?, ?, ?)
		ON CONFLICT(workspace_id, user_id) DO UPDATE SET revoked_at = excluded.revoked_at, revoked_by = excluded.revoked_by`,
		ws, userID, now(), byID)
}

// ---- the loop ----

// startGroupSync runs the sync every 15 minutes while it is switched on, and
// at once when it is switched on.
func (s *Server) startGroupSync() {
	go func() {
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-s.stopCleanup:
				return
			case <-timer.C:
			case <-s.groupSyncKick:
			}
			s.groupSyncTick()
			timer.Reset(groupSyncEvery)
		}
	}()
}

// kickGroupSync asks the loop for a run now. Never blocks: one pending kick is
// as good as ten.
func (s *Server) kickGroupSync() {
	select {
	case s.groupSyncKick <- struct{}{}:
	default:
	}
}

func (s *Server) groupSyncTick() {
	select {
	case <-s.stopCleanup:
		return // shutting down: the database is about to close
	default:
	}
	if !s.groupSyncOn() || s.newGraphClient() == nil || len(s.groupMappings()) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := s.runGroupSync(ctx, true, false)
	s.saveGroupSyncState(res, err)
	switch {
	case err != nil:
		_, msg, detail := groupSyncFailure(err)
		log.Printf("group sync: %s %s", msg, detail)
	case res.Held:
		log.Printf("group sync: held, it would take access from %d of %d people", res.Losing, res.Managed)
	case len(res.Counts) > 0:
		log.Printf("group sync: %v", res.Counts)
	}
}

// saveGroupSyncState keeps the outcome for the settings. A run that failed
// keeps the counts of the last one that did something.
func (s *Server) saveGroupSyncState(res *groupSyncResult, err error) {
	prev := s.groupSyncState()
	state := groupSyncResult{At: now(), Changes: []syncChange{}}
	if err != nil {
		state.Code, state.Error, state.Detail = groupSyncFailure(err)
		state.Counts = prev.Counts
	} else if res != nil {
		state = *res
		if state.Held {
			// Held: what it would do, so the owner can judge it.
			state.Counts = prev.Counts
		} else {
			state.Changes = []syncChange{}
		}
	}
	b, _ := json.Marshal(state)
	s.setSetting(settingGroupSyncState, string(b))
}

func (s *Server) groupSyncState() groupSyncResult {
	var st groupSyncResult
	json.Unmarshal([]byte(s.setting(settingGroupSyncState, "{}")), &st)
	if st.Changes == nil {
		st.Changes = []syncChange{}
	}
	return st
}

// ---- at sign-in ----

// signInGroups asks the directory which mapped groups an account is in. Only
// the mapped ones: the answer decides what this instance gives, and the rest
// of a person's groups are none of its business.
func (s *Server) signInGroups(ctx context.Context, oid string) (map[string]bool, error) {
	g := s.newGraphClient()
	if g == nil {
		return nil, fmt.Errorf("not configured")
	}
	seen := map[string]bool{}
	var ids []string
	for _, m := range s.groupMappings() {
		if !seen[m.GroupID] {
			seen[m.GroupID] = true
			ids = append(ids, m.GroupID)
		}
	}
	if len(ids) == 0 {
		return map[string]bool{}, nil
	}
	return g.memberOf(ctx, oid, ids)
}

// groupSyncSignIn brings one account in line with its groups as it signs in.
// The directory has just let the person in, so the account is enabled there;
// only the groups needed asking.
func (s *Server) groupSyncSignIn(userID string, memberOf map[string]bool) {
	// A full run in progress would hold the lock for its whole length. A
	// sign-in waits a little and then leaves the work to that run.
	deadline := time.Now().Add(10 * time.Second)
	for !s.groupSyncMu.TryLock() {
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer s.groupSyncMu.Unlock()

	mappings := s.groupMappings()
	snap, err := s.syncSnapshot(mappings, userID)
	if err != nil || snap.accounts[userID] == nil {
		return
	}
	plan := &syncPlan{states: map[string]string{}, grants: map[wsUser]groupGrant{}}
	names := map[string]string{}
	for _, m := range mappings {
		names[m.GroupID] = m.GroupName
		if !memberOf[m.GroupID] || userID == snap.owner {
			continue
		}
		k := wsUser{m.WorkspaceID, userID}
		gr := plan.grants[k]
		if roleRank(m.Role) > roleRank(gr.role) {
			gr.role = m.Role
		}
		gr.groups = append(gr.groups, m.GroupID)
		plan.grants[k] = gr
	}
	ms, clear := planMemberships(snap.scope, snap.rows, snap.revoked, plan.grants, snap.accounts, snap.owner, userID)
	for i := range ms {
		ms[i].WorkspaceName = snap.wsNames[ms[i].WorkspaceID]
		ids := ms[i].Groups
		if ms[i].Kind == "remove" {
			ids = snap.oldGrant[wsUser{ms[i].WorkspaceID, userID}].groups
		}
		ms[i].Groups = nil
		for _, id := range ids {
			if n := names[id]; n != "" {
				ms[i].Groups = append(ms[i].Groups, n)
			} else {
				ms[i].Groups = append(ms[i].Groups, id)
			}
		}
	}
	sortChanges(ms)
	plan.changes, plan.clear = ms, clear
	if snap.accounts[userID].MSState != msEnabled {
		plan.states[userID] = msEnabled
	}
	s.applyGroupPlan(plan, s.groupSyncTenant(), userID)
}

// reenableFromDirectory switches back on an account the sync switched off,
// when the directory lets it sign in again before the next run noticed.
func (s *Server) reenableFromDirectory(userID string) bool {
	res, err := s.db.Exec(`UPDATE users SET disabled = 0, disabled_by = '', ms_state = ? WHERE id = ? AND disabled = 1 AND disabled_by = ?`,
		msEnabled, userID, disabledByGroup)
	if err != nil || !rowsHit(res) {
		return false
	}
	if u := s.userByID(userID); u != nil {
		s.auditGroupChange(syncChange{Kind: "enable", UserID: userID, UserName: u.Name, Email: u.Email})
	}
	return true
}

// linkMicrosoftAccount records which directory account signed in. The address
// stays the identity here, as it always was; the directory decides who holds
// it. When it changes hands inside one directory, that is logged.
func (s *Server) linkMicrosoftAccount(userID, tid, oid string) {
	var curTid, curOid, name string
	if s.db.QueryRow(`SELECT ms_tid, ms_oid, name FROM users WHERE id = ?`, userID).Scan(&curTid, &curOid, &name) != nil {
		return
	}
	if curTid == tid && curOid == oid {
		return
	}
	// One account per directory account (idx_users_ms). Another account still
	// holding it lets go: the sign-in that just happened is the newer word.
	s.db.Exec(`UPDATE users SET ms_tid = '', ms_oid = '' WHERE ms_tid = ? AND ms_oid = ? AND id != ?`, tid, oid, userID)
	if _, err := s.db.Exec(`UPDATE users SET ms_tid = ?, ms_oid = ? WHERE id = ?`, tid, oid, userID); err != nil {
		log.Printf("link microsoft account: %v", err)
		return
	}
	if curOid != "" && curTid == tid {
		s.audit("system", "", "", "group_account_linked", "", "", auditDetail(map[string]any{"user": name, "reason": "changed"}))
	}
}

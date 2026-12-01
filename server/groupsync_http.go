package server

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// The group sync's settings (groupsync.go). Owner only, and from a browser:
// a mapping hands out workspaces in bulk, which is more than an admin may do
// by hand (an admin assigns only where they are a workspace admin themselves,
// see handleAdminMembership). An admin who could map a group of their own to
// somebody else's workspace would have the quiet way in that the permission
// model exists to close.

type groupSyncConfig struct {
	Enabled bool `json:"enabled"`
	// The directory and the app the sync reads it as. Empty fields fall back to
	// the sign-in's tenant and app; the secret is never sent back.
	Tenant       string             `json:"tenant"`
	SignInTenant string             `json:"signInTenant"`
	ClientID     string             `json:"clientId"`
	SecretSet    bool               `json:"secretSet"`
	SignInAppSet bool               `json:"signInAppSet"`
	Ready        bool               `json:"ready"`
	Mappings     []groupMapping     `json:"mappings"`
	Workspaces   []groupSyncWS      `json:"workspaces"`
	Roles        []string           `json:"roles"`
	State        groupSyncResult    `json:"state"`
	Revoked      []groupSyncRevoked `json:"revoked"`
}

type groupSyncWS struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type groupSyncRevoked struct {
	WorkspaceID   string `json:"workspaceId"`
	WorkspaceName string `json:"workspaceName"`
	UserID        string `json:"userId"`
	UserName      string `json:"userName"`
	RevokedAt     string `json:"revokedAt"`
}

func (s *Server) groupSyncConfigJSON() groupSyncConfig {
	cfg := groupSyncConfig{
		Enabled:      s.groupSyncOn(),
		Tenant:       s.setting(settingGroupSyncTenant, ""),
		SignInTenant: s.setting(settingMSTenant, ""),
		ClientID:     s.setting(settingGroupSyncID, ""),
		SecretSet:    s.setting(settingGroupSyncSecret, "") != "",
		Ready:        s.newGraphClient() != nil,
		Mappings:     s.groupMappings(),
		Workspaces:   []groupSyncWS{},
		Roles:        workspaceRoles,
		State:        s.groupSyncState(),
		Revoked:      []groupSyncRevoked{},
	}
	id, secret := s.oauthClient("microsoft")
	cfg.SignInAppSet = id != "" && secret != ""
	if cfg.Mappings == nil {
		cfg.Mappings = []groupMapping{}
	}
	// Personal spaces are never offered: they are handed out by their owner
	// alone, and not by a group either.
	if rows, err := s.db.Query(`SELECT id, name FROM workspaces WHERE is_personal = 0 ORDER BY name`); err == nil {
		for rows.Next() {
			var w groupSyncWS
			if rows.Scan(&w.ID, &w.Name) == nil {
				cfg.Workspaces = append(cfg.Workspaces, w)
			}
		}
		rows.Close()
	}
	if rows, err := s.db.Query(`SELECT r.workspace_id, w.name, r.user_id, u.name, r.revoked_at
		FROM group_revoked r JOIN workspaces w ON w.id = r.workspace_id JOIN users u ON u.id = r.user_id
		ORDER BY w.name, u.name`); err == nil {
		for rows.Next() {
			var x groupSyncRevoked
			if rows.Scan(&x.WorkspaceID, &x.WorkspaceName, &x.UserID, &x.UserName, &x.RevokedAt) == nil {
				cfg.Revoked = append(cfg.Revoked, x)
			}
		}
		rows.Close()
	}
	return cfg
}

func (s *Server) handleGetGroupSync(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.groupSyncConfigJSON())
}

// handlePutGroupSync stores the mappings, the directory, the app and the
// switch, in one go.
func (s *Server) handlePutGroupSync(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled  bool    `json:"enabled"`
		Tenant   string  `json:"tenant"`
		ClientID string  `json:"clientId"`
		Secret   *string `json:"secret"` // nil or "" keeps the stored one
		Mappings []struct {
			GroupID     string `json:"groupId"`
			WorkspaceID string `json:"workspaceId"`
			Role        string `json:"role"`
		} `json:"mappings"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	tenant := strings.ToLower(strings.TrimSpace(body.Tenant))
	if tenant != "" && !msTenantGUID.MatchString(tenant) {
		httpErrorCode(w, 400, "group_sync_tenant_invalid", "The directory must be given as its ID (a GUID), not as a domain.")
		return
	}
	type mapping struct{ group, ws, role string }
	var maps []mapping
	seen := map[[2]string]int{}
	for _, m := range body.Mappings {
		gid := strings.ToLower(strings.TrimSpace(m.GroupID))
		if gid == "" && m.WorkspaceID == "" {
			continue // an empty line in the form
		}
		if !msTenantGUID.MatchString(gid) {
			httpErrorData(w, 400, "group_sync_group_invalid", "A group must be given as its object ID (a GUID).", map[string]any{"detail": m.GroupID})
			return
		}
		var personal int
		if s.db.QueryRow(`SELECT is_personal FROM workspaces WHERE id = ?`, m.WorkspaceID).Scan(&personal) != nil {
			httpErrorCode(w, 400, "group_sync_workspace_unknown", "A mapped workspace does not exist.")
			return
		}
		if personal != 0 {
			httpErrorCode(w, 400, "group_sync_workspace_personal", "A personal space cannot be given out by a group.")
			return
		}
		if roleRank(m.Role) == 0 {
			httpErrorCode(w, 400, "group_sync_role_invalid", "Unknown role.")
			return
		}
		k := [2]string{gid, m.WorkspaceID}
		if i, dup := seen[k]; dup {
			maps[i].role = m.Role // the same pair twice: the later line wins
			continue
		}
		seen[k] = len(maps)
		maps = append(maps, mapping{gid, m.WorkspaceID, m.Role})
	}

	s.setSetting(settingGroupSyncTenant, tenant)
	s.setSetting(settingGroupSyncID, strings.TrimSpace(body.ClientID))
	if body.Secret != nil && *body.Secret != "" {
		s.setSetting(settingGroupSyncSecret, strings.TrimSpace(*body.Secret))
	}
	if strings.TrimSpace(body.ClientID) == "" {
		// No app of its own: the sign-in app is used, and a secret left behind
		// for an app that is no longer named would only be a forgotten key.
		s.setSetting(settingGroupSyncSecret, "")
	}

	// Names already read from the directory survive the replacement.
	names := map[string]string{}
	for _, m := range s.groupMappings() {
		names[m.GroupID] = m.GroupName
	}
	s.db.Exec(`DELETE FROM group_mappings`)
	for _, m := range maps {
		s.db.Exec(`INSERT INTO group_mappings (group_id, workspace_id, role, group_name) VALUES (?, ?, ?, ?)`,
			m.group, m.ws, m.role, names[m.group])
	}

	if body.Enabled && (s.newGraphClient() == nil || len(maps) == 0) {
		httpErrorCode(w, 400, "group_sync_not_ready", "The sync needs the directory ID, an app with its secret and at least one mapping before it can be switched on. The mappings were saved.")
		s.setSetting(settingGroupSync, "")
		return
	}
	was := s.groupSyncOn()
	if body.Enabled {
		s.setSetting(settingGroupSync, "1")
	} else {
		s.setSetting(settingGroupSync, "")
	}
	me := requestUser(r)
	s.audit("human", me.ID, me.Name, "group_sync_configured", "", "",
		auditDetail(map[string]any{"mappings": len(maps), "enabled": body.Enabled}))
	if body.Enabled && !was {
		s.kickGroupSync()
	}
	writeJSON(w, s.groupSyncConfigJSON())
}

// handleRunGroupSync is "Check now" (apply false: what would change, nothing
// changes) and "Sync now" (apply true, also past the safety stop: the owner
// has seen the list and pressed the button).
func (s *Server) handleRunGroupSync(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Apply bool `json:"apply"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		httpError(w, 400, "invalid JSON")
		return
	}
	if s.newGraphClient() == nil {
		httpErrorCode(w, 400, "group_sync_not_ready", "The sync needs the directory ID, an app with its secret and at least one mapping.")
		return
	}
	if len(s.groupMappings()) == 0 {
		httpErrorCode(w, 400, "group_sync_no_mappings", "There is no mapping to check yet.")
		return
	}
	if body.Apply && !s.groupSyncOn() {
		httpErrorCode(w, 400, "group_sync_off", "Switch the sync on before running it. Checking works while it is off.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	res, err := s.runGroupSync(ctx, body.Apply, body.Apply)
	if body.Apply {
		s.saveGroupSyncState(res, err)
	}
	if err != nil {
		code, msg, detail := groupSyncFailure(err)
		httpErrorData(w, 502, code, msg, map[string]any{"detail": detail})
		return
	}
	writeJSON(w, res)
}

// handleLiftGroupRevocation is "let the group decide again": a workspace taken
// away by hand comes back at the next run if a group still gives it.
func (s *Server) handleLiftGroupRevocation(w http.ResponseWriter, r *http.Request) {
	ws, uid := r.PathValue("workspaceId"), r.PathValue("userId")
	var wsName, userName string
	s.db.QueryRow(`SELECT name FROM workspaces WHERE id = ?`, ws).Scan(&wsName)
	s.db.QueryRow(`SELECT name FROM users WHERE id = ?`, uid).Scan(&userName)
	res, err := s.db.Exec(`DELETE FROM group_revoked WHERE workspace_id = ? AND user_id = ?`, ws, uid)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if !rowsHit(res) {
		httpErrorCode(w, 404, "not_found", "Nothing taken away by hand there.")
		return
	}
	me := requestUser(r)
	s.audit("human", me.ID, me.Name, "group_revocation_lifted", "", ws,
		auditDetail(map[string]any{"user": userName, "workspace": wsName}))
	s.kickGroupSync()
	writeJSON(w, s.groupSyncConfigJSON())
}

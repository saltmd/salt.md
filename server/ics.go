package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	// The feed turns a stored clock time into an instant, and that needs the
	// zone rules. The binary is built without cgo and runs in minimal
	// containers, where no system zone database may exist; this embeds Go's
	// own (about 450 kB) as the fallback, so it works everywhere.
	_ "time/tzdata"
)

// Calendar subscription (W22): a stable per-user token grants a read-only
// iCalendar feed of every date-typed property across the collections the user
// can read. Calendar apps (Apple/Google/Outlook) poll GET /ics/{token}.ics; no
// login, the token IS the credential (like a share link).
//
// W120: the feed takes a SCOPE — everything (as before), one workspace, or one
// collection. One token still, because the token is the identity: narrowing is
// a view on what that person may read, never a way to see more. Every scope
// therefore runs through the same two checks (visible workspaces, then no
// forbidden private ancestor); an id the subscriber cannot read yields an empty
// calendar rather than an error, so a collection that gets moved or made
// private does not leave a broken subscription in somebody's calendar app.
//
// Why in the URL and not one token per scope: a calendar app remembers a URL
// and nothing else. Rotating the token then has to invalidate every feed at
// once — which is exactly what people expect from "revoke my calendar links".
//
// The zone rides in the URL too (?tz=Europe/Berlin), for the same reason: a
// stored time of day names a clock and no zone, the calendar app has to be
// told which clock, and the dialog knows the subscriber's while the server
// does not (an account on automatic has no zone the server could read).

func (s *Server) icsToken(userID string) string {
	tok := s.setting("ics_token_"+userID, "")
	if tok == "" {
		b := make([]byte, 18)
		rand.Read(b)
		tok = hex.EncodeToString(b)
		s.setSetting("ics_token_"+userID, tok)
	}
	return tok
}

// handleICSInfo returns the caller's subscription URL (rotating on request).
//
// ?tz= is the zone the links should carry, the one the dialog's browser shows
// times in. Checked by shape like the account setting; one that does not fit
// is left out of the links rather than refused.
func (s *Server) handleICSInfo(w http.ResponseWriter, r *http.Request) {
	uid := requestUser(r).ID
	if r.URL.Query().Get("rotate") == "1" {
		s.setSetting("ics_token_"+uid, "")
	}
	tok := s.icsToken(uid)
	// External calendar apps subscribe to this URL — use the public base
	// (Domain/Tunnel) so the feed also works outside the LAN.
	base := s.publicShareBase(r)
	host := strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
	tz := strings.TrimSpace(r.URL.Query().Get("tz"))
	if !icsZoneName(tz) {
		tz = ""
	}
	feed := func(query string) map[string]string {
		if tz != "" {
			if query == "" {
				query = "?"
			} else {
				query += "&"
			}
			query += "tz=" + url.QueryEscape(tz)
		}
		return map[string]string{
			"url":    base + "/ics/" + tok + ".ics" + query,
			"webcal": "webcal://" + host + "/ics/" + tok + ".ics" + query,
		}
	}

	// The scopes on offer: the whole account, each workspace, and each
	// collection that actually HAS a date property — offering a calendar for a
	// collection without dates would hand out a permanently empty feed.
	type scope struct {
		ID    string            `json:"id"`
		Kind  string            `json:"kind"` // all | workspace | collection
		Name  string            `json:"name"`
		Links map[string]string `json:"links"`
	}
	scopes := []scope{{ID: "", Kind: "all", Name: "", Links: feed("")}}

	ws := s.visibleWorkspaces(uid)
	if len(ws) > 0 {
		wargs := make([]any, len(ws))
		for i, v := range ws {
			wargs[i] = v
		}
		wrows, err := s.db.Query(`SELECT id, name FROM workspaces WHERE id IN (`+placeholders(len(ws))+`) ORDER BY name`, wargs...)
		if err == nil {
			for wrows.Next() {
				var id, nm string
				if wrows.Scan(&id, &nm) == nil {
					scopes = append(scopes, scope{ID: id, Kind: "workspace", Name: nm, Links: feed("?workspace=" + id)})
				}
			}
			wrows.Close()
		}
		crows, err := s.db.Query(`SELECT c.page_id, c.schema, p.title, p.workspace_id FROM collections c
			JOIN pages p ON p.id = c.page_id
			WHERE p.trashed_at IS NULL AND p.workspace_id IN (`+placeholders(len(ws))+`)
			ORDER BY p.title`, wargs...)
		if err == nil {
			type cand struct{ id, schema, title, ws string }
			var cands []cand
			for crows.Next() {
				var c cand
				if crows.Scan(&c.id, &c.schema, &c.title, &c.ws) == nil {
					cands = append(cands, c)
				}
			}
			crows.Close() // drain before the per-row permission checks (single conn)
			for _, c := range cands {
				var defs []propDef
				json.Unmarshal([]byte(c.schema), &defs)
				hasDate := false
				for _, d := range defs {
					if d.Type == "date" {
						hasDate = true
						break
					}
				}
				if !hasDate || s.forbiddenPrivateAncestor(uid, c.id, c.ws) {
					continue
				}
				title := c.title
				if title == "" {
					title = "Untitled"
				}
				scopes = append(scopes, scope{ID: c.id, Kind: "collection", Name: title, Links: feed("?collection=" + c.id)})
			}
		}
	}

	all := feed("")
	writeJSON(w, map[string]any{
		// The unscoped pair stays at the top level: older clients read exactly
		// these two fields.
		"url":    all["url"],
		"webcal": all["webcal"],
		"scopes": scopes,
	})
}

func icsEscape(s string) string {
	r := strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,", "\n", "\\n", "\r", "")
	return r.Replace(s)
}

// icsZoneName reports whether a zone name is one the feed may use: the shape
// the account setting allows (see rxTimeZone), and never "Local", which
// LoadLocation would answer with the SERVER's zone.
func icsZoneName(name string) bool {
	return name != "" && name != "Local" && len(name) <= 64 && rxTimeZone.MatchString(name)
}

// icsZone is the zone a stored time of day is read in for one feed: the one
// the link was made with, else the account's own setting. nil when neither
// names a zone that exists; the feed then writes times as they are stored.
func (s *Server) icsZone(userID, fromLink string) *time.Location {
	for _, name := range []string{strings.TrimSpace(fromLink), s.loadPrefs(userID).TimeZone} {
		if !icsZoneName(name) {
			continue
		}
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	return nil
}

// icsEventLength is how long a timed event lasts. A due time is a moment and
// not a meeting, but a calendar draws an appointment by its length, and one
// without any is a sliver in a day view. Half an hour is what Outlook gives a
// new appointment.
const icsEventLength = 30 * time.Minute

// icsSpan writes the start and the end of one event from a stored date value
// ("2026-07-18" or "2026-07-18T14:30"), or two empty strings for anything
// else.
//
// A bare day is an all-day event that ends on the next day: an all-day end is
// exclusive, and that is how the format says "this one day".
//
// A day with a time is a moment. The value names a clock time and no zone (the
// interface shows 14:30 to everyone), and the calendar app has to be told whose
// clock that is: Outlook reads a time without a zone as UTC, so 14:30 arrived
// as 15:30 in a Berlin winter and 16:30 in summer. With a zone the time is
// written as the instant it names there, in UTC, which every app reads the
// same way. Without one it stays floating, which most apps read in their own
// zone.
func icsSpan(v string, loc *time.Location) (start, end string) {
	if len(v) < 10 {
		return "", ""
	}
	day, err := time.Parse("2006-01-02", v[:10])
	if err != nil {
		return "", ""
	}
	allDay := func() (string, string) {
		return "DTSTART;VALUE=DATE:" + day.Format("20060102"),
			"DTEND;VALUE=DATE:" + day.AddDate(0, 0, 1).Format("20060102")
	}
	if len(v) < 16 || v[10] != 'T' {
		return allDay()
	}
	clock, err := time.Parse("15:04", v[11:16])
	if err != nil {
		return allDay()
	}
	if loc == nil {
		at := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), 0, 0, time.UTC)
		return "DTSTART:" + at.Format("20060102T150405"), "DTEND:" + at.Add(icsEventLength).Format("20060102T150405")
	}
	at := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), 0, 0, loc).UTC()
	return "DTSTART:" + at.Format("20060102T150405Z"), "DTEND:" + at.Add(icsEventLength).Format("20060102T150405Z")
}

func (s *Server) handleICSFeed(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSuffix(r.PathValue("token"), ".ics")
	// Reverse-lookup the owning user (small instance; linear scan of the few
	// ics_token_* settings rows).
	var userID string
	rows, err := s.db.Query(`SELECT key FROM app_settings WHERE key LIKE 'ics_token_%' AND value = ?`, token)
	if err == nil {
		if rows.Next() {
			var key string
			rows.Scan(&key)
			userID = strings.TrimPrefix(key, "ics_token_")
		}
		rows.Close()
	}
	if userID == "" {
		httpError(w, 404, "not found")
		return
	}

	ws := s.visibleWorkspaces(userID)
	// Scope. A workspace the subscriber is not a member of simply drops out of
	// `ws` below, so a guessed id cannot widen the feed.
	scopeWS := r.URL.Query().Get("workspace")
	scopeCol := r.URL.Query().Get("collection")
	if scopeWS != "" {
		only := ws[:0]
		for _, w := range ws {
			if w == scopeWS {
				only = append(only, w)
			}
		}
		ws = only
	}

	var b strings.Builder
	name := "salt.md"
	inScope := func(wsID string) bool {
		for _, w := range ws {
			if w == wsID {
				return true
			}
		}
		return false
	}
	if scopeCol != "" {
		// The calendar's NAME is what the subscriber sees in their app, so it
		// says which collection or workspace this feed is — three feeds called
		// "salt.md" would be indistinguishable there.
		//
		// Only for a collection the subscriber may read. The title was looked
		// up for any id, so the calendar name gave away the title of any page
		// on the instance; the rows below were checked, the name was not.
		var title, colWS string
		s.db.QueryRow(`SELECT title, workspace_id FROM pages WHERE id = ?`, scopeCol).Scan(&title, &colWS)
		if title != "" && inScope(colWS) && !s.forbiddenPrivateAncestor(userID, scopeCol, colWS) {
			name = "salt.md · " + title
		}
	} else if scopeWS != "" && inScope(scopeWS) {
		var title string
		s.db.QueryRow(`SELECT name FROM workspaces WHERE id = ?`, scopeWS).Scan(&title)
		if title != "" {
			name = "salt.md · " + title
		}
	}
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//salt.md//Calendar//EN\r\nCALSCALE:GREGORIAN\r\nMETHOD:PUBLISH\r\nX-WR-CALNAME:" + icsEscape(name) + "\r\n")
	// How often to come back. A suggestion: Apple Calendar and Outlook on
	// Windows follow it, Outlook on the web and Google keep their own pace,
	// which can be hours.
	b.WriteString("REFRESH-INTERVAL;VALUE=DURATION:PT30M\r\nX-PUBLISHED-TTL:PT30M\r\n")
	loc := s.icsZone(userID, r.URL.Query().Get("tz"))
	base := s.publicShareBase(r)

	if len(ws) > 0 {
		wargs := make([]any, len(ws))
		for i, v := range ws {
			wargs[i] = v
		}
		q := `SELECT c.page_id, c.schema, p.title, p.workspace_id FROM collections c
			JOIN pages p ON p.id = c.page_id
			WHERE p.trashed_at IS NULL AND p.workspace_id IN (` + placeholders(len(ws)) + `)`
		if scopeCol != "" {
			q += ` AND c.page_id = ?`
			wargs = append(wargs, scopeCol)
		}
		// Every collection in scope + its date-typed props.
		crows, err := s.db.Query(q, wargs...)
		if err == nil {
			type coll struct{ id, schema, title, ws string }
			var colls []coll
			for crows.Next() {
				var c coll
				if crows.Scan(&c.id, &c.schema, &c.title, &c.ws) == nil {
					colls = append(colls, c)
				}
			}
			crows.Close() // drain before per-collection row queries (single conn)

			// Drop collections in private subtrees the subscriber can't read —
			// membership alone is not enough (same rule handleListPages applies).
			readable := colls[:0]
			for _, c := range colls {
				if !s.forbiddenPrivateAncestor(userID, c.id, c.ws) {
					readable = append(readable, c)
				}
			}
			colls = readable

			stamp := time.Now().UTC().Format("20060102T150405Z")
			for _, c := range colls {
				dateProps := map[string]string{} // id -> name
				var defs []propDef
				json.Unmarshal([]byte(c.schema), &defs)
				for _, d := range defs {
					if d.Type == "date" {
						dateProps[d.ID] = d.Name
					}
				}
				if len(dateProps) == 0 {
					continue
				}
				// The collection may be readable while single rows in it are
				// somebody else's private ones; those stay out of the feed too.
				rule, ruleArgs := s.privateRowRule(userID, c.id)
				rrows, err := s.db.Query(`SELECT id, title, props FROM pages WHERE parent_id = ? AND trashed_at IS NULL AND `+rule,
					append([]any{c.id}, ruleArgs...)...)
				if err != nil {
					continue
				}
				type row struct{ id, title, props string }
				var rowsData []row
				for rrows.Next() {
					var rw row
					if rrows.Scan(&rw.id, &rw.title, &rw.props) == nil {
						rowsData = append(rowsData, rw)
					}
				}
				rrows.Close()
				for _, rw := range rowsData {
					var pm map[string]any
					json.Unmarshal([]byte(rw.props), &pm)
					for pid, pname := range dateProps {
						v, _ := pm[pid].(string)
						start, end := icsSpan(v, loc)
						if start == "" {
							continue
						}
						title := rw.title
						if title == "" {
							title = "Untitled"
						}
						// The way back to the row, for whoever reads the event
						// in their calendar and wants the lead, not the reminder.
						link := base + "/p/" + rw.id
						b.WriteString("BEGIN:VEVENT\r\n")
						b.WriteString("UID:" + rw.id + "-" + pid + "@salt.md\r\n")
						b.WriteString("DTSTAMP:" + stamp + "\r\n")
						b.WriteString(start + "\r\n")
						b.WriteString(end + "\r\n")
						// A due date is not a meeting: it must not show anybody
						// as busy.
						b.WriteString("TRANSP:TRANSPARENT\r\n")
						b.WriteString("SUMMARY:" + icsEscape(title) + " (" + icsEscape(pname) + ")\r\n")
						b.WriteString("DESCRIPTION:" + icsEscape(c.title+"\n"+link) + "\r\n")
						b.WriteString("URL:" + link + "\r\n")
						b.WriteString("END:VEVENT\r\n")
					}
				}
			}
		}
	}
	b.WriteString("END:VCALENDAR\r\n")

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", `inline; filename="salt.ics"`)
	fmt.Fprint(w, b.String())
}

package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A due date with a time of day, "2026-12-14T14:30": the follow-up on a lead
// is a call at half past two, not just "the 14th". Two things went wrong with
// such a value before the interface could even enter one.
//
// Filters compared the whole value. "Is the 14th" missed the call at 14:30, a
// range ending on the 14th dropped it, and "after the 14th" took it in.
//
// And the calendar feed wrote the time without a zone, which Outlook reads as
// UTC: the call at 14:30 showed at 15:30 in a Berlin winter and 16:30 in
// summer.

func dateTimeFixture(t *testing.T) (s *Server, uid, cookie, col string, ids map[string]string) {
	t.Helper()
	s = testServer(t)
	uid, cookie = signedIn(t, s, "leads@example.com")
	var ws string
	if err := s.db.QueryRow(`SELECT id FROM workspaces LIMIT 1`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	col = newID()
	if _, err := s.db.Exec(`INSERT INTO pages (id, parent_id, workspace_id, title, type, props, created_at, updated_at)
		VALUES (?, NULL, ?, 'Pipeline', 'collection', '{}', ?, ?)`, col, ws, now(), now()); err != nil {
		t.Fatal(err)
	}
	schema := `[{"id":"due","name":"Due","type":"date","dateTime":true}]`
	if _, err := s.db.Exec(`INSERT INTO collections (page_id, schema, views) VALUES (?, ?, '[]')`, col, schema); err != nil {
		t.Fatal(err)
	}
	ids = map[string]string{}
	rows := []struct{ title, due string }{
		{"Call Acme", "2026-12-14T14:30"},
		{"Write to Northwind", "2026-12-14"},
		{"Visit Globex", "2026-12-15T09:00"},
		{"Late note", "2026-12-13T23:59"},
		{"Summer call", "2026-07-14T14:30"},
	}
	for i, r := range rows {
		id := newID()
		ids[r.title] = id
		props, _ := json.Marshal(map[string]any{"due": r.due})
		if _, err := s.db.Exec(`INSERT INTO pages (id, parent_id, workspace_id, title, type, props, position, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'row', ?, ?, ?, ?)`,
			id, col, ws, r.title, string(props), i, now(), now()); err != nil {
			t.Fatal(err)
		}
	}
	return s, uid, cookie, col, ids
}

func TestDateFiltersNameDaysEvenWhenTheValueHasATime(t *testing.T) {
	s, _, _, col, _ := dateTimeFixture(t)
	cases := []struct {
		name string
		f    rowFilter
		want int
	}{
		{"is the 14th, all-day and 14:30", rowFilter{Prop: "due", Op: "is", Value: "2026-12-14"}, 2},
		{"is not the 14th", rowFilter{Prop: "due", Op: "is_not", Value: "2026-12-14"}, 3},
		{"a range ending on the 14th keeps 14:30", rowFilter{Prop: "due", Op: "between", Value: "2026-12-10", Value2: "2026-12-14"}, 3},
		{"after the 14th is the 15th on", rowFilter{Prop: "due", Op: "gt", Value: "2026-12-14"}, 1},
		{"before the 14th", rowFilter{Prop: "due", Op: "lt", Value: "2026-12-14"}, 2},
		// A filter that names a moment still compares moments.
		{"after noon on the 14th", rowFilter{Prop: "due", Op: "gt", Value: "2026-12-14T12:00"}, 2},
		// Contains is a search in the text, time included.
		{"contains 14:30", rowFilter{Prop: "due", Op: "contains", Value: "14:30"}, 2},
	}
	for _, c := range cases {
		if n := count(t, s, col, c.f); n != c.want {
			t.Errorf("%s: %d rows, want %d", c.name, n, c.want)
		}
	}

	// "today" resolves to a day, and the timed row on it is part of it.
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	_, n, err := s.collectionRowsQuery(&user{ID: "u"}, col, []rowFilter{{Prop: "due", Op: "is", Value: "today"}}, nil, "", 100, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("is today on the 14th: %d rows, want 2", n)
	}
}

// icsEvent returns the VEVENT block whose summary starts with title.
func icsEvent(t *testing.T, feed, title string) string {
	t.Helper()
	for _, block := range strings.Split(feed, "BEGIN:VEVENT") {
		if strings.Contains(block, "SUMMARY:"+title+" (") {
			return block
		}
	}
	t.Fatalf("no event %q in the feed:\n%s", title, feed)
	return ""
}

func getFeed(t *testing.T, s *Server, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestCalendarFeedTellsOutlookWhoseClockATimeIs(t *testing.T) {
	s, uid, _, col, ids := dateTimeFixture(t)
	base := "/ics/" + s.icsToken(uid) + ".ics?collection=" + col

	feed := getFeed(t, s, base+"&tz=Europe/Berlin")
	for _, line := range []string{"METHOD:PUBLISH", "REFRESH-INTERVAL;VALUE=DURATION:PT30M", "X-PUBLISHED-TTL:PT30M"} {
		if !strings.Contains(feed, line+"\r\n") {
			t.Errorf("calendar lacks %q", line)
		}
	}

	// Winter: Berlin is UTC+1, so 14:30 there is 13:30 UTC. Half an hour long.
	call := icsEvent(t, feed, "Call Acme")
	for _, line := range []string{"DTSTART:20261214T133000Z", "DTEND:20261214T140000Z", "TRANSP:TRANSPARENT"} {
		if !strings.Contains(call, line+"\r\n") {
			t.Errorf("winter call lacks %q:\n%s", line, call)
		}
	}
	// Summer: UTC+2, so the same clock time is 12:30 UTC.
	if summer := icsEvent(t, feed, "Summer call"); !strings.Contains(summer, "DTSTART:20260714T123000Z\r\n") {
		t.Errorf("summer call is not at 12:30 UTC:\n%s", summer)
	}
	// A day without a time stays all-day, and ends on the next day.
	day := icsEvent(t, feed, "Write to Northwind")
	for _, line := range []string{"DTSTART;VALUE=DATE:20261214", "DTEND;VALUE=DATE:20261215"} {
		if !strings.Contains(day, line+"\r\n") {
			t.Errorf("all-day event lacks %q:\n%s", line, day)
		}
	}
	// The way back to the row.
	link := "/p/" + ids["Call Acme"]
	if !strings.Contains(call, "URL:") || !strings.Contains(call, link+"\r\n") {
		t.Errorf("event carries no link to its row %s:\n%s", link, call)
	}
	if !strings.Contains(call, "DESCRIPTION:Pipeline\\n") {
		t.Errorf("description does not name the collection before the link:\n%s", call)
	}

	// No zone anywhere: written as before, floating, for apps that read that in
	// their own zone. A junk zone and "Local" (the SERVER's zone) count as none.
	for _, q := range []string{"", "&tz=Mars/Olympus", "&tz=Local", "&tz=../../etc/passwd"} {
		call := icsEvent(t, getFeed(t, s, base+q), "Call Acme")
		if !strings.Contains(call, "DTSTART:20261214T143000\r\n") || !strings.Contains(call, "DTEND:20261214T150000\r\n") {
			t.Errorf("tz %q: want the floating 14:30 to 15:00:\n%s", q, call)
		}
	}

	// The account's own zone is the fallback for a link made without one...
	p := s.loadPrefs(uid)
	p.TimeZone = "America/New_York"
	if err := s.savePrefs(uid, p); err != nil {
		t.Fatal(err)
	}
	if call := icsEvent(t, getFeed(t, s, base), "Call Acme"); !strings.Contains(call, "DTSTART:20261214T193000Z\r\n") {
		t.Errorf("account zone New York: want 19:30 UTC:\n%s", call)
	}
	// ...and the link's zone wins over it: it is the clock the subscriber saw.
	if call := icsEvent(t, getFeed(t, s, base+"&tz=Europe/Berlin"), "Call Acme"); !strings.Contains(call, "DTSTART:20261214T133000Z\r\n") {
		t.Errorf("link zone Berlin over account New York: want 13:30 UTC:\n%s", call)
	}
}

func TestCalendarLinksCarryTheZoneTheyWereMadeIn(t *testing.T) {
	s, _, cookie, col, _ := dateTimeFixture(t)
	info := func(tz string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/ics?tz="+tz, nil)
		req.Header.Set("Cookie", cookie)
		s.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("/api/ics: %d %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	got := info("Europe/Berlin")
	if u, _ := got["url"].(string); !strings.HasSuffix(u, ".ics?tz=Europe%2FBerlin") {
		t.Errorf("unscoped link: %q", u)
	}
	found := false
	scopes, _ := got["scopes"].([]any)
	for _, sc := range scopes {
		m, _ := sc.(map[string]any)
		if m["id"] != col {
			continue
		}
		links, _ := m["links"].(map[string]any)
		if u, _ := links["url"].(string); strings.HasSuffix(u, "?collection="+col+"&tz=Europe%2FBerlin") {
			found = true
		} else {
			t.Errorf("collection link: %q", u)
		}
	}
	if !found {
		t.Errorf("the collection is not offered as a scope")
	}

	// A zone that does not have the shape of one stays out of the links.
	if u, _ := info("..%2F..%2Fetc")["url"].(string); strings.Contains(u, "tz=") {
		t.Errorf("junk zone made it into the link: %q", u)
	}
}

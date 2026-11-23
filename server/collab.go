package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Realtime collaboration relay.
//
// The server never interprets Yjs CRDT data. It replays the persisted
// document (snapshot + ordered update log) to joining clients, broadcasts
// live updates, and appends them to the log. Correctness rests on two
// invariants, both enforced by holding room.mu across the whole persist:
//
//  1. Ordered delivery. seq assignment, the DB insert, and enqueueing the
//     update to every connection's outbound queue all happen under room.mu,
//     so every client receives updates in seq order. A per-connection writer
//     goroutine drains that queue in order. Therefore, when we ask a specific
//     client for a snapshot at seq N (enqueued right after update N, still
//     under the lock), that client has provably been delivered every update
//     ≤ N — so its snapshot covers them and the log rows ≤ N can be dropped.
//     The same holds for the request sent right after the initial replay
//     plus {"synced":true}: when a writer joins a room that is already over a
//     threshold, asking then covers every row it was just replayed, so an
//     over-threshold room shrinks the moment somebody who can write opens it,
//     not only after the next persistUpdate.
//
//  2. Atomic reset. resetYjsDoc (API/MCP rewrote the materialized content)
//     deletes the persisted state and bumps the room epoch under room.mu, and
//     empties room.conns. A persist checks membership under the same lock, so
//     an in-flight write from a now-reset connection is skipped instead of
//     resurrecting a stale row.
//
// Binary frames: [type byte][payload]
//
//	0 = yjs update
//	1 = awareness update (relayed, never persisted)
//	2 = client snapshot: [2][8-byte BE seq][full-state update]
//
// Text frames (server→client) are JSON: {"isNew":bool,"gen":n}, {"synced":true},
// {"snapshotRequest":seq}. gen is the document generation (docgen.go); a
// client connecting with ?gen= of a replaced document is closed with 4001.
const (
	frameUpdate    = 0
	frameAwareness = 1
	frameSnapshot  = 2

	compactThreshold = 200
	// Compacting on row count alone misses the room that holds two or three
	// wide frames. A single large paste can put hundreds of kilobytes in a
	// handful of rows, and a reconnect pushes the full document state
	// (Y.encodeStateAsUpdate in web/src/collab.ts), so every WebSocket open
	// replays it.
	compactBytesThreshold = 64 << 10
	outBuffer             = 512
	// wsReadLimit caps a single inbound WS frame. Must exceed a full-document
	// snapshot (pushed on reconnect); 32 MiB is far above realistic docs yet
	// still bounds memory a hostile client can force us to read.
	wsReadLimit = 32 << 20
	// closeReset tells clients the server-side doc was replaced and they must
	// reload the page instead of pushing local (now stale) state.
	closeReset websocket.StatusCode = 4001

	// Keepalive. Reverse proxies (nginx: 60s, Cloudflare: 100s) silently kill
	// idle WebSockets; a viewer who only reads sends nothing and would be cut
	// off without noticing — edits from others then never arrive until a full
	// reload. A ping every pingInterval keeps the connection busy in both
	// directions and detects dead peers server-side within pingTimeout.
	pingInterval = 20 * time.Second
	pingTimeout  = 10 * time.Second
	// writeTimeout bounds a single frame write so a stalled TCP peer cannot
	// pin the writer goroutine for minutes of kernel retry.
	writeTimeout = 30 * time.Second
)

type outMsg struct {
	typ  websocket.MessageType
	data []byte
}

type collabConn struct {
	ws   *websocket.Conn
	out  chan outMsg
	done chan struct{}
	once sync.Once

	// userID: who is on the other end of this connection. Permissions are
	// checked at the upgrade and then per write frame — but a deactivated
	// account would notice none of that: its sessions and tokens are gone while
	// this socket kept running. The id is what lets us close it deliberately.
	userID string
	req    *http.Request
	// synced is set under room.mu right after {"synced":true} is enqueued,
	// marking connections that have received the initial replay and can
	// safely be asked to produce a snapshot.
	synced bool

	// Awareness bookkeeping, guarded by the room's mu. The server never
	// interprets CRDT data, but presence must not depend on the client saying
	// goodbye (a killed tab never does): we remember which awareness client
	// IDs this connection announced (and their clocks) so leave() can
	// broadcast their removal, and keep the last announced frame so joiners
	// see who is already here without waiting for the next 15s re-announce.
	aware     map[uint64]uint64
	lastAware []byte
}

func (c *collabConn) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// enqueue queues a frame for the writer goroutine. Non-blocking: a client
// too slow to keep up is disconnected rather than stalling the whole room.
func (c *collabConn) enqueue(m outMsg) {
	select {
	case <-c.done:
	case c.out <- m:
	default:
		c.shutdown(websocket.StatusPolicyViolation, "slow consumer")
	}
}

func (c *collabConn) shutdown(code websocket.StatusCode, reason string) {
	c.once.Do(func() {
		close(c.done)
		// Close blocks (close handshake, up to ~5s against a stuck peer) — and
		// shutdown is called from broadcast paths that hold room.mu (and in
		// leave even hub.mu). A single dead peer with a full out buffer would
		// otherwise stall EVERY join and leave in every room for seconds. So
		// close asynchronously.
		go c.ws.Close(code, reason)
	})
}

func (c *collabConn) writeLoop(ctx context.Context) {
	for {
		select {
		case <-c.done:
			return
		case m := <-c.out:
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Write(wctx, m.typ, m.data)
			cancel()
			if err != nil {
				c.shutdown(websocket.StatusInternalError, "write failed")
				return
			}
		}
	}
}

// pingLoop keeps the connection alive through idle-killing proxies and
// detects dead peers. The protocol-level ping (browser answers automatically)
// proves liveness to the server; the JSON ping gives the client's watchdog
// visible traffic, since browsers cannot observe protocol pings.
func (c *collabConn) pingLoop(ctx context.Context) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	appPing := []byte(`{"ping":true}`)
	misses := 0
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, pingTimeout)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				// The pong is handled by this connection's read loop — and
				// that loop may be waiting behind room.mu right now (a big
				// snapshot INSERT, say). One failure therefore proves no dead
				// peer; only the second one in a row does.
				misses++
				if misses >= 2 {
					c.shutdown(websocket.StatusGoingAway, "ping timeout")
					return
				}
				continue
			}
			misses = 0
			c.enqueue(outMsg{websocket.MessageText, appPing})
		}
	}
}

// --- lib0 varint helpers -----------------------------------------------
//
// Awareness updates are lib0-encoded by y-protocols:
//   varUint entryCount, then per entry: varUint clientID, varUint clock,
//   varString stateJSON ("null" marks the client as gone).
// This is the one Yjs wire format the server does understand — just enough
// to know which client IDs a connection announced, never the state itself.

func readVarUint(buf []byte) (v uint64, n int) {
	var shift uint
	for i, b := range buf {
		v |= uint64(b&0x7f) << shift
		if b < 0x80 {
			return v, i + 1
		}
		shift += 7
		if shift > 63 {
			return 0, 0
		}
	}
	return 0, 0
}

func appendVarUint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func appendVarString(dst []byte, s string) []byte {
	dst = appendVarUint(dst, uint64(len(s)))
	return append(dst, s...)
}

type awarenessEntry struct {
	clientID uint64
	clock    uint64
	removed  bool
}

// parseAwareness decodes an awareness payload (without the frame type byte).
// ok=false means the frame is malformed; it is then relayed untouched but not
// tracked.
func parseAwareness(p []byte) (entries []awarenessEntry, ok bool) {
	count, n := readVarUint(p)
	if n == 0 || count > 1024 {
		return nil, false
	}
	p = p[n:]
	for i := uint64(0); i < count; i++ {
		id, n := readVarUint(p)
		if n == 0 {
			return nil, false
		}
		p = p[n:]
		clock, n := readVarUint(p)
		if n == 0 {
			return nil, false
		}
		p = p[n:]
		strLen, n := readVarUint(p)
		if n == 0 || uint64(len(p)-n) < strLen {
			return nil, false
		}
		state := string(p[n : n+int(strLen)])
		p = p[n+int(strLen):]
		entries = append(entries, awarenessEntry{clientID: id, clock: clock, removed: state == "null"})
	}
	return entries, true
}

// encodeAwarenessRemoval builds the update that tells clients these client
// IDs are gone (state "null", clock bumped past the last seen value).
func encodeAwarenessRemoval(aware map[uint64]uint64) []byte {
	buf := appendVarUint(nil, uint64(len(aware)))
	for id, clock := range aware {
		buf = appendVarUint(buf, id)
		buf = appendVarUint(buf, clock+1)
		buf = appendVarString(buf, "null")
	}
	return buf
}

type collabRoom struct {
	pageID string

	mu           sync.Mutex
	conns        map[*collabConn]struct{}
	loaded       bool
	seq          int64
	pending      int64
	pendingBytes int64
	compacting   bool
	compactConn  *collabConn
	compactSeq   int64
	compactAt    time.Time
	epoch        int64
	seeded       bool
	seedConn     *collabConn
}

// compactTimeout bounds how long a request for a snapshot blocks the next one.
// A client can accept the request and never answer it — a backgrounded tab, a
// dropped socket whose leave has not landed, an old build that ignores the
// message — and without a deadline the room would try nobody else, so the log
// would grow forever. A variable so a test does not have to wait 30s.
var compactTimeout = 30 * time.Second

// shouldCompactLocked reports whether this room is over a threshold and free to
// ask somebody for a snapshot. Caller holds r.mu.
func (r *collabRoom) shouldCompactLocked(now time.Time) bool {
	if r.seq <= 0 {
		return false
	}
	if r.pending < compactThreshold && r.pendingBytes < compactBytesThreshold {
		return false
	}
	return !r.compacting || now.Sub(r.compactAt) > compactTimeout
}

// clearCompactLocked resets all in-flight compaction state. Caller holds r.mu.
func (r *collabRoom) clearCompactLocked() {
	r.compacting = false
	r.compactConn = nil
	r.compactSeq = 0
	r.compactAt = time.Time{}
}

// requestCompactLocked records the active snapshot request and enqueues it on
// target. Caller holds r.mu.
func (r *collabRoom) requestCompactLocked(target *collabConn, seq int64, now time.Time) {
	r.compacting = true
	r.compactConn = target
	r.compactSeq = seq
	r.compactAt = now
	req, _ := json.Marshal(map[string]int64{"snapshotRequest": seq})
	target.enqueue(outMsg{websocket.MessageText, req})
}

// broadcast enqueues a frame to every connection except `from`. Caller holds room.mu.
func (r *collabRoom) broadcastLocked(from *collabConn, m outMsg) {
	for c := range r.conns {
		if c != from {
			c.enqueue(m)
		}
	}
}

type collabHub struct {
	mu    sync.Mutex
	rooms map[string]*collabRoom
}

func newCollabHub() *collabHub {
	return &collabHub{rooms: map[string]*collabRoom{}}
}

// join atomically gets-or-creates the room and adds the connection to it,
// so an empty-room drop can never slip between create and membership.
func (h *collabHub) join(pageID string, c *collabConn) *collabRoom {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[pageID]
	if r == nil {
		r = &collabRoom{pageID: pageID, conns: map[*collabConn]struct{}{}, seq: -1}
		h.rooms[pageID] = r
	}
	r.mu.Lock()
	r.conns[c] = struct{}{}
	r.mu.Unlock()
	return r
}

// leave removes the connection and drops the room if it became empty, all
// atomically under the hub lock so a concurrent joiner cannot orphan a room.
// Survivors are told which awareness clients died with the connection —
// otherwise a killed tab (crash, proxy timeout, mobile sleep) would leave a
// ghost "is here" avatar until the 30s client-side awareness timeout.
func (h *collabHub) leave(r *collabConn, room *collabRoom) {
	h.mu.Lock()
	defer h.mu.Unlock()
	room.mu.Lock()
	delete(room.conns, r)
	if len(r.aware) > 0 {
		removal := append([]byte{frameAwareness}, encodeAwarenessRemoval(r.aware)...)
		room.broadcastLocked(r, outMsg{websocket.MessageBinary, removal})
	}
	if room.seedConn == r && !room.seeded {
		room.seedConn = nil // hand the seed role to the next joiner
	}
	if room.compactConn == r {
		room.clearCompactLocked()
	}
	empty := len(room.conns) == 0
	room.mu.Unlock()
	if empty {
		delete(h.rooms, room.pageID)
	}
}

// resetYjsDoc discards the persisted CRDT state and kicks connected editors.
// The DB deletes and the epoch bump happen under room.mu, and room.conns is
// emptied, so any in-flight persist from a reset connection is skipped.
func (s *Server) resetYjsDoc(pageID string) {
	s.collab.mu.Lock()
	room := s.collab.rooms[pageID]
	s.collab.mu.Unlock()

	if room != nil {
		room.mu.Lock()
	}
	s.db.Exec(`DELETE FROM yjs_updates WHERE page_id = ?`, pageID)
	s.db.Exec(`DELETE FROM yjs_state WHERE page_id = ?`, pageID)
	if room == nil {
		return
	}
	room.epoch++
	room.loaded = false
	room.seq = -1
	room.pending = 0
	room.pendingBytes = 0
	room.clearCompactLocked()
	room.seeded = false
	room.seedConn = nil
	conns := make([]*collabConn, 0, len(room.conns))
	for c := range room.conns {
		conns = append(conns, c)
	}
	room.conns = map[*collabConn]struct{}{}
	room.mu.Unlock()
	for _, c := range conns {
		c.shutdown(closeReset, "document reset")
	}
}

// dropUser closes every open connection of one account.
//
// Called on deactivation: "sessions end immediately" has to hold for an open
// editor tab too, or the account keeps reading and writing until somebody
// closes the window.
func (h *collabHub) dropUser(userID string) int {
	if userID == "" {
		return 0
	}
	h.mu.Lock()
	var doomed []*collabConn
	for _, room := range h.rooms {
		room.mu.Lock()
		for c := range room.conns {
			if c.userID == userID {
				doomed = append(doomed, c)
			}
		}
		room.mu.Unlock()
	}
	h.mu.Unlock()
	// Outside the locks: shutdown does close asynchronously, but the clean-up
	// runs through leave(), which takes hub.mu itself.
	for _, c := range doomed {
		c.shutdown(websocket.StatusPolicyViolation, "account disabled")
	}
	return len(doomed)
}

// reset closes a page's editors without touching the DB (used when the page
// is trashed/deleted — the rows are removed by the caller's transaction).
func (h *collabHub) reset(pageID string) {
	h.mu.Lock()
	room := h.rooms[pageID]
	h.mu.Unlock()
	if room == nil {
		return
	}
	room.mu.Lock()
	room.epoch++
	room.loaded = false
	conns := make([]*collabConn, 0, len(room.conns))
	for c := range room.conns {
		conns = append(conns, c)
	}
	room.conns = map[*collabConn]struct{}{}
	room.mu.Unlock()
	for _, c := range conns {
		c.shutdown(closeReset, "document reset")
	}
}

func (s *Server) handleCollab(w http.ResponseWriter, r *http.Request) {
	pageID := r.PathValue("id")
	if !s.canReadReq(r, pageID) {
		httpError(w, 404, "page not found")
		return
	}
	var exists int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pages WHERE id = ? AND trashed_at IS NULL`, pageID).Scan(&exists); err != nil || exists == 0 {
		httpError(w, 404, "page not found")
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // LAN/self-host: origins vary (IP, hostname)
	})
	if err != nil {
		return
	}
	// coder/websocket defaults to a 32 KiB inbound frame cap. The client pushes
	// the FULL document state on every reconnect and on snapshot requests, so any
	// doc larger than 32 KiB (a big paste, a long page) would fail ws.Read, drop
	// the socket, reconnect, re-push, and loop forever. Raise the limit well
	// above realistic doc sizes while still bounding a malicious client.
	ws.SetReadLimit(wsReadLimit)
	ctx := r.Context()
	// The replay below queues every stored update at once, and a queue that
	// fills up closes the socket as a slow consumer. Sized to the outBuffer
	// alone, a page with more updates than that could not be opened in any
	// editor at all: anybody with write access could get it there with a few
	// hundred one-character updates and by ignoring the snapshot request,
	// and the honest editor that would have compacted it never got in.
	var stored int
	s.db.QueryRow(`SELECT COUNT(*) FROM yjs_updates WHERE page_id = ?`, pageID).Scan(&stored)
	conn := &collabConn{ws: ws, out: make(chan outMsg, outBuffer+stored), done: make(chan struct{}), aware: map[uint64]uint64{}, userID: requestUser(r).ID, req: r}
	go conn.writeLoop(ctx)
	go conn.pingLoop(ctx)
	go s.recheckCollabAccess(ctx, r, conn, pageID)

	room := s.collab.join(pageID, conn)

	// Load persisted state and enqueue the initial replay under room.mu, so no
	// concurrent update is missed (it is either in this read or delivered live
	// after we release the lock) and none is delivered before the replay.
	room.mu.Lock()
	// An editor names the generation its local doc descends from (docgen.go):
	// the body it loaded the page with, or the document it synced before its
	// socket dropped. If that document has been replaced since, letting it in
	// would push its old state into the live doc (its socket was down for the
	// 4001), or seed the live doc from the old body (the rewrite landed between
	// loading the page and joining). Under room.mu, so a reset cannot slip
	// between this check and the membership that would make it reach us.
	gen := s.docGen(pageID)
	if want := r.URL.Query().Get("gen"); want != "" && want != strconv.FormatInt(gen, 10) {
		room.mu.Unlock()
		s.collab.leave(conn, room)
		conn.shutdown(closeReset, "document reset")
		return
	}
	var snapshot []byte
	var stateSeq int64
	haveState := s.db.QueryRow(`SELECT snapshot, seq FROM yjs_state WHERE page_id = ?`, pageID).Scan(&snapshot, &stateSeq) == nil

	type upd struct {
		seq  int64
		data []byte
	}
	var updates []upd
	if rows, err := s.db.Query(`SELECT seq, data FROM yjs_updates WHERE page_id = ? ORDER BY seq`, pageID); err == nil {
		for rows.Next() {
			var u upd
			if rows.Scan(&u.seq, &u.data) == nil {
				updates = append(updates, u)
			}
		}
		rows.Close()
	}

	if !room.loaded {
		room.seq = 0
		if haveState {
			room.seq = stateSeq
		}
		if len(updates) > 0 {
			room.seq = updates[len(updates)-1].seq
		}
		var pendingBytes int64
		for _, u := range updates {
			pendingBytes += int64(len(u.data))
		}
		room.pending = int64(len(updates))
		room.pendingBytes = pendingBytes
		room.loaded = true
	}

	isNew := !haveState && len(updates) == 0
	// Only one client seeds a brand-new doc from pages.content, so concurrent
	// first opens can't duplicate the seeded content.
	if isNew {
		if room.seeded || room.seedConn != nil {
			isNew = false
		} else {
			room.seedConn = conn
		}
	}

	hello, _ := json.Marshal(map[string]any{"isNew": isNew, "gen": gen})
	conn.enqueue(outMsg{websocket.MessageText, hello})
	if snapshot != nil {
		conn.enqueue(outMsg{websocket.MessageBinary, append([]byte{frameUpdate}, snapshot...)})
	}
	for _, u := range updates {
		conn.enqueue(outMsg{websocket.MessageBinary, append([]byte{frameUpdate}, u.data...)})
	}
	// Replay current presence so the joiner sees who is already here right
	// away instead of waiting for their next periodic awareness re-announce.
	for c := range room.conns {
		if c != conn && len(c.lastAware) > 0 {
			conn.enqueue(outMsg{websocket.MessageBinary, append([]byte{frameAwareness}, c.lastAware...)})
		}
	}
	conn.enqueue(outMsg{websocket.MessageText, []byte(`{"synced":true}`)})
	conn.synced = true
	// A room that is already over the line asks as soon as somebody who may
	// write joins, so the history shrinks without waiting for the next edit.
	now := time.Now()
	if room.shouldCompactLocked(now) && s.canWriteReq(r, pageID) {
		room.requestCompactLocked(conn, room.seq, now)
	}
	room.mu.Unlock()

	defer s.collab.leave(conn, room)
	defer conn.shutdown(websocket.StatusNormalClosure, "")

	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageBinary || len(data) < 1 {
			continue
		}
		// Whoever may only read may only read here too. The socket used to be
		// the one write door that walks past canWrite: at connection time it was
		// checked against canRead alone, and every incoming Yjs update landed in
		// the database unchecked. That covered viewers as much as a break-glass
		// access that is explicitly read-only. Receiving — and so following along
		// live — stays allowed; only sending does not.
		//
		// The check runs on EVERY frame, not once at connect: otherwise an open
		// socket would outlive the expiry or the revocation of a break-glass
		// access.
		if data[0] == frameUpdate || data[0] == frameSnapshot {
			if !s.canWriteReq(r, pageID) {
				continue
			}
		}
		switch data[0] {
		case frameUpdate:
			s.persistUpdate(ctx, room, conn, data)
		case frameAwareness:
			room.mu.Lock()
			if entries, ok := parseAwareness(data[1:]); ok {
				for _, e := range entries {
					if e.removed {
						delete(conn.aware, e.clientID)
					} else {
						conn.aware[e.clientID] = e.clock
					}
				}
				if len(conn.aware) == 0 {
					conn.lastAware = nil // client said goodbye; nothing to replay
				} else {
					conn.lastAware = data[1:]
				}
			}
			room.broadcastLocked(conn, outMsg{websocket.MessageBinary, data})
			room.mu.Unlock()
		case frameSnapshot:
			s.applySnapshot(room, conn, data)
		}
	}
}

func (s *Server) persistUpdate(ctx context.Context, room *collabRoom, conn *collabConn, data []byte) {
	payload := data[1:]
	room.mu.Lock()
	defer room.mu.Unlock()
	// A reset (or trash) emptied conns and bumped the epoch: this update is
	// from a stale connection, so drop it instead of resurrecting a row.
	if _, ok := room.conns[conn]; !ok {
		return
	}
	room.seeded = true
	room.seq++
	seq := room.seq
	if _, err := s.db.Exec(`INSERT INTO yjs_updates (page_id, seq, data) VALUES (?, ?, ?)`, room.pageID, seq, payload); err != nil {
		log.Printf("collab persist %s: %v", room.pageID, err)
		room.seq--
		return
	}
	room.pending++
	room.pendingBytes += int64(len(payload))
	room.broadcastLocked(conn, outMsg{websocket.MessageBinary, data})

	now := time.Now()
	if room.shouldCompactLocked(now) {
		target := conn
		// After a missed deadline, ask a different synced writer if one is
		// available so a slow or stalled connection does not keep absorbing
		// new snapshot requests.
		if room.compacting && conn == room.compactConn {
			for other := range room.conns {
				if other == conn || !other.synced || other.isClosed() {
					continue
				}
				if other.req != nil && s.canWriteReq(other.req, room.pageID) {
					target = other
					break
				}
			}
		}
		room.requestCompactLocked(target, seq, now)
	}
}

func (s *Server) applySnapshot(room *collabRoom, conn *collabConn, data []byte) {
	if len(data) <= 9 {
		return // header only, no actual snapshot payload
	}
	upTo := int64(binary.BigEndian.Uint64(data[1:9]))
	snap := data[9:]
	room.mu.Lock()
	defer room.mu.Unlock()
	if !room.compacting || conn != room.compactConn || upTo != room.compactSeq {
		return // unsolicited, superseded, or answer to an expired request
	}
	// A connection the server has already shut down may have missed a frame:
	// enqueue drops an update for a slow consumer and closes it, and frames
	// already on the wire still arrive while the close completes. Its picture
	// can lack that update, and the rows a snapshot replaces are deleted, so
	// the update would be in neither table. compacting stays set; leave()
	// clears it when this connection goes.
	if conn.isClosed() {
		return
	}
	if upTo <= 0 || upTo > room.seq {
		room.clearCompactLocked()
		return
	}
	// Never let yjs_state move backwards: refuse an upTo at or below what is
	// already stored without clearing compacting for the newer request.
	var storedSeq int64
	err := s.db.QueryRow(`SELECT seq FROM yjs_state WHERE page_id = ?`, room.pageID).Scan(&storedSeq)
	if err != nil && err != sql.ErrNoRows {
		log.Printf("collab snapshot %s: %v", room.pageID, err)
		room.clearCompactLocked()
		return
	}
	if err == nil && upTo <= storedSeq {
		return
	}
	res, err := s.db.Exec(`INSERT INTO yjs_state (page_id, snapshot, seq) VALUES (?, ?, ?)
		ON CONFLICT(page_id) DO UPDATE SET snapshot = excluded.snapshot, seq = excluded.seq
		WHERE excluded.seq > yjs_state.seq`, room.pageID, snap, upTo)
	if err != nil {
		log.Printf("collab snapshot %s: %v", room.pageID, err)
		room.clearCompactLocked()
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	s.db.Exec(`DELETE FROM yjs_updates WHERE page_id = ? AND seq <= ?`, room.pageID, upTo)
	// Log rows added during the round-trip (seq > upTo) remain pending.
	var remaining, remainingBytes int64
	s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(data)), 0) FROM yjs_updates WHERE page_id = ?`, room.pageID).Scan(&remaining, &remainingBytes)
	room.pending = remaining
	room.pendingBytes = remainingBytes
	room.clearCompactLocked()
}

// collabRecheck is how often an open editor's right to the page is asked
// again. A variable so a test does not have to wait for it.
var collabRecheck = 15 * time.Second

// recheckCollabAccess ends an editor connection once its reader may no longer
// read the page. Writes were checked on every frame, but what arrives was not:
// a page made private, a member removed from the workspace, a session that
// ended or a key revoked, and the open tab went on receiving every edit live.
// The credential is read again from the request, so a revoked one counts too.
func (s *Server) recheckCollabAccess(ctx context.Context, r *http.Request, conn *collabConn, pageID string) {
	t := time.NewTicker(collabRecheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.done:
			return
		case <-t.C:
		}
		u := s.currentUser(r)
		if u == nil || u.Disabled || !s.canRead(u.ID, pageID) || !s.credentialMayEnter(u, s.pageWorkspace(pageID)) {
			conn.shutdown(websocket.StatusPolicyViolation, "access ended")
			return
		}
	}
}

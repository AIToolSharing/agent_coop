package shim

// A fake hub: the agent routes of packages/hub/src/app.ts, well enough for the shim's tests.
// The tests act as the operator through its methods.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/wire"
)

type sseOut struct {
	event, id string
	data      any
}

type fakeAgent struct {
	addr     string
	instance string
	online   bool
	lead     bool
	state    string
	note     string
	out      chan sseOut // events for the open stream
}

type fakeSession struct {
	agents map[string]*fakeAgent // by address
	msgs   []message
	acts   []activity // Agent holds the address
	board  board
}

type fakeHub struct {
	srv      *httptest.Server
	machines map[string]string // token to machine
	ping     time.Duration

	mu       sync.Mutex
	seq      int
	sessions map[string]*fakeSession
	// query is the query of the last stream request.
	query string
	// viewStatus, when not zero, is the answer to every view call.
	viewStatus int
	// noBoard makes the hub answer a board call as a hub that has no board does.
	noBoard bool
	// noTeam makes the hub refuse to read the activity, as an older hub does.
	noTeam bool
}

func (h *fakeHub) withoutBoard() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.noBoard = true
}

func (h *fakeHub) failView(status int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.viewStatus = status
}

func (h *fakeHub) lastQuery() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.query
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	h := &fakeHub{
		machines: map[string]string{"t-mac-1": "mac-1", "t-vps-2": "vps-2", "t-mac-3": "mac-3"},
		ping:     50 * time.Millisecond,
		sessions: map[string]*fakeSession{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sessions/{sid}/stream", h.stream)
	mux.HandleFunc("POST /v1/sessions/{sid}/messages", h.send)
	mux.HandleFunc("GET /v1/sessions/{sid}/messages", h.history)
	mux.HandleFunc("POST /v1/sessions/{sid}/activity", h.activity)
	mux.HandleFunc("GET /v1/sessions/{sid}/activity", h.team)
	mux.HandleFunc("GET /v1/sessions/{sid}", h.view)
	mux.HandleFunc("GET /v1/sessions/{sid}/board", h.board)
	mux.HandleFunc("PUT /v1/sessions/{sid}/board", h.setBoard)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (h *fakeHub) nextID() string {
	h.seq++
	return strconv.Itoa(h.seq)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// auth gives the machine of the request's token, or answers 401.
func (h *fakeHub) auth(w http.ResponseWriter, r *http.Request) (string, bool) {
	m, ok := h.machines[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok {
		writeError(w, 401, "unauthorized", "missing or invalid token")
	}
	return m, ok
}

// session gives the session of the request with the lock held, or answers 404 and unlocks.
func (h *fakeHub) session(w http.ResponseWriter, r *http.Request) (*fakeSession, bool) {
	h.mu.Lock()
	s := h.sessions[r.PathValue("sid")]
	if s == nil {
		h.mu.Unlock()
		writeError(w, 404, "not_found", "no session "+r.PathValue("sid"))
	}
	return s, s != nil
}

// emit sends an event to every online agent of s that keep accepts. The caller holds the lock.
func (s *fakeSession) emit(ev sseOut, keep func(*fakeAgent) bool) {
	for _, a := range s.agents {
		if a.online && keep(a) {
			a.out <- ev
		}
	}
}

func (h *fakeHub) stream(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	h.query = r.URL.RawQuery
	q := r.URL.Query()
	addr := q.Get("agent") + "@" + machine
	a := s.agents[addr]
	switch {
	case a != nil && a.online && a.instance != q.Get("instance"):
		h.mu.Unlock()
		writeError(w, 409, "conflict", "name "+addr+" is taken")
		return
	}
	if a == nil {
		a = &fakeAgent{addr: addr, state: "idle"}
		s.agents[addr] = a
	}
	out := make(chan sseOut, 256)
	a.instance, a.online, a.out = q.Get("instance"), true, out
	a.lead = r.Header.Get(wire.RoleHeader) == wire.RoleLead
	h.mu.Unlock()

	openStream(w)
	writeEvent(w, "joined", "", joinedEvent{Me: addr, Session: r.PathValue("sid")})
	tick := time.NewTicker(h.ping)
	defer tick.Stop()
	defer h.left(s, a, out)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
			w.(http.Flusher).Flush()
		case ev := <-out:
			writeEvent(w, ev.event, ev.id, ev.data)
		}
	}
}

// left marks a as offline when out is still its stream, and tells the other agents.
func (h *fakeHub) left(s *fakeSession, a *fakeAgent, out chan sseOut) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a.out != out {
		return
	}
	a.online, a.out = false, nil
	ev := sseOut{event: "notice", id: h.nextID(), data: notice{Kind: noticePeerLeft, Peer: a.addr, At: now()}}
	s.emit(ev, func(*fakeAgent) bool { return true })
}

func decodeBody[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		writeError(w, 422, "invalid", err.Error())
		return v, false
	}
	return v, true
}

func (h *fakeHub) send(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	req, ok := decodeBody[sendRequest](w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	from := req.Agent + "@" + machine
	to, online, state := req.To, true, ""
	if to != wire.Broadcast {
		var found []*fakeAgent
		for _, a := range s.agents {
			if matchesPeer(req.To, a.addr) {
				found = append(found, a)
			}
		}
		switch {
		case len(found) == 0:
			h.mu.Unlock()
			writeError(w, 404, "not_found", "no peer "+req.To)
			return
		case len(found) > 1:
			h.mu.Unlock()
			writeError(w, 409, "ambiguous", "more than one peer")
			return
		case found[0].addr == from:
			h.mu.Unlock()
			writeError(w, 409, "conflict", "cannot address yourself")
			return
		}
		to, online, state = found[0].addr, found[0].online, found[0].state
		if !online {
			state = "away"
		}
	}
	m := message{ID: h.nextID(), From: from, To: to, Text: req.Text, ReplyTo: req.ReplyTo, SentAt: now()}
	s.msgs = append(s.msgs, m)
	sender := s.agents[from]
	for _, quiet := range []bool{false, true} {
		m.Quiet = quiet
		s.emit(sseOut{event: "message", id: m.ID, data: m}, func(a *fakeAgent) bool {
			return a.addr != from && (to == wire.Broadcast || to == a.addr) && quiet == (a.lead && !sender.lead)
		})
	}
	h.mu.Unlock()
	writeJSON(w, 200, sendResponse{ID: m.ID, To: to, Online: online, SentAt: m.SentAt, State: state})
}

func (h *fakeHub) activity(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	act, ok := decodeBody[activity](w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	act.Agent += "@" + machine
	s.acts = append(s.acts, act)
	if a := s.agents[act.Agent]; a != nil && act.Kind == "state" {
		a.state, a.note = act.State, act.Note
	}
	h.mu.Unlock()
	w.WriteHeader(204)
}

// team gives every message between the other agents, and their states.
func (h *fakeHub) team(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	defer h.mu.Unlock()
	if h.noTeam {
		writeError(w, 405, "invalid", "method not allowed")
		return
	}
	me, with := r.URL.Query().Get("agent")+"@"+machine, r.URL.Query().Get("with")
	v := teamResponse{Agents: []teamAgent{}, Messages: []message{}}
	for _, a := range s.agents {
		if a.addr != me && a.online {
			v.Agents = append(v.Agents, teamAgent{peer{Name: a.addr, State: a.state, Note: a.note}, "worker"})
		}
	}
	for _, m := range s.msgs {
		if m.From != me && m.To != me && (with == "" || matchesPeer(with, m.From) || matchesPeer(with, m.To)) {
			v.Messages = append(v.Messages, m)
		}
	}
	writeJSON(w, 200, v)
}

// notify sends a notice to one agent, as the hub does for a lead.
func (h *fakeHub) notify(sid, addr string, n notice) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessions[sid].emit(sseOut{event: "notice", id: h.nextID(), data: n}, func(a *fakeAgent) bool { return a.addr == addr })
}

func (h *fakeHub) withoutTeam() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.noTeam = true
}

func (h *fakeHub) view(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	if h.viewStatus != 0 {
		status := h.viewStatus
		h.mu.Unlock()
		writeError(w, status, "unavailable", "internal error")
		return
	}
	me := r.URL.Query().Get("agent") + "@" + machine
	v := sessionView{Session: r.PathValue("sid"), Me: me, Peers: []peer{}}
	for _, a := range s.agents {
		if a.addr != me && a.online {
			v.Peers = append(v.Peers, peer{Name: a.addr, State: a.state, Note: a.note})
		}
	}
	h.mu.Unlock()
	slices.SortFunc(v.Peers, func(a, b peer) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, 200, v)
}

func (h *fakeHub) board(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.auth(w, r); !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	b, noBoard := s.board, h.noBoard
	h.mu.Unlock()
	if noBoard {
		writeError(w, 404, "not_found", "no such route")
		return
	}
	writeJSON(w, 200, b)
}

// setBoard keeps the rule of the hub: the lead that is in the session is the one writer, and
// a write names the revision that the sender read.
func (h *fakeHub) setBoard(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	req, ok := decodeBody[boardRequest](w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	defer h.mu.Unlock()
	me := req.Agent + "@" + machine
	lead := s.agents[s.board.Lead]
	switch {
	case h.noBoard:
		writeError(w, 404, "not_found", "no such route")
		return
	case s.board.Rev != 0 && s.board.Lead != me && lead != nil && lead.online:
		writeError(w, 403, "forbidden", "only the lead writes the board: "+s.board.Lead+" is the lead of this session and is in it")
		return
	case req.Rev != s.board.Rev:
		writeError(w, 409, "conflict", fmt.Sprintf("the board is at revision %d, not %d: read the board again, then write", s.board.Rev, req.Rev))
		return
	}
	id := h.nextID()
	rev, _ := strconv.ParseInt(id, 10, 64)
	s.board = board{Rev: rev, Lead: me, At: now(), Text: req.Text}
	s.emit(sseOut{event: "notice", id: id, data: notice{Kind: noticeBoard, Peer: me, At: s.board.At}}, func(a *fakeAgent) bool { return a.addr != me })
	writeJSON(w, 200, s.board)
}

func (h *fakeHub) history(w http.ResponseWriter, r *http.Request) {
	machine, ok := h.auth(w, r)
	if !ok {
		return
	}
	s, ok := h.session(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	me, with := q.Get("agent")+"@"+machine, q.Get("with")
	limit, _ := strconv.Atoi(q.Get("limit"))
	out := []message{}
	for _, m := range s.msgs {
		visible := m.From == me || m.To == me || m.To == wire.Broadcast
		if visible && (with == "" || matchesPeer(with, m.From) || matchesPeer(with, m.To)) {
			out = append(out, m)
		}
	}
	h.mu.Unlock()
	writeJSON(w, 200, historyResponse{Messages: out[max(0, len(out)-limit):]})
}

// --- The test's actions --------------------------------------------------------------------

func (h *fakeHub) createSession(sid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessions[sid] = &fakeSession{agents: map[string]*fakeAgent{}}
}

// activities gives what the agents reported, in order.
func (h *fakeHub) activities(sid string) []activity {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.sessions[sid].acts)
}

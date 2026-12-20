// Package hub holds the hub's rules apart from HTTP: who a request comes from, what each agent
// may see, and what each agent and the watch feed receive. It ports packages/hub/src/hub.ts;
// the SQLite store stands in for the NATS stream and buckets, and connections fan events out
// in process.
//
// One mutex orders every write: an event goes into the store and to every live connection and
// feed in the same critical section, and a join reads the last sequence in that section too.
// So a connection gets every event after its catch-up point from its channel, and every event
// up to it from the store, with no gap and no repeat.
package hub

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/store"
	"github.com/AIToolSharing/agent_coop/internal/wire"
)

// --- Errors ------------------------------------------------------------------------------------

// Error is an error that the API returns as {error, message}.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// Status is the HTTP status of the code.
func (e *Error) Status() int {
	switch e.Code {
	case "unauthorized":
		return 401
	case "forbidden":
		return 403
	case "not_found":
		return 404
	case "conflict", "ambiguous":
		return 409
	case "dropped":
		return 410
	case "too_large":
		return 413
	case "invalid":
		return 422
	case "rate_limited":
		return 429
	}
	return 503
}

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// --- Options -----------------------------------------------------------------------------------

// Limit is a token bucket: burst calls at once, then perSecond more.
type Limit struct {
	Burst     int
	PerSecond float64
}

// Limits are the rate limits per machine. A machine runs a few agents; these leave room for
// normal use.
type Limits struct {
	Join, Msg, Activity Limit
	// Fail is the limit of refused tokens and codes per client address.
	Fail Limit
}

// DefaultLimits are the limits of the TypeScript hub, and Fail.
var DefaultLimits = Limits{
	Join:     Limit{Burst: 10, PerSecond: 1},
	Msg:      Limit{Burst: 30, PerSecond: 5},
	Activity: Limit{Burst: 120, PerSecond: 20},
	Fail:     Limit{Burst: 30, PerSecond: 0.5},
}

// Options configures a Hub.
type Options struct {
	// Ping is the interval of the SSE ping, and of the check of each live connection's token
	// and session. Zero means 15 s.
	Ping time.Duration
	// Limits are the rate limits; a zero limit means the default.
	Limits Limits
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// ReplayMax is how many missed messages an agent gets when it joins again without a resume
// point.
const ReplayMax = 100

const defaultPing = 15 * time.Second

// --- API values --------------------------------------------------------------------------------

// StreamQuery is the query of a join.
type StreamQuery struct {
	Agent string
	// Instance is random per shim process. A join with the same instance replaces the old
	// stream (a resume).
	Instance                  string
	Host, Cwd                 string
	ClientName, ClientVersion string
	// Lead is true for an agent that says it is a lead. Every other agent is a worker, also
	// an agent of an older version, which says nothing.
	Lead bool
}

// Message is a message as an agent gets it.
type Message struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	To      string `json:"to"`
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"`
	SentAt  string `json:"sent_at"`
	// Quiet is true for a message of a worker on the stream of a lead: it must not interrupt
	// the lead. Only a lead gets the field, because an older client refuses a message with a
	// field that it does not know.
	Quiet bool `json:"quiet,omitempty"`
}

// Notice is something the agent must know that is not a message: a peer left (peer_left), or
// a peer wrote the board (board). Only a lead gets two more: a worker became blocked
// (blocked, with the note of the worker), and no worker is busy any more (all_done, with the
// worker that was the last one).
type Notice struct {
	Kind string `json:"kind"`
	Peer string `json:"peer,omitempty"`
	At   string `json:"at"`
	Note string `json:"note,omitempty"`
}

type SendRequest struct {
	Agent, To, Text, ReplyTo string
}

type SendResponse struct {
	ID string `json:"id"`
	To string `json:"to"`
	// Online is false when the recipient left the session: it gets the message when it joins
	// again.
	Online bool   `json:"online"`
	SentAt string `json:"sent_at"`
	// State is the recipient's state when it is a peer: working, blocked, done or idle while
	// it is in the session, else away. Empty for all.
	State string `json:"state,omitempty"`
}

// Board is the plan of a session, as an agent reads it. Rev 0 means that the session has no
// board. The lead is the agent that wrote this version of the board.
type Board struct {
	Rev  int64  `json:"rev"`
	Lead string `json:"lead"`
	At   string `json:"at"`
	Text string `json:"text"`
}

// BoardRequest is one write of the board. Rev is the revision that the sender read.
type BoardRequest struct {
	Agent, Text string
	Rev         int64
}

// ActivityRequest is what an agent reports: state, wait_start or wait_end.
type ActivityRequest struct {
	Kind, Agent   string
	State, Note   string // state
	From, ReplyTo string // wait_start
	TimeoutS      int    // wait_start
	Result        string // wait_end
}

// Peer is another agent in the session now. An agent that left is no peer: it can still get
// a message (see Send), but it is not listed.
type Peer struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Note      string `json:"note,omitempty"`
	WaitingOn string `json:"waiting_on,omitempty"`
}

type SessionView struct {
	Session string `json:"session"`
	Me      string `json:"me"`
	Peers   []Peer `json:"peers"`
}

// TeamAgent is another agent in the view of a lead.
type TeamAgent struct {
	Peer
	Role string `json:"role"` // lead or worker
}

// TeamView is what the other agents do and say, for a lead.
type TeamView struct {
	Agents   []TeamAgent `json:"agents"`
	Messages []Message   `json:"messages"`
}

type HistoryQuery struct {
	Agent string
	With  string
	Limit int
}

// Owner is the machine that sent a request.
type Owner = store.Machine

// Sink is where a connection's server-sent events go. The hub calls it from one goroutine.
type Sink interface {
	// Write sends one event. An empty id means none.
	Write(event string, data any, id string) error
	Ping() error
}

// --- The hub -----------------------------------------------------------------------------------

// Hub applies the rules over one store.
type Hub struct {
	st                   *store.Store
	opt                  Options
	join, msg, act, fail *limiter
	mu                   sync.Mutex
	conns                map[string]*Conn // live connections, by presence key
	feeds                map[*feed]struct{}
	// out holds the processes that the operator took out of a session (Only): session, then
	// the instance of the join. Allow lets them in again.
	// ponytail: in memory only, so a restart of the hub also lets them in; put it in the
	// store when that matters.
	out    map[string]map[string]bool
	closed bool
	wg     sync.WaitGroup
}

// New makes a hub over st.
func New(st *store.Store, opt Options) *Hub {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Ping <= 0 {
		opt.Ping = defaultPing
	}
	pick := func(l, d Limit) Limit {
		if l.Burst <= 0 {
			return d
		}
		return l
	}
	opt.Limits = Limits{
		Join:     pick(opt.Limits.Join, DefaultLimits.Join),
		Msg:      pick(opt.Limits.Msg, DefaultLimits.Msg),
		Activity: pick(opt.Limits.Activity, DefaultLimits.Activity),
		Fail:     pick(opt.Limits.Fail, DefaultLimits.Fail),
	}
	return &Hub{
		st:    st,
		opt:   opt,
		join:  newLimiter(opt.Limits.Join, opt.Now),
		msg:   newLimiter(opt.Limits.Msg, opt.Now),
		act:   newLimiter(opt.Limits.Activity, opt.Now),
		fail:  newLimiter(opt.Limits.Fail, opt.Now),
		conns: map[string]*Conn{},
		feeds: map[*feed]struct{}{},
	}
}

func (h *Hub) now() string {
	return h.opt.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// Close ends every connection and feed and waits for them. The store stays open.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	for _, c := range h.conns {
		c.close("disconnected")
	}
	for f := range h.feeds {
		f.abort()
	}
	h.mu.Unlock()
	h.wg.Wait()
}

// Presence gives the live presence record of key `<sid>.<machine>.<agent>`, or false.
func (h *Hub) Presence(key string) (wire.PresenceRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.conns[key]
	if !ok {
		return wire.PresenceRecord{}, false
	}
	return c.presence(), true
}

// checked runs verify for a client at addr, and counts a refused token or code. After too many
// of them the address must wait, also with a valid token: an answer would tell a guess from a
// hit. An empty addr has no limit (see clientAddr in internal/api).
func (h *Hub) checked(addr string, verify func() error) error {
	if addr != "" && !h.fail.left(addr) {
		return errf("rate_limited", "too many refused logins from this address: wait a minute")
	}
	err := verify()
	var he *Error
	if addr != "" && errors.As(err, &he) && he.Code == "unauthorized" {
		h.fail.take(addr)
	}
	return err
}

// Auth gives the machine of a bearer token `<machine>.<secret>`, sent from addr.
func (h *Hub) Auth(header, addr string) (Owner, error) {
	var owner Owner
	err := h.checked(addr, func() error {
		token, _ := strings.CutPrefix(header, "Bearer ")
		m, ok, err := h.st.VerifyToken(token)
		if err != nil {
			return storeErr(err)
		}
		if !ok {
			return errf("unauthorized", "missing or invalid token")
		}
		owner = m
		return nil
	})
	return owner, err
}

// AuthDownload accepts a token, and also the code of an invite: a new machine downloads coop
// before it can join. The code stays valid.
func (h *Hub) AuthDownload(header, addr string) error {
	code, _ := strings.CutPrefix(header, "Bearer ")
	if strings.Contains(code, ".") {
		_, err := h.Auth(header, addr)
		return err
	}
	return h.checked(addr, func() error {
		ok, err := h.st.InviteValid(code, h.now())
		if err != nil {
			return storeErr(err)
		}
		if !ok {
			return errf("unauthorized", "missing or invalid token")
		}
		return nil
	})
}

// Redeem gives a new machine its token for the code of an invite.
func (h *Hub) Redeem(header, addr, machine string) (token string, err error) {
	code, _ := strings.CutPrefix(header, "Bearer ")
	err = h.checked(addr, func() error {
		var err error
		token, err = h.st.Redeem(code, machine, h.now())
		switch {
		case errors.Is(err, store.ErrBadCode):
			return errf("unauthorized", "the code is wrong, was used, or expired")
		case errors.Is(err, store.ErrNameTaken):
			return errf("conflict", "a machine %s joined this hub before", machine)
		}
		return storeErr(err)
	})
	return token, err
}

// --- Connections -------------------------------------------------------------------------------

// item is one thing for a connection's goroutine to send.
type item struct {
	ev *wire.Event
	// quiet marks a message that must not interrupt the agent.
	quiet bool
	// notice goes out with the event id.
	notice *Notice
	id     int64
}

// Conn is one live agent stream. The hub's mutex guards every field after the constants.
type Conn struct {
	sid      string
	owner    Owner
	me       wire.Address
	key      string
	instance string
	host     string
	cwd      string
	client   wire.Client
	joinedAt string
	resumed  bool
	lead     bool
	out      chan item

	state   string
	note    string
	waiting *wire.Waiting
	// rev is the revision of the last presence record sent for this connection.
	rev int64

	closeMu sync.Mutex
	reason  string
	done    chan struct{}
}

func (c *Conn) push(it item) {
	select {
	case c.out <- it:
	default:
		// A client that does not read gets a fresh stream: it resumes by Last-Event-ID.
		c.close("disconnected")
	}
}

// close ends the connection with a reason; the first reason wins.
func (c *Conn) close(reason string) {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	select {
	case <-c.done:
		return
	default:
	}
	c.reason = reason
	close(c.done)
}

func (c *Conn) closeReason() string {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.reason
}

// Joined is a reserved name; the caller then runs the stream with Run.
type Joined struct {
	Conn *Conn
	// StartSeq is the first sequence to deliver.
	StartSeq int64
	// CatchUpUntil is the last sequence that existed at the join; events up to it come from
	// the store, later ones from the connection.
	CatchUpUntil int64
}

// Join checks a join and reserves the name. A Joined must be followed by Run.
func (h *Hub) Join(owner Owner, sid string, q StreamQuery, lastEventID string) (*Joined, error) {
	machine := owner.Name
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errf("unavailable", "the hub is shutting down")
	}
	if !h.join.take(machine) {
		return nil, errf("rate_limited", "too many joins")
	}
	if err := h.ensureSessionLocked(sid); err != nil {
		return nil, err
	}
	me := wire.Address{Agent: q.Agent, Machine: machine}
	if h.out[sid][q.Instance] {
		return nil, errf("dropped", "the operator took this agent out of session %s", sid)
	}
	end, err := h.st.LastSeq()
	if err != nil {
		return nil, storeErr(err)
	}
	known, isKnown, err := h.st.KnownAgent(sid, me.String())
	if err != nil {
		return nil, storeErr(err)
	}
	startSeq := end + 1
	if wire.IsID(lastEventID) {
		n, _ := strconv.ParseInt(lastEventID, 10, 64)
		startSeq = n + 1
	} else if isKnown {
		// A new process of an agent the hub knows gets what the agent missed.
		startSeq = known.SeenSeq + 1
	}
	key := wire.BuildPresenceKey(wire.PresenceKey{SID: sid, Agent: me})
	old := h.conns[key]
	if old != nil && old.instance != q.Instance {
		return nil, errf("conflict", "name %s is taken", me)
	}
	if old != nil {
		old.close("replaced")
	}
	c := &Conn{
		sid: sid, owner: owner, me: me, key: key, instance: q.Instance,
		host: q.Host, cwd: q.Cwd, client: wire.Client{Name: q.ClientName, Version: q.ClientVersion},
		joinedAt: h.now(), resumed: old != nil, lead: q.Lead,
		out:   make(chan item, 256),
		state: "idle", reason: "disconnected", done: make(chan struct{}),
	}
	// The same process keeps its state over a lost connection. Otherwise a worker that works
	// would count as idle, and the lead would hear that no worker is busy.
	switch {
	case old != nil:
		c.state, c.note = old.state, old.note
	case isKnown && wire.IsID(lastEventID):
		c.state, c.note = known.State, known.Note
	}
	h.conns[key] = c
	h.wg.Add(1)
	return &Joined{Conn: c, StartSeq: startSeq, CatchUpUntil: end}, nil
}

// Run delivers events to one connection until it closes, the client goes (ctx), or a write
// fails. It then records the leave.
func (h *Hub) Run(ctx context.Context, j *Joined, sink Sink) {
	c := j.Conn
	defer h.wg.Done()
	defer h.leave(c)
	me := c.me.String()
	h.mu.Lock()
	if !c.resumed {
		_, err := h.publishLocked(wire.Event{Kind: wire.EventActivity, SID: c.sid, From: me, Activity: &wire.Activity{
			Kind: "joined", Host: c.host, Cwd: c.cwd, Client: c.client, At: c.joinedAt,
		}}, true, nil)
		if err != nil {
			h.mu.Unlock()
			return
		}
	}
	h.putPresenceLocked(c)
	h.mu.Unlock()
	if sink.Write("joined", map[string]string{"me": me, "session": c.sid}, "") != nil {
		return
	}
	if j.StartSeq <= j.CatchUpUntil {
		// Missed messages first, newest ReplayMax only. A notice from before the join is stale.
		missed, err := h.st.Events(c.sid, j.StartSeq, j.CatchUpUntil, wire.EventMsg)
		if err != nil {
			return
		}
		missed = slices.DeleteFunc(missed, func(e wire.Event) bool { return deliveryFor(&e, me) != "message" })
		if len(missed) > ReplayMax {
			missed = missed[len(missed)-ReplayMax:]
		}
		h.mu.Lock()
		items := make([]item, len(missed))
		for i := range missed {
			items[i] = item{ev: &missed[i], quiet: h.quietLocked(c, &missed[i])}
		}
		h.mu.Unlock()
		if c.lead {
			notices, err := h.missedNotices(c, j)
			if err != nil {
				return
			}
			items = append(items, notices...)
		}
		for _, it := range items {
			if !h.deliver(c, it, sink) {
				return
			}
		}
	}
	ticker := time.NewTicker(h.opt.Ping)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case it := <-c.out:
			if !h.deliver(c, it, sink) {
				return
			}
		case <-ticker.C:
			if sink.Ping() != nil {
				c.close("disconnected")
				return
			}
			if !h.sweep(c) {
				return
			}
		}
	}
}

// deliver writes what one item means to this agent. It gives false when the stream ends.
func (h *Hub) deliver(c *Conn, it item, sink Sink) bool {
	write := func(event string, data any, id string) bool {
		if err := sink.Write(event, data, id); err != nil {
			c.close("disconnected")
			return false
		}
		return true
	}
	if it.notice != nil {
		return write("notice", it.notice, strconv.FormatInt(it.id, 10))
	}
	e := it.ev
	switch deliveryFor(e, c.me.String()) {
	case "message":
		m := toMessage(e)
		m.Quiet = it.quiet
		return write("message", m, m.ID)
	case "notice":
		return write("notice", Notice{Kind: "peer_left", Peer: e.From, At: e.Activity.At}, strconv.FormatInt(e.Seq, 10))
	case "board":
		return write("notice", Notice{Kind: "board", Peer: e.From, At: e.SentAt}, strconv.FormatInt(e.Seq, 10))
	}
	return true
}

// sweep checks what another process may have changed: the token and the session. It gives
// false when the stream must end.
func (h *Hub) sweep(c *Conn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok, err := h.st.Joined(c.owner); err == nil && !ok {
		c.close("revoked")
		return false
	}
	if _, ok, err := h.st.Session(c.sid); err == nil && !ok {
		c.close("closed")
		return false
	}
	return true
}

// leave takes the connection out of the session and records it.
func (h *Hub) leave(c *Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[c.key] != c {
		return
	}
	delete(h.conns, c.key)
	reason := c.closeReason()
	if reason == "replaced" {
		return
	}
	// A deleted session keeps no record of the leave.
	if _, ok, err := h.st.Session(c.sid); err == nil && ok {
		at := h.now()
		seq, err := h.publishLocked(wire.Event{Kind: wire.EventActivity, SID: c.sid, From: c.me.String(), Activity: &wire.Activity{
			Kind: "left", Reason: reason, At: at,
		}}, true, &store.Known{State: c.state, Note: c.note})
		// When the hub stops, every agent leaves and comes back: that is no news.
		if err == nil && !h.closed {
			h.tellLeadsLocked(c, c.state, "", at, seq)
		}
	}
	if rev, err := h.st.NextRevision(); err == nil {
		h.feedAll("presence", presenceOut{Kind: "presence", Key: c.key, Revision: rev}, "")
	}
}

// publishLocked appends one event and gives it to every connection of its session and every
// feed. The caller holds the mutex.
func (h *Hub) publishLocked(e wire.Event, seen bool, k *store.Known) (int64, error) {
	seq, err := h.st.Append(e, seen, k)
	if err != nil {
		return 0, err
	}
	e.Seq = seq
	for _, c := range h.conns {
		if c.sid == e.SID {
			c.push(item{ev: &e, quiet: h.quietLocked(c, &e)})
		}
	}
	if len(h.feeds) > 0 {
		subject, payload, err := wire.EncodeEvent(e)
		if err == nil {
			h.feedAll("event", eventOut{Kind: "event", Seq: seq, Subject: subject, Payload: string(payload)}, strconv.FormatInt(seq, 10))
		}
	}
	return seq, nil
}

func (h *Hub) putPresenceLocked(c *Conn) {
	rev, err := h.st.NextRevision()
	if err != nil {
		return
	}
	c.rev = rev
	rec := c.presence()
	h.feedAll("presence", presenceOut{Kind: "presence", Key: c.key, Revision: rev, Record: &rec}, "")
}

func (c *Conn) presence() wire.PresenceRecord {
	r := wire.PresenceRecord{
		Host: c.host, Cwd: c.cwd, Client: c.client, State: c.state, Note: c.note,
		JoinedAt: c.joinedAt,
	}
	if c.waiting != nil {
		w := *c.waiting
		r.Waiting = &w
	}
	if c.lead {
		r.Role = wire.RoleLead
	}
	return r
}

// --- Agent requests ----------------------------------------------------------------------------

func (h *Hub) Send(machine, sid string, req SendRequest) (SendResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.msg.take(machine) {
		return SendResponse{}, errf("rate_limited", "too many messages")
	}
	c, err := h.requireConnLocked(machine, sid, req.Agent)
	if err != nil {
		return SendResponse{}, err
	}
	to, err := h.recipientLocked(sid, req.To, c.me)
	if err != nil {
		return SendResponse{}, err
	}
	sentAt := h.now()
	e := wire.Event{Kind: wire.EventMsg, SID: sid, From: c.me.String(), To: to, Text: req.Text, ReplyTo: req.ReplyTo, SentAt: sentAt}
	seq, err := h.publishLocked(e, false, nil)
	if err != nil {
		return SendResponse{}, storeErr(err)
	}
	res := SendResponse{ID: strconv.FormatInt(seq, 10), To: to, Online: true, SentAt: sentAt}
	if a, ok := wire.ParseAddress(to); ok {
		if peer, live := h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: sid, Agent: a})]; live {
			res.State = peer.state
		} else {
			res.Online, res.State = false, "away"
		}
	}
	return res, nil
}

// boardLocked gives the board of sid: its newest board event.
func (h *Hub) boardLocked(sid string) (Board, error) {
	e, ok, err := h.st.LastEvent(sid, wire.EventBoard)
	if err != nil || !ok {
		return Board{}, storeErr(err)
	}
	return Board{Rev: e.Seq, Lead: e.From, At: e.SentAt, Text: e.Text}, nil
}

// Board gives the board of the session to an agent that is in it.
func (h *Hub) Board(machine, sid, agent string) (Board, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := h.requireConnLocked(machine, sid, agent); err != nil {
		return Board{}, err
	}
	return h.boardLocked(sid)
}

// SetBoard writes the board. The board has one writer, so that no agent changes the plan of
// another: the lead, the agent that wrote the current board. While the lead is in the session,
// the hub refuses each other agent. When the lead left, the next writer is the new lead. A
// write must name the revision that the sender read, so that it cannot remove a change that
// the sender did not see.
func (h *Hub) SetBoard(machine, sid string, req BoardRequest) (Board, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.msg.take(machine) {
		return Board{}, errf("rate_limited", "too many messages")
	}
	c, err := h.requireConnLocked(machine, sid, req.Agent)
	if err != nil {
		return Board{}, err
	}
	cur, err := h.boardLocked(sid)
	if err != nil {
		return Board{}, err
	}
	me := c.me.String()
	claim := cur.Rev != 0 && cur.Lead != me
	if claim {
		if lead, ok := wire.ParseAddress(cur.Lead); ok && h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: sid, Agent: lead})] != nil {
			return Board{}, errf("forbidden", "only the lead writes the board: %s is the lead of this session and is in it", cur.Lead)
		}
	}
	if req.Rev != cur.Rev {
		return Board{}, errf("conflict", "the board is at revision %d, not %d: read the board again, then write", cur.Rev, req.Rev)
	}
	e := wire.Event{Kind: wire.EventBoard, SID: sid, From: me, Text: req.Text, SentAt: h.now(), Claim: claim}
	seq, err := h.publishLocked(e, false, nil)
	if err != nil {
		return Board{}, storeErr(err)
	}
	return Board{Rev: seq, Lead: me, At: e.SentAt, Text: e.Text}, nil
}

func (h *Hub) Activity(machine, sid string, req ActivityRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.act.take(machine) {
		return errf("rate_limited", "too many updates")
	}
	c, err := h.requireConnLocked(machine, sid, req.Agent)
	if err != nil {
		return err
	}
	at := h.now()
	var seq int64
	evt := func(a *wire.Activity, seen bool, k *store.Known) error {
		a.At = at
		var err error
		seq, err = h.publishLocked(wire.Event{Kind: wire.EventActivity, SID: sid, From: c.me.String(), Activity: a}, seen, k)
		return storeErr(err)
	}
	before := c.state
	switch req.Kind {
	case "state":
		c.state, c.note = req.State, req.Note
		err = evt(&wire.Activity{Kind: "state", State: req.State, Note: req.Note}, false, &store.Known{State: req.State, Note: req.Note})
	case "wait_start":
		on := ""
		if req.From != "" {
			a, err := h.peerLocked(sid, req.From, c.me, true)
			if err != nil {
				return err
			}
			on = a.String()
		}
		c.waiting = &wire.Waiting{On: on, ReplyTo: req.ReplyTo, Since: at}
		err = evt(&wire.Activity{Kind: "wait_start", From: on, ReplyTo: req.ReplyTo, TimeoutS: req.TimeoutS}, false, nil)
	case "wait_end":
		c.waiting = nil
		err = evt(&wire.Activity{Kind: "wait_end", Result: req.Result}, false, nil)
	default:
		return errf("invalid", "unknown activity kind %q", req.Kind)
	}
	if err != nil {
		return err
	}
	h.putPresenceLocked(c)
	if req.Kind == "state" {
		h.tellLeadsLocked(c, before, req.State, at, seq)
	}
	return nil
}

func (h *Hub) View(machine, sid, agent string) (SessionView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, err := h.requireConnLocked(machine, sid, agent)
	if err != nil {
		return SessionView{}, err
	}
	if err := h.requireSessionLocked(sid); err != nil {
		return SessionView{}, err
	}
	peers := []Peer{}
	live := h.inSessionLocked(sid)
	for _, p := range live {
		if p == c {
			continue
		}
		peers = append(peers, p.peer())
	}
	return SessionView{Session: sid, Me: c.me.String(), Peers: peers}, nil
}

func (c *Conn) peer() Peer {
	p := Peer{Name: c.me.String(), State: c.state, Note: c.note}
	if c.waiting != nil {
		p.WaitingOn = c.waiting.On
	}
	return p
}

// Team gives a lead the state of each other agent, and the newest messages that the others
// sent to each other or to all. Only a lead may read them. The messages to the lead itself
// are not there: the lead has them.
func (h *Hub) Team(machine, sid string, q HistoryQuery) (TeamView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, err := h.requireConnLocked(machine, sid, q.Agent)
	if err != nil {
		return TeamView{}, err
	}
	if !c.lead {
		return TeamView{}, errf("forbidden", "only a lead reads the activity of the other agents")
	}
	with := ""
	if q.With != "" {
		p, err := h.peerLocked(sid, q.With, c.me, true)
		if err != nil {
			return TeamView{}, err
		}
		with = p.String()
	}
	v := TeamView{Agents: []TeamAgent{}, Messages: []Message{}}
	for _, p := range h.inSessionLocked(sid) {
		if p == c || (with != "" && p.me.String() != with) {
			continue
		}
		role := "worker"
		if p.lead {
			role = "lead"
		}
		v.Agents = append(v.Agents, TeamAgent{Peer: p.peer(), Role: role})
	}
	last, err := h.st.LastSeq()
	if err != nil {
		return TeamView{}, storeErr(err)
	}
	events, err := h.st.Events(sid, 1, last, wire.EventMsg)
	if err != nil {
		return TeamView{}, storeErr(err)
	}
	me := c.me.String()
	for i := range events {
		e := &events[i]
		if e.From == me || e.To == me || (with != "" && e.From != with && e.To != with) {
			continue
		}
		v.Messages = append(v.Messages, toMessage(e))
	}
	v.Messages = v.Messages[max(0, len(v.Messages)-q.Limit):]
	return v, nil
}

func (h *Hub) History(machine, sid string, q HistoryQuery) ([]Message, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, err := h.requireConnLocked(machine, sid, q.Agent)
	if err != nil {
		return nil, err
	}
	var peer *wire.Address
	if q.With != "" {
		p, err := h.peerLocked(sid, q.With, c.me, true)
		if err != nil {
			return nil, err
		}
		peer = &p
	}
	last, err := h.st.LastSeq()
	if err != nil {
		return nil, storeErr(err)
	}
	events, err := h.st.Events(sid, 1, last, wire.EventMsg)
	if err != nil {
		return nil, storeErr(err)
	}
	me := c.me.String()
	msgs := []Message{}
	for i := range events {
		e := &events[i]
		if !isVisible(e, me) {
			continue
		}
		if peer != nil && !between(e, me, peer.String()) {
			continue
		}
		msgs = append(msgs, toMessage(e))
	}
	if len(msgs) > q.Limit {
		msgs = msgs[len(msgs)-q.Limit:]
	}
	return msgs, nil
}

// --- The watch API: a watch token --------------------------------------------------------------

func (h *Hub) ListSessions() ([]wire.SessionInfo, error) {
	rows, err := h.st.Sessions()
	if err != nil {
		return nil, storeErr(err)
	}
	out := make([]wire.SessionInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, wire.SessionInfo{Session: r.SID, SessionRecord: r.Record})
	}
	return out, nil
}

// DeleteSession removes a session with its messages. A session with an agent in it is a
// conflict: the agent would join again at once, and the join creates the session again.
func (h *Hub) DeleteSession(sid string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if in := h.inSessionLocked(sid); len(in) > 0 {
		names := make([]string, len(in))
		for i, c := range in {
			names[i] = c.me.String()
		}
		return errf("conflict", "agents are in session %s: %s", sid, strings.Join(names, ", "))
	}
	rev, err := h.st.DeleteSession(sid)
	if errors.Is(err, store.ErrNotFound) {
		return errf("not_found", "no session %s", sid)
	}
	if err != nil {
		return storeErr(err)
	}
	delete(h.out, sid)
	h.feedAll("session", sessionOut{Kind: "session", Session: sid, Revision: rev}, "")
	return nil
}

// liveLocked gives the connection of an agent in a session, or an error.
func (h *Hub) liveLocked(sid string, agent wire.Address) (*Conn, error) {
	c := h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: sid, Agent: agent})]
	if c == nil {
		return nil, errf("not_found", "%s is not in session %s", agent, sid)
	}
	return c, nil
}

// Drop closes the connection of an agent: for one that hangs or is dead, so that its name is
// free at once. An agent that is alive joins again in a second with the same name.
func (h *Hub) Drop(sid string, agent wire.Address) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, err := h.liveLocked(sid, agent)
	if err != nil {
		return err
	}
	c.close("revoked")
	return nil
}

// family is the name of an agent without the number that a second session of the same
// directory gets: dev-2 is of the family dev.
func family(agent string) string {
	if n := len(agent); n > 2 && agent[n-2] == '-' && agent[n-1] >= '2' && agent[n-1] <= '9' {
		return agent[:n-2]
	}
	return agent
}

// Only keeps one agent of its family on its machine (dev, dev-2, dev-3 ...) and takes the
// others out of the session. They stay out until Allow. It gives the agents it took out.
func (h *Hub) Only(sid string, agent wire.Address) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	keep, err := h.liveLocked(sid, agent)
	if err != nil {
		return nil, err
	}
	var gone []string
	for _, c := range h.inSessionLocked(sid) {
		if c == keep || c.me.Machine != agent.Machine || family(c.me.Agent) != family(agent.Agent) {
			continue
		}
		if h.out == nil {
			h.out = map[string]map[string]bool{}
		}
		if h.out[sid] == nil {
			h.out[sid] = map[string]bool{}
		}
		h.out[sid][c.instance] = true
		c.close("revoked")
		gone = append(gone, c.me.String())
	}
	sort.Strings(gone)
	return gone, nil
}

// Allow lets the agents that Only took out of a session join again.
func (h *Hub) Allow(sid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.out, sid)
}

// --- The watch feed ----------------------------------------------------------------------------

type feedItem struct {
	event string
	data  any
	id    string
}

type feed struct {
	name string
	out  chan feedItem
	once sync.Once
	done chan struct{}
}

func (f *feed) abort() { f.once.Do(func() { close(f.done) }) }

func (f *feed) push(it feedItem) {
	select {
	case f.out <- it:
	default:
		// A feed that does not keep up starts again: the client resumes by Last-Event-ID.
		f.abort()
	}
}

// The shapes of the feed's events, as packages/core/src/api.ts AdminEvent writes them.
type eventOut struct {
	Kind    string `json:"kind"`
	Seq     int64  `json:"seq"`
	Subject string `json:"subject"`
	Payload string `json:"payload"`
}

type sessionOut struct {
	Kind     string              `json:"kind"`
	Session  string              `json:"session"`
	Revision int64               `json:"revision"`
	Record   *wire.SessionRecord `json:"record"`
}

type presenceOut struct {
	Kind     string               `json:"kind"`
	Key      string               `json:"key"`
	Revision int64                `json:"revision"`
	Record   *wire.PresenceRecord `json:"record"`
}

type snapshotOut struct {
	Kind   string `json:"kind"`
	Bucket string `json:"bucket"`
}

// feedAll gives one event to every open feed. The caller holds the mutex.
func (h *Hub) feedAll(event string, data any, id string) {
	for f := range h.feeds {
		f.push(feedItem{event: event, data: data, id: id})
	}
}

func (h *Hub) feedSession(row store.SessionRow) {
	rec := row.Record
	h.feedAll("session", sessionOut{Kind: "session", Session: row.SID, Revision: row.Revision, Record: &rec}, "")
}

// AdminFeed sends the watch feed to sink until ctx ends or the token is revoked: the
// current sessions, then `snapshot sessions`; the live presence, then `snapshot presence`;
// every stored event from fromSeq; then every change as it happens.
func (h *Hub) AdminFeed(ctx context.Context, owner Owner, sink Sink, fromSeq int64) {
	f := &feed{name: owner.Name, out: make(chan feedItem, 1024), done: make(chan struct{})}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.feeds[f] = struct{}{}
	h.wg.Add(1)
	// The dump and the catch-up point come from the same critical section as the
	// registration: a later change reaches the channel with a higher revision or sequence.
	sessions, err1 := h.st.Sessions()
	end, err2 := h.st.LastSeq()
	var presence []feedItem
	for _, c := range h.conns {
		rec := c.presence()
		presence = append(presence, feedItem{event: "presence", data: presenceOut{Kind: "presence", Key: c.key, Revision: c.rev, Record: &rec}})
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.feeds, f)
		h.mu.Unlock()
		h.wg.Done()
	}()
	if err1 != nil || err2 != nil {
		return
	}
	write := func(it feedItem) bool {
		return sink.Write(it.event, it.data, it.id) == nil
	}
	for _, s := range sessions {
		rec := s.Record
		if !write(feedItem{event: "session", data: sessionOut{Kind: "session", Session: s.SID, Revision: s.Revision, Record: &rec}}) {
			return
		}
	}
	if !write(feedItem{event: "snapshot", data: snapshotOut{Kind: "snapshot", Bucket: "sessions"}}) {
		return
	}
	sort.Slice(presence, func(i, j int) bool {
		return presence[i].data.(presenceOut).Key < presence[j].data.(presenceOut).Key
	})
	for _, p := range presence {
		if !write(p) {
			return
		}
	}
	if !write(feedItem{event: "snapshot", data: snapshotOut{Kind: "snapshot", Bucket: "presence"}}) {
		return
	}
	if fromSeq <= end {
		rows, err := h.st.Rows(max(fromSeq, 1), end)
		if err != nil {
			return
		}
		for _, r := range rows {
			// A row of a kind that this version dropped (see wire.DecodeEvent) is not sent.
			if _, ok := wire.DecodeEvent(r.Subject, r.Payload, r.Seq); !ok {
				continue
			}
			if !write(feedItem{event: "event", data: eventOut{Kind: "event", Seq: r.Seq, Subject: r.Subject, Payload: string(r.Payload)}, id: strconv.FormatInt(r.Seq, 10)}) {
				return
			}
		}
	}
	ticker := time.NewTicker(h.opt.Ping)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.done:
			return
		case it := <-f.out:
			if !write(it) {
				return
			}
		case <-ticker.C:
			if sink.Ping() != nil {
				return
			}
			if ok, err := h.st.Joined(owner); err == nil && !ok {
				return
			}
		}
	}
}

// --- Internals ---------------------------------------------------------------------------------

func storeErr(err error) error {
	if err == nil {
		return nil
	}
	return errf("unavailable", "storage error: %v", err)
}

func (h *Hub) requireConnLocked(machine, sid, agent string) (*Conn, error) {
	c := h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: sid, Agent: wire.Address{Agent: agent, Machine: machine}})]
	if c == nil {
		return nil, errf("forbidden", "not in a session")
	}
	return c, nil
}

func (h *Hub) requireSessionLocked(sid string) error {
	_, ok, err := h.st.Session(sid)
	if err != nil {
		return storeErr(err)
	}
	if !ok {
		return errf("not_found", "no session %s", sid)
	}
	return nil
}

// ensureSessionLocked makes the session when it does not exist: the first join creates it.
func (h *Hub) ensureSessionLocked(sid string) error {
	_, ok, err := h.st.Session(sid)
	if err != nil || ok {
		return storeErr(err)
	}
	row, err := h.st.CreateSession(sid, h.now())
	if err != nil {
		return storeErr(err)
	}
	h.feedSession(row)
	return nil
}

func (h *Hub) inSessionLocked(sid string) []*Conn {
	var out []*Conn
	for _, c := range h.conns {
		if c.sid == sid {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// awayLocked gives the agents that were in sid and have no live connection now.
func (h *Hub) awayLocked(sid string) ([]store.KnownRow, error) {
	known, err := h.st.Known(sid)
	if err != nil {
		return nil, err
	}
	var out []store.KnownRow
	for _, k := range known {
		a, ok := wire.ParseAddress(k.Agent)
		if !ok {
			continue
		}
		if _, live := h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: sid, Agent: a})]; !live {
			out = append(out, k)
		}
	}
	return out, nil
}

// recipientLocked resolves a `send` target: all, or a peer that is or was in the session.
func (h *Hub) recipientLocked(sid, input string, me wire.Address) (string, error) {
	if input == wire.Broadcast {
		return input, nil
	}
	a, err := h.peerLocked(sid, input, me, false)
	if err != nil {
		return "", err
	}
	return a.String(), nil
}

// peerLocked turns a peer as a client writes it (`name` or `name@machine`) into an address,
// other than me. A bare name must match exactly one agent in the
// session now. Only when it matches none, an agent that left matches: the hub keeps the
// message for it. Thus an agent that left long ago cannot make a name ambiguous. With
// allowUnknown, a full address passes even if the hub never saw it (a wait or history filter).
// The error names only the agents in the session now.
func (h *Hub) peerLocked(sid, input string, me wire.Address, allowUnknown bool) (wire.Address, error) {
	var live []wire.Address
	for _, c := range h.inSessionLocked(sid) {
		live = append(live, c.me)
	}
	away, err := h.awayLocked(sid)
	if err != nil {
		return wire.Address{}, storeErr(err)
	}
	peers := slices.Clone(live)
	for _, k := range away {
		if a, ok := wire.ParseAddress(k.Agent); ok {
			peers = append(peers, a)
		}
	}
	notMe := func(p wire.Address) bool { return p != me }
	list := func() string {
		var parts []string
		for _, p := range live {
			if notMe(p) {
				parts = append(parts, p.String())
			}
		}
		if len(parts) == 0 {
			return "none"
		}
		return strings.Join(parts, ", ")
	}
	named := func(from []wire.Address) []wire.Address {
		var out []wire.Address
		for _, p := range from {
			if p.Agent == input && notMe(p) {
				out = append(out, p)
			}
		}
		return out
	}
	var matches []wire.Address
	if strings.Contains(input, "@") {
		full, ok := wire.ParseAddress(input)
		if !ok {
			return wire.Address{}, errf("invalid", "bad peer %s", input)
		}
		matches = []wire.Address{full}
	} else if matches = named(live); len(matches) == 0 {
		matches = named(peers[len(live):])
	}
	// Yourself and an ambiguous name conflict with the session state (409), not with the
	// format.
	self := input == me.Agent
	if len(matches) > 0 {
		self = matches[0] == me
	}
	if self {
		return wire.Address{}, errf("conflict", "cannot address yourself")
	}
	if len(matches) > 1 {
		var names []string
		for _, m := range matches {
			names = append(names, m.String())
		}
		return wire.Address{}, errf("ambiguous", "%q matches %s", input, strings.Join(names, ", "))
	}
	if len(matches) == 0 || (!slices.Contains(peers, matches[0]) && !allowUnknown) {
		return wire.Address{}, errf("not_found", "no peer %s in this session; peers: %s", input, list())
	}
	return matches[0], nil
}

// --- What may interrupt a lead -----------------------------------------------------------------
//
// The messages of the workers must not interrupt a lead: with many workers it then does no
// work of its own. But an idle lead does not poll, so a stuck or finished team must wake it.
// So a message of a worker is quiet, and two notices tell the lead about its workers. The
// client of the lead adds one exception: the answer to a question of the lead (ask).

// quietLocked reports whether the message e must not interrupt c: c is a lead, and the sender
// is not a lead that is in the session.
func (h *Hub) quietLocked(c *Conn, e *wire.Event) bool {
	if !c.lead || e.Kind != wire.EventMsg {
		return false
	}
	from, ok := wire.ParseAddress(e.From)
	if !ok {
		return true
	}
	sender := h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: c.sid, Agent: from})]
	return sender == nil || !sender.lead
}

// busy reports whether a worker in this state still has work that is not done.
func busy(state string) bool { return state == "working" || state == "blocked" }

// anyBusyLocked reports whether a worker in sid is busy.
func (h *Hub) anyBusyLocked(sid string) bool {
	for _, c := range h.conns {
		if c.sid == sid && !c.lead && busy(c.state) {
			return true
		}
	}
	return false
}

// tellLeadsLocked sends the leads of the session a notice when the change of worker w from
// state before to state after is news. After is "" when w left. A worker that never said
// working and is done now is news too.
func (h *Hub) tellLeadsLocked(w *Conn, before, after, at string, seq int64) {
	if w.lead {
		return
	}
	n := Notice{Peer: w.me.String(), At: at}
	switch {
	case after == "blocked" && before != "blocked":
		n.Kind, n.Note = "blocked", w.note
	case !busy(after) && (busy(before) || (after == "done" && before != "done")) && !h.anyBusyLocked(w.sid):
		n.Kind = "all_done"
	default:
		return
	}
	for _, c := range h.conns {
		if c.sid == w.sid && c.lead {
			c.push(item{notice: &n, id: seq})
		}
	}
}

// missedNotices gives the notices about the workers that changed while the lead c was away,
// if they are still true. A worker that was busy when it left in that time counts as busy: it
// can be on its way back, as after a restart of the hub.
func (h *Hub) missedNotices(c *Conn, j *Joined) ([]item, error) {
	events, err := h.st.Events(c.sid, j.StartSeq, j.CatchUpUntil, wire.EventActivity)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	rows, err := h.st.Known(c.sid)
	if err != nil {
		return nil, err
	}
	known := map[string]string{}
	for _, k := range rows {
		known[k.Agent] = k.State
	}
	var changed []string
	for _, e := range events {
		if a := e.Activity; a != nil && (a.Kind == "state" || a.Kind == "left") && !slices.Contains(changed, e.From) {
			changed = append(changed, e.From)
		}
	}
	var out []item
	stillBusy, done := h.anyBusyLocked(c.sid), ""
	for _, name := range changed {
		a, ok := wire.ParseAddress(name)
		if !ok || a == c.me {
			continue
		}
		state := known[name]
		w := h.conns[wire.BuildPresenceKey(wire.PresenceKey{SID: c.sid, Agent: a})]
		if w != nil {
			if w.lead {
				continue
			}
			state = w.state
		}
		switch {
		case state == "blocked" && w != nil:
			out = append(out, item{notice: &Notice{Kind: "blocked", Peer: name, At: h.now(), Note: w.note}, id: j.CatchUpUntil})
		case busy(state):
			stillBusy = true
		case state == "done":
			done = name
		}
	}
	if done != "" && !stillBusy {
		out = append(out, item{notice: &Notice{Kind: "all_done", Peer: done, At: h.now()}, id: j.CatchUpUntil})
	}
	return out, nil
}

// --- Delivery rules (packages/core/src/deliver.ts) ---------------------------------------------

// deliveryFor says what the hub pushes to me for one event: "message" for a message from
// someone else to all or to me; "notice" for a peer's leave; "board" for a board that a peer
// wrote; "" for nothing.
func deliveryFor(e *wire.Event, me string) string {
	switch e.Kind {
	case wire.EventMsg:
		if e.From != me && (e.To == wire.Broadcast || e.To == me) {
			return "message"
		}
	case wire.EventActivity:
		if e.Activity != nil && e.Activity.Kind == "left" && e.From != me {
			return "notice"
		}
	case wire.EventBoard:
		if e.From != me {
			return "board"
		}
	}
	return ""
}

// isVisible reports whether me may see this message in history: sent to all, to me, or by me.
func isVisible(e *wire.Event, me string) bool {
	return e.Kind == wire.EventMsg && (e.To == wire.Broadcast || e.To == me || e.From == me)
}

// between reports a message between me and one peer: from the peer to me or to all, or from
// me to the peer.
func between(e *wire.Event, me, peer string) bool {
	return (e.From == peer && (e.To == wire.Broadcast || e.To == me)) || (e.From == me && e.To == peer)
}

func toMessage(e *wire.Event) Message {
	return Message{ID: strconv.FormatInt(e.Seq, 10), From: e.From, To: e.To, Text: e.Text, ReplyTo: e.ReplyTo, SentAt: e.SentAt}
}

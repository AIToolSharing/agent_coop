// Package web serves the sessions to a browser on this machine: the page that `coop tui
// --link` gives. The server keeps the model that the feed fills. It sends the model to the
// page as a stream of frames: the first frame of a connection holds the whole timeline, and
// each later frame holds only the new items. The page only shows: the server sends nothing to
// the hub.
package web

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/model"
	"github.com/AIToolSharing/agent_coop/internal/tui/view"
	"github.com/AIToolSharing/agent_coop/internal/wire"
)

//go:embed static
var static embed.FS

// pause is the time between two frames of one connection, so that a burst of updates becomes
// one frame.
const pause = 100 * time.Millisecond

// Server holds the model and serves the page.
type Server struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Beat is the longest time between two frames of a connection. A frame with no change
	// keeps the connection open and moves the rate of the messages. Zero means 10 s.
	Beat time.Duration

	mu      sync.Mutex
	store   *model.Store
	changed chan struct{} // closed, and made again, at each update
}

// New makes a server over store. The server owns the store from now on: only Apply writes it.
func New(store *model.Store) *Server {
	return &Server{store: store, changed: make(chan struct{})}
}

// Apply takes facts of the feed in and wakes each connection.
func (s *Server) Apply(updates ...model.Update) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range updates {
		s.store.Apply(u)
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// Run applies the updates of the feed until the channel closes.
func (s *Server) Run(updates <-chan model.Update) {
	for u := range updates {
		s.Apply(u)
	}
}

// Frame is one message of the stream to the page.
type Frame struct {
	Link     model.Link   `json:"link"`
	Sessions []SessionRow `json:"sessions"`
	// Session is the session that the connection shows, or model.AllSessions.
	Session string  `json:"session"`
	Agents  []Agent `json:"agents"`
	// Asks are the open asks, oldest first. The id of an ask is the id of its question.
	Asks  []Ask  `json:"asks"`
	Board *Board `json:"board"`
	// Reset says that Items is the whole timeline: the page drops the items that it has.
	// Without it, Items are the items after the ones of the frames before.
	Reset bool   `json:"reset"`
	Items []Item `json:"items"`
}

// SessionRow is one session of the list. The first row has the id model.AllSessions.
type SessionRow struct {
	SID       string `json:"sid"`
	Online    int    `json:"online"`
	OpenAsks  int    `json:"open_asks"`
	PerMinute int    `json:"per_minute"`
}

type Waiting struct {
	On      string `json:"on,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
	Since   string `json:"since"`
}

type Left struct {
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// Agent is one agent of the shown session, in the order of first appearance.
type Agent struct {
	Address string `json:"address"`
	SID     string `json:"sid"`
	Host    string `json:"host"`
	Cwd     string `json:"cwd"`
	Client  string `json:"client"`
	Online  bool   `json:"online"`
	// Lead is true for an agent that is in the session as a lead.
	Lead       bool     `json:"lead"`
	State      string   `json:"state"`
	StateSince string   `json:"state_since"`
	Note       string   `json:"note"`
	Waiting    *Waiting `json:"waiting"`
	Sent       int      `json:"sent"`
	JoinedAt   string   `json:"joined_at"`
	Left       *Left    `json:"left"`
}

type Ask struct {
	ID    string `json:"id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Since string `json:"since"`
}

type Board struct {
	Rev  int64  `json:"rev"`
	Lead string `json:"lead"`
	At   string `json:"at"`
	Text string `json:"text"`
}

// Item is one entry of the timeline: a message or a system line.
type Item struct {
	Seq int64  `json:"seq"`
	At  string `json:"at"`
	SID string `json:"sid"`
	Msg *Msg   `json:"msg,omitempty"`
	Sys *Sys   `json:"sys,omitempty"`
}

type Msg struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	To      string `json:"to"`
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"`
}

type Sys struct {
	Who   string `json:"who"`
	Text  string `json:"text"`
	Board bool   `json:"board,omitempty"`
}

// Cursor is the place of one connection in the timeline of the session SID.
type Cursor struct {
	SID string

	view     *model.Session
	n        int
	reshaped int
}

// Frame gives the next frame for c: the state now, and the items that c did not get yet.
func (s *Server) Frame(c *Cursor) Frame {
	f, _ := s.frame(c)
	return f
}

// frame gives the next frame, and the channel that closes at the first update after it.
func (s *Server) frame(c *Cursor) (Frame, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	v := s.store.View(c.SID)
	f := Frame{
		Link:     s.store.Link,
		Sessions: []SessionRow{},
		Session:  c.SID,
		Agents:   []Agent{},
		Asks:     []Ask{},
		Items:    []Item{},
	}
	for _, sum := range view.Summaries(s.store, now) {
		f.Sessions = append(f.Sessions, SessionRow{SID: sum.SID, Online: sum.Online, OpenAsks: sum.OpenAsks, PerMinute: sum.PerMinute})
	}
	for _, a := range v.AgentList() {
		out := Agent{
			Address: a.Address, SID: a.SID, Host: a.Host, Cwd: a.Cwd, Client: a.Client, Online: a.Online, Lead: a.Lead,
			State: a.State, StateSince: a.StateSince, Note: a.Note, Sent: a.Sent, JoinedAt: a.JoinedAt,
		}
		if w := a.Waiting; w != nil {
			out.Waiting = &Waiting{On: w.On, ReplyTo: w.ReplyTo, Since: w.Since}
		}
		if l := a.Left; l != nil {
			out.Left = &Left{Reason: l.Reason, At: l.At}
		}
		f.Agents = append(f.Agents, out)
	}
	for _, q := range v.OpenAsks() {
		f.Asks = append(f.Asks, Ask{ID: q.ID, From: q.From, To: q.To, Since: q.Since})
	}
	if b := v.Board; b != nil {
		f.Board = &Board{Rev: b.Rev, Lead: b.Lead, At: b.At, Text: b.Text}
	}
	// The store makes a new view when it deletes a session. The model counts each item that
	// goes in before the end of the timeline. In these cases the items that the page has are
	// not the start of the timeline: the page starts over.
	if c.view != v || c.reshaped != v.Reshaped || c.n > len(v.Timeline) {
		c.view, c.reshaped, c.n = v, v.Reshaped, 0
		f.Reset = true
	}
	for _, it := range v.Timeline[c.n:] {
		out := Item{Seq: it.Seq, At: it.At, SID: it.SID}
		if m := it.Msg; m != nil {
			out.Msg = &Msg{ID: m.ID, From: m.From, To: m.To, Text: m.Text, ReplyTo: m.ReplyTo}
		} else {
			out.Sys = &Sys{Who: it.Sys.Who, Text: it.Sys.Text, Board: it.Sys.Board}
		}
		f.Items = append(f.Items, out)
	}
	c.n = len(v.Timeline)
	return f, s.changed
}

// Handler serves the page below /<key>/. The key is the secret of the link: a request without
// it gets 404, so that another user of this machine, or another site in the browser, cannot
// read the sessions.
func (s *Server) Handler(key string) http.Handler {
	files, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the directory is in the binary
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /feed", s.feed)
	mux.Handle("GET /", http.FileServerFS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, rest, found := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if !found || subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		// The page loads only its own files, and a text of an agent can never be a script.
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		// A new version of coop has a new page.
		h.Set("Cache-Control", "no-store")
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + rest
		r2.URL.RawPath = ""
		mux.ServeHTTP(w, r2)
	})
}

// feed streams frames (server-sent events) for the session of the query, until the page goes.
func (s *Server) feed(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("sid")
	if sid == "" {
		sid = model.AllSessions
	}
	if sid != model.AllSessions && !wire.IsToken(sid) {
		http.Error(w, "bad session name", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flush := http.NewResponseController(w).Flush
	beat := s.Beat
	if beat <= 0 {
		beat = 10 * time.Second
	}
	ticker := time.NewTicker(beat)
	defer ticker.Stop()
	c := &Cursor{SID: sid}
	for {
		f, changed := s.frame(c)
		data, err := json.Marshal(f)
		if err != nil {
			return
		}
		if _, err := w.Write(append(append([]byte("data: "), data...), '\n', '\n')); err != nil {
			return
		}
		if err := flush(); err != nil {
			return
		}
		select {
		case <-changed:
		case <-ticker.C:
		case <-r.Context().Done():
			return
		}
		select {
		case <-time.After(pause):
		case <-r.Context().Done():
			return
		}
	}
}

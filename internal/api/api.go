// Package api is the HTTP layer of the hub: the routes over internal/hub. The handlers check
// each request by hand (validate.go).
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/hub"
	"github.com/AIToolSharing/agent_coop/internal/wire"
)

// MaxBody is the largest request body: 32 KiB.
const MaxBody = 32 * 1024

// MaxBoardBody is the limit of the body of a board write. A board holds wire.MaxBoard
// characters, and JSON can write one character in up to 12 bytes.
const MaxBoardBody = 256 * 1024

// writeTimeout bounds one write to a stream. A client that does not read for this long is
// gone; the failed write ends its connection.
const writeTimeout = 10 * time.Second

// Server serves the API.
type Server struct {
	hub *hub.Hub
	log func(format string, args ...any)
	// routes by path pattern, in document order; each path has its methods.
	routes []*route
	// Version is the version of this hub, which whoami reports. Dist is the directory of the
	// release binaries that the hub gives to devices at /dl/; "" gives none. Set both before
	// the server starts.
	Version string
	Dist    string
}

type route struct {
	pattern  []string // path segments; "{sid}" is the session
	path     string
	handlers map[string]http.HandlerFunc // by method
	allow    string                      // the Allow header
}

// New makes the handler. log gets internal errors; nil discards them.
func New(h *hub.Hub, log func(format string, args ...any)) *Server {
	if log == nil {
		log = func(string, ...any) {}
	}
	s := &Server{hub: h, log: log}
	s.handle("POST", "/v1/join", s.join)
	s.add("GET", "/v1/whoami", s.whoami)
	s.add("GET", "/v1/sessions/{sid}/stream", s.stream)
	s.add("POST", "/v1/sessions/{sid}/messages", s.send)
	s.add("GET", "/v1/sessions/{sid}/messages", s.history)
	s.add("POST", "/v1/sessions/{sid}/activity", s.activity)
	s.add("GET", "/v1/sessions/{sid}/activity", s.team)
	s.add("GET", "/v1/sessions/{sid}", s.view)
	s.add("GET", "/v1/sessions/{sid}/board", s.board)
	s.addMax("PUT", "/v1/sessions/{sid}/board", MaxBoardBody, s.setBoard)
	s.add("GET", "/v1/admin/sessions", s.adminSessions)
	s.add("DELETE", "/v1/admin/sessions/{sid}", s.adminDelete)
	s.add("POST", "/v1/admin/sessions/{sid}/drop", s.adminDrop)
	s.add("POST", "/v1/admin/sessions/{sid}/only", s.adminOnly)
	s.add("POST", "/v1/admin/sessions/{sid}/allow", s.adminAllow)
	s.add("GET", "/v1/admin/stream", s.adminStream)
	return s
}

// add registers a route: a body limit, then the token.
func (s *Server) add(method, path string, h handler) { s.addMax(method, path, MaxBody, h) }

// addMax is add with another body limit than MaxBody.
func (s *Server) addMax(method, path string, limit int64, h handler) {
	s.handle(method, path, s.guard(limit, h))
}

// handle registers a route that checks the request itself.
func (s *Server) handle(method, path string, h http.HandlerFunc) {
	var r *route
	for _, x := range s.routes {
		if x.path == path {
			r = x
		}
	}
	if r == nil {
		r = &route{pattern: strings.Split(strings.TrimPrefix(path, "/"), "/"), path: path, handlers: map[string]http.HandlerFunc{}}
		s.routes = append(s.routes, r)
	}
	r.handlers[method] = h
	methods := make([]string, 0, len(r.handlers))
	for m := range r.handlers {
		methods = append(methods, m)
	}
	sort.Strings(methods)
	r.allow = strings.Join(methods, ", ")
}

// Routes gives every method and path pair the server handles, as "METHOD /path".
func (s *Server) Routes() []string {
	var out []string
	for _, r := range s.routes {
		for m := range r.handlers {
			out = append(out, m+" "+r.path)
		}
	}
	sort.Strings(out)
	return out
}

// ServeHTTP routes by hand: a known path with another method is 405 with Allow, and no path is
// ever cleaned or redirected.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.install(w, r) {
		return
	}
	segs := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for _, rt := range s.routes {
		sid, ok := match(rt.pattern, segs)
		if !ok {
			continue
		}
		h, ok := rt.handlers[r.Method]
		if !ok {
			w.Header().Set("Allow", rt.allow)
			writeError(w, 405, "invalid", "method not allowed")
			return
		}
		if sid != "" && !wire.IsToken(sid) {
			// The auth comes first, as in the TypeScript hub; a bad session name is 422 after it.
			if _, err := s.auth(r); err != nil {
				writeHubError(w, err)
				return
			}
			writeError(w, 422, "invalid", "sid: not a valid session name")
			return
		}
		r.SetPathValue("sid", sid)
		h(w, r)
		return
	}
	writeError(w, 404, "not_found", "no such route")
}

// match gives the session segment of a path that fits the pattern.
func match(pattern, segs []string) (sid string, ok bool) {
	if len(pattern) != len(segs) {
		return "", false
	}
	for i, p := range pattern {
		if p == "{sid}" {
			v, err := url.PathUnescape(segs[i])
			if err != nil || v == "" {
				return "", false
			}
			sid = v
			continue
		}
		if p != segs[i] {
			return "", false
		}
	}
	return sid, true
}

// --- Auth and plumbing -----------------------------------------------------------------------

// auth gives the machine of the request's token.
func (s *Server) auth(r *http.Request) (hub.Owner, error) {
	return s.hub.Auth(r.Header.Get("Authorization"), clientAddr(r))
}

// clientAddr gives the address that the limit of refused logins counts. Behind the proxy of
// this host it is X-Real-IP, which deploy/nginx-coop.conf sets. A connection from this host
// with no X-Real-IP gives "", which has no limit: `tailscale serve` brings every machine of
// the tailnet from one local address, and one bad token must not stop them all. One client
// can have each address of an IPv6 /64, so the network counts.
func clientAddr(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip, err := netip.ParseAddr(host)
	if err == nil && ip.IsLoopback() {
		ip, err = netip.ParseAddr(r.Header.Get("X-Real-IP"))
	}
	if err != nil {
		return ""
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

// join gives a new machine its token. The bearer token of the request is the code of an
// invite, and the body names the machine.
func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	b, ok := body(w, r)
	if !ok {
		return
	}
	var req struct {
		Machine string `json:"machine"`
	}
	if err := json.Unmarshal(b, &req); err != nil || !wire.IsToken(req.Machine) {
		writeError(w, 422, "invalid", "machine: not a valid machine name")
		return
	}
	token, err := s.hub.Redeem(r.Header.Get("Authorization"), clientAddr(r), req.Machine)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"token": token})
}

type handler func(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string)

func (s *Server) guard(limit int64, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			// Read a body of up to 1 MiB before the answer. A connection that closes with
			// unread data is reset, and a client on Windows then loses the 413 it has received.
			if r.ContentLength <= 1<<20 {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			writeError(w, 413, "too_large", "body too large")
			return
		}
		owner, err := s.auth(r)
		if err != nil {
			writeHubError(w, err)
			return
		}
		h(w, r, owner, r.PathValue("sid"))
	}
}

// body reads a request body of at most MaxBody bytes.
func body(w http.ResponseWriter, r *http.Request) ([]byte, bool) { return bodyMax(w, r, MaxBody) }

// bodyMax reads a request body of at most limit bytes.
func bodyMax(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, 413, "too_large", "body too large")
		} else {
			writeError(w, 422, "invalid", "unreadable body")
		}
		return nil, false
	}
	return b, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeError(w, 503, "unavailable", "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

// writeHubError answers with a hub error, a validation error, or 503.
func writeHubError(w http.ResponseWriter, err error) {
	var he *hub.Error
	var inv invalid
	switch {
	case errors.As(err, &he):
		writeError(w, he.Status(), he.Code, he.Message)
	case errors.As(err, &inv):
		writeError(w, 422, "invalid", inv.Error())
	default:
		writeError(w, 503, "unavailable", "internal error")
	}
}

// sink writes server-sent events to one response.
type sink struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func startStream(w http.ResponseWriter) *sink {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	s := &sink{w: w, rc: http.NewResponseController(w)}
	_ = s.rc.Flush()
	return s
}

func (s *sink) flush() error {
	// A deadline the writer cannot set (a recorder in a test) does not stop the stream.
	if err := s.rc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return s.rc.Flush()
}

func (s *sink) Write(event string, data any, id string) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "event: %s\n", event)
	if id != "" {
		fmt.Fprintf(&sb, "id: %s\n", id)
	}
	fmt.Fprintf(&sb, "data: %s\n\n", b)
	if _, err := io.WriteString(s.w, sb.String()); err != nil {
		return err
	}
	return s.flush()
}

func (s *sink) Ping() error {
	if _, err := io.WriteString(s.w, ": ping\n\n"); err != nil {
		return err
	}
	return s.flush()
}

// whoami gives the machine of the token and the version of the hub.
func (s *Server) whoami(w http.ResponseWriter, r *http.Request, owner hub.Owner, _ string) {
	if _, err := query(r.URL.Query()); err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"machine": owner.Name, "version": s.Version})
}

// --- Agent routes ----------------------------------------------------------------------------

func (s *Server) stream(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	q, err := parseStreamQuery(r.URL.Query())
	if err != nil {
		writeHubError(w, err)
		return
	}
	// The role is a header and not a query parameter: an older hub refuses a join with a
	// parameter that it does not know.
	q.Lead = r.Header.Get(wire.RoleHeader) == wire.RoleLead
	joined, err := s.hub.Join(owner, sid, q, r.Header.Get("Last-Event-ID"))
	if err != nil {
		writeHubError(w, err)
		return
	}
	s.hub.Run(r.Context(), joined, startStream(w))
}

func (s *Server) send(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	b, ok := body(w, r)
	if !ok {
		return
	}
	req, err := parseSend(b)
	if err != nil {
		writeHubError(w, err)
		return
	}
	res, err := s.hub.Send(owner.Name, sid, req)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	b, ok := body(w, r)
	if !ok {
		return
	}
	req, err := parseActivity(b)
	if err != nil {
		writeHubError(w, err)
		return
	}
	if err := s.hub.Activity(owner.Name, sid, req); err != nil {
		writeHubError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) team(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	q, err := parseHistoryQuery(r.URL.Query())
	if err != nil {
		writeHubError(w, err)
		return
	}
	v, err := s.hub.Team(owner.Name, sid, q)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

func (s *Server) view(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	agent, err := parseAgentQuery(r.URL.Query())
	if err != nil {
		writeHubError(w, err)
		return
	}
	v, err := s.hub.View(owner.Name, sid, agent)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, v)
}

func (s *Server) board(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	agent, err := parseAgentQuery(r.URL.Query())
	if err != nil {
		writeHubError(w, err)
		return
	}
	b, err := s.hub.Board(owner.Name, sid, agent)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, b)
}

func (s *Server) setBoard(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	raw, ok := bodyMax(w, r, MaxBoardBody)
	if !ok {
		return
	}
	req, err := parseBoard(raw)
	if err != nil {
		writeHubError(w, err)
		return
	}
	b, err := s.hub.SetBoard(owner.Name, sid, req)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, b)
}

func (s *Server) history(w http.ResponseWriter, r *http.Request, owner hub.Owner, sid string) {
	q, err := parseHistoryQuery(r.URL.Query())
	if err != nil {
		writeHubError(w, err)
		return
	}
	msgs, err := s.hub.History(owner.Name, sid, q)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"messages": msgs})
}

// --- Admin routes ----------------------------------------------------------------------------

func (s *Server) adminSessions(w http.ResponseWriter, r *http.Request, _ hub.Owner, _ string) {
	list, err := s.hub.ListSessions()
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"sessions": list})
}

func (s *Server) done(w http.ResponseWriter, err error) {
	if err != nil {
		writeHubError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) adminDelete(w http.ResponseWriter, _ *http.Request, owner hub.Owner, sid string) {
	if !owner.MayDelete {
		writeError(w, 403, "forbidden", owner.Name+" may not delete sessions: only a machine that joined with coop invite --delete may")
		return
	}
	s.done(w, s.hub.DeleteSession(sid))
}

func (s *Server) adminDrop(w http.ResponseWriter, r *http.Request, _ hub.Owner, sid string) {
	agent, err := parseAddressQuery(r.URL.Query())
	if err == nil {
		err = s.hub.Drop(sid, agent)
	}
	s.done(w, err)
}

func (s *Server) adminOnly(w http.ResponseWriter, r *http.Request, _ hub.Owner, sid string) {
	agent, err := parseAddressQuery(r.URL.Query())
	if err != nil {
		writeHubError(w, err)
		return
	}
	gone, err := s.hub.Only(sid, agent)
	if err != nil {
		writeHubError(w, err)
		return
	}
	if gone == nil {
		gone = []string{}
	}
	writeJSON(w, 200, map[string]any{"out": gone})
}

func (s *Server) adminAllow(w http.ResponseWriter, _ *http.Request, _ hub.Owner, sid string) {
	s.hub.Allow(sid)
	w.WriteHeader(204)
}

func (s *Server) adminStream(w http.ResponseWriter, r *http.Request, owner hub.Owner, _ string) {
	from := int64(1)
	if last := r.Header.Get("Last-Event-ID"); wire.IsID(last) {
		n, _ := strconv.ParseInt(last, 10, 64)
		from = n + 1
	}
	s.hub.AdminFeed(r.Context(), owner, startStream(w), from)
}

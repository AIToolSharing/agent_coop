package shim

// The client of the hub API: the REST calls, and the event stream with reconnect and resume.
// It ports packages/mcp/src/client.ts. An error that a call gives is an agentError: its text
// is fit for an agent and never names the service.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/wire"
)

// unreachable is the text for every failure that a retry can repair.
const unreachable = "message service unreachable (retrying)"

// agentError is an error whose text an agent may read.
type agentError string

func (e agentError) Error() string { return string(e) }

// hubError is the refusal of one call: the text for the agent, and the HTTP status.
type hubError struct {
	agentError
	status int
}

func (e hubError) Unwrap() error { return e.agentError }

// noBoard is the text for a session whose service has no board: a version before the board.
const noBoard = "this session has no board: its message service is older than this tool. Tell the user to upgrade it."

// noActivity is the text for a session whose service does not tell a lead about the others.
const noActivity = "this session has no activity view: its message service is older than this tool. Tell the user to upgrade it."

// Kinds of link: where the stream stands, for the status tool and for tool errors.
const (
	linkJoining = "joining"
	linkJoined  = "joined"
	linkRefused = "refused"
	// linkTaken: another session on this machine holds the agent's name.
	linkTaken = "taken"
	// linkDropped: the operator took this agent out of the session.
	linkDropped     = "dropped"
	linkUnreachable = "unreachable"
)

type link struct {
	kind string
	me   string // the agent's address, for joined and taken
}

// streamHandlers get what the stream gives. The stream loop calls them one at a time.
type streamHandlers struct {
	state   func(link)
	message func(message)
	notice  func(notice)
}

// joinInfo is the query of a join.
type joinInfo struct {
	agent         string // the name that the client tries now: as given, or numbered
	instance      string // random per shim process; a join with the same instance resumes
	host          string
	cwd           string
	clientName    string
	clientVersion string
	lead          bool // this agent is a lead
}

const (
	// maxNumbered is the last numbered name that the client tries when sessions on this
	// machine hold the name: <name>, <name>-2 ... <name>-maxNumbered.
	maxNumbered = 9
	// retryTaken is the wait before the next join when every numbered name is in use. The
	// hub drops a dead holder within about 25 s, so a restarted session gets a name soon.
	retryTaken = 10 * time.Second
	// maxBackoff limits the wait before the next join after a failure.
	maxBackoff = 30 * time.Second
	// defaultIdle is how long a stream may be silent. The hub pings every 15 s, so a stream
	// silent this long is dead.
	defaultIdle = 45 * time.Second
)

type hubClient struct {
	base, token, session string
	join                 joinInfo
	// name is the agent name as given. numbered is the number of the name that the client
	// tries: 1 for name, 2 for <name>-2, and so on; 0 for the name that the conversation had
	// before (newHubClient), which comes first.
	name     string
	numbered int
	// httpc nil means http.DefaultClient.
	httpc *http.Client
	// idle is how long the stream may be silent before the client opens it again.
	idle time.Duration
	// sleep waits for d. It gives false when ctx ended first.
	sleep func(ctx context.Context, d time.Duration) bool
}

// newHubClient makes the client. first is the name that this conversation had before, or "":
// the client asks for it before the name and its numbers.
func newHubClient(base, token, session string, join joinInfo, first string) *hubClient {
	c := &hubClient{base: base, token: token, session: session, join: join, name: join.agent, numbered: 1, idle: defaultIdle, sleep: sleep}
	if first != "" && first != c.name {
		c.join.agent, c.numbered = first, 0
	}
	return c
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// agent gives the agent name that the stream holds.
func (c *hubClient) agent() string { return c.join.agent }

func (c *hubClient) http() *http.Client {
	if c.httpc != nil {
		return c.httpc
	}
	return http.DefaultClient
}

func (c *hubClient) path(p string) string {
	return c.base + "/v1/sessions/" + url.PathEscape(c.session) + p
}

// run holds the stream open until ctx ends or the token is refused.
func (c *hubClient) run(ctx context.Context, h streamHandlers) {
	lastID := ""
	backoff := time.Second
	failed := func() bool {
		h.state(link{kind: linkUnreachable})
		ok := c.sleep(ctx, backoff)
		backoff = min(backoff*2, maxBackoff)
		return ok
	}
	for ctx.Err() == nil {
		// The watchdog: no bytes for idle (a lost connection shows no error) ends the request.
		reqCtx, cancel := context.WithCancel(ctx)
		watchdog := time.AfterFunc(c.idle, cancel)
		res, err := c.openStream(reqCtx, lastID)
		if err != nil {
			watchdog.Stop()
			cancel()
			if ctx.Err() != nil || !failed() {
				return
			}
			continue
		}
		if res.StatusCode < 200 || res.StatusCode > 299 {
			_ = readError(res)
			watchdog.Stop()
			cancel()
			switch {
			case res.StatusCode == 409 && lastID == "" && c.numbered < maxNumbered:
				// Another session on this machine holds the name. It keeps its place; this
				// one takes the next numbered name at once. After a resume (lastID set) a
				// 409 is not a taken name, and the name stays.
				c.numbered++
				c.join.agent = c.name
				if c.numbered > 1 {
					c.join.agent = fmt.Sprintf("%s-%d", c.name, c.numbered)
				}
			case res.StatusCode == 409:
				// Every numbered name is in use. This one says why it is out and joins when
				// a name is free.
				h.state(link{kind: linkTaken, me: c.name})
				if !c.sleep(ctx, retryTaken) {
					return
				}
			case res.StatusCode == 410:
				// The operator took this agent out. It joins when the operator allows it.
				h.state(link{kind: linkDropped, me: c.agent()})
				if !c.sleep(ctx, retryTaken) {
					return
				}
			case res.StatusCode == 401 || res.StatusCode == 403:
				// No valid token, or a token of a role that this version dropped.
				h.state(link{kind: linkRefused})
				return
			default:
				if !failed() {
					return
				}
			}
			continue
		}
		backoff = time.Second
		c.readStream(res.Body, watchdog, h, &lastID)
		_ = res.Body.Close()
		watchdog.Stop()
		cancel()
		if ctx.Err() != nil {
			return
		}
		h.state(link{kind: linkUnreachable})
		if !c.sleep(ctx, time.Second) {
			return
		}
	}
}

func (c *hubClient) openStream(ctx context.Context, lastID string) (*http.Response, error) {
	q := url.Values{
		"agent":          {c.agent()},
		"instance":       {c.join.instance},
		"host":           {c.join.host},
		"cwd":            {c.join.cwd},
		"client_name":    {c.join.clientName},
		"client_version": {c.join.clientVersion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.path("/stream")+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "text/event-stream")
	if c.join.lead {
		req.Header.Set(wire.RoleHeader, wire.RoleLead)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	return c.http().Do(req)
}

// readStream gives the stream's events to h until the body ends. Each line resets the
// watchdog.
func (c *hubClient) readStream(body io.Reader, watchdog *time.Timer, h streamHandlers, lastID *string) {
	rd := bufio.NewReader(body)
	var event, id string
	var data []string
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		watchdog.Reset(c.idle)
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if len(data) > 0 {
				dispatch(event, id, strings.Join(data, "\n"), h, lastID)
			}
			event, id, data = "", "", nil
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // a comment, such as the hub's ping
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			data = append(data, value)
		case "id":
			id = value
		}
	}
}

// dispatch gives one event to h. An event that fails its check is dropped.
func dispatch(event, id, data string, h streamHandlers, lastID *string) {
	switch event {
	case "joined":
		if j, ok := decode[joinedEvent]([]byte(data)); ok {
			h.state(link{kind: linkJoined, me: j.Me})
		}
	case "message":
		if m, ok := decode[message]([]byte(data)); ok {
			*lastID = m.ID
			h.message(m)
		}
	case "notice":
		if n, ok := decode[notice]([]byte(data)); ok {
			if id != "" {
				*lastID = id
			}
			h.notice(n)
		}
	}
}

// readError reads the error body of res and closes it. It gives nil when the body is not an
// error body.
func readError(res *http.Response) *errorBody {
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return nil
	}
	e, ok := decode[errorBody](b)
	if !ok {
		return nil
	}
	return &e
}

// errorText is the agent's text for an error response. The hub's own messages are already
// written for agents, except for 401 and failures of the service.
func errorText(status int, e *errorBody) string {
	switch {
	case status == 401:
		return "not in a session: this machine is not allowed to join"
	case status == 429:
		return "too many requests; wait a moment and try again"
	case status >= 500 || e == nil:
		return unreachable
	}
	return e.Message
}

func (c *hubClient) send(ctx context.Context, to, text, replyTo string) (sendResponse, error) {
	body := sendRequest{Agent: c.agent(), To: to, Text: text, ReplyTo: replyTo}
	return call[sendResponse](ctx, c, http.MethodPost, "/messages", body)
}

// activity reports a.Kind for the agent that the stream holds.
func (c *hubClient) activity(ctx context.Context, a activity) error {
	a.Agent = c.agent()
	res, err := c.request(ctx, http.MethodPost, "/activity", a)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

func (c *hubClient) view(ctx context.Context) (sessionView, error) {
	return call[sessionView](ctx, c, http.MethodGet, "?agent="+url.QueryEscape(c.agent()), nil)
}

// boardErr gives the error of a board call. A service that has no board answers not found; a
// service that has it never does.
func boardErr(err error) error {
	var he hubError
	if errors.As(err, &he) && he.status == http.StatusNotFound {
		return agentError(noBoard)
	}
	return err
}

func (c *hubClient) board(ctx context.Context) (board, error) {
	b, err := call[board](ctx, c, http.MethodGet, "/board?agent="+url.QueryEscape(c.agent()), nil)
	return b, boardErr(err)
}

// setBoard writes the board. rev is the revision that the agent read.
func (c *hubClient) setBoard(ctx context.Context, text string, rev int64) (board, error) {
	b, err := call[board](ctx, c, http.MethodPut, "/board", boardRequest{Agent: c.agent(), Text: text, Rev: rev})
	return b, boardErr(err)
}

// history gives the messages that the agent can see, oldest first; withPeer "" means all.
func (c *hubClient) history(ctx context.Context, withPeer string, limit int) (historyResponse, error) {
	return call[historyResponse](ctx, c, http.MethodGet, "/messages?"+c.historyQuery(withPeer, limit), nil)
}

func (c *hubClient) historyQuery(withPeer string, limit int) string {
	q := url.Values{"agent": {c.agent()}, "limit": {strconv.Itoa(limit)}}
	if withPeer != "" {
		q.Set("with", withPeer)
	}
	return q.Encode()
}

// team gives a lead the state of the other agents and the messages between them. An older
// service knows the path only for reports, so it refuses the method.
func (c *hubClient) team(ctx context.Context, withPeer string, limit int) (teamResponse, error) {
	r, err := call[teamResponse](ctx, c, http.MethodGet, "/activity?"+c.historyQuery(withPeer, limit), nil)
	var he hubError
	if errors.As(err, &he) && he.status == http.StatusMethodNotAllowed {
		return r, agentError(noActivity)
	}
	return r, err
}

func call[T interface{ valid() bool }](ctx context.Context, c *hubClient, method, p string, body any) (T, error) {
	var zero T
	res, err := c.request(ctx, method, p, body)
	if err != nil {
		return zero, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return zero, agentError(unreachable)
	}
	v, ok := decode[T](b)
	if !ok {
		return zero, agentError(unreachable)
	}
	return v, nil
}

// request sends one call. A failure gives an agentError.
func (c *hubClient) request(ctx context.Context, method, p string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.path(p), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http().Do(req)
	if err != nil {
		return nil, agentError(unreachable)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, hubError{agentError(errorText(res.StatusCode, readError(res))), res.StatusCode}
	}
	return res, nil
}

package web_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/AIToolSharing/agent_coop/internal/model"
	"github.com/AIToolSharing/agent_coop/internal/model/modeltest"
	"github.com/AIToolSharing/agent_coop/internal/web"
	"github.com/AIToolSharing/agent_coop/internal/wire"
)

// board is a write of the board by Alice, after each event of the fixture.
func board() model.Update {
	return model.Update{Event: &wire.Event{Kind: wire.EventBoard, Seq: 100, SID: modeltest.SID, From: modeltest.Alice.String(), Text: "1. ship\n2. rest", SentAt: modeltest.At(80)}}
}

func server(updates ...model.Update) *web.Server {
	s := web.New(model.New())
	s.Now = func() time.Time { return modeltest.Now }
	s.Apply(updates...)
	return s
}

func TestTheFirstFrameHoldsTheSession(t *testing.T) {
	s := server(append(modeltest.Fixture(), board())...)
	f := s.Frame(&web.Cursor{SID: modeltest.SID})
	if !f.Reset || f.Session != modeltest.SID {
		t.Fatalf("reset %v, session %q", f.Reset, f.Session)
	}
	want := []web.SessionRow{{SID: model.AllSessions, Online: 3, OpenAsks: 1}, {SID: modeltest.SID, Online: 3, OpenAsks: 1}, {SID: "docs"}}
	if !reflect.DeepEqual(f.Sessions, want) {
		t.Fatalf("sessions %+v", f.Sessions)
	}
	if len(f.Agents) != 3 || f.Agents[0].Address != "alice@mac-1" || !f.Agents[0].Online || f.Agents[0].State != "working" || f.Agents[0].Note != "parser" {
		t.Fatalf("agents %+v", f.Agents)
	}
	carol := f.Agents[2]
	if carol.Waiting == nil || carol.Waiting.On != "bob@vps-2" || carol.Host != "mac-3" || carol.Sent != 3 {
		t.Fatalf("carol %+v", carol)
	}
	if len(f.Asks) != 1 || f.Asks[0].From != "carol@mac-3" || f.Asks[0].To != "bob@vps-2" {
		t.Fatalf("asks %+v", f.Asks)
	}
	if f.Board == nil || f.Board.Rev != 100 || f.Board.Lead != "alice@mac-1" || f.Board.Text != "1. ship\n2. rest" {
		t.Fatalf("board %+v", f.Board)
	}
	var msgs, sys int
	for _, it := range f.Items {
		if (it.Msg == nil) == (it.Sys == nil) {
			t.Fatalf("item %+v is not one of a message and a system line", it)
		}
		if it.Msg != nil {
			msgs++
		} else {
			sys++
		}
	}
	last := f.Items[len(f.Items)-1]
	if msgs != 7 || sys != 9 || last.Sys == nil || !last.Sys.Board || last.Seq != 100 {
		t.Fatalf("%d messages, %d system lines, last %+v", msgs, sys, last)
	}
	answer := f.Items[7].Msg
	if answer == nil || answer.ReplyTo != "5" || answer.Text != "{ id: number, name: string, email: string }" {
		t.Fatalf("the answer of bob: %+v", f.Items[7])
	}
	// The view of every session has no board, and a frame with nothing new has no items.
	c := &web.Cursor{SID: model.AllSessions}
	if all := s.Frame(c); all.Board != nil || len(all.Items) != len(f.Items) {
		t.Fatalf("all: board %+v, %d items", all.Board, len(all.Items))
	}
	if again := s.Frame(c); again.Reset || len(again.Items) != 0 {
		t.Fatalf("the second frame: %+v", again)
	}
}

// A page that applies each frame has the timeline that a new page gets in one frame: in each
// order of the facts, with a deleted session, and wherever the frames fall.
func TestTheFramesOfAConnectionGiveTheTimeline(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		updates := append(modeltest.Fixture(), board())
		gone := model.Update{Session: &wire.SessionUpdate{SID: modeltest.SID}}
		updates = rapid.Permutation(append(updates, gone)).Draw(t, "updates")
		sid := rapid.SampledFrom([]string{modeltest.SID, model.AllSessions}).Draw(t, "sid")
		s := server()
		c := &web.Cursor{SID: sid}
		page := []web.Item{}
		take := func() {
			f := s.Frame(c)
			if f.Reset {
				page = []web.Item{}
			}
			page = append(page, f.Items...)
		}
		for _, u := range updates {
			s.Apply(u)
			if rapid.Bool().Draw(t, "frame") {
				take()
			}
		}
		take()
		if fresh := s.Frame(&web.Cursor{SID: sid}); !reflect.DeepEqual(page, fresh.Items) {
			t.Fatalf("the page has\n%s\na new page gets\n%s", seqs(page), seqs(fresh.Items))
		}
	})
}

// The hub deletes a session, and agents write to a session of that name again. The page that
// had the old items must not keep them, also when the new timeline is as long as the old one.
func TestADeletedSessionStartsThePageOver(t *testing.T) {
	msg := func(seq int64) model.Update {
		return model.Update{Event: &wire.Event{Kind: wire.EventMsg, Seq: seq, SID: modeltest.SID, From: modeltest.Alice.String(), To: "all", Text: "hello", SentAt: modeltest.At(float64(seq))}}
	}
	session := func(rec *wire.SessionRecord) model.Update {
		return model.Update{Session: &wire.SessionUpdate{SID: modeltest.SID, Record: rec}}
	}
	for _, sid := range []string{modeltest.SID, model.AllSessions} {
		s := server(session(&wire.SessionRecord{CreatedAt: modeltest.At(0)}), msg(1), msg(2))
		c := &web.Cursor{SID: sid}
		if f := s.Frame(c); len(f.Items) != 2 {
			t.Fatalf("%s: %d items", sid, len(f.Items))
		}
		s.Apply(session(nil), session(&wire.SessionRecord{CreatedAt: modeltest.At(3)}), msg(3), msg(4))
		f := s.Frame(c)
		if !f.Reset || len(f.Items) != 2 || f.Items[0].Seq != 3 || f.Items[1].Seq != 4 {
			t.Fatalf("%s: after the deletion: reset %v, items %s", sid, f.Reset, seqs(f.Items))
		}
	}
}

// A session can have several leads. The frame marks each agent that joined as a lead, and no
// agent that left.
func TestTheFrameMarksEachLead(t *testing.T) {
	rec := func(a wire.Address, role string) model.Update {
		return model.Update{Presence: &wire.PresenceUpdate{
			Key:    wire.BuildPresenceKey(wire.PresenceKey{SID: modeltest.SID, Agent: a}),
			Record: &wire.PresenceRecord{Host: a.Machine, Cwd: "/src", State: "idle", JoinedAt: modeltest.At(0), Role: role},
		}}
	}
	s := server(modeltest.Fixture()...)
	s.Apply(rec(modeltest.Alice, wire.RoleLead), rec(modeltest.Carol, wire.RoleLead))
	leads := func() string {
		var out []string
		for _, a := range s.Frame(&web.Cursor{SID: modeltest.SID}).Agents {
			if a.Lead {
				out = append(out, a.Address)
			}
		}
		return strings.Join(out, " ")
	}
	if got := leads(); got != "alice@mac-1 carol@mac-3" {
		t.Fatalf("leads %q", got)
	}
	s.Apply(model.Update{Presence: &wire.PresenceUpdate{Key: wire.BuildPresenceKey(wire.PresenceKey{SID: modeltest.SID, Agent: modeltest.Carol})}})
	if got := leads(); got != "alice@mac-1" {
		t.Fatalf("after carol left: leads %q", got)
	}
}

func seqs(items []web.Item) string {
	b, _ := json.Marshal(items)
	return string(b)
}

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func TestThePageNeedsTheKeyOfTheLink(t *testing.T) {
	srv := httptest.NewServer(server(modeltest.Fixture()...).Handler("s3cret"))
	defer srv.Close()
	for _, path := range []string{"/", "/app.js", "/feed", "/wrong/", "/wrong/feed", "/s3cret", "/s3cre/t/", "/s3cretx/"} {
		if res, body := get(t, srv.URL+path); res.StatusCode != 404 || strings.Contains(body, "coop") {
			t.Fatalf("GET %s without the key: %d %q", path, res.StatusCode, body)
		}
	}
	res, body := get(t, srv.URL+"/s3cret/")
	if res.StatusCode != 200 || !strings.Contains(body, "<title>coop</title>") {
		t.Fatalf("the page: %d %q", res.StatusCode, body)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'self'") {
		t.Fatalf("Content-Security-Policy %q", csp)
	}
	// The page names its files without a directory, so that they are below the key.
	for _, name := range []string{"app.js", "style.css"} {
		if !strings.Contains(body, `"`+name+`"`) {
			t.Fatalf("the page does not load %s", name)
		}
		if res, _ := get(t, srv.URL+"/s3cret/"+name); res.StatusCode != 200 {
			t.Fatalf("GET %s: %d", name, res.StatusCode)
		}
	}
	if res, _ := get(t, srv.URL+"/s3cret/feed?sid=No+Such"); res.StatusCode != 400 {
		t.Fatalf("a bad session name: %d", res.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/s3cret/feed", nil)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 405 {
		t.Fatalf("POST: %v %v", res, err)
	}
}

func TestTheFeedStreamsTheNewItems(t *testing.T) {
	s := server(modeltest.Fixture()...)
	srv := httptest.NewServer(s.Handler("k"))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/k/feed?sid="+modeltest.SID, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type %q", ct)
	}
	rd := bufio.NewReader(res.Body)
	next := func() web.Frame {
		t.Helper()
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var f web.Frame
			if err := json.Unmarshal([]byte(data), &f); err != nil {
				t.Fatalf("%v in %q", err, data)
			}
			return f
		}
	}
	if f := next(); !f.Reset || len(f.Items) != 15 || f.Link != model.LinkConnecting {
		t.Fatalf("the first frame: reset %v, %d items, link %q", f.Reset, len(f.Items), f.Link)
	}
	s.Apply(model.Update{Link: model.LinkLive}, board())
	f := next()
	if f.Reset || len(f.Items) != 1 || f.Items[0].Sys == nil || !f.Items[0].Sys.Board || f.Link != model.LinkLive || f.Board == nil {
		t.Fatalf("the second frame: %+v", f)
	}
}

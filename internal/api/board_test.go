package api_test

// The board: the plan of a session. It has one writer, the lead.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	coopapi "github.com/AIToolSharing/agent_coop/internal/api"
	"github.com/AIToolSharing/agent_coop/internal/wire"
	"pgregory.net/rapid"
)

// boardView is the body of a board read and of a board write. Rev 0 means no board.
type boardView struct {
	Rev  int64  `json:"rev"`
	Lead string `json:"lead"`
	At   string `json:"at"`
	Text string `json:"text"`
}

func (b *boardView) UnmarshalJSON(raw []byte) error {
	type plain boardView
	if err := strictDecode(raw, (*plain)(b), "rev", "lead", "at", "text"); err != nil {
		return err
	}
	if b.Rev == 0 {
		return checkRules(rule{b.Lead == "" && b.At == "" && b.Text == "", "rev"})
	}
	return checkRules(
		rule{b.Rev >= 1, "rev"},
		rule{isAddress(b.Lead), "lead"},
		rule{wire.IsTime(b.At), "at"},
		rule{wire.IsBoardText(b.Text), "text"},
	)
}

func (a api) board(sid, agent string) (int, []byte) {
	return a.req(http.MethodGet, "/v1/sessions/"+sid+"/board?agent="+agent, nil)
}

func (a api) setBoard(sid, agent, text string, rev int64) (int, []byte) {
	return a.req(http.MethodPut, "/v1/sessions/"+sid+"/board", map[string]any{"agent": agent, "text": text, "rev": rev})
}

// gone waits until the hub has no presence record of key: the agent left.
func (h *harness) gone(key string) bool {
	for end := time.Now().Add(defaultWait); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if _, ok := h.presence(key); !ok {
			return true
		}
	}
	return false
}

// The rule of the board, against a model: a write is accepted if and only if the sender is in
// the session, no other agent that is in the session is the lead, and the revision is the
// current one. The board is the last accepted text, and the lead is its sender.
func TestBoardHasOneWriter(t *testing.T) {
	high := limit{burst: 1_000_000, perSecond: 1_000_000}
	h := startHub(t, limits{join: high, msg: high, activity: high}, options{})
	type agent struct {
		api                 api
		name, machine, addr string
	}
	var agents []agent
	for _, a := range [][2]string{{"alice", "mac-1"}, {"bob", "vps-2"}, {"carol", "mac-3"}} {
		agents = append(agents, agent{api{h.base, h.token(a[1])}, a[0], a[1], a[0] + "@" + a[1]})
	}
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		sid := fmt.Sprintf("b%d", n)
		live := map[string]*stream{}
		defer func() {
			for _, s := range live {
				s.close()
			}
		}()
		var want boardView
		for range rapid.IntRange(1, 25).Draw(rt, "steps") {
			a := rapid.SampledFrom(agents).Draw(rt, "agent")
			switch rapid.SampledFrom([]string{"join", "leave", "write", "write", "write"}).Draw(rt, "action") {
			case "join":
				if live[a.addr] != nil {
					break
				}
				s := a.api.stream(sid, a.name)
				if _, err := s.next(eventIs("joined"), 0); err != nil {
					rt.Fatalf("%s did not join: %v", a.addr, err)
				}
				live[a.addr] = s
			case "leave":
				if live[a.addr] == nil {
					break
				}
				live[a.addr].close()
				delete(live, a.addr)
				if !h.gone(sid + "." + a.machine + "." + a.name) {
					rt.Fatalf("%s did not leave", a.addr)
				}
			case "write":
				rev := rapid.SampledFrom([]int64{want.Rev, want.Rev, want.Rev, 0, want.Rev + 1, max(want.Rev-1, 0)}).Draw(rt, "rev")
				text := rapid.StringMatching(`[a-z ]{1,30}`).Draw(rt, "text")
				wantStatus := 200
				switch {
				case live[a.addr] == nil:
					wantStatus = 403
				case want.Rev != 0 && want.Lead != a.addr && live[want.Lead] != nil:
					wantStatus = 403
				case rev != want.Rev:
					wantStatus = 409
				}
				status, body := a.api.setBoard(sid, a.name, text, rev)
				if status != wantStatus {
					rt.Fatalf("%s writes at revision %d (board %+v): status %d, want %d: %s", a.addr, rev, want, status, wantStatus, body)
				}
				if status != 200 {
					break
				}
				var got boardView
				if err := json.Unmarshal(body, &got); err != nil {
					rt.Fatalf("write: %v: %s", err, body)
				}
				if got.Rev <= want.Rev || got.Lead != a.addr || got.Text != text {
					rt.Fatalf("write gave %+v after %+v by %s", got, want, a.addr)
				}
				want = got
			}
			for _, r := range agents {
				if live[r.addr] == nil {
					continue
				}
				status, body := r.api.board(sid, r.name)
				var got boardView
				if err := json.Unmarshal(body, &got); status != 200 || err != nil || got != want {
					rt.Fatalf("%s reads %d %s (%v), want %+v", r.addr, status, body, err, want)
				}
			}
		}
	})
}

func TestBoard(t *testing.T) {
	high := limit{burst: 10_000, perSecond: 10_000}
	h := startHub(t, limits{join: high, msg: high, activity: high}, options{})
	mac1, vps2, mac3 := api{h.base, h.token("mac-1")}, api{h.base, h.token("vps-2")}, api{h.base, h.token("mac-3")}
	n := 0
	session := func() string {
		n++
		return fmt.Sprintf("s%d", n)
	}
	join := func(t *testing.T, a api, sid, name string) *stream {
		t.Helper()
		s := a.stream(sid, name)
		t.Cleanup(s.close)
		s.wait(t, eventIs("joined"))
		return s
	}
	notice := eventIs("notice")

	t.Run("a session has no board at first; an agent outside the session reads none", func(t *testing.T) {
		sid := session()
		join(t, mac1, sid, "alice")
		if b := parse[boardView](t, wantStatus(t, 200)(mac1.board(sid, "alice"))); b != (boardView{}) {
			t.Fatalf("board %+v, want none", b)
		}
		wantStatus(t, 403)(vps2.board(sid, "bob"))
		wantStatus(t, 403)(vps2.setBoard(sid, "bob", "plan", 0))
	})

	t.Run("each other agent gets a notice; the writer and a later join get none", func(t *testing.T) {
		sid := session()
		a, b := join(t, mac1, sid, "alice"), join(t, vps2, sid, "bob")
		wantStatus(t, 200)(mac1.setBoard(sid, "alice", "plan", 0))
		if got := data[noticeEvent](t, b.wait(t, notice)); got.Kind != "board" || got.Peer != "alice@mac-1" {
			t.Fatalf("notice %+v", got)
		}
		a.none(t, notice, 300*time.Millisecond)
		c := join(t, mac3, sid, "carol")
		c.none(t, notice, 300*time.Millisecond)
	})

	t.Run("the lead that is in the session keeps the board; the refusal names it", func(t *testing.T) {
		sid := session()
		join(t, mac1, sid, "alice")
		join(t, vps2, sid, "bob")
		first := parse[boardView](t, wantStatus(t, 200)(mac1.setBoard(sid, "alice", "plan", 0)))
		e := parse[errBody](t, wantStatus(t, 403)(vps2.setBoard(sid, "bob", "my plan", first.Rev)))
		if e.Error != "forbidden" || !strings.Contains(e.Message, "alice@mac-1") {
			t.Fatalf("refusal %+v", e)
		}
		e = parse[errBody](t, wantStatus(t, 409)(mac1.setBoard(sid, "alice", "plan 2", 0)))
		if e.Error != "conflict" || !strings.Contains(e.Message, fmt.Sprint(first.Rev)) {
			t.Fatalf("conflict %+v", e)
		}
	})

	t.Run("an agent takes the lead of a lead that left; the event says so", func(t *testing.T) {
		sid := session()
		a := join(t, mac1, sid, "alice")
		join(t, vps2, sid, "bob")
		first := parse[boardView](t, wantStatus(t, 200)(mac1.setBoard(sid, "alice", "plan", 0)))
		second := parse[boardView](t, wantStatus(t, 200)(mac1.setBoard(sid, "alice", "plan 2", first.Rev)))
		a.close()
		if !h.gone(sid + ".mac-1.alice") {
			t.Fatal("alice did not leave")
		}
		third := parse[boardView](t, wantStatus(t, 200)(vps2.setBoard(sid, "bob", "plan of bob", second.Rev)))
		if third.Lead != "bob@vps-2" {
			t.Fatalf("lead %q, want bob@vps-2", third.Lead)
		}
		// The old lead joins again: it is a worker now.
		join(t, mac1, sid, "alice")
		wantStatus(t, 403)(mac1.setBoard(sid, "alice", "plan 3", third.Rev))
		var claims []bool
		for _, e := range h.events(sid) {
			if e.Kind == wire.EventBoard {
				claims = append(claims, e.Claim)
			}
		}
		if fmt.Sprint(claims) != "[false false true]" {
			t.Fatalf("claims %v, want [false false true]", claims)
		}
	})

	t.Run("a board holds 16000 characters of any size; a bad write is refused", func(t *testing.T) {
		sid := session()
		join(t, mac1, sid, "alice")
		big := strings.Repeat("😀", wire.MaxBoard)
		b := parse[boardView](t, wantStatus(t, 200)(mac1.setBoard(sid, "alice", big, 0)))
		if b.Text != big {
			t.Fatal("the board is not the text that was written")
		}
		wantStatus(t, 422)(mac1.setBoard(sid, "alice", big+"x", b.Rev))
		wantStatus(t, 422)(mac1.setBoard(sid, "alice", "", b.Rev))
		wantStatus(t, 422)(mac1.setBoard(sid, "alice", "plan", -1))
		wantStatus(t, 422)(mac1.setBoard(sid, "all", "plan", b.Rev))
		path := "/v1/sessions/" + sid + "/board"
		wantStatus(t, 422)(mac1.req(http.MethodPut, path, map[string]any{"agent": "alice", "text": "plan", "rev": b.Rev, "claim": true}))
		wantStatus(t, 422)(mac1.req(http.MethodPut, path, map[string]any{"agent": "alice", "text": "plan", "rev": "1"}))
		wantStatus(t, 413)(mac1.req(http.MethodPut, path, map[string]any{"agent": "alice", "text": strings.Repeat("x", coopapi.MaxBoardBody), "rev": b.Rev}))
		wantStatus(t, 422)(mac1.req(http.MethodGet, path+"?agent=alice&x=1", nil))
	})

	t.Run("the board stays over a restart of the hub, and goes with its session", func(t *testing.T) {
		sid := session()
		a := join(t, mac1, sid, "alice")
		first := parse[boardView](t, wantStatus(t, 200)(mac1.setBoard(sid, "alice", "plan", 0)))
		a.close()
		h.restart()
		a = join(t, mac1, sid, "alice")
		if b := parse[boardView](t, wantStatus(t, 200)(mac1.board(sid, "alice"))); b != first {
			t.Fatalf("board %+v after the restart, want %+v", b, first)
		}
		a.close()
		if !h.gone(sid + ".mac-1.alice") {
			t.Fatal("alice did not leave")
		}
		wantStatus(t, 204)(admin{h.base, h.token("mac-1")}.delete(sid))
		join(t, mac1, sid, "alice")
		if b := parse[boardView](t, wantStatus(t, 200)(mac1.board(sid, "alice"))); b != (boardView{}) {
			t.Fatalf("board %+v in a new session of the same name, want none", b)
		}
	})

	t.Run("the feed carries each board event", func(t *testing.T) {
		sid := session()
		join(t, mac1, sid, "alice")
		b := parse[boardView](t, wantStatus(t, 200)(mac1.setBoard(sid, "alice", "plan", 0)))
		feed := admin{h.base, h.token("mac-3")}.stream()
		defer feed.close()
		e := feed.wait(t, func(e sseEvent) bool {
			return e.event == "event" && strings.Contains(e.data, "coop."+sid+".board.")
		})
		ev, err := wire.ParseAdminEvent([]byte(e.data))
		if err != nil || ev.Event == nil || ev.Event.Kind != wire.EventBoard || ev.Event.Seq != b.Rev || ev.Event.From != "alice@mac-1" || ev.Event.Text != "plan" {
			t.Fatalf("feed event %+v %v", ev.Event, err)
		}
	})
}

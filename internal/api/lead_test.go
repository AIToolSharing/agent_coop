package api_test

// What interrupts a lead, and what a lead sees of the other agents.

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/AIToolSharing/agent_coop/internal/wire"
)

// teamView is the body of an activity read.
type teamView struct {
	Agents []struct {
		Name      string `json:"name"`
		State     string `json:"state"`
		Note      string `json:"note"`
		WaitingOn string `json:"waiting_on"`
		Role      string `json:"role"`
	} `json:"agents"`
	Messages []apiMessage `json:"messages"`
}

func (a api) team(sid, agent, extra string) (int, []byte) {
	return a.req(http.MethodGet, "/v1/sessions/"+sid+"/activity?agent="+agent+extra, nil)
}

func (a api) setState(sid, agent, state, note string) (int, []byte) {
	return a.activity(sid, map[string]any{"kind": "state", "agent": agent, "state": state, "note": note})
}

// seen gives one line for an event of a stream: what an agent gets, in a form that a model
// can predict.
func seen(t *testing.T, e sseEvent) string {
	if e.event == "message" {
		m := data[apiMessage](t, e)
		return fmt.Sprintf("message %s quiet=%v", m.Text, m.Quiet)
	}
	n := data[noticeEvent](t, e)
	return strings.TrimSpace(fmt.Sprintf("%s %s %s", n.Kind, n.Peer, n.Note))
}

// until gives the lines of the events up to the message with the text end.
func until(t *testing.T, s *stream, end string) []string {
	t.Helper()
	var out []string
	for {
		line := seen(t, s.wait(t, func(e sseEvent) bool { return e.event == "message" || e.event == "notice" }))
		if strings.HasPrefix(line, "message "+end+" ") {
			return out
		}
		out = append(out, line)
	}
}

// The rule of the quiet messages, against a model. A lead gets each message once and in order.
// A message of a worker is quiet, and a message of another lead is not. Two notices tell the
// lead about the workers: one becomes blocked, and the last busy one stops. A worker gets no
// quiet message and neither of the two notices.
func TestWhatInterruptsALead(t *testing.T) {
	high := limit{burst: 1_000_000, perSecond: 1_000_000}
	h := startHub(t, limits{join: high, msg: high, activity: high}, options{})
	type agent struct {
		api        api
		name, addr string
		lead       bool
	}
	mk := func(name, machine string, lead bool) agent {
		return agent{api{h.base, h.token(machine)}, name, name + "@" + machine, lead}
	}
	boss, watcher := mk("boss", "mac-1", true), mk("watcher", "mac-1", false)
	others := []agent{mk("bob", "vps-2", false), mk("carol", "mac-3", false), mk("dan", "mac-3", false), mk("second", "vps-2", true)}
	run := 0
	rapid.Check(t, func(rt *rapid.T) {
		run++
		sid := fmt.Sprintf("q%d", run)
		live, state := map[string]*stream{}, map[string]string{}
		join := func(a agent) *stream {
			var opts []streamOpt
			if a.lead {
				opts = append(opts, asLead())
			}
			s := a.api.stream(sid, a.name, opts...)
			if _, err := s.next(eventIs("joined"), 0); err != nil {
				rt.Fatalf("%s did not join: %v", a.addr, err)
			}
			live[a.addr], state[a.addr] = s, "idle"
			return s
		}
		defer func() {
			for _, s := range live {
				s.close()
			}
		}()
		bossS, watcherS := join(boss), join(watcher)
		var wantBoss, wantWatcher []string
		isBusy := func(s string) bool { return s == "working" || s == "blocked" }
		changed := func(a agent, after, note string) {
			before := state[a.addr]
			state[a.addr] = after
			if a.lead {
				return
			}
			left := 0
			for _, o := range others {
				if !o.lead && isBusy(state[o.addr]) {
					left++
				}
			}
			switch {
			case after == "blocked" && before != "blocked":
				wantBoss = append(wantBoss, "blocked "+a.addr+" "+note)
			case left == 0 && !isBusy(after) && (isBusy(before) || (after == "done" && before != "done")):
				wantBoss = append(wantBoss, "all_done "+a.addr)
			}
		}
		for i := range rapid.IntRange(1, 25).Draw(rt, "steps") {
			a := rapid.SampledFrom(others).Draw(rt, "agent")
			action := rapid.SampledFrom([]string{"leave", "state", "state", "state", "send", "send"}).Draw(rt, "action")
			if live[a.addr] == nil {
				join(a)
				continue
			}
			switch action {
			case "leave":
				live[a.addr].close()
				delete(live, a.addr)
				name, machine, _ := strings.Cut(a.addr, "@")
				if !h.gone(sid + "." + machine + "." + name) {
					rt.Fatalf("%s did not leave", a.addr)
				}
				wantBoss = append(wantBoss, "peer_left "+a.addr)
				wantWatcher = append(wantWatcher, "peer_left "+a.addr)
				changed(a, "", "")
			case "state":
				to := rapid.SampledFrom([]string{"working", "blocked", "done", "idle"}).Draw(rt, "state")
				if status, body := a.api.setState(sid, a.name, to, "n"); status != 204 {
					rt.Fatalf("state: %d %s", status, body)
				}
				changed(a, to, "n")
			case "send":
				to := rapid.SampledFrom([]string{"boss", "watcher", "all"}).Draw(rt, "to")
				text := fmt.Sprintf("t%d", i)
				if status, body := a.api.send(sid, a.name, to, text, ""); status != 200 {
					rt.Fatalf("send: %d %s", status, body)
				}
				if to != "watcher" {
					wantBoss = append(wantBoss, fmt.Sprintf("message %s quiet=%v", text, !a.lead))
				}
				if to != "boss" {
					wantWatcher = append(wantWatcher, "message "+text+" quiet=false")
				}
			}
		}
		for _, x := range []struct {
			from agent
			to   string
			s    *stream
			want []string
		}{{watcher, "boss", bossS, wantBoss}, {boss, "watcher", watcherS, wantWatcher}} {
			if status, body := x.from.api.send(sid, x.from.name, x.to, "end", ""); status != 200 {
				rt.Fatalf("send: %d %s", status, body)
			}
			if got := until(t, x.s, "end"); !slices.Equal(got, x.want) {
				rt.Fatalf("%s got\n%s\nwant\n%s", x.to, strings.Join(got, "\n"), strings.Join(x.want, "\n"))
			}
		}
	})
}

func TestLead(t *testing.T) {
	high := limit{burst: 10_000, perSecond: 10_000}
	h := startHub(t, limits{join: high, msg: high, activity: high}, options{})
	mac1, vps2, mac3 := api{h.base, h.token("mac-1")}, api{h.base, h.token("vps-2")}, api{h.base, h.token("mac-3")}
	join := func(t *testing.T, a api, sid, name string, opts ...streamOpt) *stream {
		t.Helper()
		s := a.stream(sid, name, opts...)
		t.Cleanup(s.close)
		s.wait(t, eventIs("joined"))
		return s
	}
	// point gives the id of a message that the lead got: the point where it resumes.
	point := func(t *testing.T, s *stream, sid string) string {
		t.Helper()
		wantStatus(t, 200)(vps2.send(sid, "bob", "boss", "point", ""))
		return s.wait(t, eventIs("message")).id
	}
	away := func(t *testing.T, s *stream, key string) {
		t.Helper()
		s.close()
		if !h.gone(key) {
			t.Fatalf("%s did not leave", key)
		}
	}

	t.Run("a lead that was away hears of a blocked worker and of a finished team", func(t *testing.T) {
		for _, tc := range []struct {
			sid, bob, carol string
			want            []string
		}{
			{"a1", "done", "idle", []string{"message result quiet=true", "all_done bob@vps-2"}},
			{"a2", "blocked", "done", []string{"message result quiet=true", "blocked bob@vps-2 n"}},
			{"a3", "done", "working", []string{"message result quiet=true"}},
		} {
			boss := join(t, mac1, tc.sid, "boss", asLead())
			join(t, vps2, tc.sid, "bob")
			join(t, mac3, tc.sid, "carol")
			wantStatus(t, 204)(vps2.setState(tc.sid, "bob", "working", ""))
			id := point(t, boss, tc.sid)
			away(t, boss, tc.sid+".mac-1.boss")
			wantStatus(t, 200)(vps2.send(tc.sid, "bob", "boss", "result", ""))
			wantStatus(t, 204)(mac3.setState(tc.sid, "carol", tc.carol, "n"))
			wantStatus(t, 204)(vps2.setState(tc.sid, "bob", tc.bob, "n"))
			boss = join(t, mac1, tc.sid, "boss", asLead(), withInstance(boss.instance), withLastEventID(id))
			wantStatus(t, 200)(vps2.send(tc.sid, "bob", "boss", "end", ""))
			if got := until(t, boss, "end"); !slices.Equal(got, tc.want) {
				t.Errorf("%s: the lead got %q, want %q", tc.sid, got, tc.want)
			}
		}
	})

	t.Run("a worker that finished and left while the lead was away counts as finished", func(t *testing.T) {
		const sid = "b1"
		boss := join(t, mac1, sid, "boss", asLead())
		bob := join(t, vps2, sid, "bob")
		id := point(t, boss, sid)
		away(t, boss, sid+".mac-1.boss")
		wantStatus(t, 204)(vps2.setState(sid, "bob", "done", ""))
		away(t, bob, sid+".vps-2.bob")
		boss = join(t, mac1, sid, "boss", asLead(), withInstance(boss.instance), withLastEventID(id))
		if got := seen(t, boss.wait(t, eventIs("notice"))); got != "all_done bob@vps-2" {
			t.Fatalf("notice %q", got)
		}
	})

	// Each agent loses its stream when the hub restarts. That is not the end of the work.
	t.Run("a restart of the hub is no news, and a worker keeps its state", func(t *testing.T) {
		const sid = "r1"
		boss := join(t, mac1, sid, "boss", asLead())
		bob := join(t, vps2, sid, "bob")
		wantStatus(t, 200)(mac1.send(sid, "boss", "bob", "task", ""))
		bobID := bob.wait(t, eventIs("message")).id
		wantStatus(t, 204)(vps2.setState(sid, "bob", "working", "the task"))
		id := point(t, boss, sid)
		h.restart()
		boss = join(t, mac1, sid, "boss", asLead(), withInstance(boss.instance), withLastEventID(id))
		join(t, vps2, sid, "bob", withInstance(bob.instance), withLastEventID(bobID))
		v := parse[teamView](t, wantStatus(t, 200)(mac1.team(sid, "boss", "")))
		if len(v.Agents) != 1 || v.Agents[0].State != "working" || v.Agents[0].Note != "the task" {
			t.Fatalf("agents %+v, want bob working", v.Agents)
		}
		wantStatus(t, 200)(vps2.send(sid, "bob", "boss", "end", ""))
		if got := until(t, boss, "end"); len(got) != 0 {
			t.Fatalf("the lead got %q after a restart", got)
		}
	})

	t.Run("revoke of the last busy worker is news", func(t *testing.T) {
		const sid = "v1"
		boss := join(t, mac1, sid, "boss", asLead())
		join(t, vps2, sid, "bob")
		wantStatus(t, 204)(vps2.setState(sid, "bob", "working", ""))
		wantStatus(t, 204)(mac1.req(http.MethodPost, "/v1/admin/sessions/"+sid+"/drop?agent=bob@vps-2", nil))
		got := []string{seen(t, boss.wait(t, eventIs("notice"))), seen(t, boss.wait(t, eventIs("notice")))}
		if !slices.Equal(got, []string{"peer_left bob@vps-2", "all_done bob@vps-2"}) {
			t.Fatalf("notices %q", got)
		}
	})

	t.Run("only a lead sees what the others say to each other", func(t *testing.T) {
		const sid = "t1"
		join(t, mac1, sid, "boss", asLead())
		join(t, vps2, sid, "bob")
		join(t, mac3, sid, "carol")
		wantStatus(t, 204)(vps2.setState(sid, "bob", "working", "the parser"))
		wantStatus(t, 200)(vps2.send(sid, "bob", "carol", "which format?", ""))
		wantStatus(t, 200)(mac3.send(sid, "carol", "bob", "json", ""))
		wantStatus(t, 200)(vps2.send(sid, "bob", "all", "json it is", ""))
		wantStatus(t, 200)(vps2.send(sid, "bob", "boss", "for the lead", ""))
		wantStatus(t, 200)(mac1.send(sid, "boss", "bob", "from the lead", ""))
		texts := func(extra string) string {
			v := parse[teamView](t, wantStatus(t, 200)(mac1.team(sid, "boss", extra)))
			var out []string
			for _, m := range v.Messages {
				out = append(out, m.Text)
			}
			for _, a := range v.Agents {
				out = append(out, a.Name+"="+a.Role+"/"+a.State+"/"+a.Note)
			}
			return strings.Join(out, "; ")
		}
		for extra, want := range map[string]string{
			"":            "which format?; json; json it is; carol@mac-3=worker/idle/; bob@vps-2=worker/working/the parser",
			"&limit=1":    "json it is; carol@mac-3=worker/idle/; bob@vps-2=worker/working/the parser",
			"&with=carol": "which format?; json; carol@mac-3=worker/idle/",
		} {
			if got := texts(extra); got != want {
				t.Errorf("activity %q: %q, want %q", extra, got, want)
			}
		}
		if e := parse[errBody](t, wantStatus(t, 403)(vps2.team(sid, "bob", ""))); e.Error != "forbidden" {
			t.Fatalf("a worker: %+v", e)
		}
		wantStatus(t, 422)(mac1.team(sid, "boss", "&limit=0"))
		// The history of an agent stays as it was: only the messages that it can see.
		if msgs := parse[historyResponse](t, wantStatus(t, 200)(mac1.history(sid, "boss", ""))).Messages; len(msgs) != 3 {
			t.Fatalf("the history of the lead has %d messages, want 3", len(msgs))
		}
	})
}

// The presence record names the role of a lead, so that a viewer marks each lead of a session,
// also a lead that did not write the board. The record of a worker has no role.
func TestThePresenceRecordNamesALead(t *testing.T) {
	h := startHub(t, limits{}, options{})
	a := api{h.base, h.token("mac-1")}
	for _, s := range []*stream{a.stream("s", "boss", asLead()), a.stream("s", "second", asLead()), a.stream("s", "bob")} {
		t.Cleanup(s.cancel)
	}
	want := map[string]string{"s.mac-1.boss": wire.RoleLead, "s.mac-1.second": wire.RoleLead, "s.mac-1.bob": ""}
	for key, role := range want {
		deadline := time.Now().Add(5 * time.Second)
		for {
			rec, ok := h.presence(key)
			if ok && rec.Role == role {
				break
			}
			if ok || time.Now().After(deadline) {
				t.Fatalf("%s: in the session %v, role %q, want %q", key, ok, rec.Role, role)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

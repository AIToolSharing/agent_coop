package shim

// The quiet messages and the activity view, as a lead sees them.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// A quiet message is never pushed and never lost. Only the first answer to an ask that ended
// is pushed, and only when it comes from the asked peer.
func TestQuietMessagesAreKeptAndNotPushed(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		h := newHarness(true, 0)
		const asked = "bob@m2"
		h.inbox.expectReply("900", asked).stop()
		answered := false
		var pushed, queued []item
		for i := range rapid.IntRange(1, 50).Draw(t, "n") {
			replyTo := rapid.SampledFrom([]string{"", "900", "901"}).Draw(t, "reply")
			it := msgItem(i, genPeer.Draw(t, "from"), replyTo)
			it.quiet = rapid.Bool().Draw(t, "quiet")
			answer := !answered && replyTo == "900" && it.msg.From == asked
			answered = answered || answer
			if it.quiet && !answer {
				queued = append(queued, it)
			} else {
				pushed = append(pushed, it)
			}
			h.inbox.accept(it)
		}
		if !slices.Equal(ids(h.pushed), ids(pushed)) {
			t.Fatalf("pushed %v, want %v", ids(h.pushed), ids(pushed))
		}
		if h.inbox.unread() != len(queued) {
			t.Fatalf("unread %d, want %d", h.inbox.unread(), len(queued))
		}
		if got := h.inbox.take(); !slices.Equal(ids(got), ids(queued)) {
			t.Fatalf("take %v, want %v", ids(got), ids(queued))
		}
	})
}

func TestAWorkerDoesNotInterruptTheLead(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	lead := start(t, leadOptions(h, "mac-1", "s", "lead", true))
	second := start(t, leadOptions(h, "mac-3", "s", "other", true))
	bob := start(t, options(h, "vps-2", "s", "bob", true))
	joined(t, lead)
	joined(t, second)
	joined(t, bob)
	unread := func(n int) func() bool {
		return func() bool { return lead.json("status", nil)["unread"] == float64(n) }
	}
	bob.json("send", map[string]any{"to": "lead", "text": "half done"})
	bob.json("send", map[string]any{"to": "all", "text": "hello all"})
	eventually(t, "two messages wait for the lead", unread(2))
	// The answer to an ask that ended wakes the lead.
	q := lead.json("ask", map[string]any{"to": "bob", "text": "which format?", "timeout_s": 1})
	expect(t, q, map[string]any{"timeout": true})
	bob.json("send", map[string]any{"to": "lead", "text": "json", "reply_to": q["question"]})
	eventually(t, "the late answer is pushed", func() bool { return len(lead.pushes()) == 1 })
	second.json("send", map[string]any{"to": "lead", "text": "the interface changed"})
	eventually(t, "the other lead is pushed", func() bool { return len(lead.pushes()) == 2 })
	h.notify("s", "lead@mac-1", notice{Kind: noticeBlocked, Peer: "bob@vps-2", At: now(), Note: "need a key"})
	h.notify("s", "lead@mac-1", notice{Kind: noticeAllDone, Peer: "bob@vps-2", At: now()})
	eventually(t, "the notices are pushed", func() bool { return len(lead.pushes()) == 4 })
	var got []string
	for _, p := range lead.pushes() {
		got = append(got, p.Content)
	}
	want := []string{"json", "the interface changed", "bob@vps-2 is blocked: need a key", "No worker is busy now; bob@vps-2 was the last one. Call inbox for the results and activity for the states."}
	if !slices.Equal(got, want) {
		t.Fatalf("pushes %q, want %q", got, want)
	}
	in := lead.json("inbox", nil)
	expect(t, in, map[string]any{"messages": []any{map[string]any{"text": "half done"}, map[string]any{"text": "hello all"}}})
	if strings.Contains(fmt.Sprint(in), "quiet") {
		t.Fatalf("the agent sees the mark: %v", in)
	}
	// A wait is a question for the next message, so a quiet message ends it.
	waiting := lead.async("wait", map[string]any{"timeout_s": 500})
	eventually(t, "the lead waits", func() bool {
		return slices.ContainsFunc(h.activities("s"), func(x activity) bool { return x.Kind == "wait_start" && x.TimeoutS == 500 })
	})
	bob.json("send", map[string]any{"to": "lead", "text": "done"})
	expect(t, decodeResult(t, waiting), map[string]any{"messages": []any{map[string]any{"text": "done"}}})
}

func TestActivityShowsTheLeadWhatTheOthersSay(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	lead := start(t, leadOptions(h, "mac-1", "s", "lead", false))
	bob := start(t, options(h, "vps-2", "s", "bob", false))
	carol := start(t, options(h, "mac-3", "s", "carol", false))
	joined(t, lead)
	joined(t, bob)
	joined(t, carol)
	long := strings.Repeat("ü", maxCut+1)
	bob.json("set_state", map[string]any{"state": "working", "note": "the parser"})
	bob.json("send", map[string]any{"to": "carol", "text": long})
	got := lead.json("activity", nil)
	expect(t, got, map[string]any{"unread": 0, "messages": []any{map[string]any{"from": "bob@vps-2", "text": long[:2*maxCut] + " [cut]"}}})
	if !strings.Contains(fmt.Sprint(got["agents"]), "the parser") {
		t.Fatalf("agents %v", got["agents"])
	}
	expect(t, lead.json("activity", map[string]any{"with": "bob"}), map[string]any{"messages": []any{map[string]any{"text": long}}})
	h.withoutTeam()
	if r := lead.tool("activity", nil); !r.isError || r.text != noActivity {
		t.Fatalf("an older service: %+v", r)
	}
}

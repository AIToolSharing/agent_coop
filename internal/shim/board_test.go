package shim

// The board, the lead and the worker, as an agent sees them.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// leadOptions gives the options of an agent that `coop -l claude` started.
func leadOptions(h *fakeHub, machine, session, agent string, push bool) Options {
	o := options(h, machine, session, agent, push)
	o.Lead = true
	return o
}

func toolNamesOf(t *testing.T, a *testAgent) []string {
	t.Helper()
	tools, err := a.cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("%s has no description", tool.Name)
		}
	}
	slices.Sort(names)
	return names
}

// The lead and a worker get different instructions. Only the lead has the tool that writes
// the board.
func TestTheLeadAndTheWorkerGetTheirOwnInstructionsAndTools(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	lead := start(t, leadOptions(h, "mac-1", "s", "lead", false))
	worker := start(t, options(h, "vps-2", "s", "bob", false))
	common := []string{"ask", "board", "history", "inbox", "send", "set_state", "spawn", "status", "wait"}
	if got := toolNamesOf(t, worker); !slices.Equal(got, common) {
		t.Fatalf("tools of a worker %v", got)
	}
	want := slices.Sorted(slices.Values(append(slices.Clone(common), "board_set", "activity")))
	if got := toolNamesOf(t, lead); !slices.Equal(got, want) {
		t.Fatalf("tools of the lead %v", got)
	}
	li, wi := lead.cs.InitializeResult().Instructions, worker.cs.InitializeResult().Instructions
	if li != instructionsFor(true) || wi != instructionsFor(false) || li == wi {
		t.Fatalf("instructions:\nlead %q\nworker %q", li, wi)
	}
	if !strings.Contains(li, "You are the lead") || !strings.Contains(wi, "You are not the lead") {
		t.Fatal("the instructions do not name the role")
	}
	// The cause of agents that picked their own role: the old text told each agent to send
	// its role and its plan to all.
	if strings.Contains(wi, "your role, your plan") {
		t.Fatal("a worker is told to pick its role")
	}
	if r := worker.callTool("board_set", map[string]any{"text": "my plan", "rev": 0}); r.err == nil && !r.isError {
		t.Fatalf("a worker wrote the board: %s", r.text)
	}
}

// Claude Code cuts long instructions of a server. See maxInstructions for the measurement.
func TestInstructionsAreShort(t *testing.T) {
	for _, lead := range []bool{true, false} {
		if n := len(instructionsFor(lead)); n > maxInstructions {
			t.Errorf("the instructions (lead %v) have %d characters; the limit is %d", lead, n, maxInstructions)
		}
	}
}

// A decision of the user that only one machine knew caused a regression on another machine.
// An instruction that the user gave to the wrong worker was done there, and then undone. So
// the board keeps the decisions of the user in the user's words, and a worker sends work that
// is not in its role to the agent that fits it better.
func TestTheBoardKeepsTheDecisionsAndAWorkerForwardsWork(t *testing.T) {
	const section = "## Decisions of the user"
	if !strings.Contains(boardTemplate, section) || !strings.Contains(leadGuide, section) {
		t.Errorf("the template or the guide of the lead has no %q", section)
	}
	wi := instructionsFor(false)
	if strings.Contains(wi, "do it, and tell the lead what changed") {
		t.Error("a worker is told to do each instruction of the user, also outside its role")
	}
	for _, want := range []string{"fits your role", "another agent", "exact words"} {
		if !strings.Contains(wi, want) {
			t.Errorf("the instructions of a worker do not contain %q", want)
		}
	}
}

func TestBoardGivesTheLeadTheTemplateAndTheGuide(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	lead := start(t, leadOptions(h, "mac-1", "s", "lead", false))
	worker := start(t, options(h, "vps-2", "s", "bob", false))
	expect(t, joined(t, lead), map[string]any{"role": "lead", "board": map[string]any{"rev": 0, "lead": ""}})
	expect(t, joined(t, worker), map[string]any{"role": "worker", "board": map[string]any{"rev": 0, "lead": ""}})
	// No board: the lead gets the template and its guide; a worker gets one line.
	none := lead.json("board", nil)
	expect(t, none, map[string]any{"role": "lead", "rev": 0, "template": boardTemplate, "guide": leadGuide})
	wnone := worker.json("board", nil)
	if wnone["template"] != nil || wnone["guide"] != nil || !strings.Contains(fmt.Sprint(wnone["note"]), "no board") {
		t.Fatalf("a worker with no board got %v", wnone)
	}
	set := lead.json("board_set", map[string]any{"text": "# s: the plan", "rev": 0})
	expect(t, set, map[string]any{"lead": "lead@mac-1"})
	if set["rev"] == float64(0) {
		t.Fatalf("board_set gave %v", set)
	}
	// The board is there: the lead keeps the guide and gets no template; both read the text.
	got := lead.json("board", nil)
	expect(t, got, map[string]any{"rev": set["rev"], "lead": "lead@mac-1", "text": "# s: the plan", "guide": leadGuide})
	if got["template"] != nil || got["note"] != nil {
		t.Fatalf("the lead of the board got %v", got)
	}
	wgot := worker.json("board", nil)
	expect(t, wgot, map[string]any{"role": "worker", "rev": set["rev"], "lead": "lead@mac-1", "text": "# s: the plan"})
	if wgot["guide"] != nil || wgot["note"] != nil {
		t.Fatalf("a worker got %v", wgot)
	}
	expect(t, worker.json("status", nil), map[string]any{"board": map[string]any{"rev": set["rev"], "lead": "lead@mac-1"}})
	// A write with a revision that is not the current one is refused, and so is a bad text.
	for name, args := range map[string]map[string]any{
		"an old revision": {"text": "x", "rev": 0},
		"no text":         {"text": "", "rev": set["rev"]},
		"no revision":     {"text": "x"},
	} {
		if r := lead.tool("board_set", args); !r.isError {
			t.Errorf("%s: %s", name, r.text)
		}
	}
}

// Each other agent learns that the board changed: by a push, in a wait, or in the inbox.
func TestBoardNoticeReachesEachOtherAgent(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	lead := start(t, leadOptions(h, "mac-1", "s", "lead", true))
	pushed := start(t, options(h, "vps-2", "s", "bob", true))
	pulled := start(t, options(h, "mac-3", "s", "carol", false))
	joined(t, lead)
	joined(t, pushed)
	joined(t, pulled)
	waiting := pulled.async("wait", map[string]any{"timeout_s": 500})
	eventually(t, "carol waits", func() bool {
		return slices.ContainsFunc(h.activities("s"), func(x activity) bool { return x.Kind == "wait_start" })
	})
	set := lead.json("board_set", map[string]any{"text": "# plan", "rev": 0})
	const text = "lead@mac-1 changed the board. Call board to read it."
	eventually(t, "bob gets the push", func() bool { return len(pushed.pushes()) == 1 })
	want := push{Content: text, Meta: map[string]string{"kind": "notice", "notice": "board", "peer": "lead@mac-1"}}
	if p := pushed.pushes()[0]; fmt.Sprint(p) != fmt.Sprint(want) {
		t.Fatalf("push %+v", p)
	}
	expect(t, decodeResult(t, waiting), map[string]any{
		"messages": []any{},
		"notices":  []any{map[string]any{"kind": "board", "peer": "lead@mac-1", "text": text}},
	})
	lead.json("board_set", map[string]any{"text": "# plan 2", "rev": set["rev"]})
	eventually(t, "the notice is in the inbox of carol", func() bool { return pulled.json("status", nil)["unread"] == float64(1) })
	expect(t, pulled.json("inbox", nil), map[string]any{"notices": []any{map[string]any{"kind": "board", "text": text}}})
	if len(lead.pushes()) != 0 {
		t.Fatal("the lead got a notice of its own board")
	}
}

// A second agent that starts as the lead does not take the board while the lead is in the
// session. It takes it when the lead left.
func TestSecondLeadTakesTheBoardOnlyWhenTheLeadLeft(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	first := start(t, leadOptions(h, "mac-1", "s", "lead", false))
	second := start(t, leadOptions(h, "vps-2", "s", "other", false))
	joined(t, first)
	joined(t, second)
	set := first.json("board_set", map[string]any{"text": "# plan", "rev": 0})
	b := second.json("board", nil)
	if !strings.Contains(fmt.Sprint(b["note"]), "lead@mac-1") {
		t.Fatalf("the second lead is not told who the lead is: %v", b)
	}
	r := second.tool("board_set", map[string]any{"text": "# my plan", "rev": set["rev"]})
	if !r.isError || !strings.Contains(r.text, "lead@mac-1 is the lead") {
		t.Fatalf("the second lead: %+v", r)
	}
	first.stop()
	eventually(t, "the second lead takes the board", func() bool {
		return !second.tool("board_set", map[string]any{"text": "# my plan", "rev": set["rev"]}).isError
	})
	expect(t, second.json("board", nil), map[string]any{"lead": "other@vps-2", "text": "# my plan"})
}

// A hub of an earlier version has no board. The other tools work as before.
func TestAnOlderServiceHasNoBoard(t *testing.T) {
	h := newFakeHub(t)
	h.createSession("s")
	h.withoutBoard()
	lead := start(t, leadOptions(h, "mac-1", "s", "lead", false))
	s := joined(t, lead)
	if s["board"] != nil || s["role"] != "lead" {
		t.Fatalf("status %v", s)
	}
	for name, args := range map[string]map[string]any{"board": nil, "board_set": {"text": "x", "rev": 0}} {
		if r := lead.tool(name, args); !r.isError || r.text != noBoard {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestNothingOfTheBoardNamesHowTheServiceWorks(t *testing.T) {
	texts := map[string]string{
		"the instructions of the lead":  instructionsFor(true),
		"the instructions of a worker":  instructionsFor(false),
		"the guide of the lead":         leadGuide,
		"the template":                  boardTemplate,
		"the text for an older service": noBoard,
		"the board notice":              noticeText(notice{Kind: noticeBoard, Peer: "a@m"}),
		"the blocked notice":            noticeText(notice{Kind: noticeBlocked, Peer: "a@m", Note: "x"}),
		"the notice of no busy worker":  noticeText(notice{Kind: noticeAllDone, Peer: "a@m"}),
		"the text for no activity":      noActivity,
	}
	for name, text := range texts {
		if text == "" || forbiddenRE.MatchString(text) || watcherRE.MatchString(text) {
			t.Errorf("%s names the service or a watcher, or is empty", name)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/AIToolSharing/agent_coop/internal/config"
	"github.com/AIToolSharing/agent_coop/internal/pin"
	"github.com/AIToolSharing/agent_coop/internal/wire"
	"pgregory.net/rapid"
)

func TestUsageAndVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "coop login") {
		t.Fatalf("no args: code %d, stderr %q", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"nope"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), `unknown command "nope"`) {
		t.Fatalf("unknown: code %d, stderr %q", code, errOut.String())
	}
	out.Reset()
	if code := run([]string{"version"}, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "coop ") {
		t.Fatalf("version: code %d, stdout %q", code, out.String())
	}
}

// hub stands in for a hub with the secrets of two tokens: it accepts `<machine>.<secret>` for
// each machine name. Each secret is also a code that joins any machine except "taken".
func hub(t *testing.T, watch, machine string) *httptest.Server {
	t.Helper()
	secrets := map[string]bool{}
	for _, tok := range []string{watch, machine} {
		_, secret, _ := strings.Cut(tok, ".")
		secrets[secret] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		name, secret, _ := strings.Cut(auth, ".")
		switch {
		case r.URL.Path == "/v1/join":
			var req struct{ Machine string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch {
			case !secrets[auth]:
				w.WriteHeader(401)
			case req.Machine == "taken":
				w.WriteHeader(409)
			default:
				_, _ = w.Write([]byte(`{"token":"` + req.Machine + "." + auth + `"}`))
			}
		case r.URL.Path != "/v1/whoami":
			w.WriteHeader(404)
		case wire.IsToken(name) && secrets[secret]:
			_, _ = w.Write([]byte(`{"machine":"` + name + `"}`))
		default:
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"unauthorized","message":"bad token"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProbeTokenChecksTheToken(t *testing.T) {
	srv := hub(t, "me.1", "mac.2")
	ctx := context.Background()
	for _, tok := range []string{"me.1", "mac.2"} {
		if err := probeToken(ctx, srv.Client(), srv.URL, tok); err != nil {
			t.Fatal(tok, err)
		}
	}
	// A hub of a version before the roles has no whoami: the error says to upgrade it.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if err := probeToken(ctx, old.Client(), old.URL, "me.1"); err == nil || !strings.Contains(err.Error(), "older version") {
		t.Fatal(err)
	}
	if err := probeToken(ctx, srv.Client(), srv.URL, "x"); !errors.Is(err, errBadToken) {
		t.Fatal(err)
	}
	if err := probeToken(ctx, srv.Client(), "http://127.0.0.1:1", "x"); err == nil || !strings.Contains(err.Error(), "cannot reach") {
		t.Fatal(err)
	}
}

// A machine has one token, COOP_TOKEN: login gets it from the hub for the code of an invite.
// The machine is the hostname, and `<machine>.<code>` names the machine itself. login removes the second
// token of coop v0.13.0 and before, and its line.
func TestLoginStoresTheOneTokenOfTheMachine(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	srv := hub(t, "me.1", "mac.2")
	file := filepath.Join(home, ".config", "coop", "env")
	if err := config.UpdateEnvFile(file, map[string]string{"COOP_TOKEN": "mac.2", "COOP_OPERATOR_TOKEN": "op.9"}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"login", srv.URL + "/", "me.1"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	got := config.ReadEnvFile(file, func(s string) { t.Fatal(s) })
	if !maps.Equal(got, map[string]string{"COOP_URL": srv.URL, "COOP_TOKEN": "me.1"}) {
		t.Fatalf("env file %v", got)
	}
	if text, _ := os.ReadFile(file); strings.Contains(string(text), "OPERATOR") {
		t.Fatalf("env file %q", text)
	}
	if !strings.Contains(out.String(), "this machine is me to the hub "+srv.URL) || strings.Contains(out.String(), "operator") {
		t.Fatalf("stdout %q", out.String())
	}
	// The code alone: the machine is the hostname.
	hostname, _ := os.Hostname()
	host, _, _ := strings.Cut(hostname, ".")
	out.Reset()
	if code := run([]string{"login", srv.URL, "1"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	if got := config.ReadEnvFile(file, func(s string) { t.Fatal(s) }); got["COOP_TOKEN"] != config.Name(host)+".1" {
		t.Fatalf("env file %v, want the token %s.1", got, config.Name(host))
	}
	if !strings.Contains(out.String(), "this machine is "+config.Name(host)+" to the hub") {
		t.Fatalf("stdout %q", out.String())
	}
	errOut.Reset()
	if code := run([]string{"login", srv.URL, "bad"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "refused the code") {
		t.Fatalf("bad code: code %d, stderr %q", code, errOut.String())
	}
	// A refused login keeps the credential file.
	errOut.Reset()
	before, _ := os.ReadFile(file)
	if code := run([]string{"login", srv.URL, "taken.1"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "sudo coop revoke taken") {
		t.Fatalf("taken name: code %d, stderr %q", code, errOut.String())
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(before, after) {
		t.Fatalf("env file after a refused login %q", after)
	}
	if code := run([]string{"login", srv.URL, "Bad Name.1"}, &out, &errOut); code != 2 {
		t.Fatalf("bad machine name: code %d", code)
	}
	if code := run([]string{"login", "ftp://x", "t"}, &out, &errOut); code != 2 {
		t.Fatalf("bad scheme: code %d", code)
	}
}

func TestSplitCode(t *testing.T) {
	for _, c := range []struct{ arg, host, machine, code string }{
		{"C0DE", "mattbook.local", "mattbook", "C0DE"},
		{"C0DE", "My PC", "my-pc", "C0DE"},
		{"C0DE", "", "machine", "C0DE"},
		{"laptop.C0DE", "other", "laptop", "C0DE"},
		{"Bad.C0DE", "other", "", ""},
		{"laptop.", "other", "", ""},
		{"", "host", "", ""},
	} {
		machine, code, err := splitCode(c.arg, c.host)
		if (err == nil) != (c.machine != "") || machine != c.machine || code != c.code {
			t.Errorf("splitCode(%q, %q) = %q, %q, %v; want %q, %q", c.arg, c.host, machine, code, err, c.machine, c.code)
		}
	}
}

// git runs git in dir for a test, with a fixed identity, and fails the test on an error.
func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// coop claude with no session takes the name of the git repository: of its origin, as git
// clone names the directory, so that clones with other directory names meet; else of its main
// directory, also from a worktree or a subdirectory.
func TestTheSessionOfARepositoryIsItsName(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on the PATH")
	}
	root := t.TempDir()
	clone := filepath.Join(root, "Some Clone")
	if err := os.Mkdir(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "init", "-q")
	sub := filepath.Join(clone, "src")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{clone, sub} {
		if s, repo := repoSession(dir); !repo || s != "some-clone" {
			t.Fatalf("no origin, %s: %q %v", dir, s, repo)
		}
	}
	// No repository: the directory, from its absolute path.
	plain := filepath.Join(root, "Not A Repo")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if s, repo := repoSession(plain); repo || s != "not-a-repo" {
		t.Fatalf("no repository: %q %v", s, repo)
	}
	t.Chdir(plain)
	if s, repo := repoSession("."); repo || s != "not-a-repo" {
		t.Fatalf("no repository, from \".\": %q %v", s, repo)
	}
	git(t, clone, "commit", "-q", "--allow-empty", "-m", "x")
	wt := filepath.Join(root, "wt-1")
	git(t, clone, "worktree", "add", "-q", wt)
	if s, repo := repoSession(wt); !repo || s != "some-clone" {
		t.Fatalf("a worktree: %q %v", s, repo)
	}
	git(t, clone, "remote", "add", "origin", "git@github.com:AIToolSharing/agent_coop.git")
	for _, dir := range []string{clone, sub, wt} {
		if s, repo := repoSession(dir); !repo || s != "agent_coop" {
			t.Fatalf("origin, %s: %q %v", dir, s, repo)
		}
	}
}

// coop session wrote a .coop file (v0.10.0 and before). It is gone; the message says what
// takes its place.
func TestTheSessionCommandIsGone(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"session", "build-42"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "coop claude") {
		t.Fatalf("code %d stderr %q", code, errOut.String())
	}
}

func TestClaudeCommandLine(t *testing.T) {
	// Every argument goes to Claude Code as it is: a word is its prompt, not a session.
	argv := claudeCommand([]string{"build-42", "--model", "opus"})
	if strings.Join(argv, " ") != "claude --dangerously-load-development-channels server:coop build-42 --model opus" {
		t.Fatalf("%v", argv)
	}
	argv = claudeCommand([]string{"-p", "hi"})
	if strings.Join(argv, " ") != "claude --dangerously-load-development-channels server:coop -p hi" {
		t.Fatalf("%v", argv)
	}
	if argv := claudeCommand([]string{"--settings", "x.json"}); strings.Join(argv, " ") != "claude --dangerously-load-development-channels server:coop --settings x.json" {
		t.Fatalf("%v", argv)
	}
}

// Found in use (Claude Code 2.1.312): the channel sees no server that --mcp-config gives to
// one process ("server:coop · no MCP server configured with that name"), so no push reached
// an idle session. coop claude names the channel only; coop setup puts the server into Claude
// Code in user scope, and the channel flag comes first, so that it takes no argument of the
// user.
func TestClaudeCommandNamesTheChannelOnly(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		args := rapid.SliceOfN(rapid.String(), 0, 4).Draw(t, "args")
		argv := claudeCommand(args)
		if len(argv) != 3+len(args) || argv[1] != "--dangerously-load-development-channels" || argv[2] != "server:coop" || !slices.Equal(argv[3:], args) {
			t.Fatalf("argv %q", argv)
		}
		if slices.Contains(argv[:3], "--mcp-config") {
			t.Fatalf("argv %q", argv)
		}
	})
}

// The shim of one Claude Code process must use the same session and agent name in whatever
// directory the agent works later. coop claude puts both in the environment.
func TestLaunchEnvNamesTheSessionAndTheAgent(t *testing.T) {
	load := func(env map[string]string) config.Config {
		// As config.Load does: the environment wins, then the project (here: "from-dir").
		c := config.Config{Session: env["COOP_SESSION"], Agent: env["COOP_AGENT"]}
		if c.Agent == "" {
			c.Agent = "from-dir"
		}
		return c
	}
	env := launchEnv(map[string]string{"PATH": "/bin", "COOP_SESSION": "old"}, "build-42", 0, false, load)
	for _, kv := range []string{"PATH=/bin", "COOP_PUSH=1", "COOP_SESSION=build-42", "COOP_AGENT=from-dir"} {
		if !slices.Contains(env, kv) {
			t.Errorf("missing %s in %v", kv, env)
		}
	}
	// Each name one time: a second COOP_SESSION could win in the child.
	seen := map[string]int{}
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		seen[k]++
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("%s is %d times in the environment", k, n)
		}
	}
	// No session: nothing is named, and the agent gets no tools.
	env = launchEnv(map[string]string{"PATH": "/bin"}, "", 0, false, load)
	if slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "COOP_SESSION=") || e == "COOP_AGENT=from-dir" }) {
		t.Errorf("no session, but %v", env)
	}
}

// coop claude names its own process (Claude Code, after exec) as the owner. The owner of a
// coop session that started this coop claude does not stay.
func TestLaunchEnvNamesTheOwner(t *testing.T) {
	load := func(map[string]string) config.Config { return config.Config{} }
	env := launchEnv(map[string]string{"COOP_OWNER": "7"}, "s", 4242, false, load)
	if !slices.Contains(env, "COOP_OWNER=4242") || slices.Contains(env, "COOP_OWNER=7") {
		t.Errorf("owner 4242: %v", env)
	}
	env = launchEnv(map[string]string{"COOP_OWNER": "7"}, "s", 0, false, load)
	if slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "COOP_OWNER=") }) {
		t.Errorf("no owner known, but %v", env)
	}
}

// The bug of 2026-10-29: a session system-config opened the agents view; three more Claude
// Code processes got its COOP_SESSION and COOP_AGENT and joined as system-config-2, -3, -4.
// The shim of such a process is not the agent.
func TestChildOfACoopSessionStaysOut(t *testing.T) {
	env := map[string]string{"COOP_SESSION": "cix-hardware-acceleration", "COOP_AGENT": "system-config", "COOP_OWNER": "100"}
	if realAgent(env, 200, filepath.Join(t.TempDir(), "conversation")) {
		t.Error("the shim of a child Claude (parent 200, owner 100) is taken as the agent")
	}
	if !realAgent(env, 100, "") {
		t.Error("the shim of the Claude that coop claude started is not the agent")
	}
}

// realAgent is true exactly when no owner is named, the parent is the owner, or the
// conversation has a name file.
func TestRealAgentRule(t *testing.T) {
	dir := t.TempDir()
	there := filepath.Join(dir, "there")
	if err := os.WriteFile(there, []byte("s\na\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(t *rapid.T) {
		owner := rapid.SampledFrom([]string{"", "1", "2", "3"}).Draw(t, "owner")
		ppid := rapid.IntRange(1, 3).Draw(t, "ppid")
		file := rapid.SampledFrom([]string{"", there, filepath.Join(dir, "absent")}).Draw(t, "file")
		env := map[string]string{}
		if owner != "" {
			env["COOP_OWNER"] = owner
		}
		want := owner == "" || owner == strconv.Itoa(ppid) || file == there
		if got := realAgent(env, ppid, file); got != want {
			t.Fatalf("owner %q ppid %d file %q: %v, want %v", owner, ppid, file, got, want)
		}
	})
}

// fakeClaude stands in for the claude command: it records calls and answers `mcp get coop`.
type fakeClaude struct {
	calls      []string
	registered string // the command line `mcp get coop` reports, or "" for not registered
}

func (f *fakeClaude) install(t *testing.T, exe string) {
	t.Helper()
	oldRun, oldLook, oldExe := runClaude, lookPath, executable
	t.Cleanup(func() { runClaude, lookPath, executable = oldRun, oldLook, oldExe })
	runClaude = func(args ...string) (string, error) {
		f.calls = append(f.calls, strings.Join(args, " "))
		if strings.Join(args, " ") == "mcp get coop" {
			if f.registered == "" {
				return "No MCP server found with name: coop", errors.New("exit 1")
			}
			return "coop:\n  Scope: User config\n  Command: " + f.registered + "\n  Args: mcp\n", nil
		}
		if len(args) > 1 && args[1] == "add" {
			f.registered = args[len(args)-2]
		}
		if len(args) > 1 && args[1] == "remove" {
			f.registered = ""
		}
		return "", nil
	}
	lookPath = func(name string) (string, error) { return "/usr/local/bin/" + name, nil }
	executable = func() string { return exe }
}

// coop setup puts this binary into Claude Code as the server coop of user scope (the channel
// finds no server that --mcp-config gives to one process), and removes the skill and the
// hooks of an older coop.
func TestSetupRegistersTheServerAndRemovesWhatAnOlderCoopLeft(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	f := &fakeClaude{}
	f.install(t, "/opt/coop/coop")
	var out, errOut bytes.Buffer
	// Nothing yet: setup adds the server.
	if code := run([]string{"setup"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	if strings.Join(f.calls, " | ") != "mcp get coop | mcp add --scope user coop -- /opt/coop/coop mcp" || f.registered != "/opt/coop/coop" {
		t.Fatalf("calls %v, registered %q", f.calls, f.registered)
	}
	if !strings.Contains(out.String(), "added the server coop to Claude Code: /opt/coop/coop mcp") {
		t.Fatalf("stdout %q", out.String())
	}
	skillDir := filepath.Join(home, ".claude", "skills", "coop")
	settings := filepath.Join(home, ".claude", "settings.json")
	for _, path := range []string{skillDir, settings} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("setup made %s: %v", path, err)
		}
	}
	if !strings.Contains(out.String(), "coop login") || !strings.Contains(out.String(), "coop claude") {
		t.Fatalf("stdout %q", out.String())
	}
	// The setup of an older coop: the server of user scope, the skill, a hook.
	f.registered = "/old/coop"
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: coop\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := `{"model":"opus","hooks":{"PreToolUse":[{"matcher":"","hooks":[{"type":"command","command":"'/opt/coop/coop' hook pretool","timeout":30}]}]}}`
	if err := os.WriteFile(settings, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	out.Reset()
	if code := run([]string{"setup"}, &out, &errOut); code != 0 || strings.Join(f.calls, " | ") != "mcp get coop | mcp remove coop -s user | mcp add --scope user coop -- /opt/coop/coop mcp" {
		t.Fatalf("code %d calls %v: %s", code, f.calls, errOut.String())
	}
	if _, err := os.Stat(skillDir); !os.IsNotExist(err) {
		t.Fatalf("the skill of an older coop is still there: %v", err)
	}
	if text, _ := os.ReadFile(settings); strings.Contains(string(text), "hook") || !strings.Contains(string(text), "opus") {
		t.Fatalf("settings %s", text)
	}
	for _, want := range []string{"added the server coop", "removed the skill of an older coop", "removed the hooks of an older coop from " + settings} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
	// A second run finds the server and nothing to remove.
	f.calls = nil
	if code := run([]string{"setup"}, &out, &errOut); code != 0 || strings.Join(f.calls, " | ") != "mcp get coop" {
		t.Fatalf("second run: code %d calls %v", code, f.calls)
	}
	// A file of the user next to the old skill stays, with its directory.
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(skillDir, "notes.md")
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("old"), 0o644)
	_ = os.WriteFile(mine, []byte("mine"), 0o644)
	if code := run([]string{"setup"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("the file of the user is gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("the old skill is still there: %v", err)
	}
}

func TestDoctorReportsEachStep(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("COOP_SESSION", "")
	t.Setenv("COOP_AGENT", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	dir := t.TempDir()
	t.Chdir(dir)
	f := &fakeClaude{}
	f.install(t, "/opt/coop/coop")
	var out, errOut bytes.Buffer
	// Nothing set up yet.
	if code := run([]string{"doctor"}, &out, &errOut); code != 1 {
		t.Fatalf("code %d:\n%s", code, out.String())
	}
	for _, want := range []string{"FAIL  no credential file", "FAIL  no hub address", "ok    coop claude here joins the session " + config.Name(filepath.Base(dir)) + " (the name of the directory; not in a git repository)", "FAIL  Claude Code has no server coop, so no push reaches a session: run coop setup"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out.String())
		}
	}
	// Another coop is the server: an old path after an upgrade.
	f.registered = "/old/coop"
	out.Reset()
	run([]string{"doctor"}, &out, &errOut)
	if want := "FAIL  Claude Code has the server coop as /old/coop, not this coop: run coop setup"; !strings.Contains(out.String(), want) {
		t.Errorf("missing %q in\n%s", want, out.String())
	}
	// Logged in, set up, in a session.
	srv := hub(t, "op.1", "mac.2")
	if code := run([]string{"login", srv.URL, "mac.2"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	if code := run([]string{"setup"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	git(t, dir, "init", "-q")
	git(t, dir, "remote", "add", "origin", "https://github.com/org/build-42.git")
	out.Reset()
	if code := run([]string{"doctor"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d:\n%s", code, out.String())
	}
	for _, want := range []string{"ok    credential file", "ok    hub address " + srv.URL, "ok    the hub answers", "ok    token accepted: this machine is mac to the hub", "ok    coop claude here joins the session build-42 (the name of the git repository)", "ok    agent name " + filepath.Base(dir), "ok    Claude Code has the server coop: /opt/coop/coop mcp; it has tools only in a session that coop claude starts"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out.String())
		}
	}
}

func TestMCPOptionsFollowTheConfiguration(t *testing.T) {
	cfg := config.Config{URL: "http://hub:8090", Token: "mac.1", Session: "build-42", Agent: "alice", Push: true}
	o := mcpOptions(cfg, nil)
	if o.URL != cfg.URL || o.Token != cfg.Token || o.Session != "build-42" || o.Agent != "alice" || !o.Push || o.Transport != nil || o.ClientName != "" {
		t.Fatalf("%+v", o)
	}
}

func TestLoginPinsASelfSignedHubAndDoctorUsesThePin(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("COOP_SESSION", "")
	t.Setenv("COOP_AGENT", "")
	srv := httptest.NewTLSServer(hub(t, "me.1", "mac.2").Config.Handler)
	defer srv.Close()
	sum := sha256.Sum256(srv.Certificate().Raw)
	fp := hex.EncodeToString(sum[:])
	var out, errOut bytes.Buffer
	if code := run([]string{"login", srv.URL, "me.1"}, &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "self-signed") || !strings.Contains(out.String(), pin.Format(fp)) {
		t.Fatalf("stdout %q", out.String())
	}
	got := config.ReadEnvFile(filepath.Join(home, ".config", "coop", "env"), func(s string) { t.Fatal(s) })
	if got["COOP_CERT_SHA256"] != fp || got["COOP_TOKEN"] != "me.1" || got["COOP_URL"] != srv.URL {
		t.Fatalf("env file %v", got)
	}
	f := &fakeClaude{}
	f.install(t, "/opt/coop/coop")
	out.Reset()
	run([]string{"doctor"}, &out, &errOut)
	for _, want := range []string{"ok    tls: the hub's certificate is pinned, " + pin.Format(fp), "ok    the hub answers", "ok    token accepted: this machine is me to the hub"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out.String())
		}
	}
	// With COOP_CERT_SHA256, login checks the certificate before the code goes: a wrong
	// fingerprint stops it, and the hub never sees the code.
	var seen []string
	checked := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		hub(t, "me.1", "mac.2").Config.Handler.ServeHTTP(w, r)
	}))
	defer checked.Close()
	sum = sha256.Sum256(checked.Certificate().Raw)
	right := hex.EncodeToString(sum[:])
	t.Setenv("COOP_CERT_SHA256", pin.Format(strings.Repeat("ab", 32)))
	errOut.Reset()
	if code := run([]string{"login", checked.URL, "me.1"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "sent no code") || slices.Contains(seen, "Bearer 1") {
		t.Fatalf("wrong fingerprint: code %d stderr %q, the hub saw %q", code, errOut.String(), seen)
	}
	t.Setenv("COOP_CERT_SHA256", "sha256 Fingerprint="+strings.TrimPrefix(pin.Format(right), "SHA256:"))
	out.Reset()
	if code := run([]string{"login", checked.URL, "me.1"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "matches") {
		t.Fatalf("right fingerprint: code %d stdout %q stderr %q", code, out.String(), errOut.String())
	}
	t.Setenv("COOP_CERT_SHA256", "")
	// A login to a plain hub clears the pin.
	plain := hub(t, "op.1", "mac.2")
	if code := run([]string{"login", plain.URL, "mac.2"}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	got = config.ReadEnvFile(filepath.Join(home, ".config", "coop", "env"), func(s string) { t.Fatal(s) })
	if got["COOP_CERT_SHA256"] != "" || got["COOP_TOKEN"] != "mac.2" {
		t.Fatalf("env file after a plain login %v", got)
	}
}

// `coop -s <session> <command>` names the session for the run, as COOP_SESSION does. The flag
// comes before the command, so that the arguments of claude stay its own. The --agent flag of
// v0.17.0 is gone: the agent is the name of the directory.
func TestGlobalSessionFlagSetsTheSession(t *testing.T) {
	for _, args := range [][]string{{"-s", "build-42", "version"}, {"-s=build-42", "version"}} {
		t.Setenv("COOP_SESSION", "")
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "coop ") {
			t.Fatalf("%v: code %d, stdout %q, stderr %q", args, code, out.String(), errOut.String())
		}
		if got := os.Getenv("COOP_SESSION"); got != "build-42" {
			t.Fatalf("%v: COOP_SESSION %q", args, got)
		}
	}
	for _, args := range [][]string{{"-s"}, {"-s", "Not A Name", "version"}, {"-s", "-p", "version"}, {"-s", "build-42"}, {"--agent", "reviewer", "version"}} {
		t.Setenv("COOP_SESSION", "")
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || errOut.Len() == 0 {
			t.Fatalf("%v: code %d, stderr %q", args, code, errOut.String())
		}
	}
}

// The flag --orchestrator of v0.10.0 and before is gone; an old `coop hook` entry in the
// settings of Claude Code exits 0, so that it does not stop the agent.
// coop -l claude makes the agent the lead of its session. The flag, and nothing that the
// process inherits, decides it: an agent that a lead starts with coop claude is no lead.
func TestLeadFlagMakesTheLead(t *testing.T) {
	load := func(map[string]string) config.Config { return config.Config{} }
	isLead := func(env []string) bool { return slices.Contains(env, "COOP_LEAD=1") }
	if !isLead(launchEnv(map[string]string{}, "s", 0, true, load)) {
		t.Error("the flag did not name the lead")
	}
	if env := launchEnv(map[string]string{"COOP_LEAD": "1"}, "s", 0, false, load); slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "COOP_LEAD=") }) {
		t.Errorf("no flag, but %v", env)
	}
	cfg := config.Load(map[string]string{"COOP_LEAD": "1", "COOP_SESSION": "s"}, "", func(string) {}, t.TempDir())
	if !cfg.Lead || !mcpOptions(cfg, nil).Lead {
		t.Error("COOP_LEAD=1 does not reach the server")
	}
	if cfg := config.Load(map[string]string{"COOP_SESSION": "s"}, "", func(string) {}, t.TempDir()); cfg.Lead {
		t.Error("an agent with no flag is the lead")
	}
	// The flag goes with claude, before or after -s. With no claude on the PATH the command
	// stops there, which shows that it got as far as claude.
	t.Setenv("PATH", t.TempDir())
	for _, args := range [][]string{{"-l", "claude"}, {"-l", "-s", "build-42", "claude"}, {"-s", "build-42", "-l", "claude"}} {
		t.Setenv("COOP_SESSION", "")
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "claude is not on the PATH") {
			t.Fatalf("%v: code %d, stderr %q", args, code, errOut.String())
		}
	}
	for _, args := range [][]string{{"-l"}, {"-l", "tui"}, {"-l", "version"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || errOut.Len() == 0 {
			t.Fatalf("%v: code %d, stderr %q", args, code, errOut.String())
		}
	}
}

func TestTheOrchestratorFlagIsGoneAndAnOldHookPasses(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"--orchestrator", "claude", "pipe-1"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), `unknown command "--orchestrator"`) {
		t.Fatalf("--orchestrator: code %d stderr %q", code, errOut.String())
	}
	for _, arg := range oldHookArgs {
		if code := run([]string{"hook", arg}, &out, &errOut); code != 0 {
			t.Fatalf("hook %s: code %d", arg, code)
		}
	}
}

// setHome gives the test its own home directory: HOME on Unix, USERPROFILE on Windows. Without
// the second one, a test on Windows writes into the home directory of the developer.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

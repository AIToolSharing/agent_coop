package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServeListensAndStopsWithTheContext(t *testing.T) {
	data := t.TempDir()
	ready := make(chan string, 1)
	serveReady = func(addr string) { ready <- addr }
	t.Cleanup(func() { serveReady = nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- serve(ctx, []string{"--listen", "127.0.0.1:0", "--data", data}, &errOut) }()
	var addr string
	select {
	case addr = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not listen")
	}
	res, err := http.Get("http://" + addr + "/v1/whoami")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("GET /v1/whoami with no token: %d", res.StatusCode)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve ended with %d: %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	if _, err := os.Stat(filepath.Join(data, dbName)); err != nil {
		t.Fatalf("no database: %v", err)
	}
	if !strings.Contains(errOut.String(), "listening on "+addr) {
		t.Fatalf("stderr: %q", errOut.String())
	}
}

// joinAs makes an invite with coop invite, as on the host of the hub, and gives the token that
// the hub at base gives for it.
func joinAs(t *testing.T, base, data, machine string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run([]string{"invite", "--data", data}, &out, &errOut); code != 0 {
		t.Fatalf("invite: %s", errOut.String())
	}
	fields := strings.Fields(out.String())
	token, err := joinHub(context.Background(), http.DefaultClient, base, machine, fields[len(fields)-1])
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// The commands of the hub's host work on the database while the hub runs: an invite joins a
// machine, machines lists it, and revoke ends its token.
func TestInviteMachinesAndRevokeWorkOnARunningHub(t *testing.T) {
	data := t.TempDir()
	command := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := run(append([]string{args[0], "--data", data}, args[1:]...), &out, &errOut)
		return code, out.String(), errOut.String()
	}
	// Before the hub starts there is no database, and the command makes none.
	if code, _, stderr := command("invite"); code != 1 || !strings.Contains(stderr, "no hub on this host") {
		t.Fatalf("no hub: %d %q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(data, dbName)); !os.IsNotExist(err) {
		t.Fatalf("invite made a database: %v", err)
	}
	ready := make(chan string, 1)
	serveReady = func(addr string) { ready <- addr }
	t.Cleanup(func() { serveReady = nil })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var errOut bytes.Buffer
	go func() { done <- serve(ctx, []string{"--listen", "127.0.0.1:0", "--data", data}, &errOut) }()
	defer func() { cancel(); <-done }()
	base := "http://" + <-ready
	token := joinAs(t, base, data, "laptop")
	me, err := whoami(ctx, http.DefaultClient, base, token)
	if err != nil || me.Machine != "laptop" {
		t.Fatalf("whoami %+v %v", me, err)
	}
	if code, out, _ := command("machines"); code != 0 || !strings.HasPrefix(out, "laptop\tjoined ") || strings.Contains(out, "delete") {
		t.Fatalf("machines: %d %q", code, out)
	}
	// The install writes the join line. The code takes its place in it.
	if err := os.WriteFile(filepath.Join(data, joinLineName), []byte("sh -s -- https://hub <code>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ := command("invite", "--delete")
	inviteCode, found := strings.CutPrefix(out, "sh -s -- https://hub ")
	if code != 0 || !found || strings.Contains(out, "<") {
		t.Fatalf("invite --delete: %d %q", code, out)
	}
	if _, err := joinHub(ctx, http.DefaultClient, base, "desk", strings.TrimSpace(inviteCode)); err != nil {
		t.Fatal(err)
	}
	if _, out, _ := command("machines"); !strings.Contains(out, "desk\t") || !strings.Contains(out, "\tmay delete sessions\n") {
		t.Fatalf("machines: %q", out)
	}
	if code, _, stderr := command("revoke", "laptop"); code != 0 {
		t.Fatalf("revoke: %s", stderr)
	}
	if _, err := whoami(ctx, http.DefaultClient, base, token); !errors.Is(err, errBadToken) {
		t.Fatalf("the revoked token: %v", err)
	}
	if code, _, stderr := command("revoke", "laptop"); code != 1 || !strings.Contains(stderr, "no machine") {
		t.Fatalf("revoke again: %d %q", code, stderr)
	}
	if code, _, _ := command("revoke"); code != 2 {
		t.Fatalf("revoke with no name: %d", code)
	}
}

func TestServeRefusesAnArgument(t *testing.T) {
	var errOut bytes.Buffer
	if code := serve(context.Background(), []string{"extra"}, &errOut); code != 2 {
		t.Fatalf("code %d", code)
	}
}

// A device installs coop from its hub: `coop serve` reports its version and gives the release
// binaries of the directory dist in its data directory, or of --dist.
func TestServeGivesItsVersionAndItsBinaries(t *testing.T) {
	for name, flag := range map[string]bool{"dist in the data directory": false, "--dist": true} {
		data := t.TempDir()
		dist := filepath.Join(data, "dist")
		args := []string{"--listen", "127.0.0.1:0", "--data", data}
		if flag {
			dist = t.TempDir()
			args = append(args, "--dist", dist)
		}
		if err := os.MkdirAll(dist, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dist, "coop-linux-amd64"), []byte("the binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		var errOut bytes.Buffer
		ready := make(chan string, 1)
		serveReady = func(addr string) { ready <- addr }
		t.Cleanup(func() { serveReady = nil })
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- serve(ctx, args, &errOut) }()
		base := "http://" + <-ready
		token := joinAs(t, base, data, "mac-1")
		get := func(path string) (int, string) {
			req, _ := http.NewRequest(http.MethodGet, base+path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, _ := io.ReadAll(res.Body)
			return res.StatusCode, string(body)
		}
		if status, body := get("/dl/coop-linux-amd64"); status != 200 || body != "the binary" {
			t.Errorf("%s: the binary: %d %q", name, status, body)
		}
		if status, body := get("/v1/whoami"); status != 200 || !strings.Contains(body, `"version":"`+version+`"`) {
			t.Errorf("%s: whoami: %d %s", name, status, body)
		}
		cancel()
		<-done
	}
}

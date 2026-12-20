package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// coop tui --link prints the link of a page on this machine. The page answers until the
// command stops, and its feed has the sessions of the hub.
func TestTUILinkServesThePageOfTheSessions(t *testing.T) {
	setHome(t, t.TempDir())
	data := t.TempDir()
	ready := make(chan string, 1)
	serveReady = func(addr string) { ready <- addr }
	ctx, cancel := context.WithCancel(context.Background())
	hubDone := make(chan int, 1)
	var hubErr bytes.Buffer
	go func() { hubDone <- serve(ctx, []string{"--listen", "127.0.0.1:0", "--data", data}, &hubErr) }()
	base := "http://" + <-ready
	token := joinAs(t, base, data, "laptop")

	linkContext = ctx
	t.Cleanup(func() { linkContext, serveReady = context.Background(), nil })
	out, in := io.Pipe()
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run([]string{"tui", "--link", "--url", base, "--token", token}, in, &errOut) }()
	go func() {
		// The command prints nothing when it fails: end the read of the link then.
		code := <-done
		in.Close()
		done <- code
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("no link: %v, stderr %q", err, errOut.String())
	}
	link := strings.TrimSpace(line)
	if !strings.HasPrefix(link, "http://127.0.0.1:") || !strings.HasSuffix(link, "/") {
		t.Fatalf("the link: %q", link)
	}
	res, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), "<title>coop</title>") {
		t.Fatalf("the page: %d %q", res.StatusCode, body)
	}
	feed, err := http.Get(link + "feed")
	if err != nil {
		t.Fatal(err)
	}
	frame, err := bufio.NewReader(feed.Body).ReadString('\n')
	feed.Body.Close()
	if err != nil || !strings.HasPrefix(frame, `data: {"link":`) || !strings.Contains(frame, `"sessions":[{"sid":"*"`) {
		t.Fatalf("the feed: %q %v", frame, err)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("coop tui --link ended with %d: %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("coop tui --link did not stop")
	}
	<-hubDone
	if _, err := http.Get(link); err == nil {
		t.Fatal("the page answers after the command stopped")
	}
}

func TestTUIRefusesAnUnknownFlag(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"tui", "--link", "--open"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "unknown command") {
		t.Fatalf("code %d, stderr %q", code, errOut.String())
	}
}

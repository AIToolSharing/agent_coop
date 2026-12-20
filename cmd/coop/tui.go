package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/AIToolSharing/agent_coop/internal/admin"
	"github.com/AIToolSharing/agent_coop/internal/config"
	"github.com/AIToolSharing/agent_coop/internal/model"
	"github.com/AIToolSharing/agent_coop/internal/tui"
	"github.com/AIToolSharing/agent_coop/internal/web"
)

// linkContext ends `coop tui --link`, as an interrupt does. Tests set it.
var linkContext = context.Background()

// cmdTUI shows the sessions of the hub: in the terminal, or with --link in a page for the
// browser of this machine.
func cmdTUI(args []string, stdout, stderr io.Writer) int {
	url, token, link := "", "", false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--url" && i+1 < len(args):
			i++
			url = args[i]
		case args[i] == "--token" && i+1 < len(args):
			i++
			token = args[i]
		case args[i] == "--link":
			link = true
		default:
			return unknown("tui", stderr)
		}
	}
	warn := func(s string) { fmt.Fprintln(stderr, s) }
	cfg := config.Load(environ(), config.DefaultEnvFile(), warn, cwd())
	if url == "" {
		url = cfg.URL
	}
	if token == "" {
		token = cfg.Token
	}
	if url == "" || token == "" {
		fmt.Fprintln(stderr, "coop tui: no hub address or no token: paste a join line (sudo coop invite on the hub's server prints one)")
		return 1
	}
	client := &admin.Client{Base: url, Token: token, HTTP: hubHTTP(cfg, stderr)}
	check, stop := context.WithTimeout(context.Background(), 10*time.Second)
	err := client.Check(check)
	stop()
	var refused *admin.APIError
	switch {
	case errors.As(err, &refused):
		fmt.Fprintln(stderr, "coop tui: the hub refused this machine: "+refused.Message+". A new join line comes from sudo coop invite on the hub's server")
		return 1
	case err != nil:
		fmt.Fprintln(stderr, "coop: cannot reach "+url)
		return 1
	}
	if link {
		ctx, stop := signal.NotifyContext(linkContext, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return serveLink(ctx, client, stdout, stderr)
	}
	store := model.New()
	updates := make(chan model.Update, 256)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := tui.Options{Store: store, Updates: updates, Op: client}
	app := tui.New(o)
	p := tea.NewProgram(app)
	go func() {
		err := client.Feed(ctx, updates)
		close(updates)
		if err != nil {
			p.Send(tui.FeedError{Err: err})
		}
	}()
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := app.Err(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// serveLink serves the page of the sessions on a free port of this machine and prints its
// link, until ctx ends. Only this machine can open the link, and the link holds a secret:
// another user of the machine cannot guess it.
func serveLink(ctx context.Context, client *admin.Client, stdout, stderr io.Writer) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(stderr, "coop tui: %v\n", err)
		return 1
	}
	page := web.New(model.New())
	updates := make(chan model.Update, 256)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	feed := make(chan error, 1)
	go func() {
		err := client.Feed(ctx, updates)
		close(updates)
		feed <- err
	}()
	go page.Run(updates)
	key := rand.Text()
	srv := &http.Server{Handler: page.Handler(key), ReadHeaderTimeout: 10 * time.Second}
	// No WriteTimeout: the stream to the page lives for hours.
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer srv.Close()
	fmt.Fprintf(stdout, "http://%s/%s/\n", ln.Addr(), key)
	fmt.Fprintln(stderr, "coop tui: open the link in a browser of this machine; ctrl-c stops the page")
	select {
	case <-ctx.Done():
		return 0
	case err := <-feed:
		// The feed ends by itself only when the hub refuses the token.
		if err != nil {
			fmt.Fprintln(stderr, "coop tui:", err)
			return 1
		}
		return 0
	case err := <-done:
		fmt.Fprintf(stderr, "coop tui: %v\n", err)
		return 1
	}
}

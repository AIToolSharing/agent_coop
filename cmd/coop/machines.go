package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/store"
)

// joinLineName is the file inside the data directory that holds the join line of this hub,
// with codePlace where the code goes. deploy/install.sh writes it: only the install knows the
// address of the hub.
const (
	joinLineName = "join-line"
	codePlace    = "<code>"
)

// inviteTime is how long the code of an invite is valid.
const inviteTime = time.Hour

// openHub opens the database of the hub on this host. It makes none: a command that root runs
// before the hub started would make a database that the hub cannot open.
func openHub(data string) (*store.Store, error) {
	path := filepath.Join(data, dbName)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("%s belongs to the hub: run the command with sudo", path)
	}
	if err != nil {
		return nil, fmt.Errorf("no hub on this host (%w): run the command on the server of the hub", err)
	}
	_ = f.Close()
	return store.Open(path)
}

// hubCommand reads the flags and the nargs arguments of a command of the hub's host, and runs
// it on the database.
func hubCommand(fs *flag.FlagSet, usage string, args []string, nargs int, stderr io.Writer, do func(st *store.Store, data string) error) int {
	fs.SetOutput(io.Discard)
	data := fs.String("data", defaultDataDir(), "")
	if err := fs.Parse(args); err != nil || fs.NArg() != nargs {
		fmt.Fprintln(stderr, "usage: "+usage)
		return 2
	}
	st, err := openHub(*data)
	if err == nil {
		defer st.Close()
		err = do(st, *data)
	}
	if err != nil {
		fmt.Fprintf(stderr, "coop %s: %v\n", fs.Name(), err)
		return 1
	}
	return 0
}

// cmdInvite prints a join line with a new code. Stdout is the line and nothing else.
func cmdInvite(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("invite", flag.ContinueOnError)
	mayDelete := fs.Bool("delete", false, "")
	return hubCommand(fs, "coop invite [--delete] [--data <dir>]", args, 0, stderr, func(st *store.Store, data string) error {
		line := "coop login <hub address> " + codePlace
		b, err := os.ReadFile(filepath.Join(data, joinLineName))
		if err == nil {
			line = strings.TrimSpace(string(b))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		now := time.Now()
		code, err := st.Invite(*mayDelete, stamp(now), stamp(now.Add(inviteTime)))
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, strings.ReplaceAll(line, codePlace, code))
		fmt.Fprintln(stderr, "The line is for one machine, and works for one hour.")
		return nil
	})
}

// stamp is a time in the format of the hub's time stamps.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

// cmdMachines lists the machines that joined.
func cmdMachines(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("machines", flag.ContinueOnError)
	return hubCommand(fs, "coop machines [--data <dir>]", args, 0, stderr, func(st *store.Store, _ string) error {
		list, err := st.Machines()
		for _, m := range list {
			right := ""
			if m.MayDelete {
				right = "\tmay delete sessions"
			}
			fmt.Fprintf(stdout, "%s\tjoined %s%s\n", m.Name, m.CreatedAt, right)
		}
		return err
	})
}

// cmdRevoke ends the token of one machine. The hub closes its streams at the next ping.
func cmdRevoke(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	return hubCommand(fs, "coop revoke [--data <dir>] <machine>", args, 1, stderr, func(st *store.Store, _ string) error {
		ok, err := st.Revoke(fs.Arg(0))
		if err == nil && !ok {
			err = fmt.Errorf("no machine %q: coop machines lists them", fs.Arg(0))
		}
		if err == nil {
			fmt.Fprintf(stdout, "revoked %s\n", fs.Arg(0))
		}
		return err
	})
}

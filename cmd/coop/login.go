package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/AIToolSharing/agent_coop/internal/config"
	"github.com/AIToolSharing/agent_coop/internal/pin"
	"github.com/AIToolSharing/agent_coop/internal/wire"
)

// errBadToken: the hub answered, and refused the token.
var errBadToken = errors.New("the hub refused the token of this machine: it was revoked, or the hub is new. Paste a new join line (sudo coop invite on the hub's server)")

// hubIdentity is what the hub says of the token and of itself.
type hubIdentity struct {
	// Machine is the name under which the hub knows this machine: the part of the token
	// before the dot.
	Machine string `json:"machine"`
	// Version is the version of the hub: "" from a hub of a version that reports none.
	Version string `json:"version"`
}

// whoami asks the hub whether it accepts the token `<machine>.<secret>`: GET /v1/whoami gives
// the version of the hub, and 401 for a token that is not valid.
func whoami(ctx context.Context, c *http.Client, base, token string) (hubIdentity, error) {
	var me hubIdentity
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/whoami", nil)
	if err != nil {
		return me, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := c.Do(req)
	if err != nil {
		return me, fmt.Errorf("cannot reach %s: %w", base, err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 200:
		if err := json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&me); err != nil || !wire.IsToken(me.Machine) {
			return me, fmt.Errorf("%s gave no machine name for the token", base)
		}
		return me, nil
	case 401:
		return me, errBadToken
	case 404:
		return me, fmt.Errorf("%s is a hub of an older version: upgrade it", base)
	}
	return me, fmt.Errorf("%s answered %d", base, res.StatusCode)
}

// probeToken checks that the hub accepts the token (whoami).
func probeToken(ctx context.Context, c *http.Client, base, token string) error {
	_, err := whoami(ctx, c, base, token)
	return err
}

// splitCode gives the name of this machine and the code of the invite. The name is the
// hostname, cut at its first dot and made a name. `<machine>.<code>` names the machine itself.
func splitCode(arg, hostname string) (machine, code string, err error) {
	machine, code, named := strings.Cut(arg, ".")
	if !named {
		code = arg
		host, _, _ := strings.Cut(hostname, ".")
		if machine = config.Name(host); machine == "" {
			machine = "machine"
		}
	}
	if code == "" {
		return "", "", errors.New("the code is empty")
	}
	if !wire.IsToken(machine) {
		return "", "", fmt.Errorf("%q is not a machine name: a-z, 0-9, - and _", machine)
	}
	return machine, code, nil
}

// joinHub uses the code of an invite and gives the token of this machine: POST /v1/join.
func joinHub(ctx context.Context, c *http.Client, base, machine, code string) (string, error) {
	body, err := json.Marshal(map[string]string{"machine": machine})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/join", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+code)
	res, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach %s: %w", base, err)
	}
	defer res.Body.Close()
	var answer struct{ Token, Message string }
	_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&answer)
	switch res.StatusCode {
	case 200:
		if name, secret, _ := strings.Cut(answer.Token, "."); name != machine || secret == "" {
			return "", fmt.Errorf("%s gave no token", base)
		}
		return answer.Token, nil
	case 401:
		return "", errors.New("the hub refused the code: it is wrong, was used, or expired. Run sudo coop invite on the hub's server for a new one")
	case 404:
		return "", fmt.Errorf("%s is a hub of an older version: upgrade it", base)
	case 409:
		return "", fmt.Errorf("a machine %[1]s joined this hub before. If it is this one, run sudo coop revoke %[1]s on the hub's server. If not, take another name: coop login %[2]s <name>.<code>. The code is still valid", machine, base)
	}
	return "", fmt.Errorf("%s answered %d: %s", base, res.StatusCode, answer.Message)
}

// cmdLogin joins the hub with the code of an invite, and stores the hub address and the token
// of this machine in the credential file. It removes COOP_OPERATOR_TOKEN, the second token of coop v0.13.0 and before.
func cmdLogin(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, "usage: coop login <url> <code>")
		return 2
	}
	base := strings.TrimRight(args[0], "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		fmt.Fprintln(stderr, "the address must start with http:// or https://")
		return 2
	}
	hostname, _ := os.Hostname()
	machine, code, err := splitCode(args[1], hostname)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// A hub with a public certificate, or plain http, needs no pin. A self-signed certificate
	// is pinned by its fingerprint after the code was accepted through it. With the
	// fingerprint in COOP_CERT_SHA256 (as the hub's host shows it), login checks the
	// certificate before the code goes; without it, the first certificate is trusted.
	values := map[string]string{"COOP_URL": base, "COOP_CERT_SHA256": "", "COOP_OPERATOR_TOKEN": ""}
	token, err := joinHub(ctx, &http.Client{}, base, machine, code)
	if err != nil && pin.IsCertError(err) && strings.HasPrefix(base, "https://") {
		fp, ferr := pin.Fingerprint(ctx, base)
		if ferr != nil {
			fmt.Fprintln(stderr, ferr)
			return 1
		}
		want := environ()["COOP_CERT_SHA256"]
		if want != "" {
			w, perr := pin.Parse(want)
			if perr != nil {
				fmt.Fprintln(stderr, "COOP_CERT_SHA256:", perr)
				return 2
			}
			if w != fp {
				fmt.Fprintf(stderr, "the hub's certificate has the fingerprint\n  %s\nnot the one of COOP_CERT_SHA256\n  %s\ncoop sent no code. Another server can be between this machine and the hub.\n", pin.Format(fp), pin.Format(w))
				return 1
			}
		}
		pinned, _ := pin.Client(fp)
		if token, err = joinHub(ctx, pinned, base, machine, code); err == nil {
			values["COOP_CERT_SHA256"] = fp
			if want != "" {
				fmt.Fprintf(stdout, "the hub's certificate matches COOP_CERT_SHA256; its fingerprint is pinned for %s:\n  %s\n", base, pin.Format(fp))
			} else {
				fmt.Fprintf(stdout, "the hub's certificate is self-signed; its fingerprint is pinned for %s:\n  %s\n  compare it with the fingerprint the hub's host shows. If they differ, run sudo coop revoke there.\n", base, pin.Format(fp))
			}
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	values["COOP_TOKEN"] = token
	file := config.DefaultEnvFile()
	if err := config.UpdateEnvFile(file, values); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %s (mode 0600): this machine is %s to the hub %s\n", file, machine, base)
	fmt.Fprintln(stdout, "next:  cd <project> && coop claude   # Claude Code in the session of the git repository")
	fmt.Fprintln(stdout, "       coop tui                      # the sessions")
	return 0
}

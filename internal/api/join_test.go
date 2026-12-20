package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// join sends POST /v1/join with a code, from the address realIP behind the proxy ("" for none).
func join(t *testing.T, h *harness, code, body, realIP string) (int, map[string]string) {
	t.Helper()
	return call(t, http.MethodPost, h.base+"/v1/join", code, body, realIP)
}

func call(t *testing.T, method, url, bearer, body, realIP string) (int, map[string]string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if realIP != "" {
		req.Header.Set("X-Real-IP", realIP)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	_ = json.Unmarshal(b, &out)
	return res.StatusCode, out
}

func TestACodeJoinsOneMachineOneTime(t *testing.T) {
	dir, _ := distDir(t)
	h := startHub(t, limits{}, options{dist: dir})
	code := h.invite(false)
	// The new machine downloads coop with the code first. That does not use the code.
	for range 2 {
		if status, _, _ := get(t, h.base+"/dl/coop-linux-amd64", code); status != 200 {
			t.Fatalf("download with the code: %d", status)
		}
	}
	// The code is no token.
	for _, tok := range []string{code, "laptop." + code} {
		if status, _, _ := get(t, h.base+"/v1/whoami", tok); status != 401 {
			t.Fatalf("whoami with %q: %d", tok, status)
		}
	}
	for _, body := range []string{"", "{}", `{"machine":"Bad Name"}`, `{"machine":"a.b"}`} {
		if status, _ := join(t, h, code, body, ""); status != 422 {
			t.Fatalf("body %q: %d", body, status)
		}
	}
	status, got := join(t, h, code, `{"machine":"laptop"}`, "")
	if status != 200 || !strings.HasPrefix(got["token"], "laptop.") {
		t.Fatalf("join: %d %v", status, got)
	}
	if status, _, body := get(t, h.base+"/v1/whoami", got["token"]); status != 200 || !strings.Contains(string(body), `"machine":"laptop"`) {
		t.Fatalf("whoami: %d %s", status, body)
	}
	// A used code and a wrong code get the same answer, also for a name that joined.
	for _, bad := range []string{code, "nope", ""} {
		if status, _ := join(t, h, bad, `{"machine":"laptop"}`, ""); status != 401 {
			t.Fatalf("code %q: %d", bad, status)
		}
		if status, _, _ := get(t, h.base+"/dl/coop-linux-amd64", bad); status != 401 {
			t.Fatalf("download with code %q: %d", bad, status)
		}
	}
}

// A name that joined stays with its machine until a revoke. The refusal keeps the code.
func TestAJoinCannotTakeTheNameOfAMachine(t *testing.T) {
	h := startHub(t, limits{}, options{})
	old, code := h.token("mac"), h.invite(false)
	if status, got := join(t, h, code, `{"machine":"mac"}`, ""); status != 409 {
		t.Fatalf("a taken name: %d %v", status, got)
	}
	if status, _, _ := get(t, h.base+"/v1/whoami", old); status != 200 {
		t.Fatalf("the old machine: %d", status)
	}
	if ok, err := h.st.Revoke("mac"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	status, got := join(t, h, code, `{"machine":"mac"}`, "")
	if status != 200 {
		t.Fatalf("after the revoke: %d %v", status, got)
	}
	if status, _, _ := get(t, h.base+"/v1/whoami", old); status != 401 {
		t.Fatalf("the revoked token: %d", status)
	}
}

// A revoke ends the open streams of the machine, also when the name joins again at once. The
// other machines stay.
func TestARevokeEndsTheStreamsOfTheMachine(t *testing.T) {
	h := startHub(t, limits{}, options{})
	a := api{h.base, h.token("mac")}.stream("s", "alice")
	defer a.close()
	b := api{h.base, h.token("vps")}.stream("s", "bob")
	defer b.close()
	a.wait(t, nil)
	b.wait(t, nil)
	feed := admin{h.base, h.token("mac")}.stream()
	defer feed.close()
	wantStatus(t, 200)(feed.status(), feed.body)
	if ok, err := h.st.Revoke("mac"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := h.st.Redeem(h.invite(false), "mac", stamp(0)); err != nil {
		t.Fatal(err)
	}
	waitGone(t, h, "s.mac.alice")
	ended := make(chan struct{})
	go func() { feed.result(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the feed of the revoked machine is open")
	}
	if _, ok := h.presence("s.vps.bob"); !ok {
		t.Fatal("the revoke of mac ended the stream of vps")
	}
}

func TestOnlyAChosenMachineDeletesASession(t *testing.T) {
	h := startHub(t, limits{}, options{})
	a := api{h.base, h.token("mac")}.stream("s", "alice")
	a.wait(t, nil)
	a.close()
	waitGone(t, h, "s.mac.alice")
	plain, err := h.st.Redeem(h.invite(false), "plain", stamp(0))
	if err != nil {
		t.Fatal(err)
	}
	if m := parse[errBody](t, wantStatus(t, 403)(admin{h.base, plain}.delete("s"))).Message; !strings.Contains(m, "invite --delete") {
		t.Fatalf("message %q", m)
	}
	if ids := sessionIDs(parse[sessionList](t, jsonOf(admin{h.base, plain}.sessions())).Sessions); len(ids) != 1 {
		t.Fatalf("sessions %v: the refused machine deleted one, or cannot read", ids)
	}
	wantStatus(t, 204)(admin{h.base, h.token("chosen")}.delete("s"))
}

// After many refused logins an address waits, also with a valid token. Another address does
// not, and neither does a connection from this host with no X-Real-IP (tailscale serve).
func TestRefusedLoginsLimitTheAddress(t *testing.T) {
	h := startHub(t, limits{}, options{})
	tok := h.token("mac")
	whoami := func(tok, ip string) int {
		status, _ := call(t, http.MethodGet, h.base+"/v1/whoami", tok, "", ip)
		return status
	}
	for range 100 {
		if status := whoami(tok, "203.0.113.1"); status != 200 {
			t.Fatalf("a valid token spends the limit: %d", status)
		}
		if status := whoami("mac.wrong", ""); status != 401 {
			t.Fatalf("no address: %d", status)
		}
	}
	for _, c := range []struct{ bad, same, other string }{
		{"203.0.113.1", "203.0.113.1", "203.0.113.2"},
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", "2001:db8:1:3::1"},
	} {
		limited := false
		for range 200 {
			if limited = whoami("mac.wrong", c.bad) == 429; limited {
				break
			}
		}
		if !limited {
			t.Fatalf("%s: no limit", c.bad)
		}
		if status := whoami(tok, c.same); status != 429 {
			t.Errorf("%s after %s: %d, want 429", c.same, c.bad, status)
		}
		if status, _ := join(t, h, "guess", `{"machine":"x"}`, c.same); status != 429 {
			t.Errorf("join from %s: %d, want 429", c.same, status)
		}
		if status := whoami(tok, c.other); status != 200 {
			t.Errorf("%s after %s: %d, want 200", c.other, c.bad, status)
		}
	}
}

package store_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/AIToolSharing/agent_coop/internal/store"
	"pgregory.net/rapid"
)

// The store agrees with a simple model after any sequence of invites, joins and revokes: a
// code joins one machine one time before it expires, a name has one machine, and only the
// newest join of a name is valid.
func TestInvitesAndMachinesFollowTheModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s, _ := open(t)
		defer s.Close()
		type invite struct {
			code, expires string
			mayDelete     bool
		}
		now := "1"
		var invites []invite
		live := map[string]string{} // name to token
		right := map[string]bool{}
		var dead []string
		used := map[string]bool{}
		name := rapid.SampledFrom([]string{"a", "b"})
		rt.Repeat(map[string]func(*rapid.T){
			"invite": func(rt *rapid.T) {
				i := invite{expires: rapid.SampledFrom([]string{"2", "3", "4"}).Draw(rt, "expires"), mayDelete: rapid.Bool().Draw(rt, "delete")}
				i.code = must(s.Invite(i.mayDelete, now, i.expires))
				invites = append(invites, i)
			},
			"time": func(rt *rapid.T) { now = max(now, rapid.SampledFrom([]string{"1", "2", "3"}).Draw(rt, "now")) },
			"join": func(rt *rapid.T) {
				if len(invites) == 0 {
					rt.Skip()
				}
				i, n := rapid.SampledFrom(invites).Draw(rt, "code"), name.Draw(rt, "name")
				valid := !used[i.code] && i.expires > now
				if got := must(s.InviteValid(i.code, now)); got != valid {
					rt.Fatalf("InviteValid %v, want %v", got, valid)
				}
				tok, err := s.Redeem(i.code, n, now)
				switch {
				case !valid:
					if !errors.Is(err, store.ErrBadCode) {
						rt.Fatalf("a bad code: %v", err)
					}
				case live[n] != "":
					if !errors.Is(err, store.ErrNameTaken) {
						rt.Fatalf("a taken name: %v", err)
					}
				case err != nil:
					rt.Fatal(err)
				default:
					live[n], right[n], used[i.code] = tok, i.mayDelete, true
				}
			},
			"revoke": func(rt *rapid.T) {
				n := name.Draw(rt, "name")
				if got := must(s.Revoke(n)); got != (live[n] != "") {
					rt.Fatalf("revoke %s: %v", n, got)
				}
				if live[n] != "" {
					dead = append(dead, live[n])
					delete(live, n)
				}
			},
			"": func(rt *rapid.T) {
				if list := must(s.Machines()); len(list) != len(live) {
					rt.Fatalf("machines %+v, want %v", list, live)
				}
				for n, tok := range live {
					m, ok, err := s.VerifyToken(tok)
					if err != nil || !ok || m.Name != n || m.MayDelete != right[n] || !must(s.Joined(m)) {
						rt.Fatalf("token of %s: %+v %v %v", n, m, ok, err)
					}
				}
				for _, tok := range dead {
					if _, ok, err := s.VerifyToken(tok); ok || err != nil {
						rt.Fatalf("a revoked token is valid (%v)", err)
					}
				}
			},
		})
	})
}

// The database holds no token and no code, only hashes.
func TestTheDatabaseHoldsNoSecret(t *testing.T) {
	s, path := open(t)
	code := must(s.Invite(false, "1", "2"))
	tok := must(s.Redeem(must(s.Invite(false, "1", "2")), "mac", "1"))
	_, secret, _ := strings.Cut(tok, ".")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM machines WHERE sha256 = ?) + (SELECT COUNT(*) FROM invites WHERE sha256 = ?)`, secret, code).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d secrets in clear text (%v)", n, err)
	}
}

// A database of v0.16.0 and before has the table tokens. Its tokens must not be valid again.
func TestAnOldTokenTableOpensNothing(t *testing.T) {
	s, path := open(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The hash is of "old".
	_, err = db.Exec(`CREATE TABLE tokens (name TEXT PRIMARY KEY, sha256 TEXT, role TEXT, created_at TEXT, revoked_at TEXT);
		INSERT INTO tokens VALUES ('mac', 'cba06b5736faf67e54b07b561eae94395e774c517a7d910a54369e1263ccfbd4', 'watch', '', '')`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = must(store.Open(path))
	defer s.Close()
	if _, ok, err := s.VerifyToken("mac.old"); ok || err != nil {
		t.Fatalf("an old token is valid (%v)", err)
	}
}

package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/AIToolSharing/agent_coop/internal/wire"
)

var (
	// ErrBadCode means that no valid invite has this code: it was used, it expired, or there
	// was never one.
	ErrBadCode = errors.New("no valid invite has this code")
	// ErrNameTaken means that a machine of this name joined before.
	ErrNameTaken = errors.New("a machine of this name joined before")
)

// machineSchema has new names on purpose. A database of v0.16.0 and before has a table
// "tokens": to read it would make its old tokens valid again.
const machineSchema = `
CREATE TABLE IF NOT EXISTS machines (
	name       TEXT PRIMARY KEY,
	sha256     TEXT NOT NULL,
	may_delete INTEGER NOT NULL,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS invites (
	sha256     TEXT PRIMARY KEY,
	may_delete INTEGER NOT NULL,
	expires_at TEXT NOT NULL
);
`

// Machine is one machine that joined the hub.
type Machine struct {
	Name string
	// Hash is the hash of the secret in its token. It tells this join of the machine from a
	// later one with the same name. The secret itself is never stored.
	Hash string
	// MayDelete lets the machine delete sessions.
	MayDelete bool
	CreatedAt string
}

func sha(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Invite makes a code that one machine can use one time before expiresAt. Both times have the
// format of the hub's time stamps, which sort as text. Only the hash of the code is stored.
func (s *Store) Invite(mayDelete bool, now, expiresAt string) (string, error) {
	code := rand.Text()
	err := s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM invites WHERE expires_at <= ?`, now); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO invites (sha256, may_delete, expires_at) VALUES (?, ?, ?)`, sha(code), mayDelete, expiresAt)
		return err
	})
	return code, err
}

// InviteValid reports whether a machine can still join with the code. It does not use the code.
func (s *Store) InviteValid(code, now string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM invites WHERE sha256 = ? AND expires_at > ?`, sha(code), now).Scan(&n)
	return n == 1, err
}

// Redeem uses the code of an invite and gives the machine its token, `<name>.<secret>`.
// ErrBadCode comes before ErrNameTaken, so only a holder of a valid code learns a name.
// ErrNameTaken keeps the code valid for another name.
func (s *Store) Redeem(code, name, now string) (string, error) {
	if !wire.IsToken(name) {
		return "", fmt.Errorf("invalid machine name: %s", name)
	}
	secret := rand.Text()
	err := s.tx(func(tx *sql.Tx) error {
		var mayDelete bool
		err := tx.QueryRow(`DELETE FROM invites WHERE sha256 = ? AND expires_at > ? RETURNING may_delete`, sha(code), now).Scan(&mayDelete)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBadCode
		}
		if err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO machines (name, sha256, may_delete, created_at) VALUES (?, ?, ?, ?)`, name, sha(secret), mayDelete, now)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 1 {
			return err
		}
		return ErrNameTaken // the rollback keeps the invite
	})
	if err != nil {
		return "", err
	}
	return name + "." + secret, nil
}

// VerifyToken gives the machine of a valid token, or false.
func (s *Store) VerifyToken(token string) (Machine, bool, error) {
	name, secret, found := strings.Cut(token, ".")
	if !found || !wire.IsToken(name) || secret == "" {
		return Machine{}, false, nil
	}
	m := Machine{Name: name}
	err := s.db.QueryRow(`SELECT sha256, may_delete, created_at FROM machines WHERE name = ?`, name).Scan(&m.Hash, &m.MayDelete, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Machine{}, false, nil
	}
	if err != nil {
		return Machine{}, false, err
	}
	if subtle.ConstantTimeCompare([]byte(m.Hash), []byte(sha(secret))) != 1 {
		return Machine{}, false, nil
	}
	return m, true, nil
}

// Joined reports whether this join of the machine is still valid. After a revoke it is not,
// also when a machine of the same name joined since.
func (s *Store) Joined(m Machine) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM machines WHERE name = ? AND sha256 = ?`, m.Name, m.Hash).Scan(&n)
	return n == 1, err
}

// Machines gives every machine, by name.
func (s *Store) Machines() ([]Machine, error) {
	rs, err := s.db.Query(`SELECT name, sha256, may_delete, created_at FROM machines ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Machine
	for rs.Next() {
		var m Machine
		if err := rs.Scan(&m.Name, &m.Hash, &m.MayDelete, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rs.Err()
}

// Revoke ends the token of a machine and frees its name. It gives false for an unknown name.
func (s *Store) Revoke(name string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM machines WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

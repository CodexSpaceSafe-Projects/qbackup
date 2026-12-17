package state

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Hash frames each field independently. A path that contains a delimiter
// cannot produce the same key as two different fields.
func Hash(fields ...string) string {
	h := sha256.New()
	for _, v := range fields {
		fmt.Fprintf(h, "%d:", len(v))
		h.Write([]byte(v))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type Run struct {
	ID      string `json:"id"`
	Action  string `json:"action"`
	Status  string `json:"status"`
	Changed int64  `json:"changed"`
}

func (s *DB) Runs(uid string) ([]Run, error) {
	rows, err := s.conn.Query("SELECT id,action,status,changed FROM runs WHERE uid=? ORDER BY changed DESC,id", uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		if err = rows.Scan(&r.ID, &r.Action, &r.Status, &r.Changed); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *DB) Interrupted(uid string) error {
	// Called only while holding the account lock.
	_, err := s.conn.Exec("UPDATE runs SET status='interrupted' WHERE uid=? AND status='running'", uid)
	return err
}

func (s *DB) SaveRun(uid, id, action, status string, spec any) error {
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	_, err = s.conn.Exec(`INSERT INTO runs(uid,id,action,spec,status,changed) VALUES(?,?,?,?,?,?)
	 ON CONFLICT(uid,id) DO UPDATE SET spec=excluded.spec,status=excluded.status,changed=excluded.changed`,
		uid, id, action, s.seal("run:"+uid+":"+id, raw), status, time.Now().Unix())
	return err
}

func (s *DB) ReadRun(uid, id string, v any) error {
	var b []byte
	if err := s.conn.QueryRow("SELECT spec FROM runs WHERE uid=? AND id=? AND status<>'completed'", uid, id).Scan(&b); err != nil {
		return err
	}
	raw, err := s.open("run:"+uid+":"+id, b)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

type Checkpoint struct {
	store     *DB
	uid, slot string
}

func (s *DB) Checkpoint(uid, slot string) Checkpoint { return Checkpoint{s, uid, slot} }

func (c Checkpoint) label(identity string) string { return "transfer:" + Hash(c.uid, c.slot, identity) }

func (c Checkpoint) Load(v any) (string, error) {
	var id string
	var blob []byte
	err := c.store.conn.QueryRow("SELECT identity,sealed FROM transfers WHERE uid=? AND slot=?", c.uid, c.slot).Scan(&id, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	raw, err := c.store.open(c.label(id), blob)
	if err != nil {
		return "", err
	}
	if err = json.Unmarshal(raw, v); err != nil {
		return "", err
	}
	return id, nil
}

// Save replaces all part records atomically on an identity change or reset.
// It must never discard parts for a simple stage change.
func (c Checkpoint) Save(id string, meta any, reset bool) error {
	if id == "" {
		return errors.New("断点缺少版本标识")
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	b := c.store.seal(c.label(id), raw)
	return c.store.tx(func(t *sql.Tx) error {
		if _, e := t.Exec("DELETE FROM transfers WHERE uid=? AND slot=? AND (identity<>? OR ?)", c.uid, c.slot, id, reset); e != nil {
			return e
		}
		_, e := t.Exec(`INSERT INTO transfers(uid,slot,identity,sealed) VALUES (?,?,?,?)
		ON CONFLICT(uid,slot) DO UPDATE SET sealed=excluded.sealed`, c.uid, c.slot, id, b)
		return e
	})
}

type Part struct {
	Num    int
	Length int64
	// Upload: ETag matched to MD5. Download: SHA-256 of the durable bytes.
	Digest string
}

func (c Checkpoint) Mark(p Part) error {
	_, err := c.store.conn.Exec(`INSERT INTO parts(uid,slot,num,length,digest) VALUES(?,?,?,?,?)
	    ON CONFLICT(uid,slot,num) DO UPDATE SET length=excluded.length,digest=excluded.digest`,
		c.uid, c.slot, p.Num, p.Length, p.Digest)
	return err
}

func (c Checkpoint) Parts() (map[int]Part, error) {
	rows, err := c.store.conn.Query("SELECT num,length,digest FROM parts WHERE uid=? AND slot=?", c.uid, c.slot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[int]Part)
	for rows.Next() {
		var p Part
		if err = rows.Scan(&p.Num, &p.Length, &p.Digest); err != nil {
			return nil, err
		}
		m[p.Num] = p
	}
	return m, rows.Err()
}

func (c Checkpoint) Clear() error {
	_, err := c.store.conn.Exec("DELETE FROM transfers WHERE uid=? AND slot=?", c.uid, c.slot)
	return err
}

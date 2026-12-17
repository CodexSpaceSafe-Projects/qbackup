// Package state owns the private SQLite database. Never store an HTTP request,
// an unencrypted cookie, signed URL or upload authorization in a task or log.
package state

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	_ "github.com/ncruces/go-sqlite3/driver"
)

var (
	ErrIdentity  = errors.New("账号 UID 不一致，拒绝绑定或继续任务")
	ErrBusy      = errors.New("该账号有其他任务正在运行")
	ErrSecret    = errors.New("无法解密本地状态，请检查 master.key 与数据库是否匹配")
	aliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// PrivateProcess must run at program startup, before any SQLite connection.
// The VFS creates auxiliary WAL/SHM files using the process umask.
func PrivateProcess() { syscall.Umask(0077) }

func ValidAlias(s string) bool { return aliasPattern.MatchString(s) }

type DB struct {
	Home string
	conn *sql.DB
	aead cipher.AEAD
}

const schema = `
CREATE TABLE IF NOT EXISTS accounts (
 alias TEXT PRIMARY KEY, uid TEXT NOT NULL UNIQUE,
 cookies BLOB NOT NULL, is_default INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS one_default ON accounts(is_default) WHERE is_default=1;
CREATE TABLE IF NOT EXISTS runs (
 uid TEXT NOT NULL REFERENCES accounts(uid),
 id TEXT NOT NULL, action TEXT NOT NULL, spec BLOB NOT NULL,
 status TEXT NOT NULL, changed INTEGER NOT NULL,
 PRIMARY KEY(uid,id)
) STRICT;
CREATE TABLE IF NOT EXISTS transfers (
 uid TEXT NOT NULL REFERENCES accounts(uid),
 slot TEXT NOT NULL, identity TEXT NOT NULL, sealed BLOB NOT NULL,
 PRIMARY KEY(uid,slot)
) STRICT;
CREATE TABLE IF NOT EXISTS parts (
 uid TEXT NOT NULL, slot TEXT NOT NULL, num INTEGER NOT NULL CHECK(num>0),
 length INTEGER NOT NULL CHECK(length>=0), digest TEXT NOT NULL,
 PRIMARY KEY(uid,slot,num),
 FOREIGN KEY(uid,slot) REFERENCES transfers(uid,slot) ON DELETE CASCADE
) STRICT;
PRAGMA user_version=1;
`

// PrivateDir refuses to silently change permissions on a directory supplied
// by the user (which might accidentally be their home directory).
func PrivateDir(p string) error {
	if err := os.MkdirAll(p, 0700); err != nil {
		return err
	}
	return checkPrivate(p, true)
}

func checkPrivate(p string, dir bool) error {
	i, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if i.IsDir() != dir || (!dir && !i.Mode().IsRegular()) || i.Mode().Perm()&0077 != 0 ||
		i.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || (!dir && i.Sys().(*syscall.Stat_t).Nlink != 1) {
		return fmt.Errorf("状态目录必须属于当前用户且权限为 0700，文件须为独立的 0600 普通文件: %s", p)
	}
	return nil
}

func Open(home string) (*DB, error) {
	if home == "" {
		return nil, errors.New("没有指定状态目录")
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	if err = PrivateDir(abs); err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	// Serialize first-time initialization across processes. Account locks are
	// separate, so actual network and file operations may run concurrently.
	lock, err := lockFile(filepath.Join(abs, "init.lock"), false)
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	path := filepath.Join(abs, "state.sqlite")
	for _, name := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err = checkPrivate(name, false); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	key, err := masterKey(abs, path)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{"_pragma": {"busy_timeout(10000)", "foreign_keys(ON)", "journal_mode(WAL)", "synchronous(FULL)", "fullfsync(ON)", "trusted_schema(OFF)"}}
	// Our explicit transactions all write. Reserve the write lock up front
	// so independent accounts do not race to upgrade a read snapshot.
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &DB{Home: abs, conn: db, aead: aead}
	if err = s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *DB) init() error {
	var v int
	if err := s.conn.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > 1 {
		return errors.New("状态库来自更高版本，拒绝写入")
	}
	if v == 0 {
		return s.tx(func(t *sql.Tx) error { _, err := t.Exec(schema); return err })
	}
	return nil
}

func (s *DB) Close() error { return s.conn.Close() }

func (s *DB) tx(fn func(*sql.Tx) error) error {
	t, err := s.conn.Begin()
	if err != nil {
		return err
	}
	defer t.Rollback()
	if err = fn(t); err != nil {
		return err
	}
	return t.Commit()
}

func lockFile(path string, nonblock bool) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	flags := syscall.LOCK_EX
	if nonblock {
		flags |= syscall.LOCK_NB
	}
	if err = syscall.Flock(int(f.Fd()), flags); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return f, nil
}

func (s *DB) Lock(alias string) (*os.File, error) {
	if !ValidAlias(alias) {
		return nil, errors.New("无效账号别名")
	}
	return lockFile(filepath.Join(s.Home, "account-"+Hash(alias)+".lock"), true)
}

func masterKey(home, path string) ([]byte, error) {
	name := filepath.Join(home, "master.key")
	if err := checkPrivate(name, false); os.IsNotExist(err) {
		if st, e := os.Stat(path); e == nil && st.Size() != 0 {
			return nil, fmt.Errorf("已有数据库但缺少 master.key: %w", ErrSecret)
		} else if e != nil && !os.IsNotExist(e) {
			return nil, e
		}
		key := make([]byte, 32)
		rand.Read(key)
		defer clear(key)
		f, e := os.CreateTemp(home, ".key-*")
		if e != nil {
			return nil, e
		}
		defer os.Remove(f.Name())
		if _, e = f.Write(key); e == nil {
			e = f.Sync()
		}
		if ce := f.Close(); e == nil {
			e = ce
		}
		if e != nil {
			return nil, e
		}
		if e = os.Rename(f.Name(), name); e != nil {
			return nil, e
		}
		dir, e := os.Open(home)
		if e != nil {
			return nil, e
		}
		defer dir.Close()
		if e = dir.Sync(); e != nil {
			return nil, e
		}
	} else if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return nil, err
	}
	if len(b) != 32 {
		return nil, ErrSecret
	}
	return b, nil
}

func (s *DB) seal(label string, data []byte) []byte {
	return s.aead.Seal(nil, nil, data, []byte(label))
}
func (s *DB) open(label string, blob []byte) ([]byte, error) {
	b, err := s.aead.Open(nil, nil, blob, []byte(label))
	if err != nil {
		return nil, ErrSecret
	}
	return b, nil
}

type Account struct {
	Alias   string `json:"alias"`
	UID     string `json:"uid"`
	Default bool   `json:"default"`
}

func (s *DB) Accounts() ([]Account, error) {
	rows, err := s.conn.Query("SELECT alias,uid,is_default FROM accounts ORDER BY alias")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		var a Account
		if err = rows.Scan(&a.Alias, &a.UID, &a.Default); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *DB) Account(alias string) (Account, error) {
	var a Account
	err := s.conn.QueryRow("SELECT alias,uid,is_default FROM accounts WHERE alias=? OR (?='' AND is_default=1)", alias, alias).Scan(&a.Alias, &a.UID, &a.Default)
	return a, err
}

func (s *DB) Use(alias string) error {
	return s.tx(func(t *sql.Tx) error {
		if _, err := t.Exec("UPDATE accounts SET is_default=0 WHERE is_default=1"); err != nil {
			return err
		}
		res, err := t.Exec("UPDATE accounts SET is_default=1 WHERE alias=?", alias)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return sql.ErrNoRows
		}
		return nil
	})
}

func cookieLabel(a Account) string { return "cookies\x00" + a.Alias + "\x00" + a.UID }

func (s *DB) Cookies(a Account) ([]byte, error) {
	var b []byte
	if err := s.conn.QueryRow("SELECT cookies FROM accounts WHERE alias=? AND uid=?", a.Alias, a.UID).Scan(&b); err != nil {
		return nil, err
	}
	return s.open(cookieLabel(a), b)
}

// Bind is deliberately one-way. Neither an alias nor a UID can be rebound
// implicitly, even after reauthentication in another process.
func (s *DB) Bind(a Account, cookies []byte) error {
	if !ValidAlias(a.Alias) || a.UID == "" || len(cookies) == 0 {
		return ErrIdentity
	}
	blob := s.seal(cookieLabel(a), cookies)
	return s.tx(func(t *sql.Tx) error {
		var n int
		if err := t.QueryRow("SELECT count(*) FROM accounts WHERE (alias=? AND uid<>?) OR (uid=? AND alias<>?)", a.Alias, a.UID, a.UID, a.Alias).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrIdentity
		}
		_, err := t.Exec(`INSERT INTO accounts(alias,uid,cookies,is_default) VALUES (?,?,?,NOT EXISTS(SELECT 1 FROM accounts))
		 ON CONFLICT(alias) DO UPDATE SET cookies=excluded.cookies`, a.Alias, a.UID, blob)
		return err
	})
}

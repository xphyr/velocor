// Package audit keeps the appliance's audit log (docs/review-history.md A-1): who changed what
// through the API, and when, including sign-ins and refused requests.
//
// The log is its own bbolt file beside the configuration database, not a bucket in it: a
// database restore rolls the configuration back, and must not roll back (or erase) the record
// of who did it; configuration backups don't carry it either. Entries are kept for MaxAge, and
// at most MaxEntries of them; the oldest go first.
package audit

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Defaults for how much of the log is kept.
const (
	DefaultMaxAge     = 365 * 24 * time.Hour
	DefaultMaxEntries = 100000
)

// Results of a request.
const (
	ResultOK     = "ok"     // the change was made
	ResultDenied = "denied" // refused: bad credentials, or a role that may not do it
	ResultFailed = "failed" // refused or failed for another reason (invalid, conflict, error)
)

// Entry is one recorded request.
type Entry struct {
	Seq    uint64    `json:"seq"`
	Time   time.Time `json:"time"`
	Actor  string    `json:"actor"`          // user name, "token:<name>", or the name tried at a failed sign-in
	Role   string    `json:"role,omitempty"` // the actor's role, when known
	Remote string    `json:"remote"`         // the client's address
	// Action is the API route, e.g. "DELETE /api/v1/volumes/{id}", or "login".
	Action string `json:"action"`
	Path   string `json:"path"` // what was asked for, with its query
	// Request is the request's JSON body with secrets (passwords, tokens, keys) replaced, or a
	// note of its size when it isn't kept.
	Request json.RawMessage `json:"request,omitempty"`
	Status  int             `json:"status"`
	Result  string          `json:"result"`
	Error   string          `json:"error,omitempty"`
	// Resource is the ID of the object the answer names (the one created, for a create).
	Resource string `json:"resource,omitempty"`
}

// Query selects entries, newest first.
type Query struct {
	Before uint64 // only entries older than this one (0: from the newest)
	Limit  int    // at most this many (0: 100; at most 1000)
	Since  time.Time
	Until  time.Time
	Actor  string // exact actor
	Result string // "ok", "denied" or "failed"
	Text   string // a case-insensitive substring of the action, path or actor
}

var bucketEntries = []byte("entries")

// Log is the audit log.
type Log struct {
	db         *bolt.DB
	MaxAge     time.Duration
	MaxEntries uint64
	mu         sync.Mutex // orders appends with pruning
	now        func() time.Time
}

// Open opens (or creates) the log at path.
func Open(path string) (*Log, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open the audit log %s: %w", path, err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bucketEntries)
		return err
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open the audit log %s: %w", path, err)
	}
	return &Log{db: db, MaxAge: DefaultMaxAge, MaxEntries: DefaultMaxEntries, now: time.Now}, nil
}

// Close closes the log.
func (l *Log) Close() error { return l.db.Close() }

func key(seq uint64) []byte {
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], seq)
	return k[:]
}

// Append records e (its Seq and, if unset, its Time are filled in) and drops entries past
// the limits.
func (l *Log) Append(e *Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now().UTC()
	if e.Time.IsZero() {
		e.Time = now
	}
	e.Time = e.Time.UTC()
	return l.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketEntries)
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		e.Seq = seq
		raw, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if err := b.Put(key(seq), raw); err != nil {
			return err
		}
		return l.pruneTx(b, seq, now)
	})
}

// pruneTx deletes the oldest entries while there are more than MaxEntries or they are older
// than MaxAge. Keys are consecutive from the oldest kept one to last, so the count is their
// difference.
func (l *Log) pruneTx(b *bolt.Bucket, last uint64, now time.Time) error {
	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.First() {
		first := binary.BigEndian.Uint64(k)
		if first == last {
			return nil // never the entry just written
		}
		over := l.MaxEntries > 0 && last-first+1 > l.MaxEntries
		if !over && l.MaxAge > 0 {
			var e Entry
			if json.Unmarshal(v, &e) == nil && now.Sub(e.Time) <= l.MaxAge {
				return nil
			}
		}
		if err := c.Delete(); err != nil {
			return err
		}
	}
	return nil
}

func (q Query) matches(e *Entry) bool {
	if !q.Since.IsZero() && e.Time.Before(q.Since) {
		return false
	}
	if !q.Until.IsZero() && !e.Time.Before(q.Until) {
		return false
	}
	if q.Actor != "" && e.Actor != q.Actor {
		return false
	}
	if q.Result != "" && e.Result != q.Result {
		return false
	}
	if q.Text != "" {
		t := strings.ToLower(q.Text)
		if !strings.Contains(strings.ToLower(e.Action), t) && !strings.Contains(strings.ToLower(e.Path), t) &&
			!strings.Contains(strings.ToLower(e.Actor), t) && !strings.Contains(strings.ToLower(e.Resource), t) {
			return false
		}
	}
	return true
}

// List returns the entries q selects, newest first, and whether older ones match too (ask
// again with Before set to the last entry's Seq).
func (l *Log) List(q Query) ([]Entry, bool, error) {
	if q.Limit <= 0 {
		q.Limit = 100
	}
	q.Limit = min(q.Limit, 1000)
	out := []Entry{}
	more := false
	err := l.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketEntries).Cursor()
		var k, v []byte
		if q.Before == 0 {
			k, v = c.Last()
		} else {
			k, _ = c.Seek(key(q.Before))
			if k == nil {
				k, v = c.Last()
			} else {
				k, v = c.Prev()
			}
		}
		for ; k != nil; k, v = c.Prev() {
			var e Entry
			if err := json.Unmarshal(v, &e); err != nil {
				continue
			}
			if !q.Since.IsZero() && e.Time.Before(q.Since) {
				break // older entries are older still
			}
			if !q.matches(&e) {
				continue
			}
			if len(out) == q.Limit {
				more = true
				break
			}
			out = append(out, e)
		}
		return nil
	})
	return out, more, err
}

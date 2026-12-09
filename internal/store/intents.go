package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

// Intents (docs/review-history.md T-1): an API operation that takes several data-plane steps
// records what it is about to do before the first one and drops the record when it is done or
// undone. If velod is killed in between, the next run's reconciler finds the record and
// finishes the change or takes it back, instead of leaving a pool half made or a volume no
// record accounts for.

var bucketIntents = []byte("intents")

// IntentKind is the kind of change an intent records.
type IntentKind string

const (
	// IntentCreatePool: a pool's array and thin pool are being created (undone: the client
	// never heard of the pool).
	IntentCreatePool IntentKind = "CREATE_POOL"
	// IntentDeletePool: a pool's thin pool and arrays are being deleted (finished).
	IntentDeletePool IntentKind = "DELETE_POOL"
	// IntentAddArray: an array is being added to a pool (finished if the array was made and
	// recorded, else undone).
	IntentAddArray IntentKind = "ADD_ARRAY"
	// IntentCreateVolumes: volumes, snapshots or clones are being created (undone where no
	// record was written, or the group snapshot they are for wasn't).
	IntentCreateVolumes IntentKind = "CREATE_VOLUMES"
)

// Intent is a multi-step change begun and not yet finished.
type Intent struct {
	ID     string     `json:"id"`
	Kind   IntentKind `json:"kind"`
	PoolID string     `json:"pool_id,omitempty"`
	// ThinPool is the thin pool's name and Array the array (pool create and delete, add array).
	ThinPool   string   `json:"thin_pool,omitempty"`
	ThinPoolID string   `json:"thin_pool_uuid,omitempty"`
	Arrays     []string `json:"arrays,omitempty"`
	// Names are the volumes and snapshots of CREATE_VOLUMES by data-plane alias
	// ("<thin pool>/<record ID>").
	Names []string `json:"names,omitempty"`
	// Group is the volume group snapshot the snapshots are taken for: until its record is
	// written, they are undone with their records.
	Group string `json:"group,omitempty"`
	// Run is the velod run that began it: only another run's intents are left over.
	Run       string    `json:"run"`
	CreatedAt time.Time `json:"created_at"`
}

// PutIntent records an intent (replacing one with its ID).
func (s *BoltStore) PutIntent(in *Intent) error {
	if in.ID == "" || in.Kind == "" {
		return fmt.Errorf("%w: an intent needs an ID and a kind", ErrInvalidArgument)
	}
	if in.CreatedAt.IsZero() {
		in.CreatedAt = time.Now().UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketIntents)
		if err != nil {
			return err
		}
		return putJSON(b, []byte(in.ID), in)
	})
}

// DeleteIntent drops an intent; one that isn't there is no error.
func (s *BoltStore) DeleteIntent(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}

// ListIntents returns every intent, oldest first.
func (s *BoltStore) ListIntents() ([]*Intent, error) {
	var out []*Intent
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketIntents)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var in Intent
			if err := json.Unmarshal(v, &in); err != nil {
				return err
			}
			out = append(out, &in)
			return nil
		})
	})
	slices.SortStableFunc(out, func(a, b *Intent) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, err
}

// DropIntents removes every intent from the database file at path (not open elsewhere). A
// restored backup gets this: its intents describe changes of a past run against a data plane
// that has moved on since, where undoing one could remove a volume made later.
func DropIntents(path string) error {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(bucketIntents); err != nil && !errors.Is(err, berrors.ErrBucketNotFound) {
			return err
		}
		return nil
	})
	if cerr := db.Close(); err == nil {
		err = cerr
	}
	return err
}

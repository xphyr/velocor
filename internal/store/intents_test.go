package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestIntents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	st, err := OpenBoltStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if in, err := st.ListIntents(); err != nil || len(in) != 0 {
		t.Fatalf("new store: %v %v", in, err)
	}
	if err := st.PutIntent(&Intent{ID: "x"}); err == nil {
		t.Fatal("an intent without a kind was accepted")
	}
	t0 := time.Now().UTC()
	for i, id := range []string{"b", "a", "c"} {
		if err := st.PutIntent(&Intent{ID: id, Kind: IntentCreatePool, PoolID: "p" + id, Run: "r", CreatedAt: t0.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DeleteIntent("a"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteIntent("missing"); err != nil {
		t.Fatalf("deleting a missing intent: %v", err)
	}
	in, err := st.ListIntents()
	if err != nil || len(in) != 2 || in[0].ID != "b" || in[1].ID != "c" || in[0].PoolID != "pb" {
		t.Fatalf("listed: %+v %v", in, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := DropIntents(path); err != nil {
		t.Fatal(err)
	}
	if err := DropIntents(path); err != nil {
		t.Fatalf("again, with none: %v", err)
	}
	st, err = OpenBoltStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if in, err := st.ListIntents(); err != nil || len(in) != 0 {
		t.Fatalf("after DropIntents: %v %v", in, err)
	}
}

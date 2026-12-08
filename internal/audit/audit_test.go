package audit

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openLog(t *testing.T) *Log {
	t.Helper()
	l, err := Open(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func add(t *testing.T, l *Log, e Entry) {
	t.Helper()
	if err := l.Append(&e); err != nil {
		t.Fatal(err)
	}
}

func actors(es []Entry) string {
	var out []string
	for _, e := range es {
		out = append(out, e.Actor)
	}
	return strings.Join(out, ",")
}

func TestListNewestFirstInPages(t *testing.T) {
	l := openLog(t)
	for i := range 5 {
		add(t, l, Entry{Actor: fmt.Sprint("a", i), Action: "POST /api/v1/volumes", Result: ResultOK})
	}
	page, more, err := l.List(Query{Limit: 2})
	if err != nil || actors(page) != "a4,a3" || !more {
		t.Fatalf("first page = %s more=%v err=%v", actors(page), more, err)
	}
	page, more, _ = l.List(Query{Limit: 2, Before: page[1].Seq})
	if actors(page) != "a2,a1" || !more {
		t.Fatalf("second page = %s more=%v", actors(page), more)
	}
	page, more, _ = l.List(Query{Limit: 2, Before: page[1].Seq})
	if actors(page) != "a0" || more {
		t.Fatalf("last page = %s more=%v", actors(page), more)
	}
}

func TestListFilters(t *testing.T) {
	l := openLog(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return base.Add(48 * time.Hour) }
	add(t, l, Entry{Time: base, Actor: "admin", Action: "DELETE /api/v1/volumes/{id}", Path: "/api/v1/volumes/vol-1", Result: ResultOK})
	add(t, l, Entry{Time: base.Add(time.Hour), Actor: "token:nvw-csi", Action: "POST /api/v1/exports", Result: ResultOK, Resource: "exp-9"})
	add(t, l, Entry{Time: base.Add(2 * time.Hour), Actor: "mallory", Action: "login", Result: ResultDenied})
	for _, c := range []struct {
		q    Query
		want string
	}{
		{Query{Actor: "admin"}, "admin"},
		{Query{Result: ResultDenied}, "mallory"},
		{Query{Text: "VOL-1"}, "admin"},
		{Query{Text: "exp-9"}, "token:nvw-csi"},
		{Query{Since: base.Add(30 * time.Minute)}, "mallory,token:nvw-csi"},
		{Query{Until: base.Add(time.Hour)}, "admin"},
	} {
		got, _, err := l.List(c.q)
		if err != nil || actors(got) != c.want {
			t.Errorf("%+v: got %s (%v), want %s", c.q, actors(got), err, c.want)
		}
	}
}

func TestOldestEntriesGoFirst(t *testing.T) {
	l := openLog(t)
	l.MaxEntries = 3
	for i := range 5 {
		add(t, l, Entry{Actor: fmt.Sprint("a", i)})
	}
	got, _, _ := l.List(Query{})
	if actors(got) != "a4,a3,a2" {
		t.Fatalf("kept %s, want the newest three", actors(got))
	}

	l = openLog(t)
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	l.MaxAge = 24 * time.Hour
	add(t, l, Entry{Time: now.Add(-72 * time.Hour), Actor: "old"})
	add(t, l, Entry{Time: now.Add(-2 * time.Hour), Actor: "recent"})
	add(t, l, Entry{Actor: "new"})
	got, _, _ = l.List(Query{})
	if actors(got) != "new,recent" {
		t.Fatalf("kept %s, want those within a day", actors(got))
	}
}

func TestLogSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	add(t, l, Entry{Actor: "first"})
	_ = l.Close()
	if l, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	add(t, l, Entry{Actor: "second"})
	got, _, _ := l.List(Query{})
	if actors(got) != "second,first" || got[0].Seq != got[1].Seq+1 {
		t.Fatalf("after reopening: %+v", got)
	}
}

func TestRequestBodyHidesSecrets(t *testing.T) {
	body := `{"username":"bob","password":"hunter2","role":"ADMIN","groups":[{"chap_secret":"s3cret","name":"g"}],` +
		`"webhook":{"url":"https://hooks.example/T0/B0/xyz"},"api_key":"","mtu":9000}`
	raw := RequestBody([]byte(body), int64(len(body)))
	got := string(raw)
	for _, secret := range []string{"hunter2", "s3cret", "xyz"} {
		if strings.Contains(got, secret) {
			t.Errorf("kept %q: %s", secret, got)
		}
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v["username"] != "bob" || v["role"] != "ADMIN" || v["mtu"] != float64(9000) || v["password"] != Redacted || v["api_key"] != "" {
		t.Errorf("kept %s", got)
	}

	if got := string(RequestBody([]byte("not json"), 8)); !strings.Contains(got, "not JSON") {
		t.Errorf("non-JSON body: %s", got)
	}
	big := strings.Repeat("x", 100)
	if got := string(RequestBody([]byte(big), 1<<20)); !strings.Contains(got, "1048576 bytes, not kept") {
		t.Errorf("large body: %s", got)
	}
	if RequestBody(nil, 0) != nil {
		t.Error("an empty body is kept")
	}
}

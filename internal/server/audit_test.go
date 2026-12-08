package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/velocor/velocor/internal/audit"
	"github.com/velocor/velocor/internal/auth"
	"github.com/velocor/velocor/internal/store"
)

func TestAuditLogRecordsChangesAndSignIns(t *testing.T) {
	dir := t.TempDir()
	st, err := store.OpenBoltStore(filepath.Join(dir, "velocor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	authMgr, err := auth.NewManager(st, "test-password-123")
	if err != nil {
		t.Fatal(err)
	}
	clearMustChange(t, st)
	log, err := audit.Open(filepath.Join(dir, "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	h := New(st, nil, nil, authMgr, nil, nil, WithAuditLog(log, nil)).Handler()

	do := func(tok, method, path string, body any) (int, map[string]any) {
		var rb io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rb = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rb)
		req.RemoteAddr = "192.0.2.7:40000"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	if code, _ := do("", "POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": "wrong-password"}); code != http.StatusUnauthorized {
		t.Fatalf("bad sign-in: %d", code)
	}
	_, login := do("", "POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": "test-password-123"})
	admin, _ := login["access_token"].(string)
	if admin == "" {
		t.Fatalf("sign-in: %v", login)
	}
	// Without credentials: refused and not recorded.
	if code, _ := do("", "POST", "/api/v1/hosts", map[string]string{"name": "h"}); code != http.StatusUnauthorized {
		t.Fatalf("anonymous create: %d", code)
	}
	// Reads aren't recorded.
	do(admin, "GET", "/api/v1/pools", nil)
	code, created := do(admin, "POST", "/api/v1/auth/users", map[string]any{"username": "viewer", "password": "viewer-pass-123", "role": "READONLY"})
	if code != http.StatusCreated {
		t.Fatalf("create user: %d %v", code, created)
	}
	code, tok := do(admin, "POST", "/api/v1/auth/tokens", map[string]any{"name": "ci", "role": "READONLY"})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create token: %d %v", code, tok)
	}
	secret, _ := tok["secret_token"].(string)
	_, vl := do("", "POST", "/api/v1/auth/login", map[string]string{"username": "viewer", "password": "viewer-pass-123"})
	viewer, _ := vl["access_token"].(string)
	if code, _ := do(viewer, "DELETE", "/api/v1/auth/users/admin", nil); code != http.StatusForbidden {
		t.Fatalf("viewer deleting admin: %d", code)
	}
	if code, _ := do(viewer, "GET", "/api/v1/audit", nil); code != http.StatusForbidden {
		t.Fatalf("viewer reading the audit log: %d", code)
	}

	code, out := do(admin, "GET", "/api/v1/audit", nil)
	if code != http.StatusOK {
		t.Fatalf("audit list: %d %v", code, out)
	}
	raw, _ := json.Marshal(out["entries"])
	var entries []audit.Entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Actor+" "+e.Action+" "+e.Result)
		if e.Remote != "192.0.2.7" {
			t.Errorf("%s: remote %q", e.Action, e.Remote)
		}
	}
	want := []string{
		"viewer DELETE /api/v1/auth/users/{username} denied",
		"viewer login ok",
		"admin POST /api/v1/auth/tokens ok",
		"admin POST /api/v1/auth/users ok",
		"admin login ok",
		"admin login denied",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("entries:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	all := string(raw)
	for _, s := range []string{"wrong-password", "test-password-123", "viewer-pass-123", secret} {
		if s != "" && strings.Contains(all, s) {
			t.Errorf("the audit log holds a secret %q", s)
		}
	}
	if !strings.Contains(string(entries[3].Request), `"username":"viewer"`) || !strings.Contains(string(entries[3].Request), audit.Redacted) {
		t.Errorf("create user request kept as %s", entries[3].Request)
	}
	if entries[2].Resource == "" || entries[0].Error == "" || entries[0].Path != "/api/v1/auth/users/admin" {
		t.Errorf("token entry %+v / denied entry %+v", entries[2], entries[0])
	}

	// Filters.
	code, out = do(admin, "GET", "/api/v1/audit?result=denied&limit=1", nil)
	if es, _ := out["entries"].([]any); code != http.StatusOK || len(es) != 1 || out["more"] != true {
		t.Fatalf("filtered: %d %v", code, out)
	}
	if code, _ := do(admin, "GET", "/api/v1/audit?since=yesterday", nil); code != http.StatusBadRequest {
		t.Fatalf("bad since: %d", code)
	}
}

func TestWithoutAuditLogTheAPIWorksAndWarns(t *testing.T) {
	st, err := store.OpenBoltStore(filepath.Join(t.TempDir(), "velocor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	authMgr, err := auth.NewManager(st, "test-password-123")
	if err != nil {
		t.Fatal(err)
	}
	clearMustChange(t, st)
	srv := New(st, nil, nil, authMgr, nil, nil, WithAuditLog(nil, io.ErrUnexpectedEOF))
	if w := strings.Join(srv.warnings(), "\n"); !strings.Contains(w, "audit log couldn't be opened") {
		t.Fatalf("warnings: %s", w)
	}
	tok, err := authMgr.LoginSession("admin", "test-password-123")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/audit", nil)
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("audit list without a log: %d %s", w.Code, w.Body)
	}
}

func TestActionVerb(t *testing.T) {
	for _, c := range [][3]string{
		{"POST /api/v1/disks/", "/api/v1/disks/ssd-1:claim", "POST /api/v1/disks/{id}:claim"},
		{"POST /api/v1/volumes/", "/api/v1/volumes/vol-1:snapshot", "POST /api/v1/volumes/{id}:snapshot"},
		{"POST /api/v1/snapshots/", "/api/v1/snapshots/snap-1", "POST /api/v1/snapshots/{id}"},
		{"DELETE /api/v1/volumes/{id}", "/api/v1/volumes/vol-1", "DELETE /api/v1/volumes/{id}"},
		{"login", "/api/v1/auth/login", "login"},
	} {
		if got := actionVerb(c[0], c[1]); got != c[2] {
			t.Errorf("%s %s: %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

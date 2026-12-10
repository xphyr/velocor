package server

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) lines(msg string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range strings.Split(l.b.String(), "\n") {
		if strings.Contains(line, "msg=\""+msg+"\"") {
			out = append(out, line)
		}
	}
	return out
}

// A server error is logged with its cause, for reads (which the audit log doesn't record) and
// changes alike; refused requests aren't.
func TestServerErrorsAreLogged(t *testing.T) {
	h := newHarness(t)
	var buf logBuffer
	h.srv.logger = slog.New(slog.NewTextHandler(&buf, nil))
	h.addDisk("d1", "0000:01:00.0")
	h.addDisk("d2", "0000:02:00.0")
	pool := h.pool("p", "RAID1", "d1", "d2")

	h.fake.Fail("IOStats", 1)
	h.expect(h.do("GET", "/api/v1/system/iostats", h.admin, nil))(http.StatusInternalServerError)
	h.fake.Fail("CreateVolume", 1)
	h.expect(h.do("POST", "/api/v1/volumes", h.admin, map[string]any{"name": "v", "pool_id": pool, "size_bytes": 1 << 30}))(http.StatusInternalServerError)
	h.expect(h.do("GET", "/api/v1/volumes/vol-none", h.admin, nil))(http.StatusNotFound)

	// Logged once the handler returns, which may be just after the client has the answer.
	var got []string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if got = buf.lines("request failed"); len(got) >= 2 {
			break
		}
	}
	if len(got) != 2 {
		t.Fatalf("logged %d server errors, want 2: %q", len(got), got)
	}
	for i, want := range []string{"method=GET path=/api/v1/system/iostats status=500", "method=POST path=/api/v1/volumes status=500"} {
		if !strings.Contains(got[i], want) || !strings.Contains(got[i], "level=ERROR") || !strings.Contains(got[i], "err=") {
			t.Errorf("line %d: %s, want %q and its error", i, got[i], want)
		}
	}
}

// writeError finds the request's writer under the audit log's.
func TestNoteErrorThroughWrappers(t *testing.T) {
	rw := &requestWriter{ResponseWriter: httptest.NewRecorder()}
	writeError(&auditWriter{ResponseWriter: rw}, errors.New("the thin pool is gone"))
	if rw.status != http.StatusInternalServerError || rw.err == nil || rw.err.Error() != "the thin pool is gone" {
		t.Fatalf("status %d, err %v", rw.status, rw.err)
	}
}

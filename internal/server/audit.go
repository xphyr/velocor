package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velocor/velocor/internal/audit"
	"github.com/velocor/velocor/internal/store"
)

// The audit log (docs/review-history.md A-1) records every API request that changes
// something, every sign-in attempt and every database download, with who made it, from
// where, what was asked (the body, secrets replaced) and how it ended. Reads aren't recorded.
// Requests without valid credentials aren't either, except sign-ins: they change nothing,
// and anyone can send them, so they could flood the log.

// WithAuditLog gives the audit log; openErr is why it couldn't be opened (status warns).
func WithAuditLog(l *audit.Log, openErr error) Option {
	return func(s *Server) { s.audit, s.auditErr = l, openErr }
}

const auditContextKey contextKey = "audit"

// auditCaller is filled in while a recorded request is served: withAuth names the caller,
// the sign-in handler the user name tried.
type auditCaller struct {
	actor string
	role  string
}

func auditCallerFrom(ctx context.Context) *auditCaller {
	c, _ := ctx.Value(auditContextKey).(*auditCaller)
	return c
}

// audited says whether a request is recorded.
func audited(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return r.URL.Path == "/api/v1/system/backup" // the database holds password hashes
	case http.MethodOptions:
		return false
	}
	return true
}

// bodyTee keeps the start of a request body as the handler reads it.
type bodyTee struct {
	io.ReadCloser
	kept  bytes.Buffer
	total int64
}

func (t *bodyTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.total += int64(n)
		if room := audit.MaxRequestBytes + 1 - t.kept.Len(); room > 0 {
			t.kept.Write(p[:min(n, room)])
		}
	}
	return n, err
}

// maxAnswerBytes is how much of an answer is kept to find its error or the object it names.
const maxAnswerBytes = 64 << 10

// auditWriter notes the status and the start of the answer.
type auditWriter struct {
	http.ResponseWriter
	status int
	answer bytes.Buffer
}

func (w *auditWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *auditWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if room := maxAnswerBytes - w.answer.Len(); room > 0 {
		w.answer.Write(p[:min(len(p), room)])
	}
	return w.ResponseWriter.Write(p)
}

func (w *auditWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *auditWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// serveAudited serves a request and records it.
func (s *Server) serveAudited(w http.ResponseWriter, r *http.Request, serve func(http.ResponseWriter, *http.Request)) {
	caller := &auditCaller{}
	r = r.WithContext(context.WithValue(r.Context(), auditContextKey, caller))
	tee := &bodyTee{ReadCloser: r.Body}
	r.Body = tee
	aw := &auditWriter{ResponseWriter: w}
	start := time.Now()
	serve(aw, r)

	status := aw.status
	if status == 0 {
		status = http.StatusOK
	}
	login := r.Pattern == "POST /api/v1/auth/login"
	if caller.actor == "" && !login {
		return // no valid credentials: nothing changed
	}
	if status == http.StatusTooManyRequests && login {
		return // sign-ins already blocked for this address or user
	}
	e := &audit.Entry{
		Time:   start,
		Actor:  truncate(caller.actor, 128),
		Role:   caller.role,
		Remote: clientIP(r),
		Action: r.Pattern,
		Path:   r.URL.Path,
		Status: status,
	}
	if login {
		e.Action = "login"
	} else if !slices.Contains([]string{"POST /api/v1/auth/password", restoreRoute}, r.Pattern) {
		e.Request = audit.RequestBody(tee.kept.Bytes(), tee.total)
	}
	if e.Action == "" {
		e.Action = r.Method + " " + r.URL.Path // no route matched
	}
	e.Action = actionVerb(e.Action, r.URL.Path)
	if r.URL.RawQuery != "" {
		e.Path += "?" + r.URL.RawQuery
	}
	switch {
	case status < 400:
		e.Result = audit.ResultOK
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Result = audit.ResultDenied
	default:
		e.Result = audit.ResultFailed
	}
	if strings.HasPrefix(aw.Header().Get("Content-Type"), "application/json") {
		e.Error, e.Resource = answerFacts(aw.answer.Bytes(), status)
	}
	if err := s.audit.Append(e); err != nil {
		s.logger.Error("audit log write failed", "err", err, "actor", e.Actor, "action", e.Action, "path", e.Path)
	}
	s.logger.Info("audit", "actor", e.Actor, "remote", e.Remote, "action", e.Action, "path", e.Path,
		"status", e.Status, "result", e.Result, "resource", e.Resource)
}

// answerFacts picks an answer's error message, or the ID of the object it names (its own
// "id", else the first field, by name, that is an object with one).
func answerFacts(answer []byte, status int) (errMsg, resource string) {
	var top map[string]json.RawMessage
	if json.Unmarshal(answer, &top) != nil {
		return "", ""
	}
	if status >= 400 {
		var msg string
		_ = json.Unmarshal(top["error"], &msg)
		return truncate(msg, 500), ""
	}
	idOf := func(raw json.RawMessage) string {
		var obj struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &obj) != nil {
			return ""
		}
		return obj.ID
	}
	if id := idOf(answer); id != "" {
		return "", id
	}
	names := make([]string, 0, len(top))
	for k := range top {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		if id := idOf(top[k]); id != "" {
			return "", id
		}
	}
	return "", ""
}

// actionVerb names the action of a prefix route ("POST /api/v1/disks/") that serves
// "<collection>/{id}:<verb>" paths: "POST /api/v1/disks/{id}:claim".
func actionVerb(action, path string) string {
	method, prefix, ok := strings.Cut(action, " ")
	if !ok || !strings.HasSuffix(prefix, "/") {
		return action
	}
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return action
	}
	_, verb, ok := strings.Cut(rest, ":")
	if !ok || verb == "" || strings.Contains(verb, "/") {
		return action + "{id}"
	}
	return method + " " + prefix + "{id}:" + verb
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// restoreRoute's body is a database, not a request worth keeping.
const restoreRoute = "POST " + restorePath

// noteAuditCaller records the authenticated caller for the audit log.
func noteAuditCaller(ctx context.Context, actor string, role store.Role) {
	if c := auditCallerFrom(ctx); c != nil {
		c.actor, c.role = actor, string(role)
	}
}

// handleListAudit: GET /api/v1/audit[?before=&limit=&since=&until=&actor=&result=&q=]. since
// and until take a time (RFC 3339) or an age ("24h").
func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	if s.audit == nil {
		msg := "the audit log isn't available"
		if s.auditErr != nil {
			msg += ": " + s.auditErr.Error()
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": msg})
		return
	}
	v := r.URL.Query()
	q := audit.Query{Actor: v.Get("actor"), Result: v.Get("result"), Text: v.Get("q")}
	var err error
	if b := v.Get("before"); b != "" {
		if q.Before, err = strconv.ParseUint(b, 10, 64); err != nil {
			writeError(w, fmt.Errorf("%w: before must be an entry's seq", store.ErrInvalidArgument))
			return
		}
	}
	if l := v.Get("limit"); l != "" {
		if q.Limit, err = strconv.Atoi(l); err != nil || q.Limit < 1 {
			writeError(w, fmt.Errorf("%w: limit must be 1..1000", store.ErrInvalidArgument))
			return
		}
	}
	for _, p := range []struct {
		name string
		dst  *time.Time
	}{{"since", &q.Since}, {"until", &q.Until}} {
		if *p.dst, err = parseWhen(v.Get(p.name)); err != nil {
			writeError(w, fmt.Errorf("%w: %s: %v", store.ErrInvalidArgument, p.name, err))
			return
		}
	}
	switch q.Result {
	case "", audit.ResultOK, audit.ResultDenied, audit.ResultFailed:
	default:
		writeError(w, fmt.Errorf("%w: result must be ok, denied or failed", store.ErrInvalidArgument))
		return
	}
	entries, more, err := s.audit.List(q)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":     entries,
		"more":        more,
		"keep_days":   int(s.audit.MaxAge / (24 * time.Hour)),
		"max_entries": s.audit.MaxEntries,
	})
}

// parseWhen reads a time (RFC 3339) or an age before now ("24h", "7d").
func parseWhen(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n >= 0 {
			return time.Now().Add(-time.Duration(n) * 24 * time.Hour), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return time.Time{}, fmt.Errorf("%q is neither a time (RFC 3339) nor an age (24h, 7d)", s)
	}
	return time.Now().Add(-d), nil
}

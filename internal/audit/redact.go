package audit

import (
	"encoding/json"
	"fmt"
	"strings"
)

// MaxRequestBytes is the largest request body kept in an entry; a larger one is noted by size.
const MaxRequestBytes = 4096

// Redacted replaces a secret's value in a kept request.
const Redacted = "(redacted)"

// secretWords mark a JSON field whose value is a secret, wherever it is in the body.
var secretWords = []string{"password", "secret", "token", "key", "credential", "chap", "auth", "url", "smtp"}

// IsSecretField reports whether a JSON field's value must not be kept.
func IsSecretField(name string) bool {
	n := strings.ToLower(name)
	for _, w := range secretWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// RequestBody returns what an entry keeps of a request body: the JSON with every secret
// field's value replaced, or a note when the body isn't JSON or is too large (total is the
// body's full size; body may hold only its start).
func RequestBody(body []byte, total int64) json.RawMessage {
	if total == 0 || len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	note := func(s string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"note": s})
		return raw
	}
	if total > MaxRequestBytes || int64(len(body)) < total {
		return note(fmt.Sprintf("%d bytes, not kept", total))
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return note(fmt.Sprintf("%d bytes, not JSON", total))
	}
	raw, err := json.Marshal(redact(v))
	if err != nil {
		return note(fmt.Sprintf("%d bytes", total))
	}
	return raw
}

func redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if IsSecretField(k) && x != nil && x != "" {
				t[k] = Redacted
				continue
			}
			t[k] = redact(x)
		}
	case []any:
		for i := range t {
			t[i] = redact(t[i])
		}
	}
	return v
}

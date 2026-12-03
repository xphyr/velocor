// Package chap checks host authentication credentials, shared by velod and the CSI driver:
// iSCSI CHAP (RFC 7143) names and secrets, and NVMe in-band authentication (DH-HMAC-CHAP)
// keys in their "DHHC-1" text form (NVMe Base Specification 2.0, 8.13.5.8; what
// `nvme gen-dhchap-key` prints and nvmet's configfs takes).
//
// Authentication is optional throughout: an initiator group without credentials lets its
// initiators in by name alone, as before.
package chap

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
)

// Limits: LIO keeps CHAP names and secrets in 256-byte buffers (with the NUL). RFC 7143
// (12.1.3) wants secrets of at least 96 bits, i.e. 12 bytes of random text; Microsoft's
// initiator takes 12 to 16 characters.
const (
	MaxLen        = 255
	MinSecretLen  = 12
	maxNVMeKeyLen = 64
)

// ValidateUser checks a CHAP name: printable ASCII without spaces.
func ValidateUser(field, user string) error {
	if user == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	return printable(field, user)
}

// ValidateSecret checks a CHAP secret: 12 to 255 printable ASCII characters without spaces.
func ValidateSecret(field, secret string) error {
	if len(secret) < MinSecretLen {
		return fmt.Errorf("%s must be at least %d characters", field, MinSecretLen)
	}
	return printable(field, secret)
}

func printable(field, v string) error {
	if len(v) > MaxLen {
		return fmt.Errorf("%s is longer than %d characters", field, MaxLen)
	}
	for _, r := range v {
		if r <= ' ' || r > '~' {
			return fmt.Errorf("%s may hold printable ASCII characters only, without spaces", field)
		}
	}
	return nil
}

// ValidateNVMeKey checks a DH-HMAC-CHAP key: "DHHC-1:<hh>:<base64 of the key and its CRC-32>:",
// where hh is 00 (key used as is: 32, 48 or 64 bytes), 01 (32 bytes, SHA-256), 02 (48, SHA-384)
// or 03 (64, SHA-512).
func ValidateNVMeKey(field, key string) error {
	rest, ok := strings.CutPrefix(key, "DHHC-1:")
	if !ok || len(rest) < 4 || rest[2] != ':' || !strings.HasSuffix(rest, ":") {
		return fmt.Errorf("%s must look like DHHC-1:00:<base64>: (as `nvme gen-dhchap-key` prints)", field)
	}
	raw, err := base64.StdEncoding.DecodeString(rest[3 : len(rest)-1])
	if err != nil {
		return fmt.Errorf("%s: the key isn't base64: %v", field, err)
	}
	n := len(raw) - 4
	want := map[string][]int{"00": {32, 48, 64}, "01": {32}, "02": {48}, "03": {64}}[rest[:2]]
	if want == nil {
		return fmt.Errorf("%s: unknown key transformation %q (00 to 03)", field, rest[:2])
	}
	if n < 0 || !contains(want, n) {
		return fmt.Errorf("%s: a %d-byte key doesn't fit transformation %s", field, max(n, 0), rest[:2])
	}
	if binary.LittleEndian.Uint32(raw[n:]) != crc32.ChecksumIEEE(raw[:n]) {
		return fmt.Errorf("%s: the key's checksum doesn't match (mistyped?)", field)
	}
	return nil
}

func contains(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// NVMeKey formats key (32, 48 or 64 bytes) as an untransformed DHHC-1 key.
func NVMeKey(key []byte) string {
	if len(key) > maxNVMeKeyLen {
		key = key[:maxNVMeKeyLen]
	}
	buf := binary.LittleEndian.AppendUint32(append([]byte(nil), key...), crc32.ChecksumIEEE(key))
	return "DHHC-1:00:" + base64.StdEncoding.EncodeToString(buf) + ":"
}

// DeriveNVMeKey makes a DH-HMAC-CHAP key from a CHAP secret, so one secret serves both
// protocols (the CSI driver's): HMAC-SHA-256 of label under the secret. Different labels give
// unrelated keys (the host's and the controller's).
func DeriveNVMeKey(secret, label string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("velocor dh-hmac-chap " + label))
	return NVMeKey(m.Sum(nil))
}

// Credentials are an initiator's: iSCSI CHAP, with the target's own for mutual CHAP, and NVMe
// DH-HMAC-CHAP keys, the controller's for bidirectional authentication. Any part may be empty.
type Credentials struct {
	User         string
	Secret       string
	MutualUser   string
	MutualSecret string
	NVMeKey      string
	NVMeCtrlKey  string
}

// Validate checks the parts that are set and how they go together: a mutual (target) secret
// needs the initiator's, and must differ from it (RFC 7143 12.1.3); so must the NVMe keys.
func (c Credentials) Validate() error {
	if (c.User == "") != (c.Secret == "") {
		return fmt.Errorf("chap_user and chap_secret go together")
	}
	if (c.MutualUser == "") != (c.MutualSecret == "") {
		return fmt.Errorf("mutual_chap_user and mutual_chap_secret go together")
	}
	if c.MutualUser != "" && c.User == "" {
		return fmt.Errorf("mutual CHAP needs chap_user and chap_secret too")
	}
	if c.NVMeCtrlKey != "" && c.NVMeKey == "" {
		return fmt.Errorf("nvme_dhchap_ctrl_key needs nvme_dhchap_key too")
	}
	checks := []error{}
	if c.User != "" {
		checks = append(checks, ValidateUser("chap_user", c.User), ValidateSecret("chap_secret", c.Secret))
	}
	if c.MutualUser != "" {
		checks = append(checks, ValidateUser("mutual_chap_user", c.MutualUser), ValidateSecret("mutual_chap_secret", c.MutualSecret))
		if c.MutualSecret == c.Secret {
			checks = append(checks, fmt.Errorf("mutual_chap_secret must differ from chap_secret"))
		}
	}
	if c.NVMeKey != "" {
		checks = append(checks, ValidateNVMeKey("nvme_dhchap_key", c.NVMeKey))
	}
	if c.NVMeCtrlKey != "" {
		checks = append(checks, ValidateNVMeKey("nvme_dhchap_ctrl_key", c.NVMeCtrlKey))
		if c.NVMeCtrlKey == c.NVMeKey {
			checks = append(checks, fmt.Errorf("nvme_dhchap_ctrl_key must differ from nvme_dhchap_key"))
		}
	}
	for _, err := range checks {
		if err != nil {
			return err
		}
	}
	return nil
}

// Empty reports whether no credential is set.
func (c Credentials) Empty() bool { return c == Credentials{} }

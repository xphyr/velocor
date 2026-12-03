package chap

import (
	"strings"
	"testing"
)

func TestValidateNVMeKey(t *testing.T) {
	good := []string{
		// Printed by nvme-cli 2.x (`nvme gen-dhchap-key [-m 1|3] -n <host NQN>`).
		"DHHC-1:00:AjWCKJ6y/KNoAHgUo80I+QifPQ+r9p13MXA8LUuO5DWxNp4t:",
		"DHHC-1:01:k89XYsT8iEf+Ew/F3qJoNFVjS8bHaKJSyWj5K2FghOXbBISh:",
		"DHHC-1:03:Km4+QrydO2/4uyhM3v0CCQT2BKGfRDXSXOXnp4r5LacSeNfcEUXApnGHMahnwjtgqXBMT/4mSlOyuqVB28X9GKTReeQ=:",
		NVMeKey(make([]byte, 32)),
		NVMeKey(make([]byte, 48)),
		NVMeKey(make([]byte, 64)),
		DeriveNVMeKey("a-chap-secret-123", "host"),
	}
	for _, k := range good {
		if err := ValidateNVMeKey("k", k); err != nil {
			t.Errorf("%s: %v", k, err)
		}
	}
	k := NVMeKey([]byte(strings.Repeat("x", 32)))
	flipped := k[:12] + string(rune(k[12]^1)) + k[13:]
	bad := map[string]string{
		"prefix":    strings.Replace(k, "DHHC-1", "DHHC-2", 1),
		"no colon":  strings.TrimSuffix(k, ":"),
		"transform": strings.Replace(k, ":00:", ":07:", 1),
		"length":    strings.Replace(k, ":00:", ":02:", 1), // 32 bytes under SHA-384
		"checksum":  flipped,
		"base64":    "DHHC-1:00:!!!!:",
	}
	for name, k := range bad {
		if err := ValidateNVMeKey("k", k); err == nil {
			t.Errorf("%s: %s accepted", name, k)
		}
	}
}

func TestDeriveNVMeKey(t *testing.T) {
	a, b := DeriveNVMeKey("secret-one-12", "host"), DeriveNVMeKey("secret-one-12", "ctrl")
	if a == b || a != DeriveNVMeKey("secret-one-12", "host") || a == DeriveNVMeKey("secret-two-12", "host") {
		t.Fatalf("derivation: %s %s", a, b)
	}
}

func TestCredentialsValidate(t *testing.T) {
	ok := []Credentials{
		{},
		{User: "u", Secret: "123456789012"},
		{User: "u", Secret: "123456789012", MutualUser: "t", MutualSecret: "abcdefghijkl"},
		{NVMeKey: NVMeKey(make([]byte, 32))},
		{NVMeKey: NVMeKey(make([]byte, 32)), NVMeCtrlKey: NVMeKey(make([]byte, 48))},
	}
	for _, c := range ok {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := map[string]Credentials{
		"user only":      {User: "u"},
		"short secret":   {User: "u", Secret: "short"},
		"space":          {User: "a b", Secret: "123456789012"},
		"mutual alone":   {MutualUser: "t", MutualSecret: "abcdefghijkl"},
		"mutual same":    {User: "u", Secret: "123456789012", MutualUser: "t", MutualSecret: "123456789012"},
		"ctrl key alone": {NVMeCtrlKey: NVMeKey(make([]byte, 32))},
		"same keys":      {NVMeKey: NVMeKey(make([]byte, 32)), NVMeCtrlKey: NVMeKey(make([]byte, 32))},
		"bad key":        {NVMeKey: "DHHC-1:00:abc:"},
	}
	for name, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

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

	"github.com/velocor/velocor/internal/auth"
	"github.com/velocor/velocor/internal/chap"
	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/secrets"
	"github.com/velocor/velocor/internal/store"
)

// groupAPI runs a server with (box non-nil) or without a secret key and returns a request helper
// that also hands back the raw body.
func groupAPI(t *testing.T, box *secrets.Box) (*store.BoltStore, func(method, path string, body any) (int, map[string]any, string)) {
	t.Helper()
	st, err := store.OpenBoltStore(filepath.Join(t.TempDir(), "groups.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	authMgr, err := auth.NewManager(st, "bootstrap-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	clearMustChange(t, st)
	ts := httptest.NewServer(New(st, nil, nil, authMgr, nil, nil, WithSecrets(box)).Handler())
	t.Cleanup(ts.Close)
	jwt, _, _, err := authMgr.Login("admin", "bootstrap-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	return st, func(method, path string, body any) (int, map[string]any, string) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, r)
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, string(raw)
	}
}

func TestInitiatorGroupCredentials(t *testing.T) {
	box, err := secrets.New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st, do := groupAPI(t, box)
	nvmeKey := chap.NVMeKey(bytes.Repeat([]byte{1}, 32))
	ctrlKey := chap.NVMeKey(bytes.Repeat([]byte{2}, 32))

	// No credentials: works as ever, nothing required.
	code, resp, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "plain", "initiator_iqns": []string{"iqn.2026-01.x:plain"}})
	if code != http.StatusCreated {
		t.Fatalf("plain group: %d %v", code, resp)
	}

	code, resp, raw := do("POST", "/api/v1/initiator-groups", map[string]any{
		"name": "secure", "initiator_iqns": []string{"iqn.2026-01.x:a"}, "host_nqns": []string{"nqn.2026-01.x:a"},
		"chap_user": "user-a", "chap_secret": "chap-secret-123", "mutual_chap_user": "tgt", "mutual_chap_secret": "target-secret-1",
		"nvme_dhchap_key": nvmeKey, "nvme_dhchap_ctrl_key": ctrlKey,
	})
	if code != http.StatusCreated {
		t.Fatalf("group with credentials: %d %v", code, resp)
	}
	for _, leak := range []string{"chap-secret-123", "target-secret-1", nvmeKey, ctrlKey, "_encrypted"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the response shows %q", leak)
		}
	}
	g := resp["initiator_group"].(map[string]any)
	for _, f := range []string{"chap_secret_set", "mutual_chap_secret_set", "nvme_dhchap_key_set", "nvme_dhchap_ctrl_key_set"} {
		if g[f] != true {
			t.Errorf("%s = %v", f, g[f])
		}
	}
	id := g["id"].(string)
	stored, err := st.GetInitiatorGroup(id)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored.CHAPSecretEncrypted, []byte("chap-secret")) {
		t.Fatal("stored in the clear")
	}
	c, err := dataplane.OpenCredentials(box, stored)
	if err != nil || c.Secret != "chap-secret-123" || c.MutualSecret != "target-secret-1" || c.NVMeKey != nvmeKey || c.NVMeCtrlKey != ctrlKey {
		t.Fatalf("opened: %+v %v", c, err)
	}
	if _, err := dataplane.OpenCredentials(mustBox(t, 9), stored); err == nil {
		t.Fatal("opened with another appliance's key")
	}

	// The two parts change independently; an empty user or key turns a part off.
	if code, resp, _ := do("PATCH", "/api/v1/initiator-groups/"+id, map[string]any{"nvme_dhchap_key": ""}); code != http.StatusOK {
		t.Fatalf("clear NVMe keys: %d %v", code, resp)
	}
	stored, _ = st.GetInitiatorGroup(id)
	if stored.NVMeAuth || stored.NVMeKeyEncrypted != nil || stored.NVMeCtrlKeyEncrypted != nil || stored.CHAPUser != "user-a" || stored.CHAPSecretEncrypted == nil {
		t.Fatalf("after clearing NVMe keys: %+v", stored)
	}
	if code, resp, _ := do("PATCH", "/api/v1/initiator-groups/"+id, map[string]any{"chap_user": ""}); code != http.StatusOK {
		t.Fatalf("clear CHAP: %d %v", code, resp)
	}
	stored, _ = st.GetInitiatorGroup(id)
	if stored.HasCredentials() || stored.CHAPSecretEncrypted != nil || stored.MutualCHAPSecretEncrypted != nil {
		t.Fatalf("after clearing CHAP: %+v", stored)
	}

	for name, body := range map[string]map[string]any{
		"short secret":   {"chap_user": "u", "chap_secret": "short"},
		"user only":      {"chap_user": "u"},
		"mutual alone":   {"mutual_chap_user": "t", "mutual_chap_secret": "target-secret-1"},
		"bad key":        {"nvme_dhchap_key": "DHHC-1:00:nope:"},
		"ctrl key alone": {"nvme_dhchap_ctrl_key": ctrlKey},
	} {
		if code, _, _ := do("PATCH", "/api/v1/initiator-groups/"+id, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}

	// NVMe keys belong to a host: a host with keys can be in one group only.
	if code, resp, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "k1", "host_nqns": []string{"nqn.2026-01.x:shared"}, "nvme_dhchap_key": nvmeKey}); code != http.StatusCreated {
		t.Fatalf("k1: %d %v", code, resp)
	}
	if code, _, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "k2", "host_nqns": []string{"nqn.2026-01.x:shared"}}); code != http.StatusBadRequest {
		t.Errorf("a second group for a host with keys: %d, want 400", code)
	}
	// iSCSI CHAP is per target and initiator, so an IQN may be in several groups.
	if code, resp, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "i2", "initiator_iqns": []string{"iqn.2026-01.x:plain"}, "chap_user": "u", "chap_secret": "chap-secret-123"}); code != http.StatusCreated {
		t.Errorf("an IQN in a second group with CHAP: %d %v", code, resp)
	}
}

// Without a secret key, credentials are refused; groups without them work.
func TestInitiatorGroupCredentialsNeedAKey(t *testing.T) {
	_, do := groupAPI(t, nil)
	if code, _, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "g", "initiator_iqns": []string{"iqn.2026-01.x:a"}, "chap_user": "u", "chap_secret": "chap-secret-123"}); code != http.StatusBadRequest {
		t.Errorf("credentials without a key: %d, want 400", code)
	}
	if code, _, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "g", "initiator_iqns": []string{"iqn.2026-01.x:a"}}); code != http.StatusCreated {
		t.Errorf("no credentials: %d", code)
	}
}

// An export's initiator may get credentials from one of its groups only; a group restored
// without its secrets can't be applied.
func TestResolveCredentials(t *testing.T) {
	st, err := store.OpenBoltStore(filepath.Join(t.TempDir(), "acl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	box := mustBox(t, 3)
	mk := func(id string, iqns []string, c chap.Credentials) *store.InitiatorGroup {
		g := &store.InitiatorGroup{ID: id, Name: id, InitiatorIQNs: iqns}
		if err := dataplane.SealCredentials(box, g, c); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateInitiatorGroup(g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	mk("a", []string{"iqn.2026-01.x:1", "iqn.2026-01.x:2"}, chap.Credentials{User: "u", Secret: "chap-secret-123"})
	mk("b", []string{"iqn.2026-01.x:2"}, chap.Credentials{})
	mk("c", []string{"iqn.2026-01.x:1"}, chap.Credentials{User: "v", Secret: "chap-secret-456"})

	acl, err := dataplane.ResolveACL(st, []string{"a", "b"})
	if err != nil || len(acl.Auth) != 2 || acl.Auth["iqn.2026-01.x:2"].ID != "a" {
		t.Fatalf("a+b: %+v %v", acl.Auth, err)
	}
	if _, err := dataplane.ResolveACL(st, []string{"a", "c"}); err == nil {
		t.Fatal("an initiator with credentials from two groups was accepted")
	}

	restored := mk("d", []string{"iqn.2026-01.x:9"}, chap.Credentials{User: "u", Secret: "chap-secret-123"})
	restored.StripSecrets()
	if _, err := dataplane.OpenCredentials(box, restored); err == nil || !strings.Contains(err.Error(), "set them again") {
		t.Fatalf("a group without its secrets: %v", err)
	}
}

func mustBox(t *testing.T, b byte) *secrets.Box {
	t.Helper()
	box, err := secrets.New(bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

// A host's names change in place (the CSI driver moving a node to the host's own); a change that
// would put a host with NVMe keys into two groups is refused.
func TestUpdateHost(t *testing.T) {
	box := mustBox(t, 4)
	st, do := groupAPI(t, box)
	code, resp, _ := do("POST", "/api/v1/hosts", map[string]any{"name": "csi-node-a", "host_nqn": "nqn.2026-01.io.velocor:node:a", "initiator_iqn": "iqn.2026-01.io.velocor:a"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, resp)
	}
	id := resp["host"].(map[string]any)["id"].(string)
	const realNQN = "nqn.2014-08.org.nvmexpress:uuid:3b0a0642-8310-42bf-6899-71043591c56e"
	if code, resp, _ := do("PATCH", "/api/v1/hosts/"+id, map[string]any{"host_nqn": realNQN}); code != http.StatusOK {
		t.Fatalf("patch: %d %v", code, resp)
	}
	h, err := st.GetHost(id)
	if err != nil || h.HostNQN != realNQN || h.InitiatorIQN != "iqn.2026-01.io.velocor:a" || h.Name != "csi-node-a" {
		t.Fatalf("after patch: %+v %v", h, err)
	}
	if code, _, _ := do("PATCH", "/api/v1/hosts/"+id, map[string]any{"initiator_iqn": "iqn.bad name"}); code != http.StatusBadRequest {
		t.Errorf("bad IQN: %d, want 400", code)
	}
	if code, _, _ := do("PATCH", "/api/v1/hosts/host-nope", map[string]any{"host_nqn": realNQN}); code != http.StatusNotFound {
		t.Errorf("missing host: %d, want 404", code)
	}

	// The host is in a group with NVMe keys; another group lists an NQN by hand. Moving the host
	// to that NQN would put a host with keys in two groups.
	if code, resp, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "g1", "host_ids": []string{id},
		"nvme_dhchap_key": chap.NVMeKey(bytes.Repeat([]byte{1}, 32))}); code != http.StatusCreated {
		t.Fatalf("g1: %d %v", code, resp)
	}
	const other = "nqn.2014-08.org.nvmexpress:uuid:00000000-0000-4000-8000-000000000000"
	if code, resp, _ := do("POST", "/api/v1/initiator-groups", map[string]any{"name": "g2", "host_nqns": []string{other}}); code != http.StatusCreated {
		t.Fatalf("g2: %d %v", code, resp)
	}
	if code, _, raw := do("PATCH", "/api/v1/hosts/"+id, map[string]any{"host_nqn": other}); code != http.StatusBadRequest || !strings.Contains(raw, "g2") {
		t.Errorf("NQN shared with keys: %d %s, want 400 naming g2", code, raw)
	}
	if h, _ := st.GetHost(id); h.HostNQN != realNQN {
		t.Errorf("refused change saved: %+v", h)
	}
}

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/velocor/velocor/internal/auth"
	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/dataplane/planetest"
	"github.com/velocor/velocor/internal/secrets"
	"github.com/velocor/velocor/internal/server"
	"github.com/velocor/velocor/internal/store"
)

type fixture struct {
	cfg  *cliConfig
	st   *store.BoltStore
	fake *planetest.Fake
	exp  *store.Export
	ig   *store.InitiatorGroup
	vol  *store.Volume
}

// newFixture serves a real velod API (over an in-memory data plane) with one exported volume.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // keep saved tokens out of the real home directory
	st, err := store.OpenBoltStore(filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fake := planetest.New(t)
	authMgr, err := auth.NewManager(st, "bootstrap-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.New(st, fake, nil, authMgr, nil, nil, server.WithSecrets(box)).Handler())
	t.Cleanup(ts.Close)

	ctx := context.Background()
	pool := planetest.Seed(t, fake, st, &store.Pool{ID: "p1", Name: "p1", RaidLevel: store.RaidLevel0, HealthStatus: store.HealthStatusOnline},
		&store.Disk{ID: "d1", Type: store.DiskTypeNVMe, PCIAddress: "0000:01:00.0", SizeBytes: 1 << 40})
	vol := planetest.SeedVolume(t, fake, st, pool, &store.Volume{ID: "v1", Name: "v1", SizeBytes: 1 << 30})
	_ = st.CreatePortal(&store.Portal{ID: "pt", Name: "pt", Protocol: store.ExportProtocolNVMeoFTCP, IPAddress: "10.0.0.1", Port: 4420})
	ig := &store.InitiatorGroup{ID: "ig1", Name: "g", HostNQNs: []string{"nqn.2026-01.io.example:host-a"}}
	_ = st.CreateInitiatorGroup(ig)
	exp := &store.Export{ID: "e1", Name: "e1", VolumeID: "v1", Protocol: store.ExportProtocolNVMeoFTCP, SubsystemNQN: "nqn.test:e1",
		NamespaceID: 1, PortalIDs: []string{"pt"}, InitiatorGroupIDs: []string{"ig1"}}
	_ = st.CreateExport(exp)
	if err := dataplane.EnsureExport(ctx, fake, st, exp, vol); err != nil {
		t.Fatal(err)
	}

	cfg := &cliConfig{endpoint: ts.URL, httpClient: &http.Client{Timeout: 30 * time.Second}}
	return &fixture{cfg: cfg, st: st, fake: fake, exp: exp, ig: ig, vol: vol}
}

func (f *fixture) run(t *testing.T, args ...string) error {
	t.Helper()
	return dispatch(f.cfg, args)
}

func TestLoginForcedPasswordChangeAndPasswd(t *testing.T) {
	f := newFixture(t)
	if err := f.run(t, "login", "--username", "admin", "--password", "bootstrap-pass-1"); err != nil {
		t.Fatal(err)
	}
	f.cfg.token = loadSavedToken()
	err := f.run(t, "volume", "list")
	if err == nil || !strings.Contains(err.Error(), "veloctl passwd") {
		t.Fatalf("API use before the password change must point at veloctl passwd, got %v", err)
	}
	if err := f.run(t, "passwd", "--current", "bootstrap-pass-1", "--new", "a-real-password"); err != nil {
		t.Fatal(err)
	}
	// passwd saved the fresh session, since the old one was revoked.
	f.cfg.token = loadSavedToken()
	if err := f.run(t, "volume", "list"); err != nil {
		t.Fatalf("after passwd the saved session must work: %v", err)
	}
}

func signedIn(t *testing.T, f *fixture) {
	t.Helper()
	u, _ := f.st.GetAdminUser("admin")
	u.MustChangePassword = false
	_ = f.st.SaveAdminUser(u)
	if err := f.run(t, "login", "--password", "bootstrap-pass-1"); err != nil {
		t.Fatal(err)
	}
	f.cfg.token = loadSavedToken()
}

func TestExportAccessAndConnections(t *testing.T) {
	f := newFixture(t)
	signedIn(t, f)

	if err := f.run(t, "export", "access", "e1"); err == nil {
		t.Fatalf("access with nothing to change must be refused")
	}
	if err := f.run(t, "export", "access", "e1", "--initiator-groups", ""); err == nil {
		t.Fatalf("emptying the ACL without allow-any-host must be refused by the API")
	}
	if err := f.run(t, "export", "access", "e1", "--allow-any-host", "--initiator-groups", ""); err != nil {
		t.Fatal(err)
	}
	if sub, _ := f.fake.Target("nqn.test:e1"); !sub.AnyHost {
		t.Fatalf("allow-any-host not applied: %+v", sub)
	}
	if err := f.run(t, "export", "access", "--allow-any-host=false", "--initiator-groups", "ig1", "e1"); err != nil {
		t.Fatal(err)
	}
	if sub, _ := f.fake.Target("nqn.test:e1"); sub.AnyHost || len(sub.Hosts) != 1 {
		t.Fatalf("ACL not restored: %+v", sub)
	}
	f.fake.Connect("nqn.test:e1", "nqn.2026-01.io.example:host-a")
	for _, args := range [][]string{{"export", "connections", "e1"}, {"export", "get", "e1"}, {"volume", "usage", "v1"}, {"volume", "get", "v1"}, {"system", "status"}} {
		if err := f.run(t, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestInitiatorGroupUpdateSendsOnlyGivenLists(t *testing.T) {
	f := newFixture(t)
	signedIn(t, f)
	if _, err := f.st.MutateInitiatorGroup("ig1", func(g *store.InitiatorGroup) error { g.InitiatorIQNs = []string{"iqn.keep"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t, "initiator-group", "update", "ig1", "--nqns", "nqn.2026-01.io.example:host-b, nqn.2026-01.io.example:host-c"); err != nil {
		t.Fatal(err)
	}
	g, _ := f.st.GetInitiatorGroup("ig1")
	if len(g.HostNQNs) != 2 || len(g.InitiatorIQNs) != 1 || g.InitiatorIQNs[0] != "iqn.keep" {
		t.Fatalf("update changed lists it wasn't given: %+v", g)
	}
	if sub, _ := f.fake.Target("nqn.test:e1"); len(sub.Hosts) != 2 {
		t.Fatalf("group change not re-applied to the export: %+v", sub.Hosts)
	}
	if err := f.run(t, "initiator-group", "update", "ig1"); err == nil {
		t.Fatalf("update with no lists must be refused")
	}
}

// Credentials come from files, never arguments; each part can be turned off on its own.
func TestInitiatorGroupCredentialFlags(t *testing.T) {
	f := newFixture(t)
	signedIn(t, f)
	dir := t.TempDir()
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret := write("chap", "chap-secret-123")
	mutual := write("mutual", "target-secret-1")
	key := write("key", "DHHC-1:00:AjWCKJ6y/KNoAHgUo80I+QifPQ+r9p13MXA8LUuO5DWxNp4t:")
	if err := f.run(t, "initiator-group", "update", "ig1", "--chap-user", "u", "--chap-secret-file", secret,
		"--mutual-chap-user", "tgt", "--mutual-chap-secret-file", mutual, "--nvme-key-file", key); err != nil {
		t.Fatal(err)
	}
	g, _ := f.st.GetInitiatorGroup("ig1")
	if g.CHAPUser != "u" || g.MutualCHAPUser != "tgt" || !g.NVMeAuth || g.CHAPSecretEncrypted == nil || len(g.HostNQNs) == 0 {
		t.Fatalf("credentials not set (or members changed): %+v", g)
	}
	if err := f.run(t, "initiator-group", "update", "ig1", "--no-chap"); err != nil {
		t.Fatal(err)
	}
	if g, _ = f.st.GetInitiatorGroup("ig1"); g.CHAPUser != "" || !g.NVMeAuth {
		t.Fatalf("--no-chap: %+v", g)
	}
	for _, args := range [][]string{
		{"--chap-user", "u"}, // no secret file
		{"--mutual-chap-user", "t", "--mutual-chap-secret-file", mutual},
		{"--no-chap", "--chap-user", "u", "--chap-secret-file", secret},
		{"--nvme-ctrl-key-file", key},
	} {
		if err := f.run(t, append([]string{"initiator-group", "update", "ig1"}, args...)...); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestTLSConfigVerifiesByDefault(t *testing.T) {
	cfg, err := tlsConfig(false, "")
	if err != nil || cfg.InsecureSkipVerify {
		t.Fatalf("verification must be on by default: %+v %v", cfg, err)
	}
	if _, err := tlsConfig(false, filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Fatalf("a missing CA file must be an error")
	}
	bad := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(bad, []byte("not a cert"), 0o600)
	if _, err := tlsConfig(false, bad); err == nil {
		t.Fatalf("a non-PEM CA file must be an error")
	}
}

func TestPoolReplaceStartDegradedReleaseAndRebuildCommands(t *testing.T) {
	f := newFixture(t)
	signedIn(t, f)
	for i, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		pci := "0000:1" + string(rune('1'+i)) + ":00.0"
		f.fake.AddDisk(pci)
		if err := f.st.UpsertDisk(&store.Disk{ID: id, Type: store.DiskTypeNVMe, PCIAddress: pci, SizeBytes: 1 << 40}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"m1", "m2"} {
		if err := f.run(t, "disk", "claim", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.run(t, "pool", "create", "--name", "mirror", "--raid", "RAID1", "--disks", "m1,m2"); err != nil {
		t.Fatal(err)
	}
	pool, err := f.st.GetPoolByName("mirror")
	if err != nil {
		t.Fatal(err)
	}

	// A member fails; replace it with an unclaimed disk.
	m2, _ := f.st.GetDisk("m2")
	f.fake.FailDisk(m2.PCIAddress)
	if err := f.run(t, "pool", "replace", pool.ID); err == nil {
		t.Fatal("replace without --new-disk must fail")
	}
	if err := f.run(t, "pool", "replace", pool.ID, "--new-disk", "m3"); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.st.GetPool(pool.ID); p.Members[1].DiskID != "m3" || p.Members[1].State != store.MemberStateRebuilding {
		t.Fatalf("after replace: %+v", p.Members)
	}
	if err := f.run(t, "pool", "get", pool.ID); err != nil {
		t.Fatal(err)
	}
	f.fake.SetRebuildProgress(pool.ArrayName, 100)
	if err := f.run(t, "pool", "release-disk", pool.ID, "m2"); err != nil {
		t.Fatal(err)
	}
	if d, _ := f.st.GetDisk("m2"); d.PoolID != "" || d.Claimed {
		t.Fatalf("m2 not released: %+v", d)
	}

	// More disks: another mirror in the pool.
	for _, id := range []string{"m4", "m5"} {
		if err := f.run(t, "disk", "claim", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.run(t, "pool", "add-disks", pool.ID); err == nil {
		t.Fatal("add-disks without --disks must fail")
	}
	if err := f.run(t, "pool", "add-disks", pool.ID, "--disks", "m4,m5"); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.st.GetPool(pool.ID); len(p.MoreArrays) != 1 || len(p.Members) != 4 || p.Members[3].Array != 1 {
		t.Fatalf("after add-disks: %+v %+v", p.MoreArrays, p.Members)
	}
	for _, args := range [][]string{{"pool", "get", pool.ID}, {"pool", "scrub", pool.ID, "--start"}} {
		if err := f.run(t, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}

	// The rebuild speed limit.
	if err := f.run(t, "system", "rebuild", "--max-mb-per-sec", "250"); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.fake.RebuildLimit(t.Context()); n != 250 {
		t.Fatalf("limit not applied: %d", n)
	}
	if err := f.run(t, "system", "rebuild"); err != nil {
		t.Fatal(err)
	}

	// m3 dies while the appliance is down: start the pool degraded (confirmation by name).
	m3, _ := f.st.GetDisk("m3")
	f.fake.Reboot()
	f.fake.RemoveDisk(m3.PCIAddress)
	if err := f.run(t, "pool", "start-degraded", pool.ID, "--confirm", "wrong"); err == nil {
		t.Fatal("start-degraded with the wrong name must fail")
	}
	if err := f.run(t, "pool", "start-degraded", pool.ID, "--confirm", "mirror"); err != nil {
		t.Fatal(err)
	}
}

func TestPoolSpaceCommands(t *testing.T) {
	f := newFixture(t)
	signedIn(t, f)
	if err := f.run(t, "pool", "set-space", "p1", "--max-overcommit", "2", "--warning-percent", "75"); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t, "pool", "set-space", "p1", "--critical-percent", "70"); err == nil {
		t.Fatal("critical below warning must be refused")
	}
	p, _ := f.st.GetPool("p1")
	if p.SpacePolicy.MaxOvercommit != 2 || p.SpacePolicy.WarningPercent != 75 {
		t.Fatalf("policy not saved: %+v", p.SpacePolicy)
	}
	for _, args := range [][]string{{"pool", "get", "p1"}, {"pool", "list"}, {"volume", "list"}} {
		if err := f.run(t, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestRecoveryCommands(t *testing.T) {
	f := newFixture(t)
	signedIn(t, f)
	out := filepath.Join(t.TempDir(), "velocor.db")
	if err := f.run(t, "system", "backup", "-o", out); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(out); err != nil || fi.Size() < 4096 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup file: %+v %v", fi, err)
	}
	if err := store.ValidateBackup(out); err != nil {
		t.Fatalf("downloaded backup: %v", err)
	}
	if err := f.run(t, "system", "backup", "-o", out); err == nil {
		t.Fatal("an existing file must not be overwritten")
	}
	if err := f.run(t, "pool", "importable"); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t, "export", "disable", f.exp.ID); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.st.GetExport(f.exp.ID); !e.Disabled {
		t.Fatal("export not disabled")
	}
	if err := f.run(t, "export", "enable", f.exp.ID); err != nil {
		t.Fatal(err)
	}
	if e, _ := f.st.GetExport(f.exp.ID); e.Disabled || e.DisabledReason != "" {
		t.Fatalf("export not enabled: %+v", e)
	}
}

package kernel

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSplitDMName(t *testing.T) {
	for _, tc := range []struct{ name, vg, lv, layer string }{
		{"lvs_pool--6e915c6b6ad6-vol--d18839be9f00", "lvs_pool-6e915c6b6ad6", "vol-d18839be9f00", ""},
		{"lvs_pool--6e915c6b6ad6-thin-tpool", "lvs_pool-6e915c6b6ad6", "thin", "tpool"},
		{"vg-thin_tdata", "vg", "thin_tdata", ""},
		{"a----b-c", "a--b", "c", ""},
		{"velocor", "", "", ""},
		{"vg-", "", "", ""},
		{"a-b-c-d", "", "", ""},
	} {
		vg, lv, layer, ok := splitDMName(tc.name)
		if vg != tc.vg || lv != tc.lv || layer != tc.layer || ok != (tc.vg != "") {
			t.Errorf("%s: %q %q %q %v", tc.name, vg, lv, layer, ok)
		}
	}
}

// Only velod's volume groups' LVM devices are resumed, the layers below first; a table loaded and
// never swapped in is dropped and the group's tables reloaded from LVM's metadata.
func TestResumeSuspendedLVs(t *testing.T) {
	var calls []string
	p := &Plane{Run: runnerFunc(func(_ context.Context, name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		calls = append(calls, line)
		switch {
		case strings.HasPrefix(line, "dmsetup info"):
			return []byte(strings.Join([]string{
				"vg1-vol--a Suspended LVM-aaaa",
				"vg1-thin-tpool Suspended LVM-bbbb-tpool",
				"vg1-vol--b Active LVM-cccc",
				"other-vol Suspended LVM-dddd",
				"velocor-vol-a Suspended ",
				"vg2-vol--c Suspended LVM-eeee",
			}, "\n")), nil
		case line == "dmsetup table --inactive vg2-vol--c":
			return []byte("0 2048 thin 252:2 3\n"), nil
		}
		return nil, nil
	})}
	got, err := p.ResumeSuspendedLVs(context.Background(), []string{"vg1", "vg2"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"vg1/thin-tpool", "vg1/vol-a", "vg2/vol-c"}; !slices.Equal(got, want) {
		t.Fatalf("resumed %v, want %v", got, want)
	}
	var changes []string
	for _, c := range calls {
		if !strings.HasPrefix(c, "dmsetup info") && !strings.HasPrefix(c, "dmsetup table") {
			changes = append(changes, c)
		}
	}
	want := []string{
		"dmsetup resume vg1-thin-tpool",
		"dmsetup resume vg1-vol--a",
		"dmsetup clear vg2-vol--c",
		"dmsetup resume vg2-vol--c",
		"lvm vgchange --config " + lvmConfig + " --refresh vg2",
	}
	if !slices.Equal(changes, want) {
		t.Fatalf("ran %q, want %q", changes, want)
	}
}

// What is suspended while one of velod's LVM commands runs is that command's work: the resume
// waits for it to finish.
func TestResumeSuspendedLVsWaitsForLVM(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	started, release := make(chan struct{}), make(chan struct{})
	p := &Plane{Run: runnerFunc(func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "lvm" && args[0] == "lvcreate":
			close(started)
			<-release
			note("lvcreate done")
		case name == "dmsetup" && args[0] == "info":
			note("dmsetup info")
		}
		return nil, nil
	})}
	go func() { _, _ = p.lvm(context.Background(), "lvcreate", "--snapshot", "vg/vol") }()
	<-started
	done := make(chan struct{})
	go func() {
		if _, err := p.ResumeSuspendedLVs(context.Background(), []string{"vg"}); err != nil {
			t.Error(err)
		}
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("resumed while an LVM command ran")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-done
	if want := []string{"lvcreate done", "dmsetup info"}; !slices.Equal(order, want) {
		t.Fatalf("%v, want %v", order, want)
	}
}

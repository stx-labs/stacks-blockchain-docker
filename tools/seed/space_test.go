package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const gib = int64(1) << 30

// The mainnet seed of 2026-11-29: everything on one filesystem peaks near 1.65 TB
func TestPlanSpaceOneFilesystem(t *testing.T) {
	chain := fileJob{path: filepath.Join(t.TempDir(), "missing.tar.zst"), size: 278 * gib}
	dump := fileJob{path: filepath.Join(t.TempDir(), "missing.dump"), size: 102 * gib}
	needs := planSpace("mainnet", chain, dump, func(string) string { return "one" })
	if len(needs) != 1 {
		t.Fatalf("one filesystem: %d", len(needs))
	}
	want := 380*gib + int64(float64(chain.size)*2.8) + int64(float64(dump.size)*5.5)
	if needs[0].need != want {
		t.Errorf("need %s, want %s", human(needs[0].need), human(want))
	}
	lines, short, _ := checkSpace(needs, func(string) int64 { return 1400 * gib })
	if !short || !strings.Contains(lines[0], "NOT ENOUGH") || !strings.Contains(lines[0], "download 278.0 GiB + download 102.0 GiB") {
		t.Errorf("1.4 TiB free: short %v: %s", short, lines)
	}
	if _, short, tight := checkSpace(needs, func(string) int64 { return want + want/10 }); short || !tight {
		t.Errorf("10%% to spare: short %v tight %v", short, tight)
	}
	if _, short, tight := checkSpace(needs, func(string) int64 { return 2 * want }); short || tight {
		t.Errorf("plenty: short %v tight %v", short, tight)
	}
}

// Separate filesystems are checked separately; local archives need no download room
func TestPlanSpaceSeparate(t *testing.T) {
	chain := fileJob{size: 10 * gib, local: true}
	dump := fileJob{size: 2 * gib, local: true}
	needs := planSpace("testnet", chain, dump, func(dir string) string { return dir })
	if len(needs) != 2 || needs[0].dir != chainDir || needs[1].dir != pgDir || needs[0].need != 40*gib || needs[1].need != 19*gib {
		for _, n := range needs {
			t.Logf("%s %s %v", n.dir, human(n.need), n.parts)
		}
		t.Errorf("chain on one, database on another, no downloads")
	}
}

// A resumed download counts what is already on disk, even as a sparse file of the full size
func TestRemaining(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a")
	if remaining(f, 100) != 100 {
		t.Error("nothing yet")
	}
	os.WriteFile(f, make([]byte, 1<<20), 0o644)
	if r := remaining(f, 4<<20); r != 3<<20 {
		t.Errorf("1 of 4 MiB: %d", r)
	}
	sparse := filepath.Join(dir, "sparse")
	fh, _ := os.Create(sparse)
	fh.Truncate(64 << 20)
	fh.Close()
	if r := remaining(sparse, 64<<20); r < 60<<20 {
		t.Errorf("a sparse, empty file still needs nearly all of it: %d", r)
	}
}

// A full disk ends a download at once instead of an hour of retries
func TestNoSpaceIsFinal(t *testing.T) {
	if !noSpace(fmt.Errorf("write: %w", syscall.ENOSPC)) || noSpace(fmt.Errorf("timeout")) {
		t.Error("noSpace")
	}
}

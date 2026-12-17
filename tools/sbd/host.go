package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const gb = 1 << 30

// dataDir returns where a component keeps its data, resolved as compose.yaml does.
func dataDir(c *Ctx, component string) string {
	root := c.Value("DATA_ROOT")
	if root == "" {
		root = "./persistent-data"
	}
	key, sub := "STACKS_DATA_DIR", "stacks-blockchain"
	if component == "api" {
		key, sub = "POSTGRES_DATA_DIR", "postgres"
	}
	dir := c.Value(key)
	if dir == "" {
		dir = filepath.Join(root, c.Value("NETWORK"), sub)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(c.Dir, dir)
	}
	return filepath.Clean(dir)
}

// existingAncestor returns path or its nearest existing parent (the filesystem it will be on).
func existingAncestor(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

// A dir sbd can't read is judged by its subdirectories (found 2026-12-03): postgres makes its data dir
// 0700 for its own user, so the API's database was taken for missing. Counting every unreadable dir as
// data was wrong too: sbd reset leaves that dir empty but still 0700, and init then skipped the
// database user and the generated password. A postgres data dir always has subdirectories (base,
// global, pg_wal); an emptied one has none.
func hasData(dir string) bool {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrPermission) {
		return hasSubdirs(dir)
	}
	return err == nil && len(entries) > 0
}

// diskSpaceOf reads a filesystem's free and total bytes (a variable so tests can fill a disk).
var diskSpaceOf = diskSpace

// diskChecks reports how full each filesystem holding enabled components' data is, and warns when one
// is nearly full (from 85% used, as the dashboard colours it). No size estimates (owner, 2026-12-08):
// the chain grows every month, so fixed figures went stale; the seed checks the current snapshot's
// real size against the free space before it downloads.
func diskChecks(c *Ctx, profiles []string, remote bool) []Check {
	if remote {
		return []Check{{"warn", "disk space", "not checked: the data is on the remote Docker host"}}
	}
	type fsUse struct {
		free, total uint64
		parts       []string
		empty       bool
	}
	byFS := map[string]*fsUse{}
	var order []string
	for _, comp := range []string{"node", "api"} {
		if !slices.Contains(profiles, comp) {
			continue
		}
		dir := dataDir(c, comp)
		free, total, fsID, err := diskSpaceOf(existingAncestor(dir))
		if err != nil {
			return []Check{{"warn", "disk space", fmt.Sprintf("can't read the free space for %s: %v", dir, err)}}
		}
		if byFS[fsID] == nil {
			byFS[fsID] = &fsUse{free: free, total: total}
			order = append(order, fsID)
		}
		byFS[fsID].parts = append(byFS[fsID].parts, comp+" "+dir)
		byFS[fsID].empty = byFS[fsID].empty || !hasData(dir)
	}
	var checks []Check
	for _, id := range order {
		f := byFS[id]
		pct, lv := usedPct(f.total-f.free, f.total)
		detail := fmt.Sprintf("%d%% used, %d GB free of %d GB: %s", pct, f.free/gb, f.total/gb, strings.Join(f.parts, "; "))
		if f.empty {
			detail += " (no data yet: starting from a snapshot checks its size against the free space first)"
		}
		level := "ok"
		if lv != lvOK {
			level = "warn"
			detail = "nearly full: " + detail + ". Free some space, or point DATA_ROOT or the per-component *_DATA_DIR at a larger disk"
		}
		checks = append(checks, Check{level, "disk space", detail})
	}
	return checks
}

// DockerInfo is the part of `docker info` the host checks use.
type DockerInfo struct {
	ServerVersion   string `json:"ServerVersion"`
	OperatingSystem string `json:"OperatingSystem"`
	Architecture    string `json:"Architecture"`
	MemTotal        uint64 `json:"MemTotal"`
	NCPU            int    `json:"NCPU"`
}

func dockerInfo(d Docker) (DockerInfo, error) {
	var info DockerInfo
	out, err := d.Output([]string{"info", "--format", "{{json .}}"})
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(out, &info)
}

// hostChecks replace manage.sh's arm64 prompt with advice that applies to every OS:
// memory and CPUs available to Docker, and Docker Desktop's slow bind mounts for chain data.
func hostChecks(c *Ctx, info DockerInfo, profiles []string) []Check {
	var checks []Check
	minMem := uint64(4)
	if c.Value("NETWORK") == "mainnet" && slices.Contains(profiles, "api") {
		minMem = 8
	}
	mem := fmt.Sprintf("%.1f GB memory, %d CPUs available to Docker (%s, %s)", float64(info.MemTotal)/gb, info.NCPU, info.OperatingSystem, info.Architecture)
	switch {
	case info.MemTotal > 0 && info.MemTotal < minMem*gb:
		checks = append(checks, Check{"warn", "resources", mem + fmt.Sprintf(": %d GB or more is recommended", minMem)})
	case info.NCPU > 0 && info.NCPU < 2:
		checks = append(checks, Check{"warn", "resources", mem + ": 2 or more CPUs are recommended"})
	default:
		checks = append(checks, Check{"ok", "resources", mem})
	}
	if strings.Contains(info.OperatingSystem, "Docker Desktop") {
		checks = append(checks, Check{"warn", "storage", "Docker Desktop: bind-mounted chain data is much slower than on Linux, so a mainnet sync takes far longer. Fine for testnet and trying things out; use a Linux host for mainnet (docs/requirements.md)"})
	}
	if runtime.GOOS == "windows" && !strings.HasPrefix(dataDir(c, "node"), `\\wsl`) {
		checks = append(checks, Check{"warn", "storage", "data on a Windows drive is slow through Docker Desktop: keep the checkout (or DATA_ROOT) inside the WSL filesystem"})
	}
	return checks
}

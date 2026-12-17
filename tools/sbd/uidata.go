package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Data for `sbd ui`: the docker CLI for containers, stats and logs, and plain HTTP
// to the node and API on this host. Nothing here changes anything.

// Sync rules (owner, 2026-11-09). Nakamoto blocks come every few seconds, so a node at the tip always
// has a recent latest block; a public tip is a moving target, so being a few blocks short is synced.
const (
	syncedAge    = 5 * time.Minute
	burnStaleAge = 2 * time.Hour // the StacksBurnchainStalled alert's threshold
	refTolerance = 15
	refKey       = "SBD_UI_REFERENCE_API"
)

type publisher struct {
	URL           string `json:"URL"`
	TargetPort    int    `json:"TargetPort"`
	PublishedPort int    `json:"PublishedPort"`
}

// psRow is the part of `docker compose ps --format json` the dashboard uses.
type psRow struct {
	Service    string      `json:"Service"`
	Name       string      `json:"Name"`
	State      string      `json:"State"`
	Health     string      `json:"Health"`
	Image      string      `json:"Image"`
	Labels     string      `json:"Labels"`
	ExitCode   int         `json:"ExitCode"`
	Publishers []publisher `json:"Publishers"`
}

type inspectRow struct {
	Name         string `json:"Name"`
	RestartCount int    `json:"RestartCount"`
	State        struct {
		StartedAt time.Time `json:"StartedAt"`
	} `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// uiService is one container of the project.
type uiService struct {
	psRow
	Started  time.Time
	Restarts int
	IP       string
}

// collectServices lists the project's containers (every profile, stopped ones too) with restart
// counts, start times and addresses from `docker inspect`.
func collectServices(d Docker) ([]uiService, error) {
	out, err := d.Output(psArgs)
	if err != nil {
		return nil, err
	}
	rows, err := parseRows[psRow](out)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	args := []string{"inspect"}
	for _, r := range rows {
		args = append(args, r.Name)
	}
	byName := map[string]inspectRow{}
	// A container removed between the two calls fails inspect; the ps rows still show
	if out, err := d.Output(args); err == nil {
		var ins []inspectRow
		if json.Unmarshal(out, &ins) == nil {
			for _, i := range ins {
				byName[strings.TrimPrefix(i.Name, "/")] = i
			}
		}
	}
	svcs := make([]uiService, 0, len(rows))
	for _, r := range rows {
		s := uiService{psRow: r}
		if i, ok := byName[r.Name]; ok {
			s.Started, s.Restarts = i.State.StartedAt, i.RestartCount
			for _, n := range i.NetworkSettings.Networks {
				if n.IPAddress != "" {
					s.IP = n.IPAddress
					break
				}
			}
		}
		svcs = append(svcs, s)
	}
	return svcs, nil
}

// endpoint is the URL this host reaches a service's port on: the published port (API_BIND_ADDR and
// RPC_BIND_ADDR default to 127.0.0.1), else, on Linux, the container's address on the compose network.
func endpoint(svcs []uiService, service string, port int) string {
	for _, s := range svcs {
		if s.Service != service || s.State != "running" {
			continue
		}
		for _, p := range s.Publishers {
			if p.TargetPort == port && p.PublishedPort > 0 {
				host := p.URL
				if host == "" || host == "0.0.0.0" || host == "::" {
					host = "127.0.0.1"
				}
				return "http://" + net.JoinHostPort(host, strconv.Itoa(p.PublishedPort))
			}
		}
		if s.IP != "" && runtime.GOOS == "linux" {
			return "http://" + net.JoinHostPort(s.IP, strconv.Itoa(port))
		}
	}
	return ""
}

// statsRow is one line of `docker stats --format json`.
type statsRow struct {
	Name     string `json:"Name"`
	CPUPerc  string `json:"CPUPerc"`
	MemUsage string `json:"MemUsage"`
	ID       string `json:"ID"` // short
}

// parseStatsLine reads one stats line; the stream wraps each in cursor movement and line clearing.
func parseStatsLine(line string) (statsRow, bool) {
	i, j := strings.IndexByte(line, '{'), strings.LastIndexByte(line, '}')
	var r statsRow
	if i < 0 || j < i || json.Unmarshal([]byte(line[i:j+1]), &r) != nil || r.Name == "" {
		return r, false
	}
	return r, true
}

var sizeRe = regexp.MustCompile(`^([0-9.]+)\s*([kKMGTP]?i?B)$`)

// parseSize reads docker's sizes: decimal (kB, MB, GB) and binary (KiB, MiB, GiB) units.
func parseSize(s string) (uint64, bool) {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	unit := strings.ToUpper(m[2])
	base := 1000.0
	if strings.Contains(unit, "I") {
		base = 1024
	}
	exp := strings.Index("BKMGTP", unit[:1])
	return uint64(v * math.Pow(base, float64(exp))), true
}

// ioCount is a container's cumulative disk IO in bytes.
type ioCount struct {
	read, written uint64
	ok            bool
}

// cgroupIO reads a container's exact disk IO from its cgroup (Linux, cgroup v2; docker stats rounds
// to three digits, too coarse for a rate). dirs caches the cgroup dir by short ID.
func cgroupIO(id string, dirs map[string]string) ioCount {
	if runtime.GOOS != "linux" || id == "" {
		return ioCount{}
	}
	dir, ok := dirs[id]
	if !ok {
		for _, pat := range []string{"/sys/fs/cgroup/system.slice/docker-" + id + "*.scope", "/sys/fs/cgroup/docker/" + id + "*"} {
			if m, _ := filepath.Glob(pat); len(m) == 1 {
				dir = m[0]
				break
			}
		}
		dirs[id] = dir
	}
	if dir == "" {
		return ioCount{}
	}
	b, err := os.ReadFile(filepath.Join(dir, "io.stat"))
	if err != nil {
		return ioCount{}
	}
	return parseIOStat(string(b))
}

// parseIOStat reads cgroup v2 io.stat. The busiest device counts: summing would count IO through a
// device-mapper (LVM, LUKS) device twice, once on it and once on the disk below.
func parseIOStat(s string) ioCount {
	var c ioCount
	for _, line := range strings.Split(s, "\n") {
		for _, f := range strings.Fields(line) {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				continue
			}
			n, _ := strconv.ParseUint(v, 10, 64)
			switch k {
			case "rbytes":
				c.read, c.ok = max(c.read, n), true
			case "wbytes":
				c.written, c.ok = max(c.written, n), true
			}
		}
	}
	return c
}

// resUse holds the latest resource use of a container; disk IO rates are the change between two
// samples.
type resUse struct {
	CPU                 float64
	Mem                 uint64
	HasIO               bool
	ReadRate, WriteRate float64
	io                  ioCount
	at                  time.Time
}

func (u *resUse) update(r statsRow, io ioCount, now time.Time) {
	u.CPU, _ = strconv.ParseFloat(strings.TrimSuffix(r.CPUPerc, "%"), 64)
	mem, _, _ := strings.Cut(r.MemUsage, "/")
	u.Mem, _ = parseSize(mem)
	u.HasIO = io.ok
	if !io.ok {
		return
	}
	if dt := now.Sub(u.at).Seconds(); u.io.ok && dt > 0 && io.read >= u.io.read && io.written >= u.io.written {
		u.ReadRate, u.WriteRate = float64(io.read-u.io.read)/dt, float64(io.written-u.io.written)/dt
	}
	u.io, u.at = io, now
}

// chainInfo is one poll of the node, the API and, if set, the reference API.
type chainInfo struct {
	NodeErr, APIErr   string
	Tip, Burn         int64
	PeersIn, PeersOut int
	APITip            int64
	BlockTime         time.Time // latest Stacks block the API has
	BurnTime          time.Time // latest Bitcoin block the API has
	RefSet            bool
	RefTip            int64
	RefErr            string
	Pox               *poxInfo // nil when the node didn't answer /v2/pox
	Signers           int      // signers in the current cycle's set; 0 = unknown
	Signatures        int      // signatures on the API's latest block; -1 = unknown
	PoxSkipped        bool     // not asked: the node is behind (see fetchChain)
	// What this poll fetched (chainOpts): the poll loop keeps the previous values otherwise
	PeersFetched, PoxFetched bool
}

// chainOpts says what a poll asks the node for beyond /v2/info (owner, 2026-11-20). Each request is a log
// line on the node, and /v2/pox can log an ERRO, so slow-changing data is asked for less often: PoX only
// when synced and the Bitcoin height moved since PoxBurn, the neighbors only when Neighbors is set.
type chainOpts struct {
	Pox       bool
	PoxBurn   int64
	Neighbors bool
}

// poxInfo is the part of the node's /v2/pox the dashboard shows.
type poxInfo struct {
	MinUSTX uint64 `json:"min_amount_ustx"`
	Current struct {
		ID      int64  `json:"id"`
		Stacked uint64 `json:"stacked_ustx"`
	} `json:"current_cycle"`
	Next struct {
		ID           int64  `json:"id"`
		Stacked      uint64 `json:"stacked_ustx"`
		UntilPrepare int64  `json:"blocks_until_prepare_phase"`
		UntilReward  int64  `json:"blocks_until_reward_phase"`
	} `json:"next_cycle"`
}

// getErrShort shortens an HTTP client error to its cause: "connection refused", "timeout".
func getErrShort(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	msg := err.Error()
	return msg[strings.LastIndex(msg, ": ")+2:]
}

// getJSON fetches url into v. Its errors are short enough for the chain panel: "connection refused",
// "timeout", "503 Service Unavailable".
func getJSON(client *http.Client, url string, v any) error {
	resp, err := client.Get(url)
	if err != nil {
		return errors.New(getErrShort(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// fetchChain polls the node, the API and the reference in parallel. An empty URL means the service
// isn't reachable from here (not running, or its port not published). signers caches the size of
// each cycle's signer set; only the node's goroutine uses it.
//
// withPox is false while the node is behind: asked about a reward cycle beyond the Bitcoin height it has
// reached, the node logs an ERRO for every request (found 2026-11-18: one per poll during a testnet sync).
func fetchChain(client *http.Client, node, api, ref string, signers map[int64]int, opts chainOpts) chainInfo {
	ci := chainInfo{Signatures: -1, PoxSkipped: !opts.Pox}
	var wg sync.WaitGroup
	var mu sync.Mutex
	set := func(f func()) { mu.Lock(); f(); mu.Unlock() }
	wg.Go(func() {
		if node == "" {
			set(func() { ci.NodeErr = "not reachable" })
			return
		}
		var info struct {
			Tip  int64 `json:"stacks_tip_height"`
			Burn int64 `json:"burn_block_height"`
		}
		var nb struct {
			Inbound, Outbound []json.RawMessage
		}
		err := getJSON(client, node+"/v2/info", &info)
		if err == nil && opts.Neighbors {
			err = getJSON(client, node+"/v2/neighbors", &nb)
		}
		set(func() {
			ci.Tip, ci.Burn = info.Tip, info.Burn
			if opts.Neighbors {
				ci.PeersIn, ci.PeersOut, ci.PeersFetched = len(nb.Inbound), len(nb.Outbound), err == nil
			}
			if err != nil {
				ci.NodeErr = err.Error()
			}
		})
		if err != nil || !opts.Pox || info.Burn == opts.PoxBurn {
			return
		}
		// PoX and the signer set are extras: a node that doesn't serve them still shows the rest
		var pox poxInfo
		if getJSON(client, node+"/v2/pox", &pox) != nil {
			return
		}
		cycle := pox.Current.ID
		if _, ok := signers[cycle]; !ok {
			var set struct {
				StackerSet struct {
					Signers []json.RawMessage `json:"signers"`
				} `json:"stacker_set"`
			}
			if getJSON(client, fmt.Sprintf("%s/v3/stacker_set/%d", node, cycle), &set) == nil {
				signers[cycle] = len(set.StackerSet.Signers)
			}
		}
		set(func() { ci.Pox, ci.Signers, ci.PoxFetched = &pox, signers[cycle], true })
	})
	wg.Go(func() {
		if api == "" {
			set(func() { ci.APIErr = "not reachable" })
			return
		}
		var blocks struct {
			Results []struct {
				Height    int64 `json:"height"`
				BlockTime int64 `json:"block_time"`
			} `json:"results"`
		}
		var burns struct {
			Results []struct {
				Time int64 `json:"burn_block_time"`
			} `json:"results"`
		}
		err := getJSON(client, api+"/extended/v2/blocks?limit=1", &blocks)
		if err == nil {
			err = getJSON(client, api+"/extended/v2/burn-blocks?limit=1", &burns)
		}
		set(func() {
			if err != nil {
				ci.APIErr = err.Error()
			}
			if len(blocks.Results) > 0 {
				ci.APITip, ci.BlockTime = blocks.Results[0].Height, time.Unix(blocks.Results[0].BlockTime, 0)
			}
			if len(burns.Results) > 0 {
				ci.BurnTime = time.Unix(burns.Results[0].Time, 0)
			}
		})
		if err != nil || len(blocks.Results) == 0 {
			return
		}
		var sigs struct {
			Total int `json:"total"`
		}
		if getJSON(client, fmt.Sprintf("%s/extended/v2/blocks/%d/signer-signatures?limit=1", api, blocks.Results[0].Height), &sigs) == nil {
			set(func() { ci.Signatures = sigs.Total })
		}
	})
	if ref != "" {
		ci.RefSet = true
		wg.Go(func() {
			var info struct {
				Tip int64 `json:"stacks_tip_height"`
			}
			err := getJSON(client, strings.TrimRight(ref, "/")+"/v2/info", &info)
			set(func() {
				ci.RefTip = info.Tip
				if err != nil {
					ci.RefErr = err.Error()
				}
			})
		})
	}
	wg.Wait()
	return ci
}

// Levels for colouring.
const (
	lvOK = iota
	lvWarn
	lvBad
)

// syncStatus says whether the node is at the chain tip: by the reference API's tip when one is set
// and answers, else by the age of the latest block.
func syncStatus(ci chainInfo, now time.Time) (string, int) {
	if ci.RefSet && ci.RefErr == "" && ci.RefTip > 0 && ci.Tip > 0 {
		behind := ci.RefTip - ci.Tip
		if behind <= refTolerance {
			return fmt.Sprintf("synced ✔ (reference %s)", commas(ci.RefTip)), lvOK
		}
		return fmt.Sprintf("%s blocks behind reference", commas(behind)), lvWarn
	}
	note := ""
	if ci.RefSet {
		note = " (no reference)"
	}
	if ci.BlockTime.IsZero() {
		return "unknown: no block from the API" + note, lvWarn
	}
	age := max(now.Sub(ci.BlockTime), 0)
	if age < syncedAge {
		return "synced ✔ latest block " + shortDur(age) + " ago" + note, lvOK
	}
	return "behind: latest block " + shortDur(age) + " old" + note, lvWarn
}

// hostInfo is this host's free space under the data dirs, load and memory (Linux; empty elsewhere).
type hostInfo struct {
	Disks              []diskFree
	Load               string
	MemTotal, MemAvail uint64
}

// diskFree is one filesystem holding the data: "disk" when the chainstate and the API database share it,
// else "chain" and "db".
type diskFree struct {
	Label       string
	Free, Total uint64
}

func collectHost(c *Ctx) hostInfo {
	var h hostInfo
	seen := map[string]int{}
	for _, comp := range []struct{ key, label string }{{"node", "chain"}, {"api", "db"}} {
		free, total, fsID, err := diskSpace(existingAncestor(dataDir(c, comp.key)))
		if err != nil {
			continue
		}
		if i, ok := seen[fsID]; ok {
			h.Disks[i].Label = "disk"
			continue
		}
		seen[fsID] = len(h.Disks)
		h.Disks = append(h.Disks, diskFree{comp.label, free, total})
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		h.Load = parseLoadavg(string(b))
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		h.MemTotal, h.MemAvail = parseMeminfo(f)
		f.Close()
	}
	return h
}

func parseLoadavg(s string) string {
	f := strings.Fields(s)
	if len(f) < 3 {
		return ""
	}
	return strings.Join(f[:3], " ")
}

func parseMeminfo(r io.Reader) (total, avail uint64) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			avail = kb * 1024
		}
	}
	return total, avail
}

// warnRe matches warning and error lines of the node (WARN/ERRO), postgres (WARNING:/ERROR:/FATAL:)
// and the API (pino JSON levels 40, 50, 60).
var warnRe = regexp.MustCompile(`(?i)\b(WARN|WARNING|ERRO|ERROR|FATAL|CRIT|PANIC)\b|"level":\s*"?(warn|error|fatal|40|50|60)\b`)

// ring keeps the last len(v) samples.
type ring struct {
	v    []float64
	next int
	full bool
}

func newRing(n int) *ring { return &ring{v: make([]float64, n)} }

func (r *ring) add(x float64) {
	r.v[r.next] = x
	r.next = (r.next + 1) % len(r.v)
	r.full = r.full || r.next == 0
}

// values returns the samples, oldest first.
func (r *ring) values() []float64 {
	if !r.full {
		return slices.Clone(r.v[:r.next])
	}
	return append(slices.Clone(r.v[r.next:]), r.v[:r.next]...)
}

var bars = []rune("▁▂▃▄▅▆▇█")

// sparkline draws the last width values, scaled between their minimum and maximum.
func sparkline(vals []float64, width int) string {
	if len(vals) > width {
		vals = vals[len(vals)-width:]
	}
	if len(vals) == 0 {
		return ""
	}
	lo, hi := slices.Min(vals), slices.Max(vals)
	var b strings.Builder
	for _, v := range vals {
		i := 0
		if hi > lo {
			i = int((v - lo) / (hi - lo) * float64(len(bars)-1))
		}
		b.WriteRune(bars[i])
	}
	return b.String()
}

// blockBuckets turns tip-height samples into blocks per bucket of `per` samples, complete buckets only
// (a partial one would read as a slowdown). Blocks arrive every ~10 s (measured: median 9.7 s), so
// buckets of 2.5 min hold 10-15 of them, and a stall (4 min or more on the soak) empties at least one.
//
// Buckets are counted back from the newest sample (found by review, 2026-12-08): counted from the
// oldest, a full hour gave 23 bars, never drew the newest 2.5 minutes, and left the first bar's dot
// that the help calls "not seen yet" showing for good.
func blockBuckets(tips []float64, per int) []float64 {
	var b []float64
	for end := len(tips) - 1; end-per >= 0; end -= per {
		b = append(b, max(tips[end]-tips[end-per], 0))
	}
	slices.Reverse(b)
	return b
}

// meanBuckets averages samples per bucket of `per`, oldest first, complete buckets only (as blockBuckets,
// so the two graphs' bars cover the same minutes).
func meanBuckets(vals []float64, per int) []float64 {
	var b []float64
	for end := len(vals) - 1; end-per >= 0; end -= per {
		sum := 0.0
		for _, v := range vals[end-per+1 : end+1] {
			sum += v
		}
		b = append(b, sum/float64(per))
	}
	slices.Reverse(b)
	return b
}

// padLeft fills a graph narrower than width with dim dots on the left, so graphs of the same width
// line up while their history fills in.
func padLeft(graph string, width int) string {
	if n := width - len([]rune(graph)); n > 0 {
		return stDim.Render(strings.Repeat("·", n)) + graph
	}
	return graph
}

// sparkline0 is sparkline scaled from 0, so an empty bar always means none.
func sparkline0(vals []float64, width int) string {
	if len(vals) == 0 {
		return ""
	}
	return sparkline(append([]float64{0}, vals...), width+1)[len("▁"):]
}

func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

// shortDur prints the two largest units: 12s, 4m10s, 3h12m, 2d4h.
func shortDur(d time.Duration) string {
	s := int64(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	case s < 86400:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd%dh", s/86400, s%86400/3600)
}

// bytesIEC prints a size in binary units: 512 B, 3.1 GiB, 1.2 TiB.
func bytesIEC(n uint64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n), -1
	for v >= 1024 && i < 4 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %ciB", v, "KMGTP"[i])
}

// stx prints micro-STX as STX: 513.9M STX, 50,000 STX.
func stx(ustx uint64) string {
	v := ustx / 1_000_000
	if v >= 1_000_000 {
		return fmt.Sprintf("%.1fM STX", float64(v)/1e6)
	}
	return commas(int64(v)) + " STX"
}

// usedPct is the share of whole that is used, rounded down, and its level: warn from 85%, bad from
// 95% (the monitoring alert HostDiskSpaceLow fires under 10% free).
func usedPct(used, whole uint64) (int, int) {
	if whole == 0 {
		return 0, lvOK
	}
	pct := int(used * 100 / whole)
	switch {
	case pct >= 95:
		return pct, lvBad
	case pct >= 85:
		return pct, lvWarn
	}
	return pct, lvOK
}

// ofIEC prints a part of a whole in the whole's binary unit, the unit once: "439.7 free of 491.9 GiB".
func ofIEC(part, whole uint64, word string) string {
	v, i := float64(whole), -1
	for v >= 1024 && i < 4 {
		v /= 1024
		i++
	}
	if i < 0 {
		return fmt.Sprintf("%d %s of %d B", part, word, whole)
	}
	return fmt.Sprintf("%.1f %s of %.1f %ciB", float64(part)/math.Pow(1024, float64(i+1)), word, v, "KMGTP"[i])
}

// rate prints bytes per second compactly (2.4M, 812k, 0).
func rate(b float64) string {
	switch {
	case b >= 1e9:
		return fmt.Sprintf("%.1fG", b/1e9)
	case b >= 1e6:
		return fmt.Sprintf("%.1fM", b/1e6)
	case b >= 1e3:
		return fmt.Sprintf("%.0fk", b/1e3)
	}
	return fmt.Sprintf("%.0f", b)
}

// signerInfo is one poll of the signer's /metrics (the SIGNER panel).
type signerInfo struct {
	Err                  string
	NodeHeight, Cycle    int64
	Accepted, Rejected   float64 // block responses sent, cumulative
	Proposals            float64
	LatencySum, LatCount float64 // block response latency, ms
}

// parseMetrics reads Prometheus text format into name{labels} -> value; comments and bad lines are skipped.
func parseMetrics(r io.Reader) map[string]float64 {
	m := map[string]float64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			continue
		}
		if v, err := strconv.ParseFloat(line[i+1:], 64); err == nil {
			m[line[:i]] = v
		}
	}
	return m
}

func fetchSigner(client *http.Client, url string) signerInfo {
	var si signerInfo
	if url == "" {
		si.Err = "not reachable"
		return si
	}
	resp, err := client.Get(url + "/metrics")
	if err != nil {
		si.Err = getErrShort(err)
		return si
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		si.Err = resp.Status
		return si
	}
	m := parseMetrics(io.LimitReader(resp.Body, 4<<20))
	si.NodeHeight = int64(m["stacks_signer_stacks_node_height"])
	si.Cycle = int64(m["stacks_signer_current_reward_cycle"])
	si.Accepted = m[`stacks_signer_block_responses_sent{response_type="accepted"}`]
	si.Rejected = m[`stacks_signer_block_responses_sent{response_type="rejected"}`]
	si.Proposals = m["stacks_signer_block_proposals_received"]
	si.LatencySum = m["stacks_signer_block_response_latencies_histogram_sum"]
	si.LatCount = m["stacks_signer_block_response_latencies_histogram_count"]
	if si.NodeHeight == 0 && si.Cycle == 0 && si.Proposals == 0 {
		si.Err = "no signer metrics at " + url
	}
	return si
}

// poxAsked is the Bitcoin height PoX was last asked at, answered or not: PoX is asked at most once per
// Bitcoin block (found by review, 2026-12-08: a failing /v2/pox was asked twice every poll, each an
// ERRO line in the node's log).
type poxAsked struct{ burn int64 }

func (a *poxAsked) at(burn int64)      { a.burn = burn }
func (a poxAsked) due(burn int64) bool { return burn > 0 && burn != a.burn }

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestParseStatsLine(t *testing.T) {
	// As the stream prints it: cursor home before, clear-line after
	line := "\x1b[H{\"BlockIO\":\"14.5GB / 138GB\",\"CPUPerc\":\"61.20%\",\"MemUsage\":\"3.1GiB / 62.54GiB\",\"Name\":\"sbd-soak-a-stacks-blockchain\"}\x1b[K"
	r, ok := parseStatsLine(line)
	if !ok || r.Name != "sbd-soak-a-stacks-blockchain" || r.CPUPerc != "61.20%" {
		t.Fatalf("got %+v %v", r, ok)
	}
	if _, ok := parseStatsLine("\x1b[J"); ok {
		t.Error("a line without JSON parsed")
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]uint64{
		"0B": 0, "13.5MB": 13_500_000, "1.2kB": 1200, "40.73MiB": 42_708_500, "3GiB": 3 << 30, "138GB": 138e9,
	} {
		if got, ok := parseSize(in); !ok || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	if _, ok := parseSize("--"); ok {
		t.Error("parsed --")
	}
}

func TestUsageRates(t *testing.T) {
	var u resUse
	t0 := time.Unix(1000, 0)
	u.update(statsRow{CPUPerc: "50.5%", MemUsage: "1GiB / 8GiB"}, ioCount{10e6, 20e6, true}, t0)
	if u.CPU != 50.5 || u.Mem != 1<<30 || !u.HasIO || u.ReadRate != 0 {
		t.Fatalf("first sample: %+v", u)
	}
	u.update(statsRow{CPUPerc: "1%", MemUsage: "1GiB / 8GiB"}, ioCount{12e6, 30e6, true}, t0.Add(2*time.Second))
	if u.ReadRate != 1e6 || u.WriteRate != 5e6 {
		t.Errorf("rates %v/%v, want 1e6/5e6", u.ReadRate, u.WriteRate)
	}
	u.update(statsRow{CPUPerc: "1%"}, ioCount{}, t0.Add(3*time.Second))
	if u.HasIO {
		t.Error("IO shown without a cgroup")
	}
}

func TestParseIOStat(t *testing.T) {
	// Run A: the LV (254:3) and the NVMe disk under it (259:0) carry the same IO
	c := parseIOStat("254:1 rbytes=987136 wbytes=0 rios=29 wios=0 dbytes=0 dios=0\n" +
		"259:0 rbytes=20638892032 wbytes=269937957888 rios=4200259 wios=13474513 dbytes=0 dios=0\n" +
		"254:3 rbytes=20637904896 wbytes=269937957888 rios=4200230 wios=12583300 dbytes=0 dios=0\n")
	if !c.ok || c.read != 20638892032 || c.written != 269937957888 {
		t.Errorf("got %+v", c)
	}
	if parseIOStat("").ok {
		t.Error("empty io.stat is ok")
	}
}

func TestEndpoint(t *testing.T) {
	svcs := []uiService{
		{psRow: psRow{Service: "stacks-blockchain-api", State: "running", Publishers: []publisher{{URL: "127.0.0.1", TargetPort: 3999, PublishedPort: 3999}}}, IP: "172.18.0.9"},
		{psRow: psRow{Service: "stacks-blockchain", State: "running", Publishers: []publisher{{URL: "0.0.0.0", TargetPort: 20443, PublishedPort: 21443}}}},
		{psRow: psRow{Service: "postgres", State: "running", Publishers: []publisher{{TargetPort: 5432}}}, IP: "172.18.0.3"},
		{psRow: psRow{Service: "stacks-signer", State: "exited"}, IP: "172.18.0.5"},
	}
	if got := endpoint(svcs, "stacks-blockchain-api", 3999); got != "http://127.0.0.1:3999" {
		t.Errorf("api: %q", got)
	}
	if got := endpoint(svcs, "stacks-blockchain", 20443); got != "http://127.0.0.1:21443" {
		t.Errorf("node on all interfaces: %q", got)
	}
	want := ""
	if runtime.GOOS == "linux" {
		want = "http://172.18.0.3:5432"
	}
	if got := endpoint(svcs, "postgres", 5432); got != want {
		t.Errorf("unpublished: %q, want %q", got, want)
	}
	if got := endpoint(svcs, "stacks-signer", 30000); got != "" {
		t.Errorf("stopped service: %q", got)
	}
}

func TestSyncStatus(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	cases := []struct {
		ci   chainInfo
		want string
		lv   int
	}{
		{chainInfo{Tip: 100, BlockTime: now.Add(-29 * time.Second)}, "synced ✔ latest block 29s ago", lvOK},
		{chainInfo{Tip: 100, BlockTime: now.Add(-(3*time.Hour + 12*time.Minute))}, "behind: latest block 3h12m old", lvWarn},
		{chainInfo{Tip: 100}, "unknown: no block from the API", lvWarn},
		// A public tip is a moving target: up to 15 blocks short is synced
		{chainInfo{Tip: 100, RefSet: true, RefTip: 115, BlockTime: now.Add(-time.Hour)}, "synced ✔ (reference 115)", lvOK},
		{chainInfo{Tip: 100, RefSet: true, RefTip: 116, BlockTime: now}, "16 blocks behind reference", lvWarn},
		{chainInfo{Tip: 100, RefSet: true, RefErr: "timeout", BlockTime: now.Add(-10 * time.Second)}, "synced ✔ latest block 10s ago (no reference)", lvOK},
	}
	for _, c := range cases {
		got, lv := syncStatus(c.ci, now)
		if got != c.want || lv != c.lv {
			t.Errorf("%+v: got %q/%d, want %q/%d", c.ci, got, lv, c.want, c.lv)
		}
	}
}

func TestFetchChain(t *testing.T) {
	now := time.Now().Unix()
	stackerSetCalls, poxCalls, neighborCalls := 0, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/info":
			fmt.Fprint(w, `{"stacks_tip_height":9449931,"burn_block_height":975206}`)
		case "/v2/neighbors":
			neighborCalls++
			fmt.Fprint(w, `{"sample":[{},{}],"inbound":[],"outbound":[{},{},{}]}`)
		case "/extended/v2/blocks":
			fmt.Fprintf(w, `{"results":[{"height":9449930,"block_time":%d}]}`, now-12)
		case "/extended/v2/burn-blocks":
			fmt.Fprintf(w, `{"results":[{"burn_block_time":%d}]}`, now-600)
		case "/v2/pox":
			poxCalls++
			fmt.Fprint(w, `{"min_amount_ustx":50000000000,"current_cycle":{"id":147,"stacked_ustx":513912288333589},"next_cycle":{"id":148,"stacked_ustx":453050307071976,"blocks_until_prepare_phase":1534,"blocks_until_reward_phase":1634}}`)
		case "/v3/stacker_set/147":
			stackerSetCalls++
			fmt.Fprint(w, `{"stacker_set":{"signers":[{"weight":1},{"weight":2},{"weight":3}]}}`)
		case "/extended/v2/blocks/9449930/signer-signatures":
			fmt.Fprint(w, `{"limit":1,"offset":0,"total":27,"results":["0x00"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	signers := map[int64]int{}
	ci := fetchChain(srv.Client(), srv.URL, srv.URL, "", signers, chainOpts{Pox: true, Neighbors: true})
	if ci.NodeErr != "" || ci.APIErr != "" || ci.Tip != 9449931 || ci.Burn != 975206 || ci.PeersOut != 3 ||
		ci.APITip != 9449930 || ci.BlockTime.Unix() != now-12 || ci.BurnTime.Unix() != now-600 || ci.RefSet {
		t.Fatalf("got %+v", ci)
	}
	if ci.Pox == nil || ci.Pox.Current.ID != 147 || ci.Pox.Next.UntilReward != 1634 || ci.Signers != 3 || ci.Signatures != 27 {
		t.Fatalf("pox/signers: %+v %+v", ci.Pox, ci)
	}
	// While the node is behind, PoX isn't asked for: it would log an ERRO per request
	poxBefore := poxCalls
	if ci := fetchChain(srv.Client(), srv.URL, srv.URL, "", signers, chainOpts{Neighbors: true}); ci.Pox != nil || !ci.PoxSkipped || poxCalls != poxBefore || ci.Tip != 9449931 {
		t.Errorf("behind: pox %v skipped %v calls %d->%d", ci.Pox, ci.PoxSkipped, poxBefore, poxCalls)
	}
	// At the same Bitcoin height as the last PoX fetch, PoX isn't asked again; without Neighbors, no peers
	if ci := fetchChain(srv.Client(), srv.URL, srv.URL, "", signers, chainOpts{Pox: true, PoxBurn: 975206}); ci.PoxFetched || ci.PeersFetched || poxCalls != poxBefore || neighborCalls != 2 {
		t.Errorf("same burn height: pox fetched %v, peers fetched %v, pox calls %d->%d, neighbor calls %d", ci.PoxFetched, ci.PeersFetched, poxBefore, poxCalls, neighborCalls)
	}
	// A new Bitcoin block: PoX again
	if ci := fetchChain(srv.Client(), srv.URL, srv.URL, "", signers, chainOpts{Pox: true, PoxBurn: 975205}); !ci.PoxFetched || poxCalls != poxBefore+1 {
		t.Errorf("new burn height: pox fetched %v, calls %d->%d", ci.PoxFetched, poxBefore, poxCalls)
	}
	// The signer set is fetched once per cycle
	fetchChain(srv.Client(), srv.URL, srv.URL, "", signers, chainOpts{Pox: true, Neighbors: true})
	if stackerSetCalls != 1 {
		t.Errorf("stacker set fetched %d times", stackerSetCalls)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	ci = fetchChain(srv.Client(), closed.URL, srv.URL+"/nope", "", signers, chainOpts{Pox: true, Neighbors: true})
	if ci.NodeErr != "connection refused" || ci.APIErr != "404 Not Found" || ci.Pox != nil || ci.Signatures != -1 {
		t.Errorf("errors: node %q, api %q", ci.NodeErr, ci.APIErr)
	}
	ci = fetchChain(srv.Client(), "", srv.URL, srv.URL+"/", signers, chainOpts{Pox: true, Neighbors: true})
	if ci.NodeErr != "not reachable" || !ci.RefSet || ci.RefTip != 9449931 {
		t.Fatalf("without the node, with a reference: %+v", ci)
	}
}

func TestCollectServices(t *testing.T) {
	ps := `{"Service":"stacks-blockchain","Name":"sbd-x-stacks-blockchain","State":"running","Publishers":[{"URL":"","TargetPort":20443,"PublishedPort":0}]}
{"Service":"seed","Name":"sbd-x-seed-1","State":"exited"}`
	started := time.Date(2026, 11, 6, 22, 4, 18, 0, time.UTC)
	ins, _ := json.Marshal([]map[string]any{{"Name": "/sbd-x-stacks-blockchain", "RestartCount": 2,
		"State": map[string]any{"StartedAt": started}, "NetworkSettings": map[string]any{"Networks": map[string]any{"sbd-x": map[string]any{"IPAddress": "172.18.0.4"}}}}})
	svcs, err := collectServices(&fakeDocker{ps: ps, inspect: string(ins)})
	if err != nil || len(svcs) != 2 {
		t.Fatalf("%v %+v", err, svcs)
	}
	if s := svcs[0]; s.Restarts != 2 || !s.Started.Equal(started) || s.IP != "172.18.0.4" {
		t.Errorf("inspect not merged: %+v", s)
	}
}

func TestHostParsers(t *testing.T) {
	if got := parseLoadavg("1.80 1.50 1.20 3/1200 4567\n"); got != "1.80 1.50 1.20" {
		t.Errorf("loadavg %q", got)
	}
	total, avail := parseMeminfo(strings.NewReader("MemTotal:       65536000 kB\nMemFree:  100 kB\nMemAvailable:   32768000 kB\n"))
	if total != 65536000*1024 || avail != 32768000*1024 {
		t.Errorf("meminfo %d %d", total, avail)
	}
}

func TestWarnFilter(t *testing.T) {
	for line, want := range map[string]bool{
		"WARN [1731000000.1] [src/net/p2p.rs:1] connection refused":       true,
		"ERRO [1731000000.1] [src/chainstate] failed":                     true,
		"INFO [1731000000.1] [src/main.rs] Miner: false":                  false,
		`{"level":40,"msg":"slow query"}`:                                 true,
		`{"level":30,"msg":"POST /new_block 200"}`:                        false,
		"2026-11-09 10:00:00 UTC [42] WARNING:  checkpoints too frequent": true,
		"2026-11-09 10:00:00 UTC [42] LOG:  checkpoint complete":          false,
	} {
		if got := warnRe.MatchString(line); got != want {
			t.Errorf("%q: %v, want %v", line, got, want)
		}
	}
}

func TestRingAndSparkline(t *testing.T) {
	r := newRing(4)
	for i := 1; i <= 6; i++ {
		r.add(float64(i))
	}
	if got := fmt.Sprint(r.values()); got != "[3 4 5 6]" {
		t.Errorf("ring %s", got)
	}
	if got := sparkline([]float64{3, 0, 7, 14}, 3); got != "▁▄█" {
		t.Errorf("sparkline %q", got)
	}
	if got := sparkline([]float64{5, 5}, 10); got != "▁▁" {
		t.Errorf("flat sparkline %q", got)
	}
}

func TestFormat(t *testing.T) {
	if commas(9449931) != "9,449,931" || commas(-1234) != "-1,234" || commas(12) != "12" {
		t.Error("commas")
	}
	for d, want := range map[time.Duration]string{12 * time.Second: "12s", 250 * time.Second: "4m10s",
		3*time.Hour + 12*time.Minute: "3h12m", 52 * time.Hour: "2d4h"} {
		if got := shortDur(d); got != want {
			t.Errorf("shortDur(%v) = %q", d, got)
		}
	}
	if got := ofIEC(4397<<30/10, 4998<<30/10, "free"); got != "439.7 free of 499.8 GiB" || ofIEC(512, 900, "used") != "512 used of 900 B" {
		t.Errorf("ofIEC: %q", got)
	}
	if bytesIEC(3<<30+100<<20) != "3.1 GiB" || bytesIEC(512) != "512 B" || rate(2.4e6) != "2.4M" || rate(812e3) != "812k" {
		t.Error("sizes")
	}
}

// uiFixture is a dashboard with a running stack and some history.
func uiFixture(t *testing.T) *uiModel {
	t.Helper()
	c := &Ctx{Env: mustParse(t, "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api,monitoring\n")}
	m := newUIModel(c, "sbd")
	now := time.Unix(2_000_000_000, 0)
	m.now = now
	m.svcs = []uiService{
		{psRow: psRow{Service: "prometheus", Name: "sbd-x-prometheus", State: "running"}, Started: now.Add(-50 * time.Hour)},
		{psRow: psRow{Service: "stacks-blockchain-api", Name: "sbd-x-stacks-blockchain-api", State: "running", Health: "healthy"}, Started: now.Add(-50 * time.Hour)},
		{psRow: psRow{Service: "stacks-blockchain", Name: "sbd-x-stacks-blockchain", State: "running"}, Started: now.Add(-50 * time.Hour), Restarts: 1},
		{psRow: psRow{Service: "postgres", Name: "sbd-x-postgres", State: "running"}, Started: now.Add(-50 * time.Hour)},
		{psRow: psRow{Service: "seed", Name: "sbd-x-seed-1", State: "exited"}},
		{psRow: psRow{Service: "stacks-signer", Name: "sbd-x-stacks-signer", State: "exited", ExitCode: 1}},
	}
	m.use["sbd-x-stacks-blockchain"] = &resUse{CPU: 61, Mem: 3 << 30, HasIO: true, ReadRate: 42e6, WriteRate: 118e6}
	pox := &poxInfo{MinUSTX: 50_000_000_000}
	pox.Current.ID, pox.Current.Stacked = 147, 513_912_288_333_589
	pox.Next.ID, pox.Next.Stacked, pox.Next.UntilPrepare, pox.Next.UntilReward = 148, 453_050_307_071_976, 1534, 1634
	m.chain = chainInfo{Tip: 9449931, Burn: 975206, PeersOut: 6, APITip: 9449931, BlockTime: now.Add(-12 * time.Second), BurnTime: now.Add(-28 * time.Minute),
		Pox: pox, Signers: 35, Signatures: 27}
	m.chainAt = now
	m.host = hostInfo{Disks: []diskFree{{"disk", 1300 << 30, 2000 << 30}}, Load: "1.80 1.50 1.20", MemTotal: 64 << 30, MemAvail: 30 << 30}
	for i := range 20 {
		m.cpuHist.add(float64(40 + i))
		m.tipHist.add(float64(9449900 + i*2))
	}
	for i := range 40 {
		m.lines = append(m.lines, fmt.Sprintf("INFO [%d] line %d", i, i))
	}
	m.lines = append(m.lines, "WARN [99] something")
	m.warns = []string{"WARN [99] something"}
	return m
}

func mustParse(t *testing.T, s string) *Env {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte(s), 0o600)
	e, err := LoadEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRenderFits(t *testing.T) {
	m := uiFixture(t)
	for _, size := range [][2]int{{80, 24}, {120, 40}, {60, 30}, {40, 10}} {
		m.w, m.h = size[0], size[1]
		out := m.render()
		lines := strings.Split(out, "\n")
		if len(lines) != m.h {
			t.Errorf("%dx%d: %d lines", m.w, m.h, len(lines))
		}
		for i, l := range lines {
			if w := lipgloss.Width(l); w != m.w {
				t.Errorf("%dx%d: line %d is %d wide: %q", m.w, m.h, i, w, l)
			}
		}
	}
	m.w, m.h = 80, 24
	out := m.render()
	plain := ansi.Strip(out)
	// The disk and memory shares are coloured: compare their text without the colour codes
	for _, want := range []string{"disk    35% used · 1.3 free of 2.0 TiB", "memory  53% used · 34.0 of 64.0 GiB"} {
		if !strings.Contains(plain, want) {
			t.Errorf("80x24 view lacks %q:\n%s", want, plain)
		}
	}
	for _, want := range []string{"sbd ui · mainnet · node,api,monitoring", "stacks-blockchain ", "healthy", "3.0 GiB", "42.0M/118.0M",
		"9,449,931", "synced ✔ latest block 12s ago", "block 28m00s ago", "lag 0", "6 out, 0 in", "q quit",
		"── PROBLEMS", "stacks-signer exited with code 1", "cycle   147, reward phase · 148 starts in 1,634 blocks (~11d8h)",
		"stacked 513.9M STX now · 453.1M so far for cycle 148 · min to stack 50,000 STX", "signed  27 signatures on block 9,449,931 (35 signers in cycle 147)"} {
		if !strings.Contains(out, want) {
			t.Errorf("80x24 view lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "WARN [99]") {
		t.Error("logs on the dashboard")
	}
	// A finished job is not a service, a failed one shows; the node comes first
	if strings.Contains(out, "seed") || !strings.Contains(out, "stacks-signer") {
		t.Error("the finished seed job is listed, or the failed signer isn't")
	}
	if strings.Index(out, "stacks-blockchain ") > strings.Index(out, "prometheus") {
		t.Error("the node isn't listed first")
	}
}

func TestKeys(t *testing.T) {
	m := uiFixture(t)
	press := func(k string) tea.Cmd {
		_, cmd := m.Update(tea.KeyPressMsg{Code: rune(k[0]), Text: k})
		return cmd
	}
	// Stop and restart ask first; anything but y cancels
	if press("x") != nil || m.confirm != "x" || !strings.Contains(m.render(), "Stop the stack?") {
		t.Fatal("x didn't ask")
	}
	if press("n") != nil || m.confirm != "" || m.status != "cancelled" {
		t.Fatal("n didn't cancel")
	}
	press("r")
	if cmd := press("y"); cmd == nil {
		t.Fatal("y didn't run restart")
	}
	// Start runs without asking
	if cmd := press("s"); cmd == nil || m.confirm != "" {
		t.Fatal("s didn't run")
	}
	press("l")
	if !m.logView || !strings.Contains(m.render(), "LOGS stacks-blockchain ") {
		t.Fatal("l didn't open the log view")
	}
	m.lines = append(m.lines, "INFO [39] line 39", "WARN [99] something")
	m.warns = []string{"WARN [99] something"}
	press("w")
	out := m.render()
	if strings.Contains(out, "INFO [39]") || !strings.Contains(out, "WARN [99]") || !strings.Contains(out, "LOGS stacks-blockchain, WARN+") {
		t.Errorf("warn filter:\n%s", out)
	}
	m.warns = nil
	if !strings.Contains(m.render(), "no warnings or errors in the last 2 lines") {
		t.Error("empty WARN+ view has no note")
	}
	press("l")
	if m.logSvc != "stacks-blockchain-api" || len(m.lines) != 0 {
		t.Errorf("l: %q %d", m.logSvc, len(m.lines))
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.logView || strings.Contains(m.render(), "LOGS") {
		t.Error("esc didn't close the log view")
	}
	press("?")
	if !strings.Contains(m.render(), "sbd reset") {
		t.Error("help lacks the CLI-only commands")
	}
	press("a")
	if m.help {
		t.Error("help didn't close")
	}
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd == nil {
		t.Error("q didn't quit")
	}
}

func TestActionsAreCLICommands(t *testing.T) {
	// Every dashboard action is an sbd command that has a plan
	for key, args := range actions {
		if cmd := lookup(args[0]); cmd == nil || cmd.Plan == nil {
			t.Errorf("%s: sbd %v is not a planned command", key, args)
		}
	}
}

func TestProblemsLastAndOverflow(t *testing.T) {
	m := uiFixture(t)
	m.w, m.h = 80, 24
	out := m.render()
	if strings.Index(out, "── POX") > strings.Index(out, "── PROBLEMS") {
		t.Error("PROBLEMS isn't below POX")
	}
	// More problems than rows: the last visible line counts the rest, the keys stay
	m.chain.APITip -= 120
	m.chain.BlockTime = m.now.Add(-20 * time.Minute)
	m.chain.BurnTime = m.now.Add(-3 * time.Hour)
	m.chain.PeersOut = 0
	all := len(m.problems())
	m.h = 21
	out = m.render()
	lines := strings.Split(out, "\n")
	if len(lines) != 21 || !strings.Contains(lines[20], "q quit") {
		t.Fatalf("layout broke:\n%s", out)
	}
	shown := strings.Count(out[strings.Index(out, "── PROBLEMS"):], "\n") - 1
	if !strings.Contains(out, fmt.Sprintf("… and %d more", all-shown+1)) {
		t.Errorf("%d problems, %d rows, no overflow note:\n%s", all, shown, out)
	}
}

func TestProblems(t *testing.T) {
	m := uiFixture(t)
	texts := func() string {
		var s []string
		for _, p := range m.problems() {
			s = append(s, p.text)
		}
		return strings.Join(s, " | ")
	}
	// The fixture's only problem is the failed signer
	if got := texts(); got != "stacks-signer exited with code 1" {
		t.Errorf("fixture: %q", got)
	}
	m.svcs = m.svcs[:5]
	if got := texts(); got != "none" {
		t.Errorf("healthy: %q", got)
	}
	// State only: a stalled API, an old block, a stale burn chain, no peers, a recent restart
	m.chain.APITip -= 120
	m.chain.BlockTime = m.now.Add(-20 * time.Minute)
	m.chain.BurnTime = m.now.Add(-3 * time.Hour)
	m.chain.PeersOut = 0
	m.svcs[2].Started = m.now.Add(-2 * time.Minute)
	got := texts()
	for _, want := range []string{"stacks-core has no peers", "stacks-blockchain restarted 2m00s ago (1 restarts)", "behind: latest block 20m00s old",
		"the API is 120 blocks behind stacks-core"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q: %s", want, got)
		}
	}
	// A catch-up isn't a Bitcoin problem: the burn check only applies at the tip
	m2 := uiFixture(t)
	m2.svcs = m2.svcs[:5]
	m2.chain.BlockTime, m2.chain.BurnTime = m2.now.Add(-30*24*time.Hour), m2.now.Add(-30*24*time.Hour)
	var got2 []string
	for _, p := range m2.problems() {
		got2 = append(got2, p.text)
	}
	if got := strings.Join(got2, " | "); strings.Contains(got, "Bitcoin") || !strings.Contains(got, "behind") {
		t.Errorf("catching up: %s", got)
	}
	// But behind because the Bitcoin height stopped moving: a stalled peer, warned about (found by
	// review, 2026-12-08). Moving 10 minutes ago is a normal Bitcoin gap
	for _, tc := range []struct {
		since time.Duration
		warn  bool
	}{{3 * time.Hour, true}, {10 * time.Minute, false}} {
		m2.lastBurn, m2.burnSince = m2.chain.Burn, m2.now.Add(-tc.since)
		got2 = nil
		for _, p := range m2.problems() {
			got2 = append(got2, p.text)
		}
		if got := strings.Join(got2, " | "); strings.Contains(got, "no new Bitcoin block") != tc.warn {
			t.Errorf("behind, Bitcoin height unchanged for %s: %s", tc.since, got)
		}
	}
	if strings.Contains(got, "Bitcoin") {
		t.Errorf("behind, so no Bitcoin check: %s", got)
	}
	// At the tip, a Bitcoin chain stalled for 3 h is a problem
	m.chain.BlockTime = m.now.Add(-10 * time.Second)
	if got := texts(); !strings.Contains(got, "no new Bitcoin block for 3h00m") {
		t.Errorf("at the tip, stalled Bitcoin: %s", got)
	}
	m.chain.BlockTime = m.now.Add(-20 * time.Minute)
	if !strings.HasPrefix(got, "stacks-core has no peers") {
		t.Errorf("errors don't come first: %s", got)
	}
	m.chain.NodeErr = "connection refused"
	if got := texts(); !strings.Contains(got, "stacks-core doesn't answer on its RPC port: connection refused") {
		t.Errorf("node down: %s", got)
	}
}

// The owner's dry-run mainnet signer, 2026-11-13 (testdata/signer-metrics.txt)
func TestFetchSigner(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "signer-metrics.txt"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	si := fetchSigner(srv.Client(), srv.URL)
	if si.Err != "" || si.NodeHeight != 9480927 || si.Cycle != 147 || si.Accepted != 150698 || si.Rejected != 4569 ||
		si.Proposals != 154295 || si.LatCount != 155267 {
		t.Fatalf("got %+v", si)
	}
	if si := fetchSigner(srv.Client(), srv.URL+"/nope"); si.Err == "" {
		t.Error("a 404 must be an error")
	}
	if si := fetchSigner(srv.Client(), ""); si.Err != "not reachable" {
		t.Errorf("no endpoint: %q", si.Err)
	}
}

func signerFixture(t *testing.T) *uiModel {
	t.Helper()
	m := uiFixture(t)
	m.c = &Ctx{Env: mustParse(t, "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api,signer\n")}
	m.svcs = append(m.svcs, uiService{psRow: psRow{Service: "stacks-signer", Name: "sbd-x-stacks-signer", State: "running"}, Started: m.now.Add(-time.Hour)})
	m.svcs = slices.DeleteFunc(m.svcs, func(s uiService) bool { return s.Service == "stacks-signer" && s.State == "exited" })
	m.signer = signerInfo{NodeHeight: m.chain.Tip, Cycle: 147, Accepted: 150698, Rejected: 4569, Proposals: 154295, LatencySum: 1135344, LatCount: 155267}
	m.signerAt = m.now
	// 10 min of a healthy signer: 40 accepted, 1 rejected
	for i := range signerWindow {
		m.sigAcc.add(150658 + float64(i*40/(signerWindow-1)))
		m.sigRej.add(4568 + float64(i/(signerWindow-1)))
		m.sigProp.add(154254 + float64(i*41/(signerWindow-1)))
	}
	return m
}

func TestSignerPanel(t *testing.T) {
	m := signerFixture(t)
	m.w, m.h = 100, 40
	out := m.render()
	for _, want := range []string{"── SIGNER", "height 9,449,931", "lag 0", "cycle 147", "150,698 accepted · 4,569 rejected (2.9%)",
		"last 9m55s +40 accepted, +1 rejected", "avg response 7 ms"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "── SIGNER") > strings.Index(out, "── PROBLEMS") || strings.Index(out, "── POX") > strings.Index(out, "── SIGNER") {
		t.Error("SIGNER belongs between POX and PROBLEMS")
	}
	if got := m.problems(); len(got) != 1 || got[0].text != "none" {
		t.Errorf("a healthy signer is no problem: %+v", got)
	}
	// Without the signer profile there's no panel
	plain := uiFixture(t)
	plain.w, plain.h = 100, 40
	if strings.Contains(plain.render(), "SIGNER") {
		t.Error("SIGNER panel without the signer profile")
	}
}

func TestSignerProblems(t *testing.T) {
	texts := func(m *uiModel) string {
		var s []string
		for _, p := range m.problems() {
			s = append(s, p.text)
		}
		return strings.Join(s, " | ")
	}
	m := signerFixture(t)
	m.signer.NodeHeight -= 9
	if got := texts(m); !strings.Contains(got, "the signer is 9 blocks behind stacks-core") {
		t.Errorf("lag: %s", got)
	}
	m = signerFixture(t)
	m.sigRej = newRing(signerWindow)
	for i := range signerWindow {
		m.sigRej.add(4568 + float64(i*60/(signerWindow-1)))
	}
	if got := texts(m); !strings.Contains(got, "the signer rejected 60% of 100 blocks") {
		t.Errorf("rejections: %s", got)
	}
	m = signerFixture(t)
	m.sigAcc, m.sigRej = newRing(signerWindow), newRing(signerWindow)
	for range signerWindow {
		m.sigAcc.add(150698)
		m.sigRej.add(4569)
	}
	if got := texts(m); !strings.Contains(got, "received 41 proposals in the last 9m55s and answered none") {
		t.Errorf("silent signer: %s", got)
	}
	m = signerFixture(t)
	m.signer.Err = "connection refused"
	if got := texts(m); !strings.Contains(got, "the signer's metrics don't answer: connection refused") {
		t.Errorf("metrics down: %s", got)
	}
}

func TestBlockBuckets(t *testing.T) {
	// 10 min of samples every 5 s: 2 blocks a minute, then a 5-minute stall (60 samples each half)
	var tips []float64
	h := 100.0
	for i := range 120 {
		if i < 60 && i%6 == 0 {
			h++
		}
		tips = append(tips, h)
	}
	// Counted back from the newest sample: the last two bars are the stall
	b := blockBuckets(tips, 30)
	if fmt.Sprint(b) != "[5 0 0]" {
		t.Errorf("buckets %v", b)
	}
	if got := sparkline0(b, 24); got != "█▁▁" {
		t.Errorf("sparkline0 %q", got)
	}
	// A full hour: 24 bars, and a block in the newest sample shows in the last bar (found by review,
	// 2026-12-08: counted from the oldest, 23 bars and never the newest 2.5 minutes)
	hour := make([]float64, histLen)
	hour[histLen-1] = 1
	if b := blockBuckets(hour, 30); len(b) != 24 || b[23] != 1 {
		t.Errorf("a full hour: %d bars, last %v", len(b), b[len(b)-1])
	}
	if b := meanBuckets(hour, 30); len(b) != 24 || b[23] != 1.0/30 {
		t.Errorf("a full hour of means: %d bars, last %v", len(b), b[len(b)-1])
	}
	if blockBuckets(tips[:30], 30) != nil {
		t.Error("an incomplete bucket is drawn")
	}
}

// Both HOST graphs are the last hour in bars of 2.5 min and always the same width (owner, 2026-11-16)
func TestHostGraphsAlign(t *testing.T) {
	m := uiFixture(t)
	m.cpuHist, m.tipHist = newRing(histLen), newRing(histLen)
	for i := range 100 { // a little over 8 min: 3 complete bars
		m.cpuHist.add(float64(40 + i%20))
		m.tipHist.add(float64(1000 + i/2))
	}
	if got := len(meanBuckets(m.cpuHist.values(), blockBucket)); got != 3 {
		t.Errorf("cpu bars %d", got)
	}
	var widths []int
	for _, l := range m.hostLines() {
		if f := strings.Fields(ansi.Strip(l)); len(f) > 1 && (f[0] == "cpu" || f[0] == "blocks") {
			widths = append(widths, len([]rune(f[1])))
		}
	}
	if len(widths) != 2 || widths[0] != graphWidth || widths[1] != graphWidth {
		t.Errorf("graph widths %v, want both %d", widths, graphWidth)
	}
}

// The share used, coloured from 85% and 95% (owner, 2026-12-03)
func TestUsedPct(t *testing.T) {
	for _, tc := range []struct {
		used, whole uint64
		pct, lv     int
	}{{0, 0, 0, lvOK}, {12, 100, 12, lvOK}, {849, 1000, 84, lvOK}, {85, 100, 85, lvWarn}, {949, 1000, 94, lvWarn}, {95, 100, 95, lvBad}, {100, 100, 100, lvBad}} {
		if pct, lv := usedPct(tc.used, tc.whole); pct != tc.pct || lv != tc.lv {
			t.Errorf("usedPct(%d, %d) = %d, %d; want %d, %d", tc.used, tc.whole, pct, lv, tc.pct, tc.lv)
		}
	}
}

// PoX is asked once per Bitcoin block, answered or not
func TestPoxAskedOncePerBitcoinBlock(t *testing.T) {
	var a poxAsked
	if !a.due(975206) {
		t.Error("never asked: due")
	}
	a.at(975206)
	if a.due(975206) {
		t.Error("asked at this Bitcoin block (even if it failed): not again")
	}
	if !a.due(975207) || a.due(0) {
		t.Error("a new Bitcoin block: due; no height yet: not")
	}
}

// The commit the stack runs from, and a warning when sbd was built from another (owner, 2026-12-10)
func TestCommits(t *testing.T) {
	for v, want := range map[string]string{
		"v0.1.0-rc2-97-g51aac3f": "51aac3f", "v0.1.0-rc2-97-g51aac3f-dirty": "51aac3f",
		"51aac3f": "51aac3f", "v0.1.0": "", "dev": "", "v1.0.0-gamma": "",
	} {
		if got := buildCommit(v); got != want {
			t.Errorf("buildCommit(%q) = %q, want %q", v, got, want)
		}
	}
	if !sameCommit("51aac3f", "51aac3fd") || sameCommit("51aac3f", "1a2b3c4") {
		t.Error("sameCommit")
	}
	m := uiFixture(t)
	m.w, m.h = 100, 30
	m.repo, m.build = "51aac3f", "51aac3f"
	out := ansi.Strip(m.render())
	if !strings.Contains(out, "sbd ui · mainnet · node,api,monitoring · checkout 51aac3f") || strings.Contains(out, "build-sbd") {
		t.Errorf("same commit: the hash, no warning:\n%s", out)
	}
	m.build = "1a2b3c4"
	if out := ansi.Strip(m.render()); !strings.Contains(out, "sbd was built from 1a2b3c4, the checkout is at 51aac3f: ./scripts/build-sbd.sh") {
		t.Errorf("another commit: a warning:\n%s", out)
	}
	m.repo = "" // no git: sbd's own commit
	if out := ansi.Strip(m.render()); !strings.Contains(out, "· sbd 1a2b3c4") || strings.Contains(out, "build-sbd") {
		t.Errorf("without git:\n%s", out)
	}
}

// What runs vs what the checkout would start (owner, 2026-12-10)
func TestDrift(t *testing.T) {
	m := uiFixture(t)
	m.c.Dir = "/srv/stacks"
	problems := func() string {
		var p []string
		for _, x := range m.problems() {
			p = append(p, x.text)
		}
		return strings.Join(p, " | ")
	}
	node, api := -1, -1
	for i, s := range m.svcs {
		switch s.Service {
		case "stacks-blockchain":
			node = i
		case "stacks-blockchain-api":
			api = i
		}
		m.svcs[i].Labels = "com.docker.compose.project.working_dir=/srv/stacks"
	}
	m.svcs = append(m.svcs, uiService{psRow: psRow{Service: "config", Name: "x-config-1", State: "exited",
		Labels: "com.docker.compose.project.working_dir=/srv/stacks"}})
	if got := problems(); strings.Contains(got, "older configuration") || strings.Contains(got, "settings changed") || strings.Contains(got, "another checkout") {
		t.Errorf("all current: %s", got)
	}
	// compose would recreate the API: its configuration changed since it started
	m.drift.recreate = []string{m.svcs[api].Name}
	if got := problems(); !strings.Contains(got, "started from an older configuration: stacks-blockchain-api (sbd start recreates just these)") {
		t.Errorf("a changed config: %s", got)
	}
	// stacks-core among them: the hint says it stops cleanly first
	m.drift.recreate = []string{m.svcs[api].Name, m.svcs[node].Name}
	if got := problems(); !strings.Contains(got, "stacks-blockchain, stacks-blockchain-api (sbd start recreates just these; stacks-core stops cleanly first") {
		t.Errorf("stacks-core changed: %s", got)
	}
	// The dry run always says it would recreate the (built) config job: not a change by itself
	cfg := len(m.svcs) - 1
	m.svcs[cfg].Labels += ",com.docker.compose.config-hash=aaa"
	m.drift.recreate, m.drift.configHash = []string{"x-config-1"}, "aaa"
	if got := problems(); strings.Contains(got, "settings changed") {
		t.Errorf("config job, same hash: %s", got)
	}
	// Its hash changed: .env values it renders from changed
	m.drift.configHash = "bbb"
	if got := problems(); !strings.Contains(got, "stacks-core's settings changed since it started: sbd restart node restarts just stacks-core") || strings.Contains(got, "older configuration") {
		t.Errorf("config job: %s", got)
	}
	m.drift.recreate = nil
	// A template or override newer than the running node
	m.drift.settingsAt = m.svcs[node].Started.Add(time.Hour)
	if got := problems(); !strings.Contains(got, "stacks-core's settings changed since it started") {
		t.Errorf("newer settings: %s", got)
	}
	m.drift.settingsAt = m.svcs[node].Started.Add(-time.Hour)
	// Started from another checkout: said once, instead of the rest
	m.svcs[node].Labels = "com.docker.compose.project.working_dir=/srv/other"
	if got := problems(); !strings.Contains(got, "the stack was started from another checkout: /srv/other") {
		t.Errorf("another checkout: %s", got)
	}
}

// The dry run's JSON progress lines name the containers compose would recreate
type dryRunDocker struct {
	fakeDocker
	stderr string
}

func (d *dryRunDocker) Stderr([]string) ([]byte, error) { return []byte(d.stderr), nil }

func TestCollectDrift(t *testing.T) {
	d := &dryRunDocker{stderr: `{"id":"Image x Building","text":"Building"}
{"id":"Container stacks-blockchain-docker-config-1","status":"Working","text":"Recreate"}
{"id":"Container stacks-blockchain-docker-config-1","status":"Done","text":"Recreated"}
{"id":"Container stacks-blockchain-api","status":"Working","text":"Recreate"}
{"id":"Container postgres","status":"Working","text":"Running"}
not json
`}
	d.hash = "config e798da2d\n"
	got := collectDrift(&Ctx{Docker: d, Env: mustParse(t, "NETWORK=mainnet\n")})
	if strings.Join(got.recreate, ",") != "stacks-blockchain-docker-config-1,stacks-blockchain-api" || got.configHash != "e798da2d" {
		t.Errorf("recreate %v, hash %q", got.recreate, got.configHash)
	}
}

// .env set back below the running version: say it's a downgrade, not "sbd start" (owner, 2026-12-22)
func TestDriftPinDowngrade(t *testing.T) {
	m := uiFixture(t)
	for i := range m.svcs {
		if m.svcs[i].Service == "stacks-blockchain" {
			m.svcs[i].Image = "ghcr.io/stacks-network/stacks-core:4.1.1"
			m.drift.recreate = []string{m.svcs[i].Name}
		}
	}
	m.drift.env = mustParse(t, "STACKS_CORE_VERSION=4.1.0\n")
	var got []string
	m.driftProblems(func(_ int, f string, a ...any) { got = append(got, fmt.Sprintf(f, a...)) })
	all := strings.Join(got, " | ")
	if !strings.Contains(all, "stacks-core: .env pins 4.1.0, older than the running 4.1.1. Going back can fail") ||
		!strings.Contains(all, "sbd env set STACKS_CORE_VERSION=4.1.1") || !strings.Contains(all, "sbd update node=4.1.0 --allow-downgrade") ||
		strings.Contains(all, "older configuration") {
		t.Errorf("%s", all)
	}
	// The older pin name counts too; the same version is no downgrade
	m.drift.env = mustParse(t, "STACKS_BLOCKCHAIN_VERSION=4.1.0\n")
	if d := pinDowngrades(m.drift.env, []Container{{Service: "stacks-blockchain", State: "running", Image: "x/stacks-core:4.1.1"}}); len(d) != 1 {
		t.Errorf("old name: %v", d)
	}
	if d := pinDowngrades(mustParse(t, "STACKS_CORE_VERSION=4.1.1\n"), []Container{{Service: "stacks-blockchain", State: "running", Image: "x/stacks-core:4.1.1"}}); len(d) != 0 {
		t.Errorf("same: %v", d)
	}
}

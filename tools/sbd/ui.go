package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// `sbd ui` is the live dashboard. It reads the stack and runs the routine
// actions as the CLI itself (`sbd start` etc.), so the two can never disagree; everything destructive
// stays CLI-only. Quitting leaves the stack running.

func init() {
	Commands = append(Commands, &Command{Name: "ui", Usage: "ui", Help: "Live dashboard: services, chain, host, logs; start/stop/restart/pull", Run: uiRun})
}

const (
	blockBucket  = 30  // 2.5 min at the 5 s poll: one bar of the HOST graphs
	graphWidth   = 24  // bars: the last hour ((histLen-1) / blockBucket)
	signerWindow = 120 // 10 min at the 5 s poll
	logKeep      = 500
	histLen      = 721 // 1 h at the 5 s chain poll, plus one: 24 bars of block counts need 720 intervals
	pollTime     = 5 * time.Second
	peersPoll    = 30 * time.Second // /v2/neighbors: peer counts change slowly
)

func uiRun(c *Ctx, args []string) (int, error) {
	if len(args) > 0 {
		return 2, usagef("ui: unexpected argument %q", args[0])
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return 2, usagef("ui needs a terminal; for scripts use sbd status --json")
	}
	if c.Remote {
		return 2, usagef("ui runs on stacks-core's host for now (it reads stacks-core and the API on localhost); run it there")
	}
	d, ok := c.Docker.(execDocker)
	if !ok {
		return 1, errors.New("ui needs the docker CLI")
	}
	cfg, err := loadProjectConfig(d)
	if err != nil {
		return 1, err
	}
	self, err := os.Executable()
	if err != nil {
		return 1, err
	}
	m := newUIModel(c, self)
	// The terminal's Ctrl-C reaches an action's docker command (which decides how to stop), not the
	// dashboard: in the dashboard itself Ctrl-C is a key press
	p := tea.NewProgram(m, tea.WithFPS(10), tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
		if _, ok := msg.(tea.InterruptMsg); ok {
			return nil
		}
		return msg
	}))
	done := make(chan struct{})
	refresh := make(chan struct{}, 1)
	m.logs = &logFollower{d: d, send: p.Send}
	cgroups := map[string]string{} // used by the stats stream only
	// Stats arrive a line per container per second; the screen gets them as one message a second
	var smu sync.Mutex
	pending := statsMsg{}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			smu.Lock()
			batch := pending
			pending = statsMsg{}
			smu.Unlock()
			if len(batch) > 0 {
				p.Send(batch)
			}
		}
	}()
	streams := []*exec.Cmd{
		streamLines(d, []string{"stats", "--format", "json"}, func(line string) {
			if r, ok := parseStatsLine(line); ok {
				s := statsSample{r, cgroupIO(r.ID, cgroups), time.Now()}
				smu.Lock()
				pending[r.Name] = s
				smu.Unlock()
			}
		}),
		streamLines(d, []string{"events", "--format", "{{.Action}}", "--filter", "type=container",
			"--filter", "label=com.docker.compose.project=" + cfg.Name}, func(string) {
			select {
			case refresh <- struct{}{}:
			default:
			}
		}),
	}
	go poll(p, c, refresh, done)
	if c.Value(releasesKey) == "1" {
		go checkReleases(p, done)
	}
	_, err = p.Run()
	close(done)
	m.logs.stop()
	for _, s := range streams {
		if s != nil && s.Process != nil {
			s.Process.Kill()
		}
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// streamLines runs a long-lived docker command and calls fn for each line of its output.
func streamLines(d execDocker, args []string, fn func(string)) *exec.Cmd {
	cmd := d.cmd(args)
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil
	}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			fn(sc.Text())
		}
		cmd.Wait()
	}()
	return cmd
}

// poll refreshes the containers every 5 s and whenever docker reports a change, and the chain and
// host with every 5 s tick.
func poll(p *tea.Program, c *Ctx, refresh <-chan struct{}, done <-chan struct{}) {
	client := &http.Client{Timeout: 3 * time.Second}
	rpcPort := portSetting(c, "STACKS_CORE_RPC_PORT", 20443)
	apiPort := portSetting(c, "STACKS_BLOCKCHAIN_API_PORT", 3999)
	signerPort := portSetting(c, "SIGNER_METRICS_PORT", 9154)
	withSigner := slices.Contains(List(c.Value("COMPOSE_PROFILES")), "signer")
	signers := map[int64]int{}
	synced := false // from the previous poll: PoX is asked for only then (fetchChain)
	// The last peers and PoX, kept between the polls that don't ask for them (chainOpts)
	var lastPeers time.Time
	var peersIn, peersOut, poxSigners int
	var pox *poxInfo
	var asked poxAsked
	t := time.NewTicker(pollTime)
	defer t.Stop()
	for full, polls := true, 0; ; {
		svcs, err := collectServices(c.Docker)
		p.Send(svcMsg{svcs, err})
		// The checkout vs what runs, every 5 minutes: it changes on a pull or an edit, and the dry run
		// builds the local job images (from cache) each time
		if full && polls%60 == 0 {
			p.Send(collectDrift(c))
		}
		if full {
			polls++
			opts := chainOpts{Pox: synced, PoxBurn: asked.burn, Neighbors: time.Since(lastPeers) >= peersPoll}
			ci := fetchChain(client, endpoint(svcs, "stacks-blockchain", rpcPort),
				endpoint(svcs, "stacks-blockchain-api", apiPort), c.Value(refKey), signers, opts)
			if ci.PeersFetched {
				lastPeers, peersIn, peersOut = time.Now(), ci.PeersIn, ci.PeersOut
			} else {
				ci.PeersIn, ci.PeersOut = peersIn, peersOut
			}
			if opts.Pox && ci.NodeErr == "" {
				asked.at(ci.Burn)
			}
			switch {
			case ci.PoxFetched:
				pox, poxSigners = ci.Pox, ci.Signers
			case synced && pox != nil:
				ci.Pox, ci.Signers = pox, poxSigners
			}
			_, lv := syncStatus(ci, time.Now())
			synced = lv == lvOK
			// Synced with no PoX yet (the first poll after a start, which can't know it's synced until
			// now): ask right away instead of a poll later (owner, 2026-12-03: "waiting" showed at the tip)
			if synced && pox == nil && !ci.PoxFetched && asked.due(ci.Burn) {
				asked.at(ci.Burn)
				if again := fetchChain(client, endpoint(svcs, "stacks-blockchain", rpcPort), "", "", signers,
					chainOpts{Pox: true}); again.PoxFetched {
					pox, poxSigners = again.Pox, again.Signers
					ci.Pox, ci.Signers, ci.PoxSkipped = pox, poxSigners, false
				}
			}
			p.Send(chainMsg{ci, time.Now()})
			if withSigner {
				p.Send(signerMsg{fetchSigner(client, endpoint(svcs, "stacks-signer", signerPort)), time.Now()})
			}
			p.Send(hostMsg(collectHost(c)))
		}
		select {
		case <-done:
			return
		case <-t.C:
			full = true
		case <-refresh:
			full = false
		}
	}
}

func portSetting(c *Ctx, key string, def int) int {
	if n, err := strconv.Atoi(c.Value(key)); err == nil {
		return n
	}
	return def
}

// logFollower follows one service's log at a time; lines of a replaced follower are dropped by gen.
type logFollower struct {
	d    execDocker
	send func(tea.Msg)
	mu   sync.Mutex
	cmd  *exec.Cmd
	gen  int
}

// logMsg carries the lines of a quarter second: a busy node logs dozens a second, and drawing the
// screen for each would cost more CPU than the rest of the dashboard.
type logMsg struct {
	gen   int
	lines []string
}

func (f *logFollower) follow(service string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopLocked()
	f.gen++
	gen := f.gen
	lines := make(chan string, 1000)
	f.cmd = streamLines(f.d, []string{"compose", "--profile", "*", "logs", "-f", "--no-color", "--no-log-prefix", "--tail", "200", service},
		func(line string) {
			select {
			case lines <- line:
			default: // the screen can't show that many anyway
			}
		})
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for range t.C {
			var batch []string
		drain:
			for {
				select {
				case l := <-lines:
					batch = append(batch, l)
				default:
					break drain
				}
			}
			if f.current() != gen {
				return
			}
			if len(batch) > 0 {
				f.send(logMsg{gen, batch})
			}
		}
	}()
}

func (f *logFollower) current() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gen
}

func (f *logFollower) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopLocked()
}

func (f *logFollower) stopLocked() {
	if f.cmd != nil && f.cmd.Process != nil {
		f.cmd.Process.Kill()
	}
	f.cmd = nil
}

type (
	svcMsg struct {
		svcs []uiService
		err  error
	}
	statsSample struct {
		row statsRow
		io  ioCount
		at  time.Time
	}
	statsMsg map[string]statsSample // by container name
	chainMsg struct {
		ci chainInfo
		at time.Time
	}
	signerMsg struct {
		si signerInfo
		at time.Time
	}
	hostMsg   hostInfo
	clockMsg  time.Time
	actionMsg struct {
		name string
		err  error
	}
)

type uiModel struct {
	c      *Ctx
	self   string
	logs   *logFollower
	w, h   int
	now    time.Time
	svcs   []uiService
	latest releasesMsg // the latest releases, when SBD_UI_CHECK_RELEASES=1 and the check got through
	// The node's Bitcoin height and when it last changed, as seen by this dashboard (burnStall)
	lastBurn  int64
	burnSince time.Time
	svcErr    string
	use       map[string]*resUse // by container name
	chain     chainInfo
	chainAt   time.Time
	host      hostInfo
	cpuHist   *ring
	tipHist   *ring
	signer    signerInfo
	signerAt  time.Time
	// The signer's cumulative counters at each poll, for the last 10 minutes' rates
	sigAcc, sigRej, sigProp *ring
	logSvc                  string
	lines                   []string
	warns                   []string // warning and error lines, kept apart so the chatty INFO lines don't push them out
	warnOnly                bool
	logView                 bool          // the full-screen log view; logs are followed only while it is open
	confirm                 string        // the action awaiting y/N
	choosing                []updateOffer // the u menu, while it's open
	pending                 updateOffer   // the update awaiting y/N (confirm "u")
	help                    bool
	status                  string   // result of the last action
	repo, build             string   // the checkout's and sbd's commits (commit.go)
	drift                   driftMsg // the checkout's config hashes and settings' age (drift.go)
}

func newUIModel(c *Ctx, self string) *uiModel {
	return &uiModel{c: c, self: self, now: time.Now(), use: map[string]*resUse{}, repo: repoCommit(c.Dir), build: buildCommit(version),
		cpuHist: newRing(histLen), tipHist: newRing(histLen),
		sigAcc: newRing(signerWindow), sigRej: newRing(signerWindow), sigProp: newRing(signerWindow), logSvc: "stacks-blockchain"}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return clockMsg(t) })
}

func (m *uiModel) followLogs() tea.Cmd {
	m.lines, m.warns = nil, nil
	svc := m.logSvc
	return func() tea.Msg {
		if m.logs != nil {
			m.logs.follow(svc)
		}
		return nil
	}
}

func (m *uiModel) closeLogs() {
	m.logView, m.lines, m.warns = false, nil, nil
	if m.logs != nil {
		m.logs.stop()
	}
}

func (m *uiModel) Init() tea.Cmd { return tick() }

// shownServices are the containers to list: running ones, and ones that failed. A job that finished
// (seed, config-check) is not a service.
func (m *uiModel) shownServices() []uiService {
	var out []uiService
	for _, s := range m.svcs {
		if s.State != "exited" || s.ExitCode != 0 {
			out = append(out, s)
		}
	}
	rank := map[string]int{"stacks-blockchain": 0, "stacks-blockchain-api": 1, "postgres": 2, "stacks-signer": 3, "proxy": 4}
	sort.SliceStable(out, func(i, j int) bool {
		ri, ok := rank[out[i].Service]
		if !ok {
			ri = 10
		}
		rj, ok := rank[out[j].Service]
		if !ok {
			rj = 10
		}
		if ri != rj {
			return ri < rj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (m *uiModel) container(service string) string {
	for _, s := range m.svcs {
		if s.Service == service {
			return s.Name
		}
	}
	return ""
}

// actions run the CLI itself in the terminal (its own output and progress), then return.
var actions = map[string][]string{
	"s": {"start"}, "x": {"stop"}, "r": {"restart"}, "p": {"pull"}, "e": {"logs", "export"},
}

var confirmText = map[string]string{
	"x": "Stop the stack? stacks-core stops first (up to STACKS_SHUTDOWN_TIMEOUT). y/N",
	"r": "Restart the stack? stacks-core is offline until it's back. y/N",
}

// confirmPrompt is the y/N question before an action.
func (m *uiModel) confirmPrompt(key string) string {
	if key == "u" {
		return m.pending.prompt
	}
	if key == "e" {
		if m.logView {
			return "Export the " + m.logSvc + " log, gzipped, to exported-logs/<time>/? y/N"
		}
		return "Export every container's full log, gzipped (can be several GB), to exported-logs/<time>/? y/N"
	}
	return confirmText[key]
}

func (m *uiModel) run(key string) tea.Cmd {
	args := actions[key]
	if key == "u" {
		args = append([]string{"update"}, m.pending.args...)
	}
	// In the log view, the export is of the service shown
	if key == "e" && m.logView {
		args = append(slices.Clone(args), m.logSvc)
	}
	a := &actionCmd{self: m.self, dir: m.c.Dir, args: args}
	name := strings.Join(args, " ")
	return tea.Exec(a, func(err error) tea.Msg { return actionMsg{name, err} })
}

func (m *uiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case clockMsg:
		m.now = time.Time(msg)
		return m, tick()
	case svcMsg:
		m.svcs, m.svcErr = msg.svcs, ""
		if msg.err != nil {
			m.svcErr = msg.err.Error()
		}
	case statsMsg:
		for name, st := range msg {
			u := m.use[name]
			if u == nil {
				u = &resUse{}
				m.use[name] = u
			}
			u.update(st.row, st.io, st.at)
		}
	case chainMsg:
		m.chain, m.chainAt = msg.ci, msg.at
		if msg.ci.Burn > 0 && msg.ci.Burn != m.lastBurn {
			m.lastBurn, m.burnSince = msg.ci.Burn, msg.at
		}
		if u := m.use[m.container("stacks-blockchain")]; u != nil {
			m.cpuHist.add(u.CPU)
		}
		if msg.ci.Tip > 0 {
			m.tipHist.add(float64(msg.ci.Tip))
		}
	case signerMsg:
		m.signer, m.signerAt = msg.si, msg.at
		if msg.si.Err == "" {
			m.sigAcc.add(msg.si.Accepted)
			m.sigRej.add(msg.si.Rejected)
			m.sigProp.add(msg.si.Proposals)
		}
	case hostMsg:
		m.host = hostInfo(msg)
	case driftMsg:
		m.drift = msg
	case releasesMsg:
		// A failed check leaves the last known releases (none at first: versions show uncoloured)
		if m.latest == nil {
			m.latest = releasesMsg{}
		}
		for k, v := range msg {
			m.latest[k] = v
		}
	case logMsg:
		if m.logs != nil && msg.gen != m.logs.current() {
			break
		}
		for _, l := range msg.lines {
			l = cleanLine(l)
			m.lines = append(m.lines, l)
			if warnRe.MatchString(l) {
				m.warns = append(m.warns, l)
			}
		}
		m.lines, m.warns = keepLast(m.lines, logKeep), keepLast(m.warns, logKeep)
	case actionMsg:
		m.status = "sbd " + msg.name + ": done"
		if msg.err != nil {
			m.status = "sbd " + msg.name + ": " + msg.err.Error()
		}
		if m.logView {
			return m, m.followLogs()
		}
	case tea.KeyPressMsg:
		return m.key(msg.String())
	}
	return m, nil
}

func (m *uiModel) key(k string) (tea.Model, tea.Cmd) {
	if offers := m.choosing; len(offers) > 0 {
		m.choosing = nil
		if o, ok := pickOffer(offers, k); ok {
			m.pending, m.confirm = o, "u"
			return m, nil
		}
		m.status = "cancelled"
		return m, nil
	}
	if m.confirm != "" {
		a := m.confirm
		m.confirm = ""
		if k == "y" || k == "Y" {
			return m, m.run(a)
		}
		m.status = "cancelled"
		return m, nil
	}
	if m.help {
		m.help = false
		if k != "q" && k != "ctrl+c" {
			return m, nil
		}
	}
	switch k {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "?", "h":
		m.help = true
	case "x", "r", "e":
		m.confirm = k
	case "u":
		switch offers := m.updateOffers(); len(offers) {
		case 0:
			m.status = "nothing to update"
			if m.c.Value(releasesKey) != "1" {
				m.status += " (SBD_UI_CHECK_RELEASES=1 also looks for new releases)"
			}
		case 1:
			m.pending, m.confirm = offers[0], "u"
		default:
			m.choosing = offers
		}
	case "s", "p":
		return m, m.run(k)
	case "w":
		m.warnOnly = !m.warnOnly
	case "esc":
		if m.logView {
			m.closeLogs()
		}
	case "l":
		if !m.logView {
			m.logView = true
			return m, m.followLogs()
		}
		var names []string
		for _, s := range m.shownServices() {
			if !slices.Contains(names, s.Service) {
				names = append(names, s.Service)
			}
		}
		if len(names) > 0 {
			i := slices.Index(names, m.logSvc)
			m.logSvc = names[(i+1)%len(names)]
			return m, m.followLogs()
		}
	}
	return m, nil
}

func keepLast(l []string, n int) []string {
	if len(l) > n {
		return l[len(l)-n:]
	}
	return l
}

func cleanLine(s string) string {
	return strings.ReplaceAll(ansi.Strip(s), "\t", "    ")
}

var (
	stOK   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	stWarn = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	stBad  = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	stDim  = lipgloss.NewStyle().Faint(true)
	stHead = lipgloss.NewStyle().Bold(true)
)

func level(s string, lv int) string {
	switch lv {
	case lvOK:
		return stOK.Render(s)
	case lvWarn:
		return stWarn.Render(s)
	}
	return stBad.Render(s)
}

// fit truncates or pads a styled string to exactly w cells.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = ansi.Truncate(s, w, "…")
	if n := lipgloss.Width(s); n < w {
		s += strings.Repeat(" ", w-n)
	}
	return s
}

func rule(title string, w int) string {
	t := "── " + title + " "
	return stDim.Render(t + strings.Repeat("─", max(w-lipgloss.Width(t), 0)))
}

func (m *uiModel) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "sbd ui"
	return v
}

func (m *uiModel) render() string {
	w, h := m.w, m.h
	if w <= 0 || h <= 0 {
		w, h = 80, 24
	}
	if m.help {
		return clip(m.helpLines(), w, h)
	}
	if m.logView {
		return m.renderLogs(w, h)
	}
	var top []string
	head := fmt.Sprintf("sbd ui · %s · %s", m.c.Value("NETWORK"), m.c.Value("COMPOSE_PROFILES"))
	// Named for what it is: the checkout's commit, not necessarily the one the stack was started from
	switch {
	case m.repo != "":
		head += " · checkout " + m.repo
	case m.build != "":
		head += " · sbd " + m.build
	}
	title := stHead.Render(head)
	clock := m.now.Format("15:04:05")
	top = append(top, fit(title, w-len(clock)-1)+" "+clock)
	top = append(top, m.serviceLines(w)...)
	left, right := m.chainLines(), m.hostLines()
	if w >= 80 {
		lw := w / 2
		top = append(top, fit(rule("CHAIN", lw-1)+" "+rule("HOST", w-lw), w))
		for i := 0; i < max(len(left), len(right)); i++ {
			var l, r string
			if i < len(left) {
				l = left[i]
			}
			if i < len(right) {
				r = right[i]
			}
			top = append(top, fit(" "+l, lw)+fit(r, w-lw))
		}
	} else {
		top = append(top, rule("CHAIN", w))
		for _, l := range left {
			top = append(top, " "+l)
		}
		top = append(top, rule("HOST", w))
		for _, l := range right {
			top = append(top, " "+l)
		}
	}
	top = append(top, rule("POX", w))
	for _, l := range m.poxLines() {
		top = append(top, " "+l)
	}
	if m.withSigner() {
		top = append(top, rule("SIGNER", w))
		for _, l := range m.signerLines() {
			top = append(top, " "+l)
		}
	}
	// Problems come last, so the panels above stay put as the list grows into the free rows; when it
	// doesn't fit, its last line says how many more there are
	keys := "s start  x stop  r restart  p pull  l logs  e export  ? help  q quit"
	if len(m.updateOffers()) > 0 {
		keys = "u update  " + keys
	}
	top = append(top, rule("PROBLEMS", w))
	ps := m.problems()
	if room := h - len(m.bottom(keys, w)) - len(top); len(ps) > room && room > 0 {
		more := len(ps) - room + 1
		ps = append(ps[:room-1], problem{fmt.Sprintf("… and %d more", more), lvWarn})
	}
	for _, p := range ps {
		top = append(top, " "+level(p.text, p.lv))
	}
	return m.screen(top, nil, keys, w, h)
}

// bottom is the status line, if any, and the keys.
func (m *uiModel) bottom(keys string, w int) []string {
	var b []string
	switch {
	case len(m.choosing) > 0:
		for _, l := range wrapText(chooserLine(m.choosing), w) {
			b = append(b, stWarn.Render(l))
		}
	case m.confirm != "":
		for _, l := range wrapText(m.confirmPrompt(m.confirm), w) {
			b = append(b, stWarn.Render(l))
		}
	case m.status != "" || m.svcErr != "":
		s := m.status
		if m.svcErr != "" {
			s = stBad.Render("docker: " + m.svcErr)
		}
		b = append(b, s)
	}
	if w < lipgloss.Width(keys) {
		keys = "? keys  q quit"
	}
	return append(b, stDim.Render(keys))
}

// screen lays out a view: top, then the tail of fill, then the status line and the keys at the bottom.
func (m *uiModel) screen(top, fill []string, keys string, w, h int) string {
	bottom := m.bottom(keys, w)
	room := max(h-len(bottom), 0)
	if len(top) > room {
		top = top[:room]
	}
	if n := room - len(top); len(fill) > n {
		fill = fill[len(fill)-n:]
	}
	out := append(top, fill...)
	for len(out) < room {
		out = append(out, "")
	}
	return clip(append(out, bottom...), w, h)
}

// renderLogs is the full-screen log view of one service.
func (m *uiModel) renderLogs(w, h int) string {
	filter := ""
	logs := m.lines
	if m.warnOnly {
		filter = ", WARN+"
		logs = m.warns
		if len(logs) == 0 {
			logs = []string{stDim.Render(fmt.Sprintf("no warnings or errors in the last %d lines (w shows all)", len(m.lines)))}
		}
	}
	top := []string{rule("LOGS "+m.logSvc+filter, w)}
	return m.screen(top, logs, "l next service  w warn+  e export  esc back  q quit", w, h)
}

// clip makes every line exactly w wide and keeps the first h lines.
func clip(lines []string, w, h int) string {
	if len(lines) > h {
		lines = lines[:h]
	}
	for i, l := range lines {
		lines[i] = fit(l, w)
	}
	return strings.Join(lines, "\n")
}

func (m *uiModel) serviceLines(w int) []string {
	wide := w >= 80
	// VERSION (owner, 2026-12-04): the image tag; for stacks-core, the signer and the API, green when it is
	// the latest release, yellow with ↑ when a newer one is out, uncoloured when that isn't known
	row := func(svc, ver, state, up, cpu, mem, io, rst string) string {
		if wide {
			return fit(svc, 22) + " " + fit(ver, 7) + " " + fit(state, 9) + " " + fmt.Sprintf("%6s %5s %9s %12s %4s", up, cpu, mem, io, rst)
		}
		return fit(svc, max(w-36, 8)) + " " + fit(state, 9) + " " + fmt.Sprintf("%6s %10s", cpu, mem)
	}
	lines := []string{stDim.Render(row("SERVICE", "VERSION", "STATE", "UP", "CPU", "MEM", "IO R/W", "RST"))}
	svcs := m.shownServices()
	if len(svcs) == 0 {
		return append(lines, stWarn.Render("no containers: the stack isn't running (s starts it)"))
	}
	for _, s := range svcs {
		state, lv := s.State, lvBad
		switch {
		case s.State == "running" && s.Health == "unhealthy":
			state, lv = "unhealthy", lvBad
		case s.State == "running" && s.Health == "starting":
			state, lv = "starting", lvWarn
		case s.State == "running" && s.Health == "healthy":
			state, lv = "healthy", lvOK
		case s.State == "running":
			lv = lvOK
		case s.State == "restarting":
			lv = lvWarn
		}
		up, cpu, mem, io, rst := "-", "-", "-", "-", strconv.Itoa(s.Restarts)
		if s.State == "running" {
			if !s.Started.IsZero() {
				up = shortDur(m.now.Sub(s.Started))
			}
			if u := m.use[s.Name]; u != nil {
				cpu, mem = fmt.Sprintf("%.0f%%", u.CPU), bytesIEC(u.Mem)
				if u.HasIO {
					io = rate(u.ReadRate) + "/" + rate(u.WriteRate)
				}
			}
		}
		rl := lvOK
		if s.Restarts > 0 {
			rl = lvWarn
		}
		ver := imageVersion(s.Image)
		if _, tracked := releaseOf[s.Service]; tracked && ver != "" && m.latest[releaseOf[s.Service]] != "" {
			if m.newerRelease(s) != "" {
				ver = level(ver+"↑", lvWarn)
			} else {
				ver = level(ver, lvOK)
			}
		}
		l := row(s.Service, ver, level(state, lv), up, cpu, mem, io, "")
		if wide {
			l = strings.TrimRight(l, " ") + " " + level(fmt.Sprintf("%3s", rst), rl)
		}
		lines = append(lines, l)
	}
	return lines
}

func (m *uiModel) chainLines() []string {
	ci := m.chain
	if m.chainAt.IsZero() {
		return []string{stDim.Render("waiting for the first poll…")}
	}
	var l []string
	if ci.NodeErr != "" {
		l = append(l, "node    "+stBad.Render(ci.NodeErr))
	} else {
		tip := "tip     " + commas(ci.Tip)
		if vals := m.tipHist.values(); len(vals) > 12 {
			tip += stDim.Render(fmt.Sprintf("  +%.0f/min", vals[len(vals)-1]-vals[len(vals)-13]))
		}
		l = append(l, tip)
	}
	s, lv := syncStatus(ci, m.now)
	l = append(l, "status  "+level(s, lv))
	if ci.NodeErr == "" {
		burn := "burn    " + commas(ci.Burn)
		if !ci.BurnTime.IsZero() {
			age := m.now.Sub(ci.BurnTime)
			blv := lvOK
			if _, stalled := m.burnStall(); stalled {
				blv = lvWarn
			}
			burn += "  " + level("block "+shortDur(max(age, 0))+" ago", blv)
		}
		l = append(l, burn)
	}
	if ci.APIErr != "" && ci.APITip == 0 {
		l = append(l, "api     "+stBad.Render(ci.APIErr))
	} else {
		lag := ci.Tip - ci.APITip
		llv := lvOK
		if lag > refTolerance {
			llv = lvWarn
		}
		l = append(l, "api     "+commas(ci.APITip)+"  "+level("lag "+commas(lag), llv))
	}
	if ci.NodeErr == "" {
		plv := lvOK
		if ci.PeersIn+ci.PeersOut == 0 {
			plv = lvBad
		}
		l = append(l, "peers   "+level(fmt.Sprintf("%d out, %d in", ci.PeersOut, ci.PeersIn), plv))
	}
	return l
}

func (m *uiModel) hostLines() []string {
	h := m.host
	var l []string
	// Free space on the filesystem(s) holding the chainstate and the API database (not their size)
	// "84% used · 345.0 free of 2.0 TiB": the share first, coloured as it fills, then the free space,
	// which is what decides whether a seed or the next months fit (owner, 2026-12-03)
	for _, d := range h.Disks {
		pct, lv := usedPct(d.Total-d.Free, d.Total)
		l = append(l, fmt.Sprintf("%-7s %s · %s", d.Label, level(fmt.Sprintf("%d%% used", pct), lv), ofIEC(d.Free, d.Total, "free")))
	}
	if h.Load != "" {
		l = append(l, "load    "+h.Load)
	}
	if h.MemTotal > 0 {
		used := h.MemTotal - h.MemAvail
		pct, lv := usedPct(used, h.MemTotal)
		l = append(l, "memory  "+level(fmt.Sprintf("%d%% used", pct), lv)+" · "+strings.Replace(ofIEC(used, h.MemTotal, "used"), " used of ", " of ", 1))
	}
	cpu := m.cpuHist.values()
	if len(cpu) > 0 {
		// The last hour in 24 bars of 2.5 min (the average of each), like the blocks graph below
		l = append(l, fmt.Sprintf("cpu     %s %.0f%%", padLeft(sparkline0(meanBuckets(cpu, blockBucket), graphWidth), graphWidth), cpu[len(cpu)-1]))
	}
	// Blocks per 2.5 min over the last hour (24 bars), and the last minute's rate
	if tips := m.tipHist.values(); len(tips) > 12 {
		bars := padLeft(sparkline0(blockBuckets(tips, blockBucket), graphWidth), graphWidth)
		l = append(l, fmt.Sprintf("blocks  %s %.0f/min", bars, tips[len(tips)-1]-tips[len(tips)-13]))
	}
	return l
}

type problem struct {
	text string
	lv   int
}

// problems are what needs a look, from state only: containers, whether the node and the API answer,
// and the chain checks. Log messages change between releases, so none are matched (owner, 2026-11-09).
// burnStall reports how long the node's Bitcoin height has stood still, and whether that is longer
// than Bitcoin's own gaps (burnStaleAge). At the tip, from the latest Bitcoin block's age. While
// behind, that block is old by nature (F10), so from how long this dashboard has seen the height
// unchanged: a stalled Bitcoin peer, which stops the node and makes it fall behind, still shows
// (found by review, 2026-12-08: the warning hid itself in that case).
func (m *uiModel) burnStall() (time.Duration, bool) {
	ci := m.chain
	if _, lv := syncStatus(ci, m.now); lv == lvOK {
		if ci.BurnTime.IsZero() {
			return 0, false
		}
		d := m.now.Sub(ci.BurnTime)
		return d, d > burnStaleAge
	}
	if m.burnSince.IsZero() {
		return 0, false
	}
	d := m.now.Sub(m.burnSince)
	return d, d > burnStaleAge
}

func (m *uiModel) problems() []problem {
	if m.chainAt.IsZero() {
		return []problem{{"checking…", lvOK}}
	}
	var ps []problem
	add := func(lv int, format string, a ...any) { ps = append(ps, problem{fmt.Sprintf(format, a...), lv}) }
	if m.repo != "" && m.build != "" && !sameCommit(m.repo, m.build) {
		add(lvWarn, "sbd was built from %s, the checkout is at %s: ./scripts/build-sbd.sh", m.build, m.repo)
	}
	m.driftProblems(add)
	running := map[string]bool{}
	for _, s := range m.shownServices() {
		switch {
		case s.State == "exited":
			add(lvBad, "%s exited with code %d", s.Service, s.ExitCode)
		case s.State == "restarting":
			add(lvBad, "%s is restarting (%d restarts)", s.Service, s.Restarts)
		case s.State == "running" && s.Health == "unhealthy":
			add(lvBad, "%s is unhealthy", s.Service)
		case s.State == "running" && s.Restarts > 0 && m.now.Sub(s.Started) < 15*time.Minute:
			add(lvWarn, "%s restarted %s ago (%d restarts)", s.Service, shortDur(m.now.Sub(s.Started)), s.Restarts)
		}
		running[s.Service] = running[s.Service] || s.State == "running"
		if v := m.newerRelease(s); v != "" {
			short := shortName[s.Service]
			add(lvWarn, "%s %s is out (running %s): u updates it", short, v, imageVersion(s.Image))
		}
	}
	ci := m.chain
	if running["stacks-blockchain"] && ci.NodeErr != "" {
		add(lvBad, "stacks-core doesn't answer on its RPC port: %s", ci.NodeErr)
	}
	if running["stacks-blockchain-api"] && ci.APIErr != "" {
		add(lvBad, "the API doesn't answer: %s", ci.APIErr)
	}
	if ci.NodeErr == "" && ci.APIErr == "" {
		if s, lv := syncStatus(ci, m.now); lv != lvOK {
			add(lv, "%s", s)
		}
		if lag := ci.Tip - ci.APITip; lag > refTolerance {
			add(lvWarn, "the API is %s blocks behind stacks-core: is it receiving blocks?", commas(lag))
		}
	}
	if d, stalled := m.burnStall(); stalled {
		add(lvWarn, "no new Bitcoin block for %s: check the Bitcoin peer (BTC_HOST)", shortDur(d))
	}
	if ci.NodeErr == "" && ci.PeersIn+ci.PeersOut == 0 {
		add(lvBad, "stacks-core has no peers")
	}
	ps = append(ps, m.signerProblems(running["stacks-signer"])...)
	if len(ps) == 0 {
		return []problem{{"none", lvOK}}
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].lv > ps[j].lv })
	return ps
}

// poxLines show the stacking cycle and how many signers signed the latest block. The count is of
// signatures, not signing weight (blocks need 70% of the weight): the API doesn't say who signed.
func (m *uiModel) poxLines() []string {
	ci := m.chain
	if ci.Pox == nil {
		if ci.PoxSkipped {
			return []string{stDim.Render("shown once stacks-core has caught up")}
		}
		return []string{stDim.Render("no PoX data from stacks-core yet")}
	}
	p := ci.Pox
	eta := func(blocks int64) string { return shortDur(time.Duration(blocks) * 10 * time.Minute) }
	cycle := fmt.Sprintf("cycle   %d, reward phase · %d starts in %s blocks (~%s)", p.Current.ID, p.Next.ID, commas(p.Next.UntilReward), eta(p.Next.UntilReward))
	if p.Next.UntilPrepare <= 0 {
		cycle = fmt.Sprintf("cycle   %d, prepare phase for %d · starts in %s blocks (~%s)", p.Current.ID, p.Next.ID, commas(p.Next.UntilReward), eta(p.Next.UntilReward))
	}
	l := []string{cycle, fmt.Sprintf("stacked %s now · %s so far for cycle %d · min to stack %s", stx(p.Current.Stacked), strings.TrimSuffix(stx(p.Next.Stacked), " STX"), p.Next.ID, stx(p.MinUSTX))}
	switch {
	case ci.Signatures >= 0 && ci.Signers > 0:
		l = append(l, fmt.Sprintf("signed  %d signatures on block %s (%d signers in cycle %d)", ci.Signatures, commas(ci.APITip), ci.Signers, p.Current.ID))
	case ci.Signatures >= 0:
		l = append(l, fmt.Sprintf("signed  %d signatures on block %s", ci.Signatures, commas(ci.APITip)))
	}
	return l
}

func (m *uiModel) helpLines() []string {
	return []string{
		stHead.Render("sbd ui: keys"),
		"",
		"  s  start      sbd start (the services in COMPOSE_PROFILES)",
		"  x  stop       sbd stop (asks first; stacks-core stops first)",
		"  r  restart    sbd restart (asks first)",
		"  p  pull       sbd pull (then restart to use the new images)",
		"  u  update     sbd update (asks first): to this repo's pin or the latest release,",
		"                whichever is newer; a for all at once (one stacks-core restart)",
		"  e  export     sbd logs export (asks first): every container's log, gzipped,",
		"                to exported-logs/<time>/; in the log view, that service only",
		"  l  logs       full-screen log: l next service, w warnings only, esc back",
		"  q  quit       the stack keeps running",
		"",
		"VERSION: the image's tag. With SBD_UI_CHECK_RELEASES=1 the stacks-core, signer and API",
		"versions are green when current, yellow with ↑ when a newer release is out.",
		"HOST disk: how full the filesystem with the chainstate and the API database is",
		"(chain and db when they're on different ones), and its free space; not their size.",
		"HOST cpu and blocks: the last hour in bars of 2.5 min (stacks-core CPU averaged; new",
		"blocks counted, so an empty bar is a stall); dots are minutes not seen yet.",
		"",
		stHead.Render("In a shell (not in the dashboard)"),
		"",
		"  sbd seed                  restore from the Hiro archive (stack stopped)",
		"  sbd reset                 delete this network's chainstate and API database",
		"  sbd db upgrade            upgrade the API database to POSTGRES_VERSION",
		"  sbd env set KEY=VALUE     change a setting, e.g. COMPOSE_PROFILES",
		"  sbd init, sbd migrate, sbd bns, sbd doctor",
		"",
		"Every action is a plain docker compose command: sbd plan <command> shows it.",
		"",
		stDim.Render("any key returns"),
	}
}

// actionCmd runs `sbd <args>` in the terminal while the dashboard is paused, then waits for Enter
// so its output can be read.
type actionCmd struct {
	self, dir string
	args      []string
	in        io.Reader
	out, err  io.Writer
}

func (a *actionCmd) SetStdin(r io.Reader)  { a.in = r }
func (a *actionCmd) SetStdout(w io.Writer) { a.out = w }
func (a *actionCmd) SetStderr(w io.Writer) { a.err = w }

func (a *actionCmd) Run() error {
	fmt.Fprintf(a.out, "$ sbd %s\n", strings.Join(a.args, " "))
	cmd := exec.Command(a.self, append([]string{"--project-dir", a.dir}, a.args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	err := cmd.Run()
	fmt.Fprint(a.out, "\nPress Enter to return to the dashboard.")
	bufio.NewReader(a.in).ReadString('\n')
	return err
}

func (m *uiModel) withSigner() bool {
	return slices.Contains(List(m.c.Value("COMPOSE_PROFILES")), "signer")
}

// window is the change of a cumulative counter over the samples kept (at most 10 min).
func window(r *ring) (float64, time.Duration) {
	v := r.values()
	if len(v) < 2 {
		return 0, 0
	}
	return v[len(v)-1] - v[0], time.Duration(len(v)-1) * pollTime
}

// signerLines: the signer's view of the node, its cycle, and the block responses it sent. Whether it
// is registered in the cycle's signer set isn't shown: that needs its public key.
func (m *uiModel) signerLines() []string {
	si := m.signer
	switch {
	case m.signerAt.IsZero():
		return []string{stDim.Render("waiting for the first poll…")}
	case si.Err != "":
		return []string{"metrics " + stBad.Render(si.Err)}
	}
	node := fmt.Sprintf("node    height %s", commas(si.NodeHeight))
	if m.chain.Tip > 0 {
		lag := m.chain.Tip - si.NodeHeight
		lv := lvOK
		if lag > signerMaxLag {
			lv = lvWarn
		}
		node += "  " + level("lag "+commas(lag), lv)
	}
	node += fmt.Sprintf(" · cycle %d", si.Cycle)
	total := si.Accepted + si.Rejected
	share := 0.0
	if total > 0 {
		share = 100 * si.Rejected / total
	}
	l := []string{node, fmt.Sprintf("blocks  %s accepted · %s rejected (%.1f%%)", commas(int64(si.Accepted)), commas(int64(si.Rejected)), share)}
	acc, span := window(m.sigAcc)
	rej, _ := window(m.sigRej)
	recent := ""
	if span > 0 {
		recent = fmt.Sprintf("last %s +%.0f accepted, +%.0f rejected", shortDur(span), acc, rej)
	}
	if si.LatCount > 0 {
		if recent != "" {
			recent += " · "
		}
		recent += fmt.Sprintf("avg response %.0f ms", si.LatencySum/si.LatCount)
	}
	if recent != "" {
		l = append(l, recent)
	}
	return l
}

// Thresholds of the StacksSignerBehindNode and StacksSignerRejecting alerts (conf/monitoring/rules)
const (
	signerMaxLag     = 5
	signerMinSample  = 10 // responses in the window before a rejection share means anything
	signerRejectRate = 0.5
)

func (m *uiModel) signerProblems(running bool) []problem {
	if !m.withSigner() || m.signerAt.IsZero() || !running {
		return nil
	}
	si := m.signer
	if si.Err != "" {
		return []problem{{"the signer's metrics don't answer: " + si.Err, lvBad}}
	}
	var ps []problem
	if lag := m.chain.Tip - si.NodeHeight; m.chain.Tip > 0 && lag > signerMaxLag {
		ps = append(ps, problem{fmt.Sprintf("the signer is %s blocks behind stacks-core", commas(lag)), lvWarn})
	}
	acc, span := window(m.sigAcc)
	rej, _ := window(m.sigRej)
	prop, _ := window(m.sigProp)
	switch {
	case acc+rej >= signerMinSample && rej/(acc+rej) > signerRejectRate:
		ps = append(ps, problem{fmt.Sprintf("the signer rejected %.0f%% of %.0f blocks in the last %s", 100*rej/(acc+rej), acc+rej, shortDur(span)), lvWarn})
	case prop >= signerMinSample && acc+rej == 0:
		ps = append(ps, problem{fmt.Sprintf("the signer received %.0f proposals in the last %s and answered none", prop, shortDur(span)), lvWarn})
	}
	return ps
}

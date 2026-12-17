package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// scripted answers the questions in order and records them; an exhausted script takes the defaults.
type scripted struct {
	answers []string
	asked   []string
	out     bytes.Buffer
}

func (s *scripted) next(q string) string {
	s.asked = append(s.asked, q)
	if len(s.answers) == 0 {
		return ""
	}
	a := s.answers[0]
	s.answers = s.answers[1:]
	return a
}
func (s *scripted) Ask(q, def string) string {
	if a := s.next(q); a != "" {
		return a
	}
	return def
}
func (s *scripted) Secret(q string) string { return s.next(q) }
func (s *scripted) Confirm(q string, def bool) bool {
	switch s.next(q) {
	case "y":
		return true
	case "n":
		return false
	}
	return def
}
func (s *scripted) Say(f string, a ...any) { fmt.Fprintf(&s.out, f+"\n", a...) }

// The default peers are never probed; the tests' own peers listen on 127.0.0.1
const initSample = sampleEnv + "AUTH_TOKEN=1234\nBTC_HOST=btc.default.invalid\nBTC_P2P_PORT=8333\nTBTC_HOST=tbtc.default.invalid\nTBTC_P2P_PORT=18444\nPG_PASSWORD=postgres\n"

func initProject(t *testing.T, env string) (string, *Ctx) {
	t.Helper()
	dir := project(t, env)
	os.WriteFile(filepath.Join(dir, "sample.env"), []byte(initSample), 0o644)
	c := &Ctx{Dir: dir, Docker: &fakeDocker{version: "2.39.1"}, Out: &bytes.Buffer{}}
	c.Sample, _ = LoadEnv(filepath.Join(dir, "sample.env"))
	if e, err := LoadEnv(filepath.Join(dir, ".env")); err == nil {
		c.Env = e
	}
	return dir, c
}

func readEnv(t *testing.T, dir string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(k, "#") {
			m[k] = unquote(v)
		}
	}
	return m
}

func TestInitFreshInstall(t *testing.T) {
	dir, c := initProject(t, "-")
	host, port, _ := net.SplitHostPort(fakePeer(t, btcMagic["testnet"], "/Satoshi:25.1.0/", 35619, false))
	// network, signer, proxy (default yes on a new install), HTTPS (default no), monitoring, BTC host, port, P2P reachable, data root, write, bootstrap, start now
	p := &scripted{answers: []string{"testnet", "n", "", "", "y", host, port, "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	e := readEnv(t, dir)
	if e["NETWORK"] != "testnet" || e["COMPOSE_PROFILES"] != "node,api,proxy,monitoring" {
		t.Errorf("network/profiles: %s / %s", e["NETWORK"], e["COMPOSE_PROFILES"])
	}
	out := p.out.String()
	for _, k := range []string{"AUTH_TOKEN", "PG_PASSWORD", "GRAFANA_ADMIN_PASSWORD"} {
		if v := e[k]; !regexp.MustCompile(`^[0-9a-f]{24,64}$`).MatchString(v) || strings.Contains(out, v) {
			t.Errorf("%s must be generated and never printed (%q)", k, v)
		}
		if !strings.Contains(out, "sbd env get "+k) {
			t.Errorf("the notes must say how to read %s", k)
		}
	}
	for _, want := range []string{"answers: /Satoshi:25.1.0/ at height 35619", "Proxy:", "Grafana:", "Next:       sbd doctor, then sbd start"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, q := range p.asked {
		if strings.Contains(q, "Run the Stacks Blockchain API") {
			t.Errorf("the API always runs: %q", q)
		}
	}
}

func TestInitKeepsAnExistingInstall(t *testing.T) {
	dir, c := initProject(t, initSample+"GRAFANA_ADMIN_PASSWORD=keep\n")
	for _, d := range []string{"postgres/base", "stacks-blockchain/mainnet"} {
		os.MkdirAll(filepath.Join(dir, "persistent-data", "mainnet", d), 0o755)
	}
	p := defaultsPrompter{out: &bytes.Buffer{}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v", code, err)
	}
	e := readEnv(t, dir)
	if e["PG_PASSWORD"] != "postgres" || e["AUTH_TOKEN"] == "1234" || e["GRAFANA_ADMIN_PASSWORD"] != "keep" || e["NETWORK"] != "mainnet" {
		t.Errorf("an existing database keeps its password, the placeholder token is replaced, settings are kept: %v", e)
	}
	if d := c.Docker.(*fakeDocker); len(d.ran) > 0 {
		t.Errorf("an existing chainstate is kept by default, nothing runs: %v", d.ran)
	}
}

func TestInitSigner(t *testing.T) {
	dir, c := initProject(t, initSample)
	host, port, _ := net.SplitHostPort(fakePeer(t, btcMagic["mainnet"], "/Satoshi:31.1.0/", 974829, false))
	key := strings.Repeat("ab", 32) + "01"
	// network, signer yes, continue, a bad key, a good key, proxy, monitoring, host, port, data, write, bootstrap, start
	p := &scripted{answers: []string{"", "y", "y", "nothex", key, "n", "n", host, port, "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	e := readEnv(t, dir)
	if e["SIGNER_PRIVATE_KEY"] != key || e["COMPOSE_PROFILES"] != "node,api,signer" {
		t.Errorf("signer: %v", e)
	}
	out := p.out.String()
	for _, want := range []string{"liveness dependency", "registered on chain", "not a 64-character hex key", "Signer:"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, key) {
		t.Errorf("the key must never be printed")
	}
	// The signer's follow-up comes straight after its question, before the proxy's (owner, 2026-11-29)
	if len(p.asked) < 3 || !strings.HasPrefix(p.asked[1], "Run a signer?") || p.asked[2] != "Continue with the signer?" {
		t.Errorf("order: %q", p.asked[:min(len(p.asked), 4)])
	}

	_, c = initProject(t, initSample)
	code, err := runInit(c, defaultsPrompter{out: &bytes.Buffer{}}, map[string]string{
		"NETWORK": "testnet", "COMPOSE_PROFILES": "node,api,signer", "TESTNET_SIGNER_PRIVATE_KEY": "bad"}, false)
	if code != 2 || err == nil || !strings.Contains(err.Error(), "TESTNET_SIGNER_PRIVATE_KEY") {
		t.Errorf("a bad key in the answers file must fail: %d %v", code, err)
	}
}

// Choosing to seed doesn't start a download: that needs its own yes (the default; the seed job asks again)
func TestInitSeedNeedsItsOwnYes(t *testing.T) {
	_, c := initProject(t, initSample)
	host, port, _ := net.SplitHostPort(fakePeer(t, btcMagic["mainnet"], "/Satoshi:31.1.0/", 1, false))
	// network, signer, proxy, monitoring, host, port, data, write, bootstrap=seed, run now? no
	p := &scripted{answers: []string{"", "n", "n", "n", host, port, "", "", "", "y", "seed", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if d := c.Docker.(*fakeDocker); len(d.ran) > 0 {
		t.Errorf("nothing may run without its own yes: %v", d.ran)
	}
	if !strings.Contains(p.out.String(), "Next:       sbd doctor, then sbd seed, then sbd start") {
		t.Errorf("next steps:\n%s", p.out.String())
	}

	_, c = initProject(t, initSample)
	host, port, _ = net.SplitHostPort(fakePeer(t, btcMagic["mainnet"], "/Satoshi:31.1.0/", 1, false))
	// Enter at "Run the seed now?": it defaults to yes (owner, 2026-11-29)
	p = &scripted{answers: []string{"", "n", "n", "n", host, port, "", "", "", "y", "seed", "", "y"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v", code, err)
	}
	if d := c.Docker.(*fakeDocker); strings.Join(d.ran, ";") != "compose run --rm seed;compose up -d" {
		t.Errorf("seed, then start: %v", d.ran)
	}
}

// The default peer serves many nodes and often turns handshakes away: it isn't probed (owner, 2026-11-06)
func TestInitDoesntProbeTheDefaultPeer(t *testing.T) {
	dir, c := initProject(t, initSample)
	// network, signer, proxy, monitoring, host (default), port (default), data, write, bootstrap, start
	p := &scripted{answers: []string{"", "n", "n", "n", "", "", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	out := p.out.String()
	if strings.Contains(out, "WARNING") || strings.Contains(out, "answers:") || !strings.Contains(out, "Follow your own Bitcoin node") {
		t.Errorf("no probe of btc.default.invalid, and the own-node advice:\n%s", out)
	}
	if readEnv(t, dir)["BTC_HOST"] != "btc.default.invalid" {
		t.Errorf("the default peer is kept")
	}
}

func TestInitBadBitcoinPeer(t *testing.T) {
	// a closed port three times, declined each time: init goes back to the previous peer (owner, 2026-11-29)
	dir, c := initProject(t, initSample)
	p := &scripted{answers: []string{"", "n", "n", "n", "127.0.0.1", "1", "n", "127.0.0.1", "1", "n", "127.0.0.1", "1", "n", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	out := p.out.String()
	if n := strings.Count(out, "WARNING: can't reach 127.0.0.1:1"); n != 3 || !strings.Contains(out, "keeping the previous btc.default.invalid:8333") {
		t.Errorf("three warnings, then the previous peer:\n%s", out)
	}
	if e := readEnv(t, dir); e["BTC_HOST"] != "btc.default.invalid" || e["BTC_P2P_PORT"] != "8333" {
		t.Errorf("a declined peer was kept: %s:%s", e["BTC_HOST"], e["BTC_P2P_PORT"])
	}

	// Confirmed, it is kept
	dir, c = initProject(t, initSample)
	p = &scripted{answers: []string{"", "n", "n", "n", "127.0.0.1", "1", "y", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if e := readEnv(t, dir); e["BTC_HOST"] != "127.0.0.1" || e["BTC_P2P_PORT"] != "1" {
		t.Errorf("use it anyway: %s:%s", e["BTC_HOST"], e["BTC_P2P_PORT"])
	}
}

func TestInitNeedsATerminalOrAnswers(t *testing.T) {
	dir := project(t, sampleEnv)
	code, _, errOut := sbd(t, dir, &fakeDocker{version: "2.39.1"}, "init")
	if code != 2 || !strings.Contains(errOut, "run it in a terminal") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

// Behind NAT is the default; a forwarded port asks for the address peers use (owner, 2026-11-13)
func TestInitP2PAddress(t *testing.T) {
	dir, c := initProject(t, initSample)
	// network, signer, proxy, monitoring, host, port, reachable? (default no), data, write, bootstrap, start
	p := &scripted{answers: []string{"", "n", "n", "n", "", "", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if v := readEnv(t, dir)["STACKS_P2P_ADDRESS"]; v != "" {
		t.Errorf("behind NAT by default, got %q", v)
	}
	// yes, then a bad address, sample.env's placeholder, then a good one
	dir, c = initProject(t, initSample)
	p = &scripted{answers: []string{"", "n", "n", "n", "", "", "y", "0.0.0.0:20444", "<your public IP>:20444", "203.0.113.7:20444", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if v := readEnv(t, dir)["STACKS_P2P_ADDRESS"]; v != "203.0.113.7:20444" || !strings.Contains(p.out.String(), "peers can't reach 0.0.0.0") ||
		!strings.Contains(p.out.String(), "with your public IP or a DNS name") {
		t.Errorf("got %q:\n%s", v, p.out.String())
	}
}

// The proxy serves HTTP unless HTTPS is asked for; a domain gets Let's Encrypt (owner, 2026-11-13)
func TestInitProxyHTTPS(t *testing.T) {
	for _, tc := range []struct {
		answers     []string
		tls, domain string
	}{
		// network, signer, proxy yes, HTTPS?, [domain], monitoring, host, port, P2P, data, write, bootstrap, start
		{[]string{"", "n", "y", "n", "n", "", "", "", "", "", "y", "genesis", "n"}, "", ""},
		{[]string{"", "n", "y", "y", "", "n", "", "", "", "", "", "y", "genesis", "n"}, "1", ""},
		{[]string{"", "n", "y", "y", "https://bad", "Wileyj.net", "n", "", "", "", "", "", "y", "genesis", "n"}, "1", "wileyj.net"},
	} {
		dir, c := initProject(t, initSample)
		p := &scripted{answers: tc.answers}
		if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
			t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
		}
		e := readEnv(t, dir)
		if e["PROXY_TLS"] != tc.tls || e["PROXY_DOMAIN"] != tc.domain || !strings.Contains(e["COMPOSE_PROFILES"], "proxy") {
			t.Errorf("%v: PROXY_TLS=%q PROXY_DOMAIN=%q\n%s", tc.answers, e["PROXY_TLS"], e["PROXY_DOMAIN"], p.out.String())
		}
	}
}

// In a terminal, init styles its lines; without color they are plain (owner, 2026-11-29)
func TestInitColor(t *testing.T) {
	var b strings.Builder
	p := &termPrompter{out: &b, color: true}
	p.Say("sbd init: sets up .env")
	p.Say("  WARNING: can't reach x:1")
	p.Say("  x:8333 answers: /Satoshi:31.1.0/ at height 1")
	p.Say("  Follow your own Bitcoin node")
	p.Say("  set up (see below)")
	p.Say("  COMPOSE_PROFILES=node,api")
	p.Say("\nChanges to .env:")
	want := ansiBold + "sbd init: sets up .env" + ansiReset + "\n" +
		ansiYellow + "  WARNING: can't reach x:1" + ansiReset + "\n" +
		ansiGreen + "  x:8333 answers: /Satoshi:31.1.0/ at height 1" + ansiReset + "\n" +
		ansiYellow + "  Follow your own Bitcoin node" + ansiReset + "\n" +
		ansiDim + "  set up (see below)" + ansiReset + "\n" +
		"  COMPOSE_PROFILES=node,api\n" +
		"\n" + ansiBold + "Changes to .env:" + ansiReset + "\n"
	if b.String() != want {
		t.Errorf("got %q\nwant %q", b.String(), want)
	}
	if q := p.question("Run monitoring (Prometheus and Grafana)?", "y/N"); q != ansiBold+"Run monitoring "+ansiReset+"(Prometheus and Grafana)"+ansiBold+"?"+ansiReset+" "+ansiCyan+"[y/N]"+ansiReset+": " {
		t.Errorf("question %q", q)
	}
	plain := &termPrompter{out: &b}
	if q := plain.question("Network", "mainnet"); q != "Network [mainnet]: " {
		t.Errorf("plain question %q", q)
	}
}

// The database user: postgres by default, asked only before the database exists (owner, 2026-11-29)
func TestInitDatabaseUser(t *testing.T) {
	// network, signer, proxy, monitoring, host, port, P2P, data, user (bad, then good), write, bootstrap, start
	dir, c := initProject(t, initSample)
	p := &scripted{answers: []string{"", "n", "n", "n", "", "", "", "", "Stacks-User", "stacks", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if e := readEnv(t, dir); e["PG_USER"] != "stacks" || !strings.Contains(p.out.String(), `"Stacks-User": use lowercase letters`) {
		t.Errorf("PG_USER %q:\n%s", e["PG_USER"], p.out.String())
	}

	// With an API database already there, it isn't asked and stays as it is
	dir, c = initProject(t, initSample)
	os.MkdirAll(filepath.Join(dir, "persistent-data", "mainnet", "postgres"), 0o755)
	os.WriteFile(filepath.Join(dir, "persistent-data", "mainnet", "postgres", "PG_VERSION"), []byte("17\n"), 0o644)
	p = &scripted{answers: []string{"", "n", "n", "n", "", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if slices.ContainsFunc(p.asked, func(q string) bool { return strings.HasPrefix(q, "Database user") }) {
		t.Errorf("asked with a database there: %q", p.asked)
	}
	if _, ok := readEnv(t, dir)["PG_USER"]; ok && readEnv(t, dir)["PG_USER"] != "postgres" {
		t.Errorf("PG_USER changed: %q", readEnv(t, dir)["PG_USER"])
	}

	// From an answers file, a bad name fails
	_, c = initProject(t, initSample)
	if code, _ := runInit(c, defaultsPrompter{out: io.Discard}, map[string]string{"PG_USER": "bad name"}, false); code != 2 {
		t.Errorf("bad PG_USER from answers: exit %d", code)
	}
}

// On mainnet the slow NFT index is built after the stack starts (owner, 2026-11-29)
func TestInitDefersTheNFTIndexOnMainnet(t *testing.T) {
	dir, c := initProject(t, initSample)
	p := &scripted{answers: []string{"", "n", "n", "n", "", "", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if v := readEnv(t, dir)["SEED_DEFER_INDEXES"]; v != "nft_events_asset_identifier_index" {
		t.Errorf("mainnet: %q", v)
	}
	// Testnet doesn't need it, and a value already in .env (even empty) is kept
	dir, c = initProject(t, initSample)
	p = &scripted{answers: []string{"testnet", "n", "n", "n", "", "", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if _, ok := readEnv(t, dir)["SEED_DEFER_INDEXES"]; ok {
		t.Error("testnet: set")
	}
	dir, c = initProject(t, initSample+"SEED_DEFER_INDEXES=\n")
	p = &scripted{answers: []string{"", "n", "n", "n", "", "", "", "", "", "y", "genesis", "n"}}
	if code, err := runInit(c, p, map[string]string{}, false); code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s", code, err, p.out.String())
	}
	if v := readEnv(t, dir)["SEED_DEFER_INDEXES"]; v != "" {
		t.Errorf("an explicit empty value was replaced: %q", v)
	}
}

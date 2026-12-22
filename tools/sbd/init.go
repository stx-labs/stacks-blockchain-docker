package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// `sbd init`: first-time setup (owner, 2026-11-05: "init", still needed). It asks for
// the network, the services and their settings, shows every change, and writes .env (and nothing
// else: everything it does can be done by editing .env by hand). Secrets it can choose itself are
// generated instead of left at their sample defaults. Non-interactive: --from answers.env (KEY=VALUE,
// the .env format) and/or --yes (take the defaults).

// Registered here rather than in Commands: init runs other commands (seed, start) through lookup,
// which reads Commands, so a static entry would be an initialization cycle.
func init() {
	Commands = append([]*Command{{Name: "init", Usage: "init [--from answers.env] [--start]",
		Help: "Set up .env step by step (network, services, keys, data location); writes only .env", Run: initRun}}, Commands...)
}

// Prompter asks the questions. The terminal one reads stdin; the defaults one (--yes) answers each
// question with its default.
type Prompter interface {
	Ask(question, def string) string
	Secret(question string) string
	Confirm(question string, def bool) bool
	Say(format string, a ...any)
}

type termPrompter struct {
	in    *bufio.Reader
	out   io.Writer
	fd    int
	tty   bool
	color bool // stdout is a terminal, NO_COLOR unset, TERM not dumb (useColor)
}

func (p *termPrompter) style(s string, codes ...string) string { return paint(p.color, s, codes...) }

// boldText makes s bold except for text in parentheses, which stays plain (owner, 2026-11-29):
// the question stands out, its explanation doesn't.
func (p *termPrompter) boldText(s string) string {
	if !p.color {
		return s
	}
	var b, run strings.Builder
	depth := 0
	flush := func(bold bool) {
		if bold {
			b.WriteString(p.style(run.String(), ansiBold))
		} else {
			b.WriteString(run.String())
		}
		run.Reset()
	}
	for _, r := range s {
		switch {
		case r == '(':
			if depth == 0 {
				flush(true)
			}
			depth++
		case r == ')' && depth > 0:
			run.WriteRune(r)
			if depth--; depth == 0 {
				flush(false)
			}
			continue
		}
		run.WriteRune(r)
	}
	flush(depth == 0)
	return b.String()
}

// question renders "q [def]: " with the question bold and the default cyan.
func (p *termPrompter) question(q, def string) string {
	if def == "" {
		return p.boldText(q) + ": "
	}
	return p.boldText(q) + " " + p.style("["+def+"]", ansiCyan) + ": "
}

func (p *termPrompter) line() string {
	s, _ := p.in.ReadString('\n')
	return strings.TrimSpace(s)
}

func (p *termPrompter) Ask(q, def string) string {
	fmt.Fprint(p.out, p.question(q, def))
	if v := p.line(); v != "" {
		return v
	}
	return def
}

func (p *termPrompter) Secret(q string) string {
	fmt.Fprint(p.out, p.question(q, ""))
	if p.tty {
		b, err := term.ReadPassword(p.fd)
		fmt.Fprintln(p.out)
		if err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return p.line()
}

func (p *termPrompter) Confirm(q string, def bool) bool {
	d := "y/N"
	if def {
		d = "Y/n"
	}
	for {
		fmt.Fprint(p.out, p.question(q, d))
		switch strings.ToLower(p.line()) {
		case "":
			return def
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
	}
}

// Say styles init's own lines by their shape: headers (unindented) bold, warnings yellow, failures red,
// a peer that answers green, other indented notes dim; the values in "Changes to .env" stay plain.
func (p *termPrompter) Say(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	if !p.color {
		fmt.Fprintln(p.out, s)
		return
	}
	lead := len(s) - len(strings.TrimLeft(s, "\n"))
	body := s[lead:]
	t := strings.TrimSpace(body)
	switch {
	case body == "":
	case strings.HasPrefix(t, "FAIL"):
		body = p.style(body, ansiRed)
	case strings.HasPrefix(t, "WARNING") || strings.HasPrefix(t, "WARN") || strings.HasPrefix(t, "Follow your own Bitcoin node"):
		body = p.style(body, ansiYellow)
	case strings.Contains(t, " answers: "):
		body = p.style(body, ansiGreen)
	case !strings.HasPrefix(body, " "):
		body = p.boldText(body)
	case envLineRe.MatchString(t) || strings.HasPrefix(t, "sbd env get") || strings.HasPrefix(t, "(created"):
	default:
		body = p.style(body, ansiDim)
	}
	fmt.Fprintln(p.out, s[:lead]+body)
}

type defaultsPrompter struct{ out io.Writer }

func (p defaultsPrompter) Ask(q, def string) string        { return def }
func (p defaultsPrompter) Secret(string) string            { return "" }
func (p defaultsPrompter) Confirm(q string, def bool) bool { return def }
func (p defaultsPrompter) Say(format string, a ...any)     { fmt.Fprintf(p.out, format+"\n", a...) }

var signerKeyRe = regexp.MustCompile(`^[0-9a-fA-F]{64}(01)?$`)

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// initState collects the edits: the values .env will have, starting from .env or sample.env.
type initState struct {
	c         *Ctx
	answers   map[string]string // --from
	edits     []Step
	values    map[string]string
	generated []string // keys whose values init chose (listed at the end, never shown)
}

func (st *initState) get(key string) string {
	if v, ok := st.values[key]; ok {
		return v
	}
	return st.c.Value(key)
}

func (st *initState) set(key, value string) {
	if st.get(key) == value {
		return
	}
	st.values[key] = value
	st.edits = slices.DeleteFunc(st.edits, func(s Step) bool { return s.SetKey == key })
	st.edits = append(st.edits, Step{SetKey: key, SetValue: value})
}

// answer returns the answers file's value for key, or asks.
func (st *initState) answer(p Prompter, key, question, def string) string {
	if v, ok := st.answers[key]; ok {
		return v
	}
	return p.Ask(question, def)
}

func initRun(c *Ctx, args []string) (int, error) {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	from := fs.String("from", "", "")
	start := fs.Bool("start", false, "")
	if _, err := parseFlags(fs, args); err != nil {
		return 2, err
	}
	answers := map[string]string{}
	if *from != "" {
		env, err := LoadEnv(*from)
		if err != nil {
			return 2, usagef("init --from: %v", err)
		}
		for _, l := range env.lines {
			if m := envLineRe.FindStringSubmatch(l); m != nil {
				answers[m[1]] = unquote(m[2])
			}
		}
	}
	var p Prompter
	fd := int(os.Stdin.Fd())
	tty := term.IsTerminal(fd)
	switch {
	case c.Yes || (*from != "" && !tty):
		p = defaultsPrompter{out: c.Out}
	case tty:
		p = &termPrompter{in: bufio.NewReader(os.Stdin), out: c.Out, fd: fd, tty: true,
			color: colorOut(c.Out)}
	default:
		return 2, usagef("init asks questions: run it in a terminal, or pass --yes (defaults) and/or --from answers.env")
	}
	return runInit(c, p, answers, *start)
}

// runInit is init with its prompter and answers injected (tests drive it directly).
//
// Decisions (owner, 2026-11-06): preflight only warns; the network defaults to the existing one, else
// mainnet; the node and the API always run, the signer (off by default), the proxy and monitoring are
// optional; the Bitcoin peer is checked with a real P2P handshake; generated secrets are listed at the
// end, never shown on the way; an existing chainstate is kept unless the user asks to seed or resync.
func runInit(c *Ctx, p Prompter, answers map[string]string, start bool) (int, error) {
	st := &initState{c: c, answers: answers, values: map[string]string{}}
	p.Say("sbd init: sets up .env for this checkout (%s). Nothing is written until you confirm.", c.Dir)
	if c.Env != nil {
		p.Say("An .env exists: its values are the defaults, and only what you change is rewritten.")
	}

	// 1. Preflight: warnings only, writing .env doesn't depend on them
	for _, ch := range Doctor(c) {
		if ch.Level != "ok" && ch.What != ".env" && ch.What != "disk space" && ch.What != "NETWORK" && ch.What != "COMPOSE_PROFILES" && ch.What != "signer key" {
			p.Say("  %s %s: %s", strings.ToUpper(ch.Level), ch.What, ch.Detail)
		}
	}

	// 2. Network: the existing one, else mainnet (one network per host)
	for {
		n := strings.ToLower(st.answer(p, "NETWORK", "Network (mainnet, testnet)", orDefault(st.get("NETWORK"), "mainnet")))
		if checkNetwork(n) == nil {
			st.set("NETWORK", n)
			break
		}
		if _, ok := answers["NETWORK"]; ok {
			return 2, checkNetwork(n)
		}
		p.Say("  mainnet or testnet")
	}
	net := st.get("NETWORK")

	// 3. Services: the node and the API always; the rest optional. Each follow-up comes straight after its
	// own question (owner, 2026-11-29: the signer's details came after the proxy and monitoring questions)
	current := List(st.get("COMPOSE_PROFILES"))
	profiles := []string{"node", "api"}

	// 3a. Signer: only when asked for, with what it implies
	signerFollowUp := func() error {
		keyVar := signerKeyVar(net)
		key := st.get(keyVar)
		if v, ok := answers[keyVar]; ok {
			key = v
		}
		if !signerKeyRe.MatchString(key) {
			if _, ok := answers[keyVar]; ok || isDefaults(p) {
				return usagef("%s must be a 64-character hex private key (optionally ending in 01)", keyVar)
			}
			p.Say(`  A signer:
    - changes stacks-core's config (stacker = true, and an event observer for the signer);
    - becomes a liveness dependency: stacks-core waits on it, so a stopped signer stalls stacks-core;
    - signs only with a key registered on chain through stacking (stacked or delegated STX);
    - keeps the key in .env and Signer.toml: back it up, and never use it on a second signer;
    - can sign only once stacks-core is at the tip, and should be monitored (it affects the network).`)
			if !p.Confirm("Continue with the signer?", true) {
				profiles = slices.DeleteFunc(profiles, func(s string) bool { return s == "signer" })
			} else {
				for !signerKeyRe.MatchString(key) {
					if key != "" {
						p.Say("  not a 64-character hex key (optionally ending in 01)")
					}
					key = p.Secret("Signer private key (hex, not shown)")
				}
			}
		}
		if slices.Contains(profiles, "signer") {
			st.set(keyVar, key)
		}
		return nil
	}
	// 3b. The proxy's HTTPS (owner, 2026-11-13): HTTP only unless asked for. A domain gets a Let's Encrypt
	// certificate, which needs the name to point here and ports 80/443 reachable; none, a self-signed one
	httpsFollowUp := func() {
		if v, ok := answers["PROXY_TLS"]; ok {
			st.set("PROXY_TLS", v)
			if d, ok := answers["PROXY_DOMAIN"]; ok {
				st.set("PROXY_DOMAIN", d)
			}
		} else if !isDefaults(p) {
			if p.Confirm("Serve HTTPS too (port 443; HTTP then redirects to it)?", st.get("PROXY_TLS") == "1") {
				st.set("PROXY_TLS", "1")
				for attempt := 1; ; attempt++ {
					d := strings.ToLower(strings.TrimSpace(p.Ask("Domain for a Let's Encrypt certificate (it must point at this host, with ports 80 and 443 reachable from the internet); empty for a self-signed certificate", st.get("PROXY_DOMAIN"))))
					if d == "" || domainRe.MatchString(d) {
						st.set("PROXY_DOMAIN", d)
						break
					}
					p.Say("  %q isn't a DNS name like api.example.org", d)
					if attempt == 3 {
						p.Say("  leaving PROXY_DOMAIN unchanged")
						break
					}
				}
			} else if st.get("PROXY_TLS") == "1" {
				st.set("PROXY_TLS", "0")
				st.set("PROXY_DOMAIN", "")
			}
		}
	}

	if v, ok := answers["COMPOSE_PROFILES"]; ok {
		if err := checkProfiles(List(v)); err != nil {
			return 2, err
		}
		profiles = List(v)
		if slices.Contains(profiles, "signer") {
			if err := signerFollowUp(); err != nil {
				return 2, err
			}
		}
		if slices.Contains(profiles, "proxy") {
			httpsFollowUp()
		}
	} else {
		if p.Confirm("Run a signer? Only for stackers who sign blocks with a signer key registered on chain (if yes, what it involves comes next)", slices.Contains(current, "signer")) {
			profiles = append(profiles, "signer")
			if err := signerFollowUp(); err != nil {
				return 2, err
			}
		}
		// Yes by default on a new install (owner, 2026-11-29); a re-run keeps what .env has, and --defaults
		// stays at sample.env's profiles, publishing nothing it wasn't asked to
		withProxy := slices.Contains(current, "proxy") || (c.Env == nil && !isDefaults(p))
		if p.Confirm("Serve the API to other machines through the proxy (HTTP on port 80; HTTPS is the next question)?", withProxy) {
			profiles = append(profiles, "proxy")
			httpsFollowUp()
		}
		if p.Confirm("Run monitoring (Prometheus and Grafana, on this host only)?", slices.Contains(current, "monitoring")) {
			profiles = append(profiles, "monitoring")
		}
	}
	st.set("COMPOSE_PROFILES", strings.Join(profiles, ","))
	// The node/signer shared secret, also guarding the node's privileged RPC: never the sample's placeholder
	if tok := st.get("AUTH_TOKEN"); tok == "" || tok == "1234" {
		st.set("AUTH_TOKEN", randomHex(32))
		st.generated = append(st.generated, "AUTH_TOKEN")
	}

	// 5. Bitcoin peer. Owner, 2026-11-06: users should run their own Bitcoin node if at all possible.
	// The sample's default peer serves many nodes and often turns handshakes away while the node's own
	// retries get through, so it isn't checked; any other peer gets a real P2P handshake (a TCP connect
	// would accept anything listening, e.g. the RPC port or a node on another network)
	btc := "BTC_"
	if net == "testnet" {
		btc = "TBTC_"
	}
	_, scripted := answers[btc+"HOST"]
	sampleHost := ""
	if c.Sample != nil {
		sampleHost, _ = c.Sample.Get(btc + "HOST")
	}
	if !scripted && !isDefaults(p) && st.get(btc+"HOST") == sampleHost && net == "mainnet" {
		p.Say("  Follow your own Bitcoin node if at all possible: the default public peer serves many nodes and is often busy.")
	}
	origHost, origPort := st.get(btc+"HOST"), st.get(btc+"P2P_PORT")
	for attempt := 1; ; attempt++ {
		host := st.answer(p, btc+"HOST", "Bitcoin node to follow (host; your own if you have one)", st.get(btc+"HOST"))
		port := st.answer(p, btc+"P2P_PORT", "Its P2P port", st.get(btc+"P2P_PORT"))
		st.set(btc+"HOST", host)
		st.set(btc+"P2P_PORT", port)
		if scripted || isDefaults(p) || (host == sampleHost && sampleHost != "") {
			break
		}
		peer, err := ProbeBtcPeer(net, host, port, 8*time.Second)
		outcome := classify(err)
		switch outcome {
		case peerOK:
			p.Say("  %s:%s answers: %s at height %d", host, port, peer.UserAgent, peer.Height)
		case peerBusy:
			p.Say("  %s:%s accepted the connection but turned the handshake away: it is busy. The node retries and normally gets through; your own Bitcoin node avoids the wait.", host, port)
		case peerWrong:
			hint := ""
			if port == "8332" || port == "18332" || port == "18443" {
				hint = " (that looks like an RPC port; the P2P port is usually 8333, or 18444 on regtest)"
			}
			p.Say("  WARNING: %s:%s isn't a Bitcoin P2P port for %s: %v%s", host, port, net, err, hint)
		default:
			p.Say("  WARNING: can't reach %s:%s: %v", host, port, err)
		}
		if outcome == peerOK || outcome == peerBusy {
			break
		}
		if p.Confirm("Use it anyway?", false) {
			break
		}
		// Never keep a peer just declined (owner, 2026-11-29: the third failure was kept without asking)
		if attempt == 3 {
			st.set(btc+"HOST", origHost)
			st.set(btc+"P2P_PORT", origPort)
			p.Say("  keeping the previous %s:%s; change it later with sbd env set %sHOST=... %sP2P_PORT=...", origHost, origPort, btc, btc)
			break
		}
	}

	// 5b. Inbound peers (owner, 2026-11-13): the default is a node behind NAT, which only connects out.
	// When the P2P port is forwarded (or the host has a public IP), the node has to advertise the address
	// peers use, or they can't find it (the mainnet soak: no inbound peer until it was set)
	p2pPort := orDefault(st.get("STACKS_CORE_P2P_PORT"), "20444")
	if v, ok := answers["STACKS_P2P_ADDRESS"]; ok {
		st.set("STACKS_P2P_ADDRESS", v)
	} else if !isDefaults(p) {
		current := st.get("STACKS_P2P_ADDRESS")
		if p.Confirm(fmt.Sprintf("Can peers on the internet reach this host on P2P port %s (forwarded on your router, or a public IP)? Behind NAT, the usual case, answer no", p2pPort), current != "") {
			for attempt := 1; ; attempt++ {
				a := strings.TrimSpace(p.Ask("The address peers use (your public IP or DNS name, and port)", orDefault(current, "<public-ip>:"+p2pPort)))
				err := checkP2PAddress(a)
				if err == nil {
					st.set("STACKS_P2P_ADDRESS", a)
					if hasData(dataDir(c, "node")) && a != current {
						p.Say("  stacks-core advertises it once its peer database is rebuilt: see docs/requirements.md#behind-a-nat")
					}
					break
				}
				p.Say("  %v", err)
				if attempt == 3 {
					p.Say("  leaving STACKS_P2P_ADDRESS unchanged")
					break
				}
			}
		} else if current != "" {
			st.set("STACKS_P2P_ADDRESS", "")
		}
	}

	// 6. Data location
	root := st.answer(p, "DATA_ROOT", "Where to keep the data (chainstate, API database, signer)", orDefault(st.get("DATA_ROOT"), "./persistent-data"))
	if root != orDefault(st.get("DATA_ROOT"), "./persistent-data") {
		st.set("DATA_ROOT", root)
	}
	view := &Ctx{Dir: c.Dir, Sample: c.Sample, Docker: c.Docker, Remote: c.Remote, Env: overlay(c, st.values)}
	for _, ch := range diskChecks(view, profiles, c.Remote) {
		p.Say("  %s: %s", ch.What, ch.Detail)
	}

	// 6b. The database user (owner, 2026-11-29): postgres by default, and only for a database that
	// doesn't exist yet, since postgres keeps the user it was created with
	if !hasData(dataDir(view, "api")) {
		prev := orDefault(st.get("PG_USER"), "postgres")
		for attempt := 1; ; attempt++ {
			u := st.answer(p, "PG_USER", "Database user for the API (the default is fine; it can't be changed once the database exists)", prev)
			if pgUserRe.MatchString(u) {
				if u != prev {
					st.set("PG_USER", u)
				}
				break
			}
			if _, ok := st.answers["PG_USER"]; ok {
				return 2, usagef("PG_USER %q: use lowercase letters, digits and _, starting with a letter or _", u)
			}
			p.Say("  %q: use lowercase letters, digits and _, starting with a letter or _", u)
			if attempt == 3 {
				p.Say("  keeping %s", prev)
				break
			}
		}
	}

	// 6c. Mainnet: build the slowest API index after the stack starts, not during the seed's restore
	// (owner, 2026-11-29: about 19 hours, with the stack down until it's done). Unless .env says otherwise
	if net == "mainnet" {
		if _, set := c.envGet("SEED_DEFER_INDEXES"); !set {
			st.set("SEED_DEFER_INDEXES", "nft_events_asset_identifier_index")
		}
	}

	// 7. Generated passwords (listed at the end)
	if slices.Contains(profiles, "monitoring") && st.get("GRAFANA_ADMIN_PASSWORD") == "" {
		st.set("GRAFANA_ADMIN_PASSWORD", randomHex(12))
		st.generated = append(st.generated, "GRAFANA_ADMIN_PASSWORD")
	}
	// Only for a database that doesn't exist yet: postgres keeps the password it was created with
	if orDefault(st.get("PG_PASSWORD"), "postgres") == "postgres" && !hasData(dataDir(view, "api")) {
		st.set("PG_PASSWORD", randomHex(16))
		st.generated = append(st.generated, "PG_PASSWORD")
	}

	// 8. Review and write
	if len(st.edits) == 0 && c.Env != nil {
		p.Say("Nothing to change: .env already has these settings.")
	} else {
		p.Say("\nChanges to .env:")
		if c.Env == nil {
			p.Say("  (created from sample.env)")
		}
		for _, s := range st.edits {
			p.Say("  %s=%s", s.SetKey, shown(s.SetKey, s.SetValue))
		}
		if !p.Confirm("Write .env?", true) {
			return 1, fmt.Errorf("nothing written")
		}
		var plan Plan
		if c.Env == nil {
			plan = append(plan, Step{CreateEnv: true})
		}
		if code, err := append(plan, st.edits...).Execute(c.Dir, c.Docker); err != nil {
			return code, err
		}
		p.Say(".env written (the previous one is in .env.save).")
	}

	// 9. Bootstrap: keep an existing chainstate unless asked; seed by default when there is none
	fresh, err := LoadEnv(filepath.Join(c.Dir, ".env"))
	if err != nil {
		return 1, err
	}
	run := &Ctx{Dir: c.Dir, Env: fresh, Sample: c.Sample, Docker: c.Docker, Yes: c.Yes, Out: c.Out, Remote: c.Remote}
	var bootstrap string
	if hasData(dataDir(run, "node")) {
		bootstrap = strings.ToLower(st.answer(p, "SBD_INIT_BOOTSTRAP", "A "+net+" chainstate exists. Keep it, or delete it and seed from the Hiro archive / resync from genesis (keep, seed, resync)", "keep"))
	} else {
		bootstrap = strings.ToLower(st.answer(p, "SBD_INIT_BOOTSTRAP", "No "+net+" chainstate yet. Seed from the Hiro archive, or sync from genesis (much slower) (seed, genesis)", "seed"))
	}
	switch bootstrap {
	case "keep", "seed", "resync", "genesis":
	default:
		return 2, usagef("bootstrap %q: keep, seed, resync or genesis", bootstrap)
	}
	// A seed downloads hundreds of GB and a resync deletes data: each gets its own yes, never implied by
	// the choice above. The seed's defaults to yes (owner, 2026-11-29): with no chainstate yet nothing is
	// replaced, and the seed job shows the snapshot, its size and the free space first. A resync's stays no
	now := false
	if bootstrap == "seed" || bootstrap == "resync" {
		// Sizes and times change with the chain: the seed job prints the snapshot's before downloading
		what, def := "Run the seed now (it shows the snapshot, its size and the free space, then downloads and restores)?", true
		if bootstrap == "resync" {
			what, def = "Delete this network's data now (a resync from genesis follows on start)?", false
		}
		now = !isDefaults(p) && p.Confirm(what, def)
	}
	if !start && !isDefaults(p) && (now || bootstrap == "keep" || bootstrap == "genesis") {
		q := "Start the stack now?"
		if now {
			q = "Start the stack when that's done?"
		}
		start = p.Confirm(q, true)
	}
	if now {
		cmd := map[string]string{"seed": "seed", "resync": "reset"}[bootstrap]
		if code, err := runCommand(run, cmd, nil); err != nil || code != 0 {
			return code, err
		}
	}
	if start && (now || bootstrap == "keep" || bootstrap == "genesis") {
		if code, err := runCommand(run, "start", nil); err != nil || code != 0 {
			return code, err
		}
	} else {
		start = false
	}
	initNotes(p, st, profiles, bootstrap, now, start)
	return 0, nil
}

// initNotes ends init like a Helm chart's NOTES: what was generated and how to read it back (values are
// never printed), where the services are, and what's next.
func initNotes(p Prompter, st *initState, profiles []string, bootstrap string, done, started bool) {
	p.Say("\nNotes:")
	if len(st.generated) > 0 {
		p.Say("  Generated and stored in .env (read them with sbd, or grep with plain Compose):")
		for _, k := range st.generated {
			p.Say("    sbd env get %-24s # grep '^%s=' .env", k, k)
		}
	}
	p.Say("  API:         http://127.0.0.1:%s (this host only)", orDefault(st.get("STACKS_BLOCKCHAIN_API_PORT"), "3999"))
	p.Say("  stacks-core: http://127.0.0.1:%s/v2/info", orDefault(st.get("STACKS_CORE_RPC_PORT"), "20443"))
	if slices.Contains(profiles, "proxy") {
		switch {
		case st.get("PROXY_TLS") == "1" && st.get("PROXY_DOMAIN") != "":
			p.Say("  Proxy:       https://%s (the API, for other machines; Let's Encrypt certificate)", st.get("PROXY_DOMAIN"))
		case st.get("PROXY_TLS") == "1":
			p.Say("  Proxy:       https://<this host>:%s (the API, for other machines; self-signed certificate)", orDefault(st.get("PROXY_HTTPS_PORT"), "443"))
		default:
			p.Say("  Proxy:       http://<this host>:%s (the API, for other machines)", orDefault(st.get("PROXY_HTTP_PORT"), "80"))
		}
	}
	if slices.Contains(profiles, "monitoring") {
		p.Say("  Grafana:     http://127.0.0.1:%s (user admin)", orDefault(st.get("GRAFANA_PORT"), "3000"))
	}
	if slices.Contains(profiles, "signer") {
		p.Say("  Signer:      signs once stacks-core is at the tip and its key is registered through stacking")
	}
	if !started {
		next := []string{"sbd doctor"}
		switch {
		case bootstrap == "seed" && !done:
			next = append(next, "sbd seed")
		case bootstrap == "resync" && !done:
			next = append(next, "sbd reset")
		}
		p.Say("  Next:       %s", strings.Join(append(next, "sbd start"), ", then "))
	} else {
		p.Say("  Next:       sbd status, sbd logs")
	}
}

func isDefaults(p Prompter) bool { _, ok := p.(defaultsPrompter); return ok }

// overlay is .env (or sample.env) with the edits applied, for checks that read settings.
func overlay(c *Ctx, values map[string]string) *Env {
	base := c.Env
	if base == nil {
		base = c.Sample
	}
	e := &Env{}
	if base != nil {
		e.lines = slices.Clone(base.lines)
	}
	for k, v := range values {
		e.Set(k, v)
	}
	return e
}

// runCommand runs another sbd command (with its guard) on behalf of init.
func runCommand(c *Ctx, name string, args []string) (int, error) {
	cmd := lookup(name)
	plan, err := cmd.Plan(c, args)
	if err != nil {
		return 1, err
	}
	if cmd.Guard != nil {
		if err := cmd.Guard(c, args); err != nil {
			return 1, err
		}
	}
	return plan.Execute(c.Dir, c.Docker)
}

// pgUserRe is a postgres role name that needs no quoting.
var pgUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// domainRe is the config job's PROXY_DOMAIN check (tools/config).
var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// checkP2PAddress is the config job's check (tools/config), so init catches a bad value before start does.
func checkP2PAddress(a string) error {
	host, port, err := net.SplitHostPort(a)
	p, perr := strconv.ParseUint(port, 10, 16)
	ok := net.ParseIP(host) != nil || domainRe.MatchString(strings.ToLower(host))
	if err != nil || perr != nil || p == 0 || !ok {
		return fmt.Errorf("STACKS_P2P_ADDRESS must be host:port with your public IP or a DNS name, e.g. node.example.com:%s, got %q", orDefault(port, "20444"), a)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return fmt.Errorf("peers can't reach %s: use this host's public address", host)
	}
	return nil
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

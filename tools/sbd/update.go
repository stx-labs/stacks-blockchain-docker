package main

import (
	"flag"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// `sbd update <service>` replaces one running service with its pinned (or a new) image and leaves the
// rest running (owner, 2026-11-13). Meant for the API and the signer, which get releases more often than
// the node: the node holds its tip while an event observer is away and catches up when it is back
// (measured: 162 s after a 15-min API outage, at the backoff cap). Postgres isn't offered: a new major
// is `sbd db upgrade`.

func init() {
	Commands = append(Commands, &Command{Name: "update", Usage: "update <service>[=V]... (stacks-blockchain|stacks-blockchain-api|stacks-signer|proxy, or node, api, signer) | update <service> --version V | update --all; --allow-downgrade to go back a version",
		Help: "Pull and recreate services, the others keep running (=V or --version sets the pin in .env first; several services restart together); --all takes sample.env's versions and restarts",
		Plan: updatePlan, Guard: updateGuard})
}

type updatable struct {
	service, pin, note string
}

var updatables = map[string]updatable{
	"node": {"stacks-blockchain", "STACKS_CORE_VERSION",
		"stacks-core stops (up to STACKS_SHUTDOWN_TIMEOUT) and restarts; the API and signer wait for it"},
	"api": {"stacks-blockchain-api", "STACKS_BLOCKCHAIN_API_VERSION",
		"stacks-core holds its tip while the API restarts (a database migration can take minutes), then catches up"},
	"signer": {"stacks-signer", "STACKS_SIGNER_VERSION",
		"the signer misses signatures while it restarts"},
	"proxy": {"proxy", "CADDY_VERSION",
		"the API is unreachable through the proxy while it restarts"},
}

// legacyPins are a pin's older names, which compose.yaml still reads (owner, 2026-12-22: the stacks-core
// pin was STACKS_BLOCKCHAIN_VERSION, next to STACKS_CORE_RPC_PORT and STACKS_CORE_P2P_PORT).
var legacyPins = map[string]string{"STACKS_CORE_VERSION": "STACKS_BLOCKCHAIN_VERSION"}

// pinValue is a pin's value in .env, under its current or its older name.
func pinValue(c *Ctx, key string) string {
	if v := c.Value(key); v != "" {
		return v
	}
	if old, ok := legacyPins[key]; ok {
		return c.Value(old)
	}
	return ""
}

// setPin sets a pin. A .env that has it only under its older name gets that line renamed first, so the
// file keeps one assignment, where it was.
func setPin(c *Ctx, key, value string) []Step {
	var p []Step
	if old, ok := legacyPins[key]; ok && c.Env != nil {
		_, hasOld := c.Env.Get(old)
		_, hasNew := c.Env.Get(key)
		if hasOld && !hasNew {
			p = append(p, Step{RenameKey: old, RenameTo: key})
		}
	}
	return append(p, Step{SetKey: key, SetValue: value})
}

// lookupUpdatable takes a compose service name (stacks-blockchain) or its short name (node).
func lookupUpdatable(name string) (string, updatable, bool) {
	if u, ok := updatables[name]; ok {
		return name, u, true
	}
	for k, u := range updatables {
		if u.service == name {
			return k, u, true
		}
	}
	return "", updatable{}, false
}

var imageTagRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,127}$`)

// order is the order targets go in a plan: stacks-core before the signer that follows it.
var order = []string{"node", "signer", "api", "proxy"}

// target is one service to update, and the version to pin ("" keeps its pin).
type target struct {
	name, version string
	u             updatable
}

// parseTargets reads `service[=version]...`, or one service with --version.
func parseTargets(c *Ctx, pos []string, version string) ([]target, error) {
	var services []string
	for _, u := range updatables {
		services = append(services, u.service)
	}
	slices.Sort(services)
	if len(pos) == 0 || (version != "" && (len(pos) > 1 || strings.Contains(pos[0], "="))) {
		return nil, usagef("usage: sbd update <%s>[=V]... (or one service with --version V)", strings.Join(services, "|"))
	}
	var ts []target
	for _, a := range pos {
		n, v, _ := strings.Cut(a, "=")
		if version != "" {
			v = version
		}
		name, u, ok := lookupUpdatable(n)
		if !ok {
			if n == "postgres" {
				return nil, usagef("postgres isn't updated this way: a new major is sbd db upgrade (docs/upgrade.md)")
			}
			return nil, usagef("update: unknown service %q (one of %s; or node, api, signer)", n, strings.Join(services, ", "))
		}
		if slices.ContainsFunc(ts, func(t target) bool { return t.name == name }) {
			return nil, usagef("update: %s is named twice", n)
		}
		if v = strings.TrimSpace(v); v != "" && !imageTagRe.MatchString(v) {
			return nil, usagef("update: %q isn't an image tag", v)
		}
		ts = append(ts, target{name, v, u})
	}
	slices.SortStableFunc(ts, func(a, b target) int { return slices.Index(order, a.name) - slices.Index(order, b.name) })
	// 4.0.6+ signers rely on endpoints only 4.0.6+ stacks-core has: stacks-core goes first, or together
	core := pinValue(c, "STACKS_CORE_VERSION")
	for _, t := range ts {
		if t.name == "node" && t.version != "" {
			core = t.version
		}
		if t.name == "signer" && t.version != "" && newer(t.version, core) {
			return nil, usagef("update: signer %s is newer than stacks-core (%s): update stacks-core first, or both (sbd update node=%s signer=%s)",
				t.version, core, t.version, t.version)
		}
	}
	return ts, nil
}

// signerFollows is the version to pin the signer at when t moves stacks-core and the signer isn't part
// of the update because it isn't running (owner, 2026-12-22): a signer turned on later then starts on
// stacks-core's version. A running signer is left to the user (u updates it with stacks-core).
func signerFollows(c *Ctx, ts []target, t target) string {
	if t.name != "node" || t.version == "" || t.version == pinValue(c, "STACKS_SIGNER_VERSION") ||
		slices.ContainsFunc(ts, func(x target) bool { return x.name == "signer" }) {
		return ""
	}
	up, err := running(c.Docker)
	if err != nil || slices.ContainsFunc(up, func(ct Container) bool { return ct.Service == "stacks-signer" }) {
		return ""
	}
	return t.version
}

// checks validate the rendered config with the image about to run, before anything is replaced: with
// --no-deps, up wouldn't run them, and a release that rejects the config would leave the service down.
var checks = map[string]string{"node": "config-check", "signer": "signer-config-check"}

// downgrades are the targets older than what runs (or, for a stopped service, its pin). A newer release
// often migrates its data on first start, and an older one may then fail on it (owner, 2026-12-22:
// stacks-core 4.1.0 after 4.1.1 looped on "Unable to sync with burnchain: Parse error").
func downgrades(c *Ctx, ts []target) []string {
	up, _ := running(c.Docker)
	var out []string
	for _, t := range ts {
		if t.version == "" {
			continue
		}
		have := pinValue(c, t.u.pin)
		if i := slices.IndexFunc(up, func(ct Container) bool { return ct.Service == t.u.service }); i >= 0 {
			if v := imageVersion(up[i].Image); v != "" {
				have = v
			}
		}
		if newer(have, t.version) {
			out = append(out, fmt.Sprintf("%s %s is older than %s", componentName[t.name], t.version, have))
		}
	}
	return out
}

// pinDown is a running service whose .env pin is older than the version it runs.
type pinDown struct {
	name, key, pin, have string
}

func (d pinDown) String() string {
	return fmt.Sprintf("%s: .env pins %s, older than the running %s", componentName[d.name], d.pin, d.have)
}

// pinDowngrades: what `up` would downgrade, because .env was set back by hand (owner, 2026-12-22: sbd
// start would have recreated stacks-core 4.1.1 as 4.1.0).
func pinDowngrades(env *Env, up []Container) []pinDown {
	if env == nil {
		return nil
	}
	var out []pinDown
	for _, name := range order {
		u := updatables[name]
		pin, _ := env.Get(u.pin)
		if old, ok := legacyPins[u.pin]; ok && pin == "" {
			pin, _ = env.Get(old)
		}
		i := slices.IndexFunc(up, func(ct Container) bool { return ct.Service == u.service && ct.State == "running" })
		if pin == "" || i < 0 {
			continue
		}
		if have := imageVersion(up[i].Image); have != "" && newer(have, pin) {
			out = append(out, pinDown{name, u.pin, pin, have})
		}
	}
	return out
}

const downgradeRisk = "newer versions often migrate their data on first start, and an older one may then fail to start " +
	"(stacks-core 4.1.0 after 4.1.1 loops on \"Parse error\"). Check the release notes"

func updatePlan(c *Ctx, args []string) (Plan, error) {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	version := fs.String("version", "", "")
	all := fs.Bool("all", false, "")
	allowDowngrade := fs.Bool("allow-downgrade", false, "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return nil, err
	}
	if *all {
		if len(pos) > 0 || *version != "" {
			return nil, usagef("usage: sbd update --all (no service or --version: it takes the versions in sample.env)")
		}
		return updateAllPlan(c)
	}
	ts, err := parseTargets(c, pos, *version)
	if err != nil {
		return nil, err
	}
	var p Plan
	if d := downgrades(c, ts); len(d) > 0 {
		if !*allowDowngrade {
			return nil, usagef("update: %s: %s; to go ahead anyway, add --allow-downgrade", strings.Join(d, ", "), downgradeRisk)
		}
		p = append(p, Step{Note: "downgrade: " + strings.Join(d, ", ") + ": " + downgradeRisk})
	}
	var svcs, checked []string
	for _, t := range ts {
		if t.version != "" && t.version != pinValue(c, t.u.pin) {
			p = append(p, setPin(c, t.u.pin, t.version)...)
		}
		if v := signerFollows(c, ts, t); v != "" {
			p = append(p, Step{Note: "the signer's pin follows stacks-core (it isn't running: nothing restarts)"},
				Step{SetKey: "STACKS_SIGNER_VERSION", SetValue: v})
		}
		svcs = append(svcs, t.u.service)
		if ch, ok := checks[t.name]; ok {
			checked = append(checked, ch)
		}
	}
	for _, t := range ts {
		p = append(p, Step{Note: t.u.note})
	}
	p = append(p, compose(append([]string{"pull"}, svcs...)...), compose("run", "--rm", "config"))
	if len(checked) > 0 {
		p = append(p, Step{Note: "if a config check fails, nothing is replaced (the previous .env is in .env.save)"})
		for _, ch := range checked {
			p = append(p, compose("run", "--rm", "--no-deps", ch))
		}
	}
	return append(p, compose(append([]string{"up", "-d", "--no-deps", "--force-recreate"}, svcs...)...)), nil
}

// updateAllPlan moves the image pins in .env up to sample.env's (owner, 2026-11-23): after a git pull,
// sample.env has the versions CI checks together, so this is "update to the repo's pins". sbd looks nothing up online. A pin newer than sample.env's is kept, and POSTGRES_VERSION is
// left out (a new major is sbd db upgrade). Then pull and restart the whole stack, node first.
func updateAllPlan(c *Ctx) (Plan, error) {
	sample, err := LoadEnv(filepath.Join(c.Dir, "sample.env"))
	if err != nil {
		return nil, err
	}
	var p Plan
	for _, k := range sample.Keys() {
		want, _ := sample.Get(k)
		if !strings.HasSuffix(k, "_VERSION") || k == "POSTGRES_VERSION" || want == "" {
			continue
		}
		have := pinValue(c, k)
		switch {
		case have == want:
		case newer(have, want):
			p = append(p, Step{Note: fmt.Sprintf("keeping %s=%s, newer than sample.env's %s", k, have, want)})
		default:
			p = append(p, Step{Note: fmt.Sprintf("%s %s -> %s", k, orDefault(have, "(unset)"), want)})
			p = append(p, setPin(c, k, want)...)
		}
	}
	if !slices.ContainsFunc(p, func(s Step) bool { return s.SetKey != "" }) {
		return append(p, Step{Note: "the versions already match sample.env: nothing to update (git pull for a newer sample.env)"}), nil
	}
	start, err := startPlan(c, nil)
	if err != nil {
		return nil, err
	}
	p = append(p, Step{Note: "stacks-core stops (up to STACKS_SHUTDOWN_TIMEOUT); on start, it and the API migrate their data"},
		compose("pull", "--ignore-buildable"), stopStep)
	return append(p, start...), nil
}

// updateGuard: on a stopped stack, `up --no-deps` would start that one service alone.
func updateGuard(c *Ctx, args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	version := fs.String("version", "", "")
	all := fs.Bool("all", false, "")
	fs.Bool("allow-downgrade", false, "")
	pos, err := parseFlags(fs, args)
	if err != nil || *all {
		return err
	}
	ts, err := parseTargets(c, pos, *version)
	if err != nil {
		return nil // the plan reports it
	}
	up, err := running(c.Docker)
	if err != nil {
		return err
	}
	for _, t := range ts {
		if svc := t.u.service; !slices.ContainsFunc(up, func(ct Container) bool { return ct.Service == svc }) {
			return fmt.Errorf("%s isn't running: set the version (sbd env set) and use sbd start, which starts everything", svc)
		}
	}
	return nil
}

// newer reports whether dotted version a is newer than b; a non-numeric part compares as 0.
func newer(a, b string) bool {
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// restartServicesPlan is `sbd restart <service>...` (owner, 2026-12-22): recreate just those services, e.g.
// stacks-core to load a re-rendered Config.toml, after re-rendering and checking the config like sbd
// update does. A full restart would stop the whole stack.
func restartServicesPlan(c *Ctx, args []string) (Plan, error) {
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	allowDowngrade := fs.Bool("allow-downgrade", false, "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return nil, err
	}
	up, err := running(c.Docker)
	if err != nil {
		return nil, err
	}
	var p Plan
	var svcs, checked []string
	for _, a := range pos {
		svc := a
		name, u, known := lookupUpdatable(a)
		if known {
			svc = u.service
		}
		if !slices.ContainsFunc(up, func(ct Container) bool { return ct.Service == svc }) {
			return nil, fmt.Errorf("%s isn't running (sbd start starts everything)", svc)
		}
		if slices.Contains(svcs, svc) {
			continue
		}
		svcs = append(svcs, svc)
		if known {
			p = append(p, Step{Note: u.note})
			if ch, ok := checks[name]; ok {
				checked = append(checked, ch)
			}
		}
	}
	// The pins apply on a recreate, so a pin set below the running version would downgrade
	var down []string
	for _, d := range pinDowngrades(c.Env, up) {
		if slices.Contains(svcs, updatables[d.name].service) {
			down = append(down, d.String())
		}
	}
	if len(down) > 0 && !*allowDowngrade {
		return nil, usagef("%s: %s. Put it back (sbd env set), or add --allow-downgrade", strings.Join(down, "; "), downgradeRisk)
	}
	p = append(p, compose("run", "--rm", "config"))
	if len(checked) > 0 {
		p = append(p, Step{Note: "if a config check fails, nothing is restarted"})
		for _, ch := range checked {
			p = append(p, compose("run", "--rm", "--no-deps", ch))
		}
	}
	return append(p, compose(append([]string{"up", "-d", "--no-deps", "--force-recreate"}, svcs...)...)), nil
}

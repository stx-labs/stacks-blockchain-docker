package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Ctx is what a command sees: the project, its .env (nil when there is none yet; sample.env then
// supplies the defaults), docker, and the global options.
type Ctx struct {
	Dir    string
	Env    *Env
	Sample *Env
	Docker Docker
	Yes    bool
	JSON   bool
	Out    io.Writer
	// Remote: docker runs on another machine (--host, or a tcp/ssh DOCKER_HOST), so this host's
	// disks say nothing about where the data lives
	Remote bool
}

// Value reads a setting from .env, falling back to sample.env (what `sbd start` would create).
func (c *Ctx) Value(key string) string {
	if c.Env != nil {
		v, _ := c.Env.Get(key)
		return v
	}
	if c.Sample != nil {
		v, _ := c.Sample.Get(key)
		return v
	}
	return ""
}

type Command struct {
	Name    string
	Aliases []string
	Usage   string
	Help    string
	// Plan builds the steps from the arguments and .env (only `logs export` also lists containers), so
	// `sbd plan` shows exactly what will run; Guard checks the live state just before the steps run.
	Plan  func(c *Ctx, args []string) (Plan, error)
	Guard func(c *Ctx, args []string) error
	// Run is for commands that report instead of change (status, doctor, env get).
	Run func(c *Ctx, args []string) (int, error)
}

// usageError exits 2; everything else that fails exits 1.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

var (
	Networks = []string{"mainnet", "testnet"}
	// Profiles are the long-running services a user enables in COMPOSE_PROFILES; job profiles (seed,
	// reset, bns) are launched with `docker compose run` instead.
	Profiles = []string{"node", "api", "signer", "proxy", "monitoring"}
)

func signerKeyVar(network string) string {
	if network == "testnet" {
		return "TESTNET_SIGNER_PRIVATE_KEY"
	}
	return "SIGNER_PRIVATE_KEY"
}

func checkNetwork(n string) error {
	if !slices.Contains(Networks, n) {
		return usagef("unknown network %q (supported: %s)", n, strings.Join(Networks, ", "))
	}
	return nil
}

func checkProfiles(ps []string) error {
	// The node and the API always run; signer, proxy and monitoring are optional (owner, 2026-11-06)
	for _, need := range []string{"node", "api"} {
		if !slices.Contains(ps, need) {
			return usagef("COMPOSE_PROFILES must include node and api (they always run); add any of signer, proxy, monitoring")
		}
	}
	for _, p := range ps {
		if !slices.Contains(Profiles, p) {
			return usagef("unknown service set %q (supported: %s)", p, strings.Join(Profiles, ", "))
		}
	}
	return nil
}

// parseFlags parses fs from args, allowing flags and positional arguments in any order.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usagef("%s: %v", fs.Name(), err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, List(v)...); return nil }

// refuseIfRunning is the CLI's friendly form of the guard the jobs carry themselves.
func refuseIfRunning(what string) func(c *Ctx, args []string) error {
	return func(c *Ctx, _ []string) error {
		up, err := running(c.Docker)
		if err != nil {
			return err
		}
		if len(up) > 0 {
			return fmt.Errorf("%s needs the stack stopped (%s network; running: %s). Stop it first: sbd stop",
				what, c.Value("NETWORK"), names(up))
		}
		return nil
	}
}

func names(cs []Container) string {
	var n []string
	for _, c := range cs {
		n = append(n, c.Name)
	}
	sort.Strings(n)
	return strings.Join(n, ", ")
}

// startPlan selects the network and services (persisted in .env) and starts them.
// startSelection is the network and profiles a start asks for: .env's, changed by the options.
func startSelection(c *Ctx, args []string) (string, []string, error) {
	net, sel, _, err := startOptions(c, args)
	return net, sel, err
}

// startOptions also says whether --allow-downgrade was given.
func startOptions(c *Ctx, args []string) (string, []string, bool, error) {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	network := fs.String("network", "", "")
	allowDowngrade := fs.Bool("allow-downgrade", false, "")
	var with, without, profiles listFlag
	fs.Var(&with, "with", "")
	fs.Var(&without, "without", "")
	fs.Var(&profiles, "profiles", "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return "", nil, false, err
	}
	if len(pos) > 0 {
		return "", nil, false, usagef("start: unexpected argument %q", pos[0])
	}
	net := c.Value("NETWORK")
	if *network != "" {
		net = strings.ToLower(*network)
	}
	if err := checkNetwork(net); err != nil {
		return "", nil, false, err
	}
	sel := List(c.Value("COMPOSE_PROFILES"))
	if len(profiles) > 0 {
		sel = profiles
	}
	for _, w := range with {
		if !slices.Contains(sel, w) {
			sel = append(sel, w)
		}
	}
	sel = slices.DeleteFunc(sel, func(s string) bool { return slices.Contains(without, s) })
	if err := checkProfiles(sel); err != nil {
		return "", nil, false, err
	}
	return net, sel, *allowDowngrade, nil
}

func startPlan(c *Ctx, args []string) (Plan, error) {
	net, sel, allowDowngrade, err := startOptions(c, args)
	if err != nil {
		return nil, err
	}
	// `up` recreates a service with whatever .env pins, also an older version than it runs
	if up, err := running(c.Docker); err == nil && !allowDowngrade {
		if d := pinDowngrades(c.Env, up); len(d) > 0 {
			var parts, fixes []string
			for _, x := range d {
				parts = append(parts, x.String())
				fixes = append(fixes, x.key+"="+x.have)
			}
			return nil, usagef("%s: %s. Put it back (sbd env set %s), or add --allow-downgrade",
				strings.Join(parts, "; "), downgradeRisk, strings.Join(fixes, " "))
		}
	}
	var p Plan
	if c.Env == nil {
		p = append(p, Step{CreateEnv: true})
	}
	current := c.Value("COMPOSE_PROFILES")
	if slices.Contains(sel, "signer") {
		key := signerKeyVar(net)
		if strings.TrimSpace(c.Value(key)) == "" {
			return nil, usagef("the signer needs %s set in .env (sbd env set %s=<hex key>)", key, key)
		}
	}
	if net != c.Value("NETWORK") {
		p = append(p, Step{SetKey: "NETWORK", SetValue: net})
	}
	if joined := strings.Join(sel, ","); joined != current {
		p = append(p, Step{SetKey: "COMPOSE_PROFILES", SetValue: joined})
	}
	// Grafana won't start without a password; sbd init generates one only when monitoring is chosen
	// there (owner, 2026-12-14: monitoring added later)
	if slices.Contains(sel, "monitoring") && strings.TrimSpace(c.Value("GRAFANA_ADMIN_PASSWORD")) == "" {
		p = append(p, Step{Note: "GRAFANA_ADMIN_PASSWORD is empty: generating one (read it with sbd env get GRAFANA_ADMIN_PASSWORD)"},
			Step{SetKey: "GRAFANA_ADMIN_PASSWORD", SetValue: randomHex(12)})
	}
	return append(p, compose("up", "-d")), nil
}

// addLive are the profiles that can join a running stack: their services are new and stacks-core's
// config doesn't change. The signer does change it (stacker = true, its observer), so it needs a
// restart; so do a removed profile and another network.
var addLive = []string{"proxy", "monitoring"}

// startGuard lets sbd start add proxy or monitoring to a running stack (owner, 2026-12-14): `up -d`
// starts the new services and leaves the rest running. With the same profiles it applies what an
// update changed (owner, 2026-12-22): `up -d` recreates only the services whose definition changed,
// the ones sbd ui lists as "started from an older configuration". Anything else is refused.
func startGuard(c *Ctx, args []string) error {
	up, err := running(c.Docker)
	if err != nil || len(up) == 0 {
		return err
	}
	net, sel, err := startSelection(c, args)
	if err != nil {
		return nil // the plan reports it
	}
	current := List(c.Value("COMPOSE_PROFILES"))
	var added, removed []string
	for _, p := range sel {
		if !slices.Contains(current, p) {
			added = append(added, p)
		}
	}
	for _, p := range current {
		if !slices.Contains(sel, p) {
			removed = append(removed, p)
		}
	}
	switch {
	case net != c.Value("NETWORK"):
		return fmt.Errorf("already running on %s: sbd stop, then sbd start --network %s", c.Value("NETWORK"), net)
	case len(removed) > 0:
		return fmt.Errorf("already running (%s): to remove %s, sbd restart with the new options", names(up), strings.Join(removed, ", "))
	case len(added) == 0:
		return nil
	}
	for _, p := range added {
		if !slices.Contains(addLive, p) {
			return fmt.Errorf("adding %s changes stacks-core's config, so it needs a restart: sbd restart --with %s", p, strings.Join(added, ","))
		}
	}
	return nil
}

// stopStep stops every service, also ones dropped from COMPOSE_PROFILES since they started. No -t:
// it would override the node's stop_grace_period (STACKS_SHUTDOWN_TIMEOUT).
var stopStep = compose("--profile", "*", "down")

func jobPlan(service string, passYes bool) func(c *Ctx, args []string) (Plan, error) {
	return func(c *Ctx, args []string) (Plan, error) {
		a := append([]string{"run", "--rm", service}, args...)
		if passYes && c.Yes && !slices.Contains(args, "--yes") {
			a = append(a, "--yes")
		}
		return Plan{compose(a...)}, nil
	}
}

func noArgs(name string, p Plan) func(c *Ctx, args []string) (Plan, error) {
	return func(c *Ctx, args []string) (Plan, error) {
		if len(args) > 0 {
			return nil, usagef("%s: unexpected argument %q", name, args[0])
		}
		return p, nil
	}
}

func logsPlan(c *Ctx, args []string) (Plan, error) {
	if len(args) > 0 && args[0] == "export" {
		return logsExportPlan(c, args[1:])
	}
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	tail := fs.String("tail", "100", "")
	noFollow := fs.Bool("no-follow", false, "")
	services, err := parseFlags(fs, args)
	if err != nil {
		return nil, err
	}
	a := []string{"logs"}
	if !*noFollow {
		a = append(a, "-f")
	}
	a = append(a, "--tail", *tail)
	return Plan{compose(append(a, services...)...)}, nil
}

// serviceAliases are the short names commands accept for the main services.
var serviceAliases = map[string]string{
	"node": "stacks-blockchain", "api": "stacks-blockchain-api", "signer": "stacks-signer", "proxy": "proxy", "postgres": "postgres",
}

// now is the clock plans read (tests fix it).
var now = time.Now

// logsExportPlan writes containers' full logs, gzipped, to exported-logs/<UTC time>/<container>.log.gz
// (or --dir), then lists them: every container, or the services named (owner, 2026-11-16). It lists
// the containers, so unlike the other plans it reads docker state.
func logsExportPlan(c *Ctx, args []string) (Plan, error) {
	fs := flag.NewFlagSet("logs export", flag.ContinueOnError)
	dir := fs.String("dir", "", "")
	since := fs.String("since", "", "")
	names, err := parseFlags(fs, args)
	if err != nil {
		return nil, err
	}
	cs, err := containers(c.Docker)
	if err != nil {
		return nil, err
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
	have := map[string]bool{}
	for _, ct := range cs {
		have[ct.Service] = true
	}
	want := map[string]bool{}
	for _, n := range names {
		svc := n
		if a, ok := serviceAliases[n]; ok {
			svc = a
		}
		if !have[svc] {
			return nil, usagef("logs export: no %q container (the project has: %s)", n, strings.Join(slices.Sorted(maps.Keys(have)), ", "))
		}
		want[svc] = true
	}
	if *dir == "" {
		*dir = filepath.Join("exported-logs", now().UTC().Format("20060102T150405Z"))
	}
	var p Plan
	seen := map[string]bool{}
	for _, ct := range cs {
		if seen[ct.Service] || (len(want) > 0 && !want[ct.Service]) {
			continue
		}
		seen[ct.Service] = true
		a := []string{"--profile", "*", "logs", "--no-color", "--no-log-prefix", "--timestamps"}
		if *since != "" {
			a = append(a, "--since", *since)
		}
		s := compose(append(a, ct.Service)...)
		s.Stdout, s.Gzip = filepath.Join(*dir, ct.Name+".log.gz"), true
		p = append(p, s)
	}
	if len(p) == 0 {
		return nil, errors.New("logs export: the project has no containers")
	}
	return append(p, Step{List: *dir}), nil
}

func configPlan(c *Ctx, args []string) (Plan, error) {
	if len(args) != 1 || args[0] != "render" {
		return nil, usagef("usage: sbd config render")
	}
	return Plan{compose("run", "--rm", "config")}, nil
}

func envRun(c *Ctx, args []string) (int, error) {
	if len(args) == 0 || args[0] != "get" {
		return 2, usagef("usage: sbd env get [KEY...] | sbd env set KEY=VALUE...")
	}
	if c.Env == nil {
		_, err := mustEnv(c.Dir)
		return 1, err
	}
	keys := args[1:]
	if len(keys) == 0 {
		keys = []string{"NETWORK", "COMPOSE_PROFILES"}
	}
	for _, k := range keys {
		v, _ := c.Env.Get(k)
		if len(args) == 2 {
			fmt.Fprintln(c.Out, v)
		} else {
			fmt.Fprintf(c.Out, "%s=%s\n", k, v)
		}
	}
	return 0, nil
}

func envSetPlan(c *Ctx, args []string) (Plan, error) {
	if len(args) == 0 {
		return nil, usagef("usage: sbd env set KEY=VALUE...")
	}
	var p Plan
	if c.Env == nil {
		p = append(p, Step{CreateEnv: true})
	}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || !envLineRe.MatchString(k+"=") {
			return nil, usagef("env set: %q is not KEY=VALUE", a)
		}
		switch k {
		case "NETWORK":
			v = strings.ToLower(v)
			if err := checkNetwork(v); err != nil {
				return nil, err
			}
		case "COMPOSE_PROFILES":
			ps := List(v)
			if err := checkProfiles(ps); err != nil {
				return nil, err
			}
			v = strings.Join(ps, ",")
		}
		p = append(p, Step{SetKey: k, SetValue: v})
	}
	return p, nil
}

// Commands is the CLI. Every one that changes something is a Plan of documented compose commands
// (docs/usage.md, checked by TestPlansAreDocumented).
var Commands = []*Command{
	{Name: "start", Aliases: []string{"up"}, Usage: "start [--network mainnet|testnet] [--with svc,...] [--without svc,...] [--profiles svc,...] [--allow-downgrade]",
		Help: "Start the services in COMPOSE_PROFILES (the options update NETWORK/COMPOSE_PROFILES in .env first)",
		Plan: startPlan, Guard: startGuard},
	{Name: "stop", Aliases: []string{"down"}, Usage: "stop", Help: "Stop everything gracefully (stacks-core first, up to STACKS_SHUTDOWN_TIMEOUT)",
		Plan: noArgs("stop", Plan{stopStep})},
	{Name: "restart", Usage: "restart [start options] | restart <service>... [--allow-downgrade]",
		Help: "Stop, then start (accepts the start options); with services, recreate just those (stacks-core still stops cleanly)",
		Plan: func(c *Ctx, args []string) (Plan, error) {
			if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
				return restartServicesPlan(c, args)
			}
			p, err := startPlan(c, args)
			if err != nil {
				return nil, err
			}
			return append(Plan{stopStep}, p...), nil
		}},
	{Name: "status", Usage: "status [--json]", Help: "Show the containers; exit 0 if running, 1 if not", Run: statusRun},
	{Name: "logs", Aliases: []string{"log"}, Usage: "logs [service...] [--tail N] [--no-follow] | logs export [service...] [--since 24h] [--dir DIR]",
		Help: "Follow the logs, or export them gzipped to exported-logs/<time>/ (all containers, or those named)", Plan: logsPlan},
	{Name: "pull", Aliases: []string{"upgrade"}, Usage: "pull", Help: "Pull the images pinned in .env (then sbd restart to use them)",
		Plan: noArgs("pull", Plan{compose("pull", "--ignore-buildable")})},
	{Name: "seed", Usage: "seed [seed job options, e.g. --dry-run, --chainstate F --pgdump F]",
		Help: "Restore chainstate and API database from the Hiro archive (stack must be stopped)",
		Plan: jobPlan("seed", true), Guard: refuseIfRunning("seed")},
	{Name: "reset", Usage: "reset", Help: "Delete this network's chainstate and API database (stack must be stopped)",
		Plan: func(c *Ctx, args []string) (Plan, error) {
			if len(args) > 0 {
				return nil, usagef("reset: unexpected argument %q (use the global --yes)", args[0])
			}
			return jobPlan("reset", true)(c, nil)
		}, Guard: refuseIfRunning("reset")},
	{Name: "db", Usage: "db upgrade [--dry-run] [--mode auto|clone|copy|link]",
		Help: "Upgrade the API database to POSTGRES_VERSION with pg_upgrade (stack must be stopped)",
		Plan: func(c *Ctx, args []string) (Plan, error) {
			if len(args) == 0 || args[0] != "upgrade" {
				return nil, usagef("usage: sbd db upgrade [--dry-run] [--mode auto|clone|copy|link]")
			}
			return jobPlan("pg-upgrade", true)(c, args[1:])
		}, Guard: refuseIfRunning("db upgrade")},
	{Name: "bns", Usage: "bns", Help: "Download the legacy BNS data (stack must be stopped)",
		Plan: noArgs("bns", Plan{compose("run", "--rm", "bns")}), Guard: refuseIfRunning("bns")},
	{Name: "config", Usage: "config render", Help: "Render Config.toml/Signer.toml now (start does this too)", Plan: configPlan},
	{Name: "env", Usage: "env get [KEY...] | env set KEY=VALUE...", Help: "Read or change settings in .env",
		Run: envRun},
	{Name: "migrate", Usage: "migrate", Help: "Update an install from the old layout (.env, hand-edited Config.toml); moves no data",
		Plan: migratePlan},
	{Name: "doctor", Usage: "doctor [--json]", Help: "Check Docker, Compose, .env and the running services", Run: doctorRun},
}

// envSet is `env set`, dispatched from `env` because it is a plan while `env get` is a report.
var envSet = &Command{Name: "env set", Plan: envSetPlan}

func lookup(name string) *Command {
	for _, c := range Commands {
		if c.Name == name || slices.Contains(c.Aliases, name) {
			return c
		}
	}
	return nil
}

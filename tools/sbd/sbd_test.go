package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const sampleEnv = `## comment kept
NETWORK=mainnet
COMPOSE_PROFILES=node,api
SIGNER_PRIVATE_KEY=
TESTNET_SIGNER_PRIVATE_KEY=
`

// fakeDocker answers the read-only queries and records what would have run.
type fakeDocker struct {
	ps      string // docker compose ps --format json output
	version string
	config  string // docker compose config --format json output
	info    string // docker info --format '{{json .}}' output
	inspect string // docker inspect output (any containers)
	legacy  string // docker ps -q output for the old layout's project
	exit    int
	failOn  string // a Run whose command contains this exits 1
	hash    string // docker compose config --hash config output
	ran     []string
}

func (f *fakeDocker) Run(args []string, _ io.Writer) (int, error) {
	f.ran = append(f.ran, strings.Join(args, " "))
	if f.failOn != "" && strings.Contains(strings.Join(args, " "), f.failOn) {
		return 1, nil
	}
	return f.exit, nil
}

func (f *fakeDocker) Output(args []string) ([]byte, error) {
	switch strings.Join(args, " ") {
	case strings.Join(psArgs, " "):
		return []byte(f.ps), nil
	case "compose version --short":
		return []byte(f.version + "\n"), nil
	case "info --format {{json .}}":
		if f.info != "" {
			return []byte(f.info), nil
		}
		return []byte(`{"ServerVersion":"28.0.0","OperatingSystem":"Debian","Architecture":"x86_64","MemTotal":68719476736,"NCPU":20}`), nil
	case "compose --profile * config --format json":
		return []byte(f.config), nil
	case "compose config --hash config":
		return []byte(f.hash), nil
	}
	if args[0] == "inspect" {
		return []byte(f.inspect), nil
	}
	if strings.Join(args, " ") == strings.Join(legacyPSArgs, " ") {
		return []byte(f.legacy), nil
	}
	return nil, nil
}

func init() {
	now = func() time.Time { return time.Date(2026, 11, 16, 18, 30, 0, 0, time.UTC) }
}

// project makes a repo checkout with sample.env and, unless env is "-", a .env.
func project(t *testing.T, env string) string {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("name: stacks-blockchain-docker\nservices: {}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "sample.env"), []byte(sampleEnv), 0o644)
	if env != "-" {
		os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600)
	}
	return dir
}

func sbd(t *testing.T, dir string, d Docker, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(append([]string{"-C", dir}, args...), &out, &errb, d)
	return code, out.String(), errb.String()
}

const runningPS = `{"Service":"stacks-blockchain","Name":"stacks-blockchain","State":"running","Health":"healthy","Status":"Up 2 hours"}
{"Service":"config","Name":"stacks-blockchain-docker-config-1","State":"exited","Status":"Exited (0)"}`

func TestPlans(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		args      []string
		want      string
		code      int
	}{
		{"start", sampleEnv, []string{"start"}, "docker compose up -d\n", 0},
		{"up alias", sampleEnv, []string{"up"}, "docker compose up -d\n", 0},
		{"start creates .env", "-", []string{"start"}, "cp sample.env .env\ndocker compose up -d\n", 0},
		{"start testnet with monitoring", sampleEnv, []string{"start", "--network", "TESTNET", "--with", "monitoring"},
			"edit .env: NETWORK=testnet\nedit .env: COMPOSE_PROFILES=node,api,monitoring\n" +
				"# GRAFANA_ADMIN_PASSWORD is empty: generating one (read it with sbd env get GRAFANA_ADMIN_PASSWORD)\n" +
				"edit .env: GRAFANA_ADMIN_PASSWORD=<hidden>\ndocker compose up -d\n", 0},
		{"node and api always run", sampleEnv, []string{"start", "--without=api"}, "", 2},
		{"start exact profiles", sampleEnv, []string{"start", "--profiles", "node,api,proxy"}, "edit .env: COMPOSE_PROFILES=node,api,proxy\ndocker compose up -d\n", 0},
		{"exact profiles without api", sampleEnv, []string{"start", "--profiles", "node,proxy"}, "", 2},
		{"start signer without key", sampleEnv, []string{"start", "--with", "signer"}, "", 2},
		{"start signer with key", strings.Replace(sampleEnv, "SIGNER_PRIVATE_KEY=\n", "SIGNER_PRIVATE_KEY=ab01\n", 1), []string{"start", "--with", "signer"},
			"edit .env: COMPOSE_PROFILES=node,api,signer\ndocker compose up -d\n", 0},
		{"start testnet signer needs the testnet key", strings.Replace(sampleEnv, "SIGNER_PRIVATE_KEY=\n", "SIGNER_PRIVATE_KEY=ab01\n", 1), []string{"start", "--network", "testnet", "--with", "signer"}, "", 2},
		{"start bad network", sampleEnv, []string{"start", "--network", "mocknet"}, "", 2},
		{"start bad profile", sampleEnv, []string{"start", "--with", "seed"}, "", 2},
		{"start nothing selected", sampleEnv, []string{"start", "--without", "node,api"}, "", 2},
		{"stop", sampleEnv, []string{"stop"}, "docker compose --profile '*' down\n", 0},
		{"restart", sampleEnv, []string{"restart", "--with", "proxy"}, "docker compose --profile '*' down\nedit .env: COMPOSE_PROFILES=node,api,proxy\ndocker compose up -d\n", 0},
		{"logs", sampleEnv, []string{"logs"}, "docker compose logs -f --tail 100\n", 0},
		{"logs service", sampleEnv, []string{"logs", "stacks-blockchain", "--tail", "10", "--no-follow"}, "docker compose logs --tail 10 stacks-blockchain\n", 0},
		{"logs export", sampleEnv, []string{"logs", "export"},
			"docker compose --profile '*' logs --no-color --no-log-prefix --timestamps stacks-blockchain | gzip > exported-logs/20261116T183000Z/stacks-blockchain.log.gz\n" +
				"docker compose --profile '*' logs --no-color --no-log-prefix --timestamps config | gzip > exported-logs/20261116T183000Z/stacks-blockchain-docker-config-1.log.gz\n" +
				"ls -lh exported-logs/20261116T183000Z\n", 0},
		{"logs export one service, since, dir", sampleEnv, []string{"logs", "export", "node", "--since", "24h", "--dir", "/tmp/x"},
			"docker compose --profile '*' logs --no-color --no-log-prefix --timestamps --since 24h stacks-blockchain | gzip > /tmp/x/stacks-blockchain.log.gz\n" +
				"ls -lh /tmp/x\n", 0},
		{"logs export unknown service", sampleEnv, []string{"logs", "export", "signer"}, "", 2},
		{"pull", sampleEnv, []string{"pull"}, "docker compose pull --ignore-buildable\n", 0},
		{"upgrade alias", sampleEnv, []string{"upgrade"}, "docker compose pull --ignore-buildable\n", 0},
		{"seed", sampleEnv, []string{"seed"}, "docker compose run --rm seed\n", 0},
		{"seed passes its options through", sampleEnv, []string{"seed", "--dry-run", "--chainstate", "a.tar.zst", "--yes"},
			"docker compose run --rm seed --dry-run --chainstate a.tar.zst --yes\n", 0},
		{"global yes reaches the seed job", sampleEnv, []string{"--yes", "seed"}, "docker compose run --rm seed --yes\n", 0},
		{"reset", sampleEnv, []string{"reset"}, "docker compose run --rm reset\n", 0},
		{"reset --yes", sampleEnv, []string{"reset", "--yes"}, "docker compose run --rm reset --yes\n", 0},
		{"bns", sampleEnv, []string{"bns"}, "docker compose run --rm bns\n", 0},
		{"db upgrade", sampleEnv, []string{"db", "upgrade"}, "docker compose run --rm pg-upgrade\n", 0},
		{"db upgrade passes its options through", sampleEnv, []string{"db", "upgrade", "--dry-run", "--mode", "link", "--yes"},
			"docker compose run --rm pg-upgrade --dry-run --mode link --yes\n", 0},
		{"db without upgrade", sampleEnv, []string{"db"}, "", 2},
		{"config render", sampleEnv, []string{"config", "render"}, "docker compose run --rm config\n", 0},
		{"config without render", sampleEnv, []string{"config"}, "", 2},
		{"env set", sampleEnv, []string{"env", "set", "NETWORK=Testnet", "STACKS_LOG_DEBUG=1"}, "edit .env: NETWORK=testnet\nedit .env: STACKS_LOG_DEBUG=1\n", 0},
		{"env set hides secrets", sampleEnv, []string{"env", "set", "SIGNER_PRIVATE_KEY=ab01", "GRAFANA_ADMIN_PASSWORD=pw", "AUTH_TOKEN=t", "BTC_HOST=h"},
			"edit .env: SIGNER_PRIVATE_KEY=<hidden>\nedit .env: GRAFANA_ADMIN_PASSWORD=<hidden>\nedit .env: AUTH_TOKEN=<hidden>\nedit .env: BTC_HOST=h\n", 0},
		{"env set bad profiles", sampleEnv, []string{"env", "set", "COMPOSE_PROFILES=node,seed"}, "", 2},
		{"unknown command", sampleEnv, []string{"frobnicate"}, "", 2},
		{"stop takes no arguments", sampleEnv, []string{"stop", "now"}, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := project(t, tc.env)
			d := &fakeDocker{ps: runningPS}
			code, out, errOut := sbd(t, dir, d, append([]string{"plan"}, tc.args...)...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d (stderr: %s)", code, tc.code, errOut)
			}
			if tc.code == 0 && out != tc.want {
				t.Errorf("plan:\n%s\nwant:\n%s", out, tc.want)
			}
			if len(d.ran) > 0 {
				t.Errorf("plan must not run anything, ran %v", d.ran)
			}
		})
	}
}

func TestVersionNeedsNoCheckout(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"version"}, &out, io.Discard, &fakeDocker{}); code != 0 || out.String() != "sbd dev\n" {
		t.Errorf("exit %d, %q", code, out.String())
	}
}

func TestStartEditsEnvAndRefusesWhileRunning(t *testing.T) {
	dir := project(t, sampleEnv)
	d := &fakeDocker{ps: runningPS}
	if code, _, errOut := sbd(t, dir, d, "start", "--network", "testnet"); code != 1 || !strings.Contains(errOut, "already running") {
		t.Fatalf("start while running: exit %d, %s", code, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".env")); string(b) != sampleEnv {
		t.Errorf(".env must be untouched when start refuses")
	}

	d.ps = `{"Service":"config","Name":"c","State":"exited"}`
	if code, _, errOut := sbd(t, dir, d, "start", "--network", "testnet", "--with", "monitoring"); code != 0 {
		t.Fatalf("start: exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".env"))
	want := strings.Replace(strings.Replace(sampleEnv, "NETWORK=mainnet", "NETWORK=testnet", 1), "COMPOSE_PROFILES=node,api", "COMPOSE_PROFILES=node,api,monitoring", 1)
	if !strings.HasPrefix(string(b), want) || !regexp.MustCompile(`(?m)^GRAFANA_ADMIN_PASSWORD=[0-9a-f]{24}$`).Match(b) {
		t.Errorf(".env after start (with a generated Grafana password):\n%s\nwant:\n%s", b, want)
	}
	if prev, _ := os.ReadFile(filepath.Join(dir, ".env.save")); string(prev) != sampleEnv {
		t.Errorf(".env.save must hold .env as it was before the command:\n%s", prev)
	}
	if len(d.ran) != 1 || d.ran[0] != "compose up -d" {
		t.Errorf("ran %v", d.ran)
	}
}

func TestStartCreatesEnv(t *testing.T) {
	dir := project(t, "-")
	d := &fakeDocker{}
	if code, _, errOut := sbd(t, dir, d, "start", "--with", "proxy"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".env"))
	if !strings.Contains(string(b), "## comment kept\n") || !strings.Contains(string(b), "COMPOSE_PROFILES=node,api,proxy\n") {
		t.Errorf(".env:\n%s", b)
	}
}

func TestJobsRefuseWhileRunning(t *testing.T) {
	for _, args := range [][]string{{"reset", "--yes"}, {"seed"}, {"bns"}, {"db", "upgrade"}} {
		dir := project(t, sampleEnv)
		d := &fakeDocker{ps: runningPS}
		code, _, errOut := sbd(t, dir, d, args...)
		if code != 1 || !strings.Contains(errOut, "sbd stop") || !strings.Contains(errOut, "mainnet") {
			t.Errorf("%v: exit %d, %q", args, code, errOut)
		}
		if len(d.ran) > 0 {
			t.Errorf("%v ran %v", args, d.ran)
		}
	}
}

func TestDockerExitCodePassesThrough(t *testing.T) {
	d := &fakeDocker{exit: 2}
	if code, _, _ := sbd(t, project(t, sampleEnv), d, "reset"); code != 2 {
		t.Errorf("a job's exit 2 (needs --yes) must reach the caller, got %d", code)
	}
}

func TestStatus(t *testing.T) {
	dir := project(t, sampleEnv)
	code, out, _ := sbd(t, dir, &fakeDocker{ps: runningPS}, "status")
	if code != 0 || !strings.Contains(out, "mainnet (node,api): running") || !strings.Contains(out, "healthy") {
		t.Errorf("running: exit %d\n%s", code, out)
	}
	code, out, _ = sbd(t, dir, &fakeDocker{ps: `[{"Service":"config","Name":"c","State":"exited"}]`}, "status", "--json")
	var st struct {
		Network    string
		Running    bool
		Containers []Container
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil || code != 1 || st.Running || st.Network != "mainnet" || len(st.Containers) != 1 {
		t.Errorf("stopped (old compose array format): exit %d, %+v, %v\n%s", code, st, err, out)
	}
}

func TestDoctor(t *testing.T) {
	cfg := `{"services":{"config":{},"stacks-blockchain":{"profiles":["node"]},"grafana":{"profiles":["monitoring"]}}}`
	ps := runningPS + "\n" + `{"Service":"grafana","Name":"stacks-grafana","State":"running"}`
	code, out, _ := sbd(t, project(t, sampleEnv), &fakeDocker{version: "2.39.1", ps: ps, config: cfg}, "doctor")
	if code != 0 || !strings.Contains(out, "stacks-grafana running but not in COMPOSE_PROFILES") {
		t.Errorf("exit %d\n%s", code, out)
	}
	code, out, _ = sbd(t, project(t, sampleEnv), &fakeDocker{version: "2.20.2"}, "doctor")
	if code != 1 || !strings.Contains(out, "2.24.0 or newer is required") {
		t.Errorf("old compose: exit %d\n%s", code, out)
	}
	code, out, _ = sbd(t, project(t, sampleEnv+"API_BIND_ADDR=0.0.0.0\n"), &fakeDocker{version: "5.1.4"}, "doctor")
	if code != 0 || !strings.Contains(out, "API_BIND_ADDR=0.0.0.0: reachable from other machines") {
		t.Errorf("exposed API: exit %d\n%s", code, out)
	}
	code, out, _ = sbd(t, project(t, strings.Replace(sampleEnv, "node,api", "node,api,signer", 1)), &fakeDocker{version: "5.1.4"}, "doctor")
	if code != 1 || !strings.Contains(out, "SIGNER_PRIVATE_KEY is empty") {
		t.Errorf("signer without key: exit %d\n%s", code, out)
	}
}

func TestEnvEditing(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("# c\nA=1\nexport B = 'x y' # not a comment inside quotes\nC=plain # trailing\nA=2\n"), 0o600)
	env, err := LoadEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"A": "2", "B": "x y", "C": "plain"} {
		if v, _ := env.Get(k); v != want {
			t.Errorf("%s = %q, want %q", k, v, want)
		}
	}
	if env.Set("C", "plain") {
		t.Errorf("setting the same value is not a change")
	}
	env.Set("A", "three words")
	env.Set("D", `it's`)
	env.Save(true)
	b, _ := os.ReadFile(path)
	want := "# c\nA=1\nexport B = 'x y' # not a comment inside quotes\nC=plain # trailing\nA='three words'\nD=\"it's\"\n"
	if string(b) != want {
		t.Errorf("saved:\n%s\nwant:\n%s", b, want)
	}
	again, _ := LoadEnv(path)
	if v, _ := again.Get("D"); v != "it's" {
		t.Errorf("round trip: %q", v)
	}
}

func TestFindProject(t *testing.T) {
	dir := project(t, sampleEnv)
	sub := filepath.Join(dir, "a", "b")
	os.MkdirAll(sub, 0o755)
	if got, err := FindProject("", sub); err != nil || got != dir {
		t.Errorf("from a subdir: %s, %v", got, err)
	}
	if _, err := FindProject("", t.TempDir()); err == nil {
		t.Errorf("outside a checkout must fail")
	}
}

// Every compose command sbd runs is documented for plain-Compose users: each plan
// line, with service and container names replaced by placeholders, appears in docs/usage.md.
func TestPlansAreDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/usage.md")
	if err != nil {
		t.Fatal(err)
	}
	dir := project(t, strings.Replace(sampleEnv, "SIGNER_PRIVATE_KEY=\n", "SIGNER_PRIVATE_KEY=ab\n", 1))
	os.MkdirAll(filepath.Join(dir, "conf", "mainnet"), 0o755) // a hand-edited config, so migrate has a step
	os.WriteFile(filepath.Join(dir, "conf", "mainnet", "Config.toml"), []byte("[node]\n"), 0o644)
	placeholders := strings.NewReplacer(
		"--timestamps stacks-blockchain | gzip > exported-logs/20261116T183000Z/stacks-blockchain.log.gz", "--timestamps <service> | gzip > exported-logs/<time>/<container>.log.gz",
		"ls -lh exported-logs/20261116T183000Z", "ls -lh exported-logs/<time>",
		"--tail 100 stacks-blockchain", "--tail 100 <service>",
		"pull stacks-blockchain-api", "pull <service>", "--force-recreate stacks-blockchain-api", "--force-recreate <service>")
	seen := map[string]bool{}
	for _, args := range [][]string{
		{"start"}, {"stop"}, {"logs"}, {"logs", "stacks-blockchain"}, {"logs", "export"},
		{"pull"}, {"seed"}, {"reset", "--yes"}, {"bns"}, {"db", "upgrade"}, {"config", "render"}, {"migrate"}, {"update", "api"},
	} {
		_, out, _ := sbd(t, dir, &fakeDocker{ps: strings.SplitN(runningPS, "\n", 2)[0]}, append([]string{"plan"}, args...)...)
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			line = placeholders.Replace(line)
			if !strings.HasPrefix(line, "docker ") || seen[line] {
				continue
			}
			seen[line] = true
			if !regexp.MustCompile(`(?m)` + regexp.QuoteMeta(line) + "(`|\\s*$|\\s+#)").Match(doc) {
				t.Errorf("docs/usage.md doesn't show `%s` (sbd %s)", line, strings.Join(args, " "))
			}
		}
	}
}

// An install from before the compose-first layout: no COMPOSE_PROFILES, an event-replay setting, a
// hand-edited Config.toml with the signer on, and an event-replay data dir.
func TestMigrate(t *testing.T) {
	dir := project(t, "VERBOSE=false\nNETWORK=mainnet\nSIGNER_PRIVATE_KEY=ab01\nSTACKS_EXPORT_EVENTS_FILE=/tmp/events.tsv\nEXPOSE_POSTGRES=true\n")
	os.MkdirAll(filepath.Join(dir, "conf", "mainnet"), 0o755)
	os.WriteFile(filepath.Join(dir, "conf", "mainnet", "Config.toml"), []byte("[node]\n# stacker = false\nstacker = true\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "persistent-data", "mainnet", "event-replay"), 0o755)
	code, out, errOut := sbd(t, dir, &fakeDocker{}, "plan", "migrate")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"edit .env: COMPOSE_PROFILES=node,api,signer\n",
		"# STACKS_EXPORT_EVENTS_FILE in .env is no longer used",
		"# VERBOSE in .env is no longer used (manage.sh's output switch",
		"# EXPOSE_POSTGRES in .env is no longer used (use POSTGRES_LOCAL=1",
		"edit .env: API_BIND_ADDR=0.0.0.0\n", "edit .env: RPC_BIND_ADDR=0.0.0.0\n", "keeping that",
		"docker compose run --rm config suggest --apply\n",
		"Carrying your settings over to Config.overrides.toml",
		"event-replay is no longer used",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}

	// The signer stays off without its key; a suggestion already written is pointed to, not redone
	os.WriteFile(filepath.Join(dir, ".env"), []byte("NETWORK=mainnet\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "conf", "mainnet", "Config.overrides.toml.suggested"), []byte("[node]\n"), 0o644)
	_, out, _ = sbd(t, dir, &fakeDocker{}, "plan", "migrate")
	if !strings.Contains(out, "COMPOSE_PROFILES=node,api\n") || !strings.Contains(out, "SIGNER_PRIVATE_KEY is empty") ||
		strings.Contains(out, "config suggest") || !strings.Contains(out, "review conf/mainnet/Config.overrides.toml.suggested") {
		t.Errorf("no key / suggestion pending:\n%s", out)
	}
	os.Remove(filepath.Join(dir, "conf", "mainnet", "Config.overrides.toml.suggested"))

	// With overrides of their own already: a suggestion to compare, never applied over them
	os.WriteFile(filepath.Join(dir, "conf", "mainnet", "Config.overrides.toml"), []byte("[node]\n"), 0o644)
	_, out, _ = sbd(t, dir, &fakeDocker{}, "plan", "migrate")
	if !strings.Contains(out, "docker compose run --rm config suggest\n") || strings.Contains(out, "--apply") {
		t.Errorf("existing overrides:\n%s", out)
	}
	os.Remove(filepath.Join(dir, "conf", "mainnet", "Config.overrides.toml"))

	// Up to date: a generated Config.toml and COMPOSE_PROFILES set
	os.WriteFile(filepath.Join(dir, "conf", "mainnet", "Config.toml"), []byte("# Generated by the config job from x\n"), 0o644)
	os.RemoveAll(filepath.Join(dir, "persistent-data"))
	os.WriteFile(filepath.Join(dir, ".env"), []byte(sampleEnv), 0o600)
	if _, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "migrate"); out != "# nothing to migrate\n" {
		t.Errorf("up to date:\n%s", out)
	}
}

func TestDoctorHostAndDisk(t *testing.T) {
	dir := project(t, sampleEnv)
	desktop := `{"ServerVersion":"28.0.0","OperatingSystem":"Docker Desktop","Architecture":"aarch64","MemTotal":4294967296,"NCPU":4}`
	code, out, _ := sbd(t, dir, &fakeDocker{version: "2.39.1", info: desktop}, "doctor")
	for _, want := range []string{"8 GB or more is recommended", "Docker Desktop: bind-mounted chain data", "disk space"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor lacks %q:\n%s", want, out)
		}
	}
	if code != 0 {
		t.Errorf("host and disk findings are warnings, never failures: exit %d\n%s", code, out)
	}

	// How full each filesystem is, both components on the temp dir's one; no size estimates (owner,
	// 2026-12-08: fixed figures went stale as the chain grew)
	env := strings.Replace(sampleEnv, "NETWORK=mainnet", "NETWORK=testnet", 1)
	os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600)
	disk := func() []Check {
		_, out, _ := sbd(t, dir, &fakeDocker{version: "2.39.1"}, "doctor", "--json")
		var checks, d []Check
		if err := json.Unmarshal([]byte(out), &checks); err != nil {
			t.Fatal(err)
		}
		for _, c := range checks {
			if c.What == "disk space" {
				d = append(d, c)
			}
		}
		return d
	}
	if d := disk(); len(d) != 1 || !strings.Contains(d[0].Detail, "% used, ") || !strings.Contains(d[0].Detail, "node ") ||
		!strings.Contains(d[0].Detail, "api ") || !strings.Contains(d[0].Detail, "no data yet") || strings.Contains(d[0].Detail, "wanted") {
		t.Errorf("testnet fresh: one filesystem, how full, no estimate: %+v", d)
	}
	for _, sub := range []string{"stacks-blockchain", "postgres"} {
		os.MkdirAll(filepath.Join(dir, "persistent-data", "testnet", sub, "x"), 0o755)
	}
	if d := disk(); len(d) != 1 || strings.Contains(d[0].Detail, "no data yet") {
		t.Errorf("with data, no snapshot note: %+v", d)
	}
	// Nearly full: a warning from 85% used
	defer func(f func(string) (uint64, uint64, string, error)) { diskSpaceOf = f }(diskSpaceOf)
	diskSpaceOf = func(string) (uint64, uint64, string, error) { return 100 * gb, 1000 * gb, "fs", nil }
	if d := disk(); len(d) != 1 || d[0].Level != "warn" || !strings.HasPrefix(d[0].Detail, "nearly full: 90% used, 100 GB free of 1000 GB") {
		t.Errorf("90%% used: %+v", d)
	}
	diskSpaceOf = func(string) (uint64, uint64, string, error) { return 500 * gb, 1000 * gb, "fs", nil }
	if d := disk(); len(d) != 1 || d[0].Level != "ok" {
		t.Errorf("50%% used: %+v", d)
	}

	_, out, _ = sbd(t, dir, &fakeDocker{version: "2.39.1"}, "--host", "ssh://node1", "doctor")
	if !strings.Contains(out, "not checked: the data is on the remote Docker host") {
		t.Errorf("remote docker host:\n%s", out)
	}
}

// sbd migrate lists the settings an upgraded .env never saw, commented out (owner, 2026-11-23)
func TestMigrateAddsNewSettings(t *testing.T) {
	sample := "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api\n\n## Exposure: this host only\n# API_BIND_ADDR=127.0.0.1\n# RPC_BIND_ADDR=127.0.0.1\n" +
		"\n###########\n## Proxy\n##\nPROXY_TLS=\n# PROXY_DOMAIN=api.example.org\n"
	dir := project(t, "NETWORK=mainnet\nRPC_BIND_ADDR=127.0.0.1\nPROXY_TLS=1\n")
	os.WriteFile(filepath.Join(dir, "sample.env"), []byte(sample), 0o644)
	_, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "migrate")
	if !strings.Contains(out, "append to .env, commented out (from sample.env): PROXY_DOMAIN\n") {
		t.Errorf("plan: COMPOSE_PROFILES and API_BIND_ADDR are set by the plan, RPC_BIND_ADDR and PROXY_TLS are already there:\n%s", out)
	}
	if !strings.Contains(out, "edit .env: API_BIND_ADDR=0.0.0.0\n") || strings.Contains(out, "RPC_BIND_ADDR=0.0.0.0") {
		t.Errorf("only the unset bind address keeps the legacy 0.0.0.0:\n%s", out)
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{}, "migrate"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".env"))
	want := "NETWORK=mainnet\nRPC_BIND_ADDR=127.0.0.1\nPROXY_TLS=1\nCOMPOSE_PROFILES=node,api\nAPI_BIND_ADDR=0.0.0.0\n\n###############################\n" +
		"## Added by sbd migrate (2026-11-16): settings this .env didn't list, from sample.env.\n" +
		"## All optional and commented out, so nothing changes: uncomment one to use it.\n\n" +
		"## Proxy\n# PROXY_DOMAIN=api.example.org\n"
	if string(b) != want {
		t.Errorf(".env:\n%s\nwant:\n%s", b, want)
	}
	if _, err := os.Stat(filepath.Join(dir, ".env.save")); err != nil {
		t.Error("no .env.save")
	}
	if _, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "migrate"); strings.Contains(out, "append to .env") {
		t.Errorf("second run adds nothing:\n%s", out)
	}
}

// sbd migrate stops a stack still running from the old layout, the node first (owner, 2026-11-18)
func TestMigrateStopsTheOldStack(t *testing.T) {
	dir := project(t, "NETWORK=testnet\nSTACKS_SHUTDOWN_TIMEOUT=900\n")
	_, out, _ := sbd(t, dir, &fakeDocker{legacy: "abc123\ndef456\n"}, "plan", "migrate")
	want := "# the old layout's stack (project compose-files) is running: stopping it, stacks-core first\n" +
		"docker stop -t 900 stacks-blockchain\ndocker compose -p compose-files down\n"
	if !strings.HasPrefix(out, want) {
		t.Errorf("plan:\n%s", out)
	}
	d := &fakeDocker{legacy: "abc123\n"}
	if code, _, errOut := sbd(t, dir, d, "migrate"); code != 0 || len(d.ran) < 2 || d.ran[0] != "stop -t 900 stacks-blockchain" || d.ran[1] != "compose -p compose-files down" {
		t.Errorf("exit %d %s, ran %v", code, errOut, d.ran)
	}
	if _, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "migrate"); strings.Contains(out, "compose-files") {
		t.Errorf("nothing old running, nothing to stop:\n%s", out)
	}
}

// A data dir a container made private still has data (found 2026-12-03)
func TestHasDataUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every dir")
	}
	dir := filepath.Join(t.TempDir(), "postgres")
	os.Mkdir(dir, 0o700)
	os.Chmod(dir, 0o000)
	if hasData(dir) {
		t.Error("an unreadable but empty dir (after sbd reset) has no data")
	}
	os.Chmod(dir, 0o700)
	os.Mkdir(filepath.Join(dir, "base"), 0o700)
	os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("17\n"), 0o644)
	os.Chmod(dir, 0o000)
	defer os.Chmod(dir, 0o700)
	if !hasData(dir) {
		t.Error("an unreadable postgres data dir (with subdirectories) has data")
	}
	if hasData(filepath.Join(t.TempDir(), "missing")) {
		t.Error("a missing dir has no data")
	}
}

// writeThenReadDocker writes a line to the output of its first run, and its second run reads the
// first run's gzipped file back: what Step{List} after a logs export depends on
type writeThenReadDocker struct {
	fakeDocker
	path string
	got  string
	err  error
}

func (w *writeThenReadDocker) Run(args []string, out io.Writer) (int, error) {
	if len(w.ran) == 0 {
		w.ran = append(w.ran, "write")
		fmt.Fprintln(out, "the whole log line")
		return 0, nil
	}
	w.ran = append(w.ran, "read")
	f, err := os.Open(w.path)
	if err != nil {
		w.err = err
		return 0, nil
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		w.err = err
		return 0, nil
	}
	b, err := io.ReadAll(zr)
	w.got, w.err = string(b), err
	return 0, nil
}

// An exported log is complete when the plan's next step runs (found by review, 2026-12-08)
func TestExportedLogClosedBeforeNextStep(t *testing.T) {
	dir := t.TempDir()
	d := &writeThenReadDocker{path: filepath.Join(dir, "exported-logs", "x", "a.log.gz")}
	p := Plan{{Docker: []string{"logs", "a"}, Stdout: "exported-logs/x/a.log.gz", Gzip: true}, {Docker: []string{"read"}}}
	if code, err := p.Execute(dir, d); code != 0 || err != nil {
		t.Fatalf("exit %d: %v", code, err)
	}
	if d.err != nil || d.got != "the whole log line\n" {
		t.Errorf("the next step read %q, %v", d.got, d.err)
	}
}

// A running stack can gain proxy or monitoring without a restart; other changes still need one
// (owner, 2026-12-14)
func TestStartAddsToARunningStack(t *testing.T) {
	dir := project(t, sampleEnv+"GRAFANA_ADMIN_PASSWORD=set\n")
	for _, tc := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"start", "--with", "monitoring"}, 0, ""},
		{[]string{"start", "--with", "proxy,monitoring"}, 0, ""},
		{[]string{"start", "--with", "signer"}, 1, "adding signer changes stacks-core's config, so it needs a restart: sbd restart --with signer"},
		{[]string{"start", "--network", "testnet"}, 1, "already running on mainnet: sbd stop, then sbd start --network testnet"},
		{[]string{"start"}, 0, ""}, // the same profiles: up -d applies what changed
	} {
		os.WriteFile(filepath.Join(dir, ".env"), []byte(sampleEnv+"GRAFANA_ADMIN_PASSWORD=set\nSIGNER_PRIVATE_KEY="+strings.Repeat("ab", 32)+"\n"), 0o600)
		d := &fakeDocker{ps: runningPS}
		code, _, errOut := sbd(t, dir, d, tc.args...)
		if code != tc.code || !strings.Contains(errOut, tc.msg) {
			t.Errorf("%v: exit %d %q", tc.args, code, errOut)
		}
		if tc.code == 0 && (len(d.ran) != 1 || d.ran[0] != "compose up -d") {
			t.Errorf("%v: ran %v (up -d only, nothing stopped)", tc.args, d.ran)
		}
		if tc.code != 0 && len(d.ran) != 0 {
			t.Errorf("%v: refused but ran %v", tc.args, d.ran)
		}
	}
	// Removing a profile needs a restart
	os.WriteFile(filepath.Join(dir, ".env"), []byte(strings.Replace(sampleEnv, "COMPOSE_PROFILES=node,api", "COMPOSE_PROFILES=node,api,proxy", 1)), 0o600)
	if code, _, errOut := sbd(t, dir, &fakeDocker{ps: runningPS}, "start", "--without", "proxy"); code != 1 || !strings.Contains(errOut, "to remove proxy, sbd restart") {
		t.Errorf("remove: exit %d %q", code, errOut)
	}
}

// sbd migrate renames the stacks-core pin's older name, and doesn't then add the new name as a
// commented-out setting (owner, 2026-12-22)
func TestMigrateRenamesTheOldCorePin(t *testing.T) {
	sample := "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api\n## Versions\nSTACKS_CORE_VERSION=4.1.0\n"
	dir := project(t, "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api\nSTACKS_BLOCKCHAIN_VERSION=4.0.7\n")
	os.WriteFile(filepath.Join(dir, "sample.env"), []byte(sample), 0o644)
	_, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "migrate")
	if !strings.Contains(out, "edit .env: rename STACKS_BLOCKCHAIN_VERSION to STACKS_CORE_VERSION\n") || strings.Contains(out, "append to .env") {
		t.Errorf("plan:\n%s", out)
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{}, "migrate"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".env")); string(b) != "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api\nSTACKS_CORE_VERSION=4.0.7\n" {
		t.Errorf(".env:\n%s", b)
	}
}

// Rename keeps the value as written (quotes, inline comments) and its place; it never shadows a value
// already set under the new name
func TestEnvRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("A=1\nOLD=\"4.0.7\" # pinned\nB=2\n"), 0o600)
	e, _ := LoadEnv(path)
	if !e.Rename("OLD", "NEW") {
		t.Fatal("nothing renamed")
	}
	e.Save(false)
	if b, _ := os.ReadFile(path); string(b) != "A=1\nNEW=\"4.0.7\" # pinned\nB=2\n" {
		t.Errorf("got:\n%s", b)
	}
	os.WriteFile(path, []byte("OLD=1\nNEW=2\n"), 0o600)
	e, _ = LoadEnv(path)
	if e.Rename("OLD", "NEW") {
		t.Error("renamed although NEW is set")
	}
}

// sbd start and restart don't downgrade a running service whose pin was set back by hand
func TestStartRefusesAPinDowngrade(t *testing.T) {
	dir := project(t, sampleEnv+"STACKS_CORE_VERSION=4.1.0\n")
	ps := `{"Service":"stacks-blockchain","Name":"stacks-blockchain","State":"running","Image":"ghcr.io/stacks-network/stacks-core:4.1.1"}`
	for _, cmd := range []string{"start", "restart"} {
		d := &fakeDocker{ps: ps}
		code, _, errOut := sbd(t, dir, d, cmd)
		if code != 2 || !strings.Contains(errOut, "stacks-core: .env pins 4.1.0, older than the running 4.1.1") ||
			!strings.Contains(errOut, "sbd env set STACKS_CORE_VERSION=4.1.1") || len(d.ran) != 0 {
			t.Errorf("%s: exit %d %q, ran %v", cmd, code, errOut, d.ran)
		}
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{ps: ps}, "start", "--allow-downgrade"); code != 0 {
		t.Errorf("allowed: exit %d %q", code, errOut)
	}
}

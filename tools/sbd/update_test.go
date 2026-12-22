package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const signerRunningPS = `{"Service":"stacks-blockchain","Name":"stacks-blockchain","State":"running"}
{"Service":"stacks-blockchain-api","Name":"stacks-blockchain-api","State":"running"}
{"Service":"stacks-signer","Name":"stacks-signer","State":"running"}`

func TestUpdatePlan(t *testing.T) {
	dir := project(t, sampleEnv+"STACKS_CORE_VERSION=4.0.7\nSTACKS_SIGNER_VERSION=4.0.5\nSTACKS_BLOCKCHAIN_API_VERSION=9.10.0\n")
	code, out, errOut := sbd(t, dir, &fakeDocker{}, "plan", "update", "api")
	want := "# stacks-core holds its tip while the API restarts (a database migration can take minutes), then catches up\n" +
		"docker compose pull stacks-blockchain-api\ndocker compose run --rm config\n" +
		"docker compose up -d --no-deps --force-recreate stacks-blockchain-api\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d %s\ngot:\n%s\nwant:\n%s", code, errOut, out, want)
	}
	// --version pins first; the same version is no edit
	_, out, _ = sbd(t, dir, &fakeDocker{}, "plan", "update", "signer", "--version", "4.0.6")
	if !strings.HasPrefix(out, "edit .env: STACKS_SIGNER_VERSION=4.0.6\n") || !strings.Contains(out, "--force-recreate stacks-signer") {
		t.Errorf("signer --version:\n%s", out)
	}
	// The compose service name works the same as the short name
	if _, byService, _ := sbd(t, dir, &fakeDocker{}, "plan", "update", "stacks-blockchain-api"); byService != want {
		t.Errorf("by service name:\n%s", byService)
	}
	if _, out, _ = sbd(t, dir, &fakeDocker{}, "plan", "update", "--version", "9.10.0", "api"); strings.Contains(out, "edit .env") {
		t.Errorf("an unchanged pin is no edit:\n%s", out)
	}
	for _, tc := range []struct {
		args []string
		msg  string
	}{
		{[]string{"update"}, "usage: sbd update <proxy|stacks-blockchain|stacks-blockchain-api|stacks-signer>"},
		{[]string{"update", "postgres"}, "sbd db upgrade"},
		{[]string{"update", "grafana"}, "unknown service"},
		{[]string{"update", "api", "--version", "9.10;rm"}, "isn't an image tag"},
		{[]string{"update", "signer", "--version", "4.0.8"}, "update stacks-core first"},
		{[]string{"update", "stacks-signer", "--version", "4.0.8"}, "update stacks-core first"},
	} {
		code, _, errOut := sbd(t, dir, &fakeDocker{}, append([]string{"plan"}, tc.args...)...)
		if code != 2 || !strings.Contains(errOut, tc.msg) {
			t.Errorf("%v: exit %d, %q", tc.args, code, errOut)
		}
	}
}

func TestUpdateNeedsTheServiceRunning(t *testing.T) {
	dir := project(t, sampleEnv)
	d := &fakeDocker{ps: runningPS} // the node only
	code, _, errOut := sbd(t, dir, d, "update", "signer")
	if code != 1 || !strings.Contains(errOut, "stacks-signer isn't running") || len(d.ran) != 0 {
		t.Errorf("exit %d %q, ran %v", code, errOut, d.ran)
	}
	d = &fakeDocker{ps: signerRunningPS}
	if code, _, errOut := sbd(t, dir, d, "update", "signer"); code != 0 || len(d.ran) != 4 || d.ran[2] != "compose run --rm --no-deps signer-config-check" ||
		d.ran[3] != "compose up -d --no-deps --force-recreate stacks-signer" {
		t.Errorf("exit %d %q, ran %v", code, errOut, d.ran)
	}
}

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{{"4.0.8", "4.0.7", true}, {"4.0.7", "4.0.7", false}, {"4.0.10", "4.0.9", true}, {"4.0.6", "4.0.7", false}, {"4.1", "4.0.9", true}, {"v4.0.8", "4.0.7", true}} {
		if got := newer(tc.a, tc.b); got != tc.want {
			t.Errorf("newer(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
}

// sbd update --all takes sample.env's versions (owner, 2026-11-23)
func TestUpdateAll(t *testing.T) {
	sample := sampleEnv + "STACKS_CORE_VERSION=4.0.7\nSTACKS_SIGNER_VERSION=4.0.7\nSTACKS_BLOCKCHAIN_API_VERSION=9.10.0\nPOSTGRES_VERSION=18\n# CADDY_VERSION=2.11.9-alpine\n"
	dir := project(t, "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api\nSTACKS_CORE_VERSION=4.0.1\nSTACKS_SIGNER_VERSION=4.0.1\n"+
		"STACKS_BLOCKCHAIN_API_VERSION=9.11.0\nPOSTGRES_VERSION=17\n")
	os.WriteFile(filepath.Join(dir, "sample.env"), []byte(sample), 0o644)
	code, out, errOut := sbd(t, dir, &fakeDocker{}, "plan", "update", "--all")
	want := "# STACKS_CORE_VERSION 4.0.1 -> 4.0.7\nedit .env: STACKS_CORE_VERSION=4.0.7\n" +
		"# STACKS_SIGNER_VERSION 4.0.1 -> 4.0.7\nedit .env: STACKS_SIGNER_VERSION=4.0.7\n" +
		"# keeping STACKS_BLOCKCHAIN_API_VERSION=9.11.0, newer than sample.env's 9.10.0\n" +
		"# stacks-core stops (up to STACKS_SHUTDOWN_TIMEOUT); on start, it and the API migrate their data\n" +
		"docker compose pull --ignore-buildable\n"
	if code != 0 || !strings.HasPrefix(out, want) || !strings.HasSuffix(out, "docker compose up -d\n") || strings.Contains(out, "POSTGRES") {
		t.Fatalf("exit %d %s\n%s", code, errOut, out)
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{}, "update", "--all"); code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if _, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "update", "--all"); !strings.Contains(out, "nothing to update") || strings.Contains(out, "docker") {
		t.Errorf("second run:\n%s", out)
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{}, "plan", "update", "--all", "api"); code != 2 || !strings.Contains(errOut, "usage: sbd update --all") {
		t.Errorf("--all with a service: exit %d %q", code, errOut)
	}
}

// An older .env names the stacks-core pin STACKS_BLOCKCHAIN_VERSION (owner, 2026-12-22): it's still read,
// and setting the version renames that line in place, keeping one assignment
func TestUpdateRenamesTheOldCorePin(t *testing.T) {
	old := "NETWORK=mainnet\nCOMPOSE_PROFILES=node,api\n# the pin\nSTACKS_BLOCKCHAIN_VERSION=4.0.7\nSTACKS_SIGNER_VERSION=4.0.7\n"
	dir := project(t, old)
	// The signer check reads the old name
	if code, _, errOut := sbd(t, dir, &fakeDocker{}, "plan", "update", "signer", "--version", "4.1.0"); code != 2 || !strings.Contains(errOut, "newer than stacks-core (4.0.7)") {
		t.Errorf("signer past the old-named pin: exit %d %q", code, errOut)
	}
	_, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "update", "node", "--version", "4.1.0")
	if !strings.HasPrefix(out, "edit .env: rename STACKS_BLOCKCHAIN_VERSION to STACKS_CORE_VERSION\nedit .env: STACKS_CORE_VERSION=4.1.0\n") {
		t.Fatalf("plan:\n%s", out)
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{ps: runningPS}, "update", "node", "--version", "4.1.0"); code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".env"))
	// The signer isn't running, so its pin follows too
	want := strings.Replace(strings.Replace(old, "STACKS_BLOCKCHAIN_VERSION=4.0.7", "STACKS_CORE_VERSION=4.1.0", 1), "STACKS_SIGNER_VERSION=4.0.7", "STACKS_SIGNER_VERSION=4.1.0", 1)
	if string(b) != want {
		t.Errorf(".env:\n%s\nwant:\n%s", b, want)
	}
	// The same version under the old name is no edit
	dir = project(t, old)
	if _, out, _ := sbd(t, dir, &fakeDocker{}, "plan", "update", "node", "--version", "4.0.7"); strings.Contains(out, "edit .env") {
		t.Errorf("same version:\n%s", out)
	}
}

// Several services in one plan restart together, stacks-core first, after their config checks
// (owner, 2026-12-22: an update of everything means one stacks-core restart)
func TestUpdateSeveral(t *testing.T) {
	dir := project(t, sampleEnv+"STACKS_CORE_VERSION=4.1.0\nSTACKS_SIGNER_VERSION=4.1.0\nSTACKS_BLOCKCHAIN_API_VERSION=9.10.2\n")
	code, out, errOut := sbd(t, dir, &fakeDocker{}, "plan", "update", "api=9.11.0", "signer=4.1.1", "node=4.1.1")
	want := "edit .env: STACKS_CORE_VERSION=4.1.1\nedit .env: STACKS_SIGNER_VERSION=4.1.1\nedit .env: STACKS_BLOCKCHAIN_API_VERSION=9.11.0\n" +
		"# stacks-core stops (up to STACKS_SHUTDOWN_TIMEOUT) and restarts; the API and signer wait for it\n" +
		"# the signer misses signatures while it restarts\n" +
		"# stacks-core holds its tip while the API restarts (a database migration can take minutes), then catches up\n" +
		"docker compose pull stacks-blockchain stacks-signer stacks-blockchain-api\ndocker compose run --rm config\n" +
		"# if a config check fails, nothing is replaced (the previous .env is in .env.save)\n" +
		"docker compose run --rm --no-deps config-check\ndocker compose run --rm --no-deps signer-config-check\n" +
		"docker compose up -d --no-deps --force-recreate stacks-blockchain stacks-signer stacks-blockchain-api\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d %s\ngot:\n%s\nwant:\n%s", code, errOut, out, want)
	}
	// The signer may follow stacks-core in the same plan, not pass it
	for _, args := range [][]string{{"signer=4.1.1"}, {"node=4.1.1", "signer=4.1.2"}} {
		if code, _, errOut := sbd(t, dir, &fakeDocker{}, append([]string{"plan", "update"}, args...)...); code != 2 || !strings.Contains(errOut, "newer than stacks-core") {
			t.Errorf("%v: exit %d %q", args, code, errOut)
		}
	}
	for _, args := range [][]string{{"node", "node=4.1.1"}, {"node=4.1.1", "api", "--version", "1"}, {"node=x y"}} {
		if code, _, _ := sbd(t, dir, &fakeDocker{}, append([]string{"plan", "update"}, args...)...); code != 2 {
			t.Errorf("%v: exit %d, want a usage error", args, code)
		}
	}
	// Each must be running
	d := &fakeDocker{ps: runningPS}
	if code, _, errOut := sbd(t, dir, d, "update", "node=4.1.1", "signer=4.1.1"); code != 1 || !strings.Contains(errOut, "stacks-signer isn't running") || len(d.ran) != 0 {
		t.Errorf("exit %d %q, ran %v", code, errOut, d.ran)
	}
}

// A release that rejects the config stops the update before anything is replaced
func TestUpdateStopsOnAFailedConfigCheck(t *testing.T) {
	dir := project(t, sampleEnv+"STACKS_CORE_VERSION=4.1.0\n")
	d := &fakeDocker{ps: runningPS, failOn: "config-check"}
	code, _, _ := sbd(t, dir, d, "update", "node=4.1.1")
	if code == 0 || slices.ContainsFunc(d.ran, func(r string) bool { return strings.Contains(r, "up -d") }) {
		t.Errorf("exit %d, ran %v", code, d.ran)
	}
}

// A signer that isn't running gets its pin moved with stacks-core's, so it starts in step later (owner,
// 2026-12-22); a running one is left alone unless named
func TestUpdateMovesAStoppedSignersPin(t *testing.T) {
	env := sampleEnv + "STACKS_CORE_VERSION=4.1.0\nSTACKS_SIGNER_VERSION=4.1.0\n"
	dir := project(t, env)
	_, out, _ := sbd(t, dir, &fakeDocker{ps: runningPS}, "plan", "update", "node=4.1.1")
	if !strings.Contains(out, "edit .env: STACKS_CORE_VERSION=4.1.1\n# the signer's pin follows stacks-core (it isn't running: nothing restarts)\nedit .env: STACKS_SIGNER_VERSION=4.1.1\n") ||
		strings.Contains(out, "stacks-signer\n") || strings.Contains(out, "signer-config-check") {
		t.Errorf("signer stopped:\n%s", out)
	}
	if _, out, _ := sbd(t, dir, &fakeDocker{ps: signerRunningPS}, "plan", "update", "node=4.1.1"); strings.Contains(out, "STACKS_SIGNER_VERSION") {
		t.Errorf("signer running, not named:\n%s", out)
	}
	if _, out, _ := sbd(t, dir, &fakeDocker{ps: runningPS}, "plan", "update", "api"); strings.Contains(out, "STACKS_SIGNER_VERSION") {
		t.Errorf("no stacks-core version:\n%s", out)
	}
}

// Going back a version is refused unless asked for: the newer one may have migrated the data
// (owner, 2026-12-22: 4.1.0 after 4.1.1 looped on "Parse error")
func TestUpdateRefusesADowngrade(t *testing.T) {
	dir := project(t, sampleEnv+"STACKS_CORE_VERSION=4.1.1\nSTACKS_BLOCKCHAIN_API_VERSION=9.10.2\n")
	ps := `{"Service":"stacks-blockchain","Name":"stacks-blockchain","State":"running","Image":"ghcr.io/stacks-network/stacks-core:4.1.1"}
{"Service":"stacks-blockchain-api","Name":"stacks-blockchain-api","State":"running","Image":"hirosystems/stacks-blockchain-api:9.10.2"}`
	d := &fakeDocker{ps: ps}
	code, _, errOut := sbd(t, dir, d, "update", "node=4.1.0")
	if code != 2 || !strings.Contains(errOut, "stacks-core 4.1.0 is older than 4.1.1") || !strings.Contains(errOut, "--allow-downgrade") ||
		slices.ContainsFunc(d.ran, func(r string) bool { return strings.Contains(r, "up -d") }) {
		t.Errorf("exit %d %q, ran %v", code, errOut, d.ran)
	}
	// The running version counts, not the pin: .env says 4.1.1 but 4.2.0 runs
	d = &fakeDocker{ps: strings.Replace(ps, "stacks-core:4.1.1", "stacks-core:4.2.0", 1)}
	if code, _, errOut := sbd(t, dir, d, "plan", "update", "node=4.1.1"); code != 2 || !strings.Contains(errOut, "older than 4.2.0") {
		t.Errorf("running newer than the pin: exit %d %q", code, errOut)
	}
	_, out, _ := sbd(t, dir, &fakeDocker{ps: ps}, "plan", "update", "node=4.1.0", "--allow-downgrade")
	if !strings.HasPrefix(out, "# downgrade: stacks-core 4.1.0 is older than 4.1.1:") || !strings.Contains(out, "STACKS_CORE_VERSION=4.1.0") {
		t.Errorf("allowed:\n%s", out)
	}
	// Same or newer: no warning
	if _, out, _ := sbd(t, dir, &fakeDocker{ps: ps}, "plan", "update", "node=4.1.2", "api"); strings.Contains(out, "downgrade") {
		t.Errorf("upgrade:\n%s", out)
	}
}

// sbd restart <service> recreates just that service, after re-rendering and checking the config
// (owner, 2026-12-22); without a service it's still the full restart
func TestRestartServices(t *testing.T) {
	dir := project(t, sampleEnv+"STACKS_CORE_VERSION=4.1.1\n")
	ps := `{"Service":"stacks-blockchain","Name":"stacks-blockchain","State":"running","Image":"ghcr.io/stacks-network/stacks-core:4.1.1"}
{"Service":"grafana","Name":"stacks-grafana","State":"running","Image":"grafana/grafana-oss:13.0.2"}`
	for _, args := range [][]string{{"node"}, {"stacks-blockchain"}} {
		_, out, _ := sbd(t, dir, &fakeDocker{ps: ps}, append([]string{"plan", "restart"}, args...)...)
		want := "# stacks-core stops (up to STACKS_SHUTDOWN_TIMEOUT) and restarts; the API and signer wait for it\n" +
			"docker compose run --rm config\n# if a config check fails, nothing is restarted\n" +
			"docker compose run --rm --no-deps config-check\ndocker compose up -d --no-deps --force-recreate stacks-blockchain\n"
		if out != want {
			t.Errorf("%v:\n%s\nwant:\n%s", args, out, want)
		}
	}
	if _, out, _ := sbd(t, dir, &fakeDocker{ps: ps}, "plan", "restart", "grafana"); out != "docker compose run --rm config\ndocker compose up -d --no-deps --force-recreate grafana\n" {
		t.Errorf("grafana:\n%s", out)
	}
	if code, _, errOut := sbd(t, dir, &fakeDocker{ps: ps}, "plan", "restart", "api"); code == 0 || !strings.Contains(errOut, "stacks-blockchain-api isn't running") {
		t.Errorf("not running: exit %d %q", code, errOut)
	}
	// A pin set back below what runs is refused here too
	dir = project(t, sampleEnv+"STACKS_CORE_VERSION=4.1.0\n")
	if code, _, errOut := sbd(t, dir, &fakeDocker{ps: ps}, "plan", "restart", "node"); code != 2 || !strings.Contains(errOut, ".env pins 4.1.0, older than the running 4.1.1") {
		t.Errorf("downgrade: exit %d %q", code, errOut)
	}
	if code, _, _ := sbd(t, dir, &fakeDocker{ps: ps}, "plan", "restart", "grafana"); code != 0 {
		t.Errorf("another service isn't held up by stacks-core's pin: exit %d", code)
	}
	// No service: the full restart, as before
	if _, out, _ := sbd(t, project(t, sampleEnv), &fakeDocker{}, "plan", "restart"); !strings.HasPrefix(out, "docker compose --profile '*' down") {
		t.Errorf("full restart:\n%s", out)
	}
}

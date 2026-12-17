package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// The real templates: tests fail if a sample stops rendering.
var repoConf = filepath.Join("..", "..", "conf")

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func baseEnv(network, profiles string) map[string]string {
	return map[string]string{
		"NETWORK": network, "COMPOSE_PROFILES": profiles,
		"BTC_HOST": "btc.example", "BTC_P2P_PORT": "8333",
		"TBTC_HOST": "tbtc.example", "TBTC_P2P_PORT": "18444",
		"AUTH_TOKEN": "tok", "NODE_METRICS_PORT": "9153", "STACKS_SIGNER_PORT": "30000", "SIGNER_METRICS_PORT": "9154",
		"SIGNER_PRIVATE_KEY": "aa", "TESTNET_SIGNER_PRIVATE_KEY": "bb",
	}
}

func renderNode(t *testing.T, kv map[string]string, overrides string) map[string]any {
	t.Helper()
	s, err := SettingsFromEnv(env(kv))
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := os.ReadFile(filepath.Join(repoConf, s.Network, "Config.toml.sample"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := RenderNode(tmpl, []byte(overrides), s, "Config.toml.sample")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(out), Marker) {
		t.Fatalf("rendered file must start with the marker")
	}
	m := map[string]any{}
	if err := toml.Unmarshal(out, &m); err != nil {
		t.Fatalf("rendered TOML doesn't parse: %v\n%s", err, out)
	}
	return m
}

func endpoints(m map[string]any) []string {
	var eps []string
	obs, _ := m["events_observer"].([]any)
	for _, o := range obs {
		eps = append(eps, o.(map[string]any)["endpoint"].(string))
	}
	return eps
}

func TestObserversFollowProfiles(t *testing.T) {
	for _, tc := range []struct {
		profiles string
		want     []string
		stacker  bool
	}{
		{"node,api", []string{"stacks-blockchain-api:3700"}, false},
		{"node,api,signer", []string{"stacks-blockchain-api:3700", "stacks-signer:30000"}, true},
		{" Node , API ", []string{"stacks-blockchain-api:3700"}, false},
		{"*", []string{"stacks-blockchain-api:3700", "stacks-signer:30000"}, true},
	} {
		for _, network := range []string{"mainnet", "testnet"} {
			m := renderNode(t, baseEnv(network, tc.profiles), "")
			if got := strings.Join(endpoints(m), ","); got != strings.Join(tc.want, ",") {
				t.Errorf("%s %q: observers %q, want %q", network, tc.profiles, got, tc.want)
			}
			if got := m["node"].(map[string]any)["stacker"]; got != tc.stacker {
				t.Errorf("%s %q: stacker=%v, want %v", network, tc.profiles, got, tc.stacker)
			}
		}
	}
}

func TestDeploymentKeys(t *testing.T) {
	m := renderNode(t, baseEnv("mainnet", "node,api"), "")
	burn := m["burnchain"].(map[string]any)
	if burn["peer_host"] != "btc.example" || burn["rpc_port"] != int64(8332) {
		t.Errorf("mainnet burnchain: %v", burn)
	}
	if m["connection_options"].(map[string]any)["auth_token"] != "tok" {
		t.Errorf("auth_token not set")
	}
	obs := m["events_observer"].([]any)[0].(map[string]any)
	if obs["timeout_ms"] != int64(60000) {
		t.Errorf("API observer timeout_ms = %v, want 60000", obs["timeout_ms"])
	}

	// testnet uses TBTC_* and keeps the template's network definition
	m = renderNode(t, baseEnv("testnet", "node,api"), "")
	burn = m["burnchain"].(map[string]any)
	if burn["peer_host"] != "tbtc.example" || burn["mode"] != "krypton" {
		t.Errorf("testnet burnchain: %v", burn)
	}
	if epochs, _ := burn["epochs"].([]any); len(epochs) == 0 {
		t.Errorf("testnet epochs lost")
	}
}

// A follower has no bitcoind RPC credentials; a miner sets them in the overrides (owner, 2026-11-29)
func TestFollowerWithoutRPCCredentials(t *testing.T) {
	kv := baseEnv("mainnet", "node,api")
	kv["BTC_RPC_USER"], kv["BTC_RPC_PASS"] = "u", "p" // no longer read
	burn := renderNode(t, kv, "")["burnchain"].(map[string]any)
	if _, ok := burn["username"]; ok {
		t.Errorf("username must not be rendered")
	}
	if _, ok := burn["password"]; ok {
		t.Errorf("password must not be rendered")
	}
	burn = renderNode(t, kv, "[burnchain]\nusername = 'miner'\npassword = 'secret'\n")["burnchain"].(map[string]any)
	if burn["username"] != "miner" || burn["password"] != "secret" {
		t.Errorf("overrides: %v", burn)
	}
}

func TestValuesAreEscaped(t *testing.T) {
	kv := baseEnv("mainnet", "node,api")
	kv["AUTH_TOKEN"] = `a"b'c\d` + "\nx"
	m := renderNode(t, kv, "")
	if got := m["connection_options"].(map[string]any)["auth_token"]; got != kv["AUTH_TOKEN"] {
		t.Errorf("auth_token round trip: %q", got)
	}
}

func TestOverrides(t *testing.T) {
	overrides := `
[node]
txindex = true
[burnchain]
peer_host = "my-btc"
[[events_observer]]
endpoint = "my-indexer:9999"
events_keys = ["*"]
`
	m := renderNode(t, baseEnv("mainnet", "node,api"), overrides)
	if m["node"].(map[string]any)["txindex"] != true {
		t.Errorf("override key not merged")
	}
	if m["node"].(map[string]any)["rpc_bind"] == nil {
		t.Errorf("template keys must survive a table merge")
	}
	if m["burnchain"].(map[string]any)["peer_host"] != "my-btc" {
		t.Errorf("override must win over .env")
	}
	if got := strings.Join(endpoints(m), ","); got != "stacks-blockchain-api:3700,my-indexer:9999" {
		t.Errorf("extra observers must be appended, got %q", got)
	}
}

func TestSigner(t *testing.T) {
	kv := baseEnv("testnet", "node,api,signer")
	s, _ := SettingsFromEnv(env(kv))
	tmpl, _ := os.ReadFile(filepath.Join(repoConf, "testnet", "Signer.toml.sample"))
	out, err := RenderSigner(tmpl, nil, s, "Signer.toml.sample")
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := toml.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["stacks_private_key"] != "bb" || m["auth_password"] != "tok" || m["node_host"] != "stacks-blockchain:20443" || m["network"] != "testnet" {
		t.Errorf("signer: %v", m)
	}

	kv["TESTNET_SIGNER_PRIVATE_KEY"] = ""
	s, _ = SettingsFromEnv(env(kv))
	if _, err := RenderSigner(tmpl, nil, s, ""); err == nil || !strings.Contains(err.Error(), "TESTNET_SIGNER_PRIVATE_KEY") {
		t.Errorf("missing key must fail naming the variable, got %v", err)
	}
}

// The node listens on the ports compose publishes and the API and signer call (found 2026-11-13: a
// changed STACKS_CORE_RPC_PORT left the node on 20443 and the API unable to reach it)
func TestNodePortsFollowEnv(t *testing.T) {
	kv := baseEnv("testnet", "node,api")
	node := renderNode(t, kv, "")["node"].(map[string]any)
	if node["rpc_bind"] != "0.0.0.0:20443" || node["p2p_bind"] != "0.0.0.0:20444" {
		t.Errorf("defaults: %v %v", node["rpc_bind"], node["p2p_bind"])
	}
	kv["STACKS_CORE_RPC_PORT"], kv["STACKS_CORE_P2P_PORT"] = "21443", "21444"
	node = renderNode(t, kv, "")["node"].(map[string]any)
	if node["rpc_bind"] != "0.0.0.0:21443" || node["p2p_bind"] != "0.0.0.0:21444" {
		t.Errorf("changed ports: %v %v", node["rpc_bind"], node["p2p_bind"])
	}
	kv["STACKS_CORE_P2P_PORT"] = "2o444"
	if _, err := SettingsFromEnv(env(kv)); err == nil {
		t.Error("a bad P2P port is accepted")
	}
}

func TestP2PAddress(t *testing.T) {
	kv := baseEnv("mainnet", "node,api")
	// Behind NAT, the default: the template's value (none) stays
	if _, ok := renderNode(t, kv, "")["node"].(map[string]any)["p2p_address"]; ok {
		t.Errorf("p2p_address set without STACKS_P2P_ADDRESS")
	}
	for _, a := range []string{"203.0.113.7:20444", "node.example.com:30444", "[2001:db8::7]:20444"} {
		kv["STACKS_P2P_ADDRESS"] = " " + a + " "
		if got := renderNode(t, kv, "")["node"].(map[string]any)["p2p_address"]; got != a {
			t.Errorf("%s rendered as %v", a, got)
		}
	}
	for _, bad := range []string{"<your public IP>:20444", "my node:20444", "203.0.113.7", "http://203.0.113.7:20444", "0.0.0.0:20444", "[::]:20444", ":20444", "203.0.113.7:0", "203.0.113.7:70000"} {
		kv["STACKS_P2P_ADDRESS"] = bad
		if _, err := SettingsFromEnv(env(kv)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSettingsErrors(t *testing.T) {
	for name, kv := range map[string]map[string]string{
		"no .env":         {},
		"node only":       {"NETWORK": "mainnet", "COMPOSE_PROFILES": "node"},
		"api only":        {"NETWORK": "mainnet", "COMPOSE_PROFILES": "api,monitoring"},
		"no profiles":     {"NETWORK": "mainnet"},
		"mocknet":         {"NETWORK": "mocknet"},
		"bad port":        {"NETWORK": "mainnet", "BTC_P2P_PORT": "83a2"},
		"bad timeout":     {"NETWORK": "mainnet", "API_OBSERVER_TIMEOUT_MS": "1m"},
		"negative metric": {"NETWORK": "mainnet", "NODE_METRICS_PORT": "-1"},
	} {
		if _, err := SettingsFromEnv(env(kv)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := SettingsFromEnv(env(map[string]string{})); !strings.Contains(err.Error(), "cp sample.env .env") {
		t.Errorf("missing NETWORK must tell the user to create .env, got %v", err)
	}
}

func TestRunMovesLegacyFileOnce(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "mainnet")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmpl, _ := os.ReadFile(filepath.Join(repoConf, "mainnet", "Config.toml.sample"))
	os.WriteFile(filepath.Join(dir, "Config.toml.sample"), tmpl, 0o644)
	os.WriteFile(filepath.Join(dir, "Config.toml"), []byte("# my hand edits\n"), 0o644)

	kv := baseEnv("mainnet", "node,api")
	for i := 0; i < 2; i++ {
		if err := run(root, env(kv)); err != nil {
			t.Fatal(err)
		}
	}
	legacy, err := os.ReadFile(filepath.Join(dir, "Config.toml.legacy"))
	if err != nil || string(legacy) != "# my hand edits\n" {
		t.Fatalf("hand-edited file must be kept as Config.toml.legacy: %v %q", err, legacy)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "Config.toml.legacy*"))
	if len(matches) != 1 {
		t.Errorf("a rendered file must not be moved aside again: %v", matches)
	}
	if _, err := os.Stat(filepath.Join(dir, "Signer.toml")); err == nil {
		t.Errorf("Signer.toml must not be written without the signer profile")
	}
}

func TestRunSignerFileMode(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "mainnet")
	os.MkdirAll(dir, 0o755)
	for _, f := range []string{"Config.toml.sample", "Signer.toml.sample"} {
		b, _ := os.ReadFile(filepath.Join(repoConf, "mainnet", f))
		os.WriteFile(filepath.Join(dir, f), b, 0o644)
	}
	if err := run(root, env(baseEnv("mainnet", "node,api,signer"))); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "Signer.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("Signer.toml holds the private key: mode %v, want 0600", fi.Mode().Perm())
	}
}

// Metrics listen on every interface in the container, even without NODE_METRICS_PORT: the upstream
// samples (4.1.0) bind 127.0.0.1, which Prometheus can't reach
func TestMetricsBind(t *testing.T) {
	kv := baseEnv("mainnet", "node,api")
	delete(kv, "NODE_METRICS_PORT")
	if got := renderNode(t, kv, "")["node"].(map[string]any)["prometheus_bind"]; got != "0.0.0.0:9153" {
		t.Errorf("default: %v", got)
	}
	kv["NODE_METRICS_PORT"] = "19153"
	if got := renderNode(t, kv, "")["node"].(map[string]any)["prometheus_bind"]; got != "0.0.0.0:19153" {
		t.Errorf("set: %v", got)
	}
}

// The signer's metrics endpoint is always set: its healthcheck, Prometheus and sbd ui read it
// (SIGNER_METRICS_PORT left sample.env, owner 2026-12-14)
func TestSignerMetricsDefault(t *testing.T) {
	kv := baseEnv("testnet", "node,api,signer")
	delete(kv, "SIGNER_METRICS_PORT")
	s, err := SettingsFromEnv(env(kv))
	if err != nil {
		t.Fatal(err)
	}
	out, err := RenderSigner([]byte(""), nil, s, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `metrics_endpoint = '0.0.0.0:9154'`) && !strings.Contains(string(out), `metrics_endpoint = "0.0.0.0:9154"`) {
		t.Errorf("metrics_endpoint missing:\n%s", out)
	}
}

// Rendering the same content again leaves the file (and its time) alone
func TestWriteAtomicUnchanged(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "Config.toml")
	if err := writeAtomic(dest, []byte("a = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	os.Chtimes(dest, old, old)
	if err := writeAtomic(dest, []byte("a = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dest); !fi.ModTime().Equal(old) {
		t.Errorf("unchanged content was rewritten: %v", fi.ModTime())
	}
	if err := writeAtomic(dest, []byte("a = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dest); fi.ModTime().Equal(old) {
		t.Error("changed content was not written")
	}
}

// The proxy's directory isn't in the repo: the job creates it, nested dirs included
func TestMkdirLikeCreates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "conf", "proxy")
	if err := mkdirLike(dir); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || !sameOwner(dir, filepath.Dir(dir)) {
		t.Fatalf("%v %v", fi, err)
	}
}

// Command config renders conf/<network>/Config.toml (and Signer.toml when the signer profile is
// enabled) from the network template (*.sample), the .env values and the user's *.overrides.toml.
// It runs as the one-shot `config` service on every `docker compose up`.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

func main() {
	// `config template ...` builds conf/<network>/Config.toml.sample (tools/sync-upstream-conf.sh)
	if len(os.Args) > 1 && os.Args[1] == "template" {
		if err := runTemplate(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "config: %v\n", err)
			os.Exit(1)
		}
		return
	}
	confRoot := flag.String("conf", "/conf", "directory holding conf/<network>/")
	flag.Parse()
	// `config suggest` writes Config.overrides.toml.suggested from a legacy Config.toml; with --apply
	// (sbd migrate) it writes Config.overrides.toml itself when there is none yet
	if flag.Arg(0) == "suggest" {
		apply := slices.Contains(flag.Args()[1:], "--apply")
		if err := runSuggest(*confRoot, os.Getenv, apply); err != nil {
			fmt.Fprintf(os.Stderr, "config: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*confRoot, os.Getenv); err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}
}

func run(confRoot string, getenv func(string) string) error {
	s, err := SettingsFromEnv(getenv)
	if err != nil {
		return err
	}
	dir := filepath.Join(confRoot, s.Network)
	profiles := make([]string, 0, len(s.Profiles))
	for p := range s.Profiles {
		profiles = append(profiles, p)
	}
	sort.Strings(profiles)
	fmt.Printf("config: network=%s profiles=%s\n", s.Network, strings.Join(profiles, ","))

	if err := renderFile(dir, "Config.toml", s, RenderNode); err != nil {
		return err
	}
	if s.Profiles["signer"] {
		if err := renderFile(dir, "Signer.toml", s, RenderSigner); err != nil {
			return err
		}
	}
	if s.Profiles["monitoring"] {
		if err := mkdirLike(filepath.Join(confRoot, "monitoring")); err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(confRoot, "monitoring", "prometheus.yml"), RenderPrometheus(s), 0o644); err != nil {
			return err
		}
		fmt.Println("config: wrote monitoring/prometheus.yml")
		if err := renderAlerting(confRoot, s); err != nil {
			return err
		}
	}
	if err := renderProxy(confRoot, s); err != nil {
		return err
	}
	for _, o := range s.Observers() {
		fmt.Printf("config: events_observer %s\n", o.(map[string]any)["endpoint"])
	}
	return nil
}

// renderProxy writes conf/proxy/Caddyfile for the proxy profile and removes it otherwise. The nginx
// proxy's conf/nginx/proxy.conf (before 2026-11-13) is removed when it is one of ours.
func renderProxy(confRoot string, s Settings) error {
	if old := filepath.Join(confRoot, "nginx", "proxy.conf"); generated(old) {
		if err := os.Remove(old); err != nil {
			return err
		}
	}
	dest := filepath.Join(confRoot, "proxy", "Caddyfile")
	if !s.Profiles["proxy"] {
		if err := os.Remove(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := mkdirLike(filepath.Dir(dest)); err != nil {
		return err
	}
	if err := writeAtomic(dest, RenderProxy(s), 0o644); err != nil {
		return err
	}
	mode := "HTTP"
	switch {
	case s.ProxyTLS && s.ProxyDomain != "":
		mode = "HTTPS for " + s.ProxyDomain + " (Let's Encrypt)"
	case s.ProxyTLS:
		mode = "HTTPS (self-signed)"
	}
	fmt.Printf("config: wrote proxy/Caddyfile: %s\n", mode)
	return nil
}

// renderAlerting writes Grafana's alerting provisioning file with MONITORING_ALERTS=1 and removes it
// otherwise, so turning alerts off takes effect on the next start.
func renderAlerting(confRoot string, s Settings) error {
	dir := filepath.Join(confRoot, "monitoring", "grafana", "provisioning", "alerting")
	dest := filepath.Join(dir, "stacks.json")
	if !s.Alerts {
		if err := os.Remove(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	rules, err := os.ReadFile(filepath.Join(confRoot, "monitoring", "rules", "stacks.yml"))
	if err != nil {
		return fmt.Errorf("reading the alert rules: %w", err)
	}
	out, err := RenderGrafanaAlerting(rules, s)
	if err != nil {
		return err
	}
	if err := mkdirLike(dir); err != nil {
		return err
	}
	if err := writeAtomic(dest, out, 0o644); err != nil {
		return err
	}
	fmt.Println("config: wrote monitoring/grafana/provisioning/alerting/stacks.json (Grafana alerting on)")
	return nil
}

type renderer func(tmpl, overrides []byte, s Settings, source string) ([]byte, error)

func renderFile(dir, name string, s Settings, render renderer) error {
	base := strings.TrimSuffix(name, ".toml")
	tmplPath := filepath.Join(dir, name+".sample")
	tmpl, err := os.ReadFile(tmplPath)
	if err != nil {
		return fmt.Errorf("reading template: %w", err)
	}
	overridesName := base + ".overrides.toml"
	overrides, err := os.ReadFile(filepath.Join(dir, overridesName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	source := name + ".sample"
	if len(overrides) > 0 {
		source += " + " + overridesName
	}
	out, err := render(tmpl, overrides, s, source)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	dest := filepath.Join(dir, name)
	if err := moveLegacy(dest, overridesName); err != nil {
		return err
	}
	// Signer.toml holds the private key
	mode := os.FileMode(0o644)
	if name == "Signer.toml" {
		mode = 0o600
	}
	if err := writeAtomic(dest, out, mode); err != nil {
		return err
	}
	fmt.Printf("config: wrote %s\n", filepath.Join(s.Network, name))
	return nil
}

// generated reports whether path exists and was written by this job.
func generated(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && bytes.HasPrefix(b, []byte(Marker))
}

// moveLegacy moves a file that wasn't written by this job (a hand-edited or manage.sh-rendered
// Config.toml) to <name>.legacy once, so no edit is silently overwritten.
func moveLegacy(dest, overridesName string) error {
	b, err := os.ReadFile(dest)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if bytes.HasPrefix(b, []byte(Marker)) {
		return nil
	}
	legacy := dest + ".legacy"
	if _, err := os.Stat(legacy); err == nil {
		legacy = fmt.Sprintf("%s.legacy.%d", dest, time.Now().Unix())
	}
	if err := os.Rename(dest, legacy); err != nil {
		return err
	}
	fmt.Printf("config: moved the existing %s to %s. It is generated from now on;\n"+
		"config: copy any custom settings from it into %s\n",
		filepath.Base(dest), filepath.Base(legacy), overridesName)
	return nil
}

// writeAtomic writes via a temp file and rename, owned like the directory it lands in, so the
// files on the host belong to the repo owner rather than root.
func writeAtomic(dest string, data []byte, mode os.FileMode) error {
	// Unchanged content is left alone, so a file's time says when its content last changed: sbd ui
	// compares the rendered Config.toml's with stacks-core's start (owner, 2026-12-14)
	dir := filepath.Dir(dest)
	if old, err := os.ReadFile(dest); err == nil && bytes.Equal(old, data) {
		if fi, err := os.Stat(dest); err == nil && fi.Mode().Perm() == mode.Perm() && sameOwner(dest, dir) {
			return nil
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	if uid, gid, ok := owner(dir); ok {
		_ = os.Chown(tmp.Name(), uid, gid)
	}
	return os.Rename(tmp.Name(), dest)
}

// mkdirLike creates dir owned like its parent, as writeAtomic does for files: the job runs as root,
// and conf/proxy isn't in the repo, so it was left root's, Caddyfile included (fixed 2026-12-16). A dir
// left root's by an earlier run is handed back the same way.
func mkdirLike(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !sameOwner(dir, filepath.Dir(dir)) {
		if uid, gid, ok := owner(filepath.Dir(dir)); ok {
			_ = os.Chown(dir, uid, gid)
		}
	}
	return nil
}

func owner(path string) (int, int, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// sameOwner: a and b have the same owner, or it can't be told
func sameOwner(a, b string) bool {
	ua, ga, oka := owner(a)
	ub, gb, okb := owner(b)
	return !oka || !okb || (ua == ub && ga == gb)
}

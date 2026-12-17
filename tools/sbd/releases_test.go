package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The tags as git's smart HTTP lists them, with the noise stacks-core's repo has
const refsFixture = "001e# service=git-upload-pack\n0000" +
	"0155aaaa HEAD\x00multi_ack side-band-64k\n" +
	"003f1111 refs/heads/master\n" +
	"003f2222 refs/tags/4.0.7\n" +
	"003f3333 refs/tags/4.1.0\n" +
	"00423333 refs/tags/4.1.0^{}\n" +
	"003f4444 refs/tags/4.2.0-rc1\n" +
	"003f5555 refs/tags/v24.3.3.0-xenon\n" +
	"003f6666 refs/tags/signer-3.4.0.0.4.0\n" +
	"003f7777 refs/tags/v9.10.2\n" +
	"0000"

func TestLatestRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repo.git/info/refs" || r.URL.Query().Get("service") != "git-upload-pack" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, refsFixture)
	}))
	defer srv.Close()
	core := releaseSources["core"]
	core.repo = srv.URL + "/repo"
	if v, err := latestRelease(srv.Client(), core); err != nil || v != "4.1.0" {
		t.Errorf("core: %q %v (release candidates and other tag families are not releases)", v, err)
	}
	api := releaseSources["api"]
	api.repo = srv.URL + "/repo"
	if v, err := latestRelease(srv.Client(), api); err != nil || v != "9.10.2" {
		t.Errorf("api: %q %v", v, err)
	}
	// A page that isn't git's (a captive portal), with lines ending in refs/tags/: no release, no crash
	// (found by review, 2026-12-08)
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>see refs/tags/\n refs/tags/\x00\nrefs/tags/   \n</html>")
	}))
	defer portal.Close()
	core.repo = portal.URL + "/repo"
	if v, err := latestRelease(portal.Client(), core); err != nil || v != "" {
		t.Errorf("portal: %q %v", v, err)
	}
	core.repo = srv.URL + "/repo"
	// Unreachable: an error, which the dashboard ignores (versions stay uncoloured)
	srv.Close()
	if _, err := latestRelease(srv.Client(), core); err == nil {
		t.Error("a closed server must fail")
	}
}

func TestImageVersion(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/stacks-network/stacks-core:4.1.0": "4.1.0",
		"hirosystems/stacks-blockchain-api:9.10.2": "9.10.2",
		"postgres:17-alpine":                       "17",
		"caddy:2.11.9-alpine":                      "2.11.9",
		"localhost:5000/stacks-core":               "",
		"stacks-blockchain-docker-config:local":    "local",
		"ghcr.io/stacks-network/stacks-core":       "",
	} {
		if got := imageVersion(image); got != want {
			t.Errorf("%s: %q, want %q", image, got, want)
		}
	}
	if !newer("4.1.0", "4.0.7") || newer("4.0.10", "4.1.0") || !newer("9.10.2", "9.9.0") || newer("4.1.0", "4.1.0") {
		t.Error("newer")
	}
}

// The VERSION column: uncoloured until the latest releases are known, then green or yellow with ↑
func TestVersionColumn(t *testing.T) {
	m := uiFixture(t)
	m.w, m.h = 80, 30
	for i := range m.svcs {
		switch m.svcs[i].Service {
		case "stacks-blockchain":
			m.svcs[i].Image = "ghcr.io/stacks-network/stacks-core:4.1.0"
		case "stacks-blockchain-api":
			m.svcs[i].Image = "hirosystems/stacks-blockchain-api:9.10.0"
		case "postgres":
			m.svcs[i].Image = "postgres:17-alpine"
		}
	}
	out := ansi.Strip(m.render())
	if !strings.Contains(out, "SERVICE                VERSION STATE") || !strings.Contains(out, "stacks-blockchain      4.1.0   running") ||
		!strings.Contains(out, "postgres               17 ") || strings.Contains(out, "↑") || strings.Contains(out, "is out") {
		t.Errorf("not checked: plain versions, no ↑:\n%s", out)
	}
	m.latest = releasesMsg{"core": "4.1.0", "api": "9.10.2"}
	out = ansi.Strip(m.render())
	if !strings.Contains(out, "stacks-blockchain-api  9.10.0↑") ||
		!strings.Contains(out, "api 9.10.2 is out (running 9.10.0): sbd update api --version 9.10.2") ||
		strings.Contains(out, "4.1.0↑") {
		t.Errorf("checked: the API behind, the node current:\n%s", out)
	}
	for i, l := range strings.Split(m.render(), "\n") {
		if w := ansi.StringWidth(l); w != 80 {
			t.Errorf("line %d is %d wide: %q", i, w, ansi.Strip(l))
		}
	}
}

package main

import (
	"slices"
	"strings"
	"testing"
)

// updateFixture: stacks-core 4.1.0, the signer 4.1.0 and the API 9.10.2 running; sample.env as given.
func updateFixture(t *testing.T, sample string) *uiModel {
	m := uiFixture(t)
	m.c.Sample = mustParse(t, sample)
	for i := range m.svcs {
		switch m.svcs[i].Service {
		case "stacks-blockchain":
			m.svcs[i].Image = "ghcr.io/stacks-network/stacks-core:4.1.0"
		case "stacks-signer":
			m.svcs[i].Image, m.svcs[i].State = "ghcr.io/stacks-network/stacks-signer:4.1.0", "running"
		case "stacks-blockchain-api":
			m.svcs[i].Image = "hirosystems/stacks-blockchain-api:9.10.2"
		}
	}
	return m
}

const pins410 = "STACKS_CORE_VERSION=4.1.0\nSTACKS_SIGNER_VERSION=4.1.0\nSTACKS_BLOCKCHAIN_API_VERSION=9.10.2\n"

// u offers the newest of the repo's pin and the latest release; the signer goes with stacks-core; "all"
// comes first when there's more than one (owner, 2026-12-22)
func TestUpdateOffers(t *testing.T) {
	m := updateFixture(t, pins410)
	if o := m.updateOffers(); len(o) != 0 {
		t.Fatalf("current, no release check: %+v", o)
	}
	// A git pull brought a newer API pin
	m = updateFixture(t, "STACKS_CORE_VERSION=4.1.0\nSTACKS_SIGNER_VERSION=4.1.0\nSTACKS_BLOCKCHAIN_API_VERSION=9.11.0\n")
	o := m.updateOffers()
	if len(o) != 1 || !slices.Equal(o[0].args, []string{"api=9.11.0"}) || !strings.Contains(o[0].prompt, "the API 9.10.2 -> 9.11.0 (pinned in this repo)") {
		t.Fatalf("pin: %+v", o)
	}
	// A newer stacks-core release, and the API pin: all first, stacks-core with the signer
	m.latest = releasesMsg{"core": "4.1.1", "api": "9.10.2"}
	o = m.updateOffers()
	if len(o) != 3 || !slices.Equal(o[0].args, []string{"node=4.1.1", "signer=4.1.1", "api=9.11.0"}) ||
		!slices.Equal(o[1].args, []string{"node=4.1.1", "signer=4.1.1"}) || !slices.Equal(o[2].args, []string{"api=9.11.0"}) {
		t.Fatalf("all: %+v", o)
	}
	p := o[0].prompt
	for _, want := range []string{"stacks-core 4.1.0 -> 4.1.1 (the latest release; this repo pins 4.1.0)", "the signer 4.1.0 -> 4.1.1 (stacks-core's version)",
		"stacks-core stops", "can't be undone", "https://github.com/stacks-network/stacks-core/releases/tag/4.1.1",
		"https://github.com/hirosystems/stacks-blockchain-api/releases/tag/v9.11.0", "y/N"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "tested") {
		t.Errorf("the prompt vouches for nothing:\n%s", p)
	}
	// A signer behind stacks-core is offered on its own, up to stacks-core's version only
	m = updateFixture(t, pins410)
	for i := range m.svcs {
		if m.svcs[i].Service == "stacks-signer" {
			m.svcs[i].Image = "ghcr.io/stacks-network/stacks-signer:4.0.7"
		}
	}
	if o := m.updateOffers(); len(o) != 1 || !slices.Equal(o[0].args, []string{"signer=4.1.0"}) {
		t.Errorf("signer behind: %+v", o)
	}
}

// u, then a menu key, then y runs sbd update with the offer's arguments; anything else cancels
func TestUpdateKeys(t *testing.T) {
	m := updateFixture(t, pins410)
	m.key("u")
	if m.status != "nothing to update (SBD_UI_CHECK_RELEASES=1 also looks for new releases)" || m.confirm != "" {
		t.Errorf("nothing: %q %q", m.status, m.confirm)
	}
	m = updateFixture(t, "STACKS_CORE_VERSION=4.1.0\nSTACKS_SIGNER_VERSION=4.1.0\nSTACKS_BLOCKCHAIN_API_VERSION=9.11.0\n")
	m.latest = releasesMsg{"core": "4.1.1"}
	m.w, m.h = 100, 40
	if !strings.Contains(m.render(), "u update") {
		t.Error("the keys don't offer u")
	}
	m.key("u")
	if len(m.choosing) != 3 || !strings.Contains(chooserLine(m.choosing), "a) all: stacks-core 4.1.1, the signer 4.1.1, the API 9.11.0   1) stacks-core 4.1.1, the signer 4.1.1   2) the API 9.11.0   esc) cancel") {
		t.Fatalf("menu: %s", chooserLine(m.choosing))
	}
	m.key("2")
	if m.confirm != "u" || !slices.Equal(m.pending.args, []string{"api=9.11.0"}) {
		t.Fatalf("picked: %q %+v", m.confirm, m.pending)
	}
	if _, cmd := m.key("y"); cmd == nil {
		t.Error("y runs nothing")
	}
	m.key("u")
	m.key("x")
	if m.status != "cancelled" || m.confirm != "" || len(m.choosing) != 0 {
		t.Errorf("x in the menu: %q %q", m.status, m.confirm)
	}
	// The prompt wraps to the width instead of being cut off
	m.key("u")
	m.key("a")
	m.w = 60
	for _, l := range strings.Split(m.render(), "\n") {
		if strings.Contains(l, "releases/tag") && strings.HasSuffix(strings.TrimSpace(l), "…") {
			t.Errorf("cut off: %q", l)
		}
	}
}

// The signer not running: u's prompt says its pin follows stacks-core's
func TestUpdateOfferSignerPinFollows(t *testing.T) {
	m := updateFixture(t, pins410)
	for i := range m.svcs {
		if m.svcs[i].Service == "stacks-signer" {
			m.svcs[i].State = "exited"
		}
	}
	m.c.Env = mustParse(t, "NETWORK=mainnet\nSTACKS_CORE_VERSION=4.1.0\nSTACKS_SIGNER_VERSION=4.1.0\n")
	m.latest = releasesMsg{"core": "4.1.1"}
	o := m.updateOffers()
	if len(o) != 1 || !slices.Equal(o[0].args, []string{"node=4.1.1"}) || !strings.Contains(o[0].prompt, "The signer's pin follows stacks-core's version") {
		t.Errorf("%+v", o)
	}
}

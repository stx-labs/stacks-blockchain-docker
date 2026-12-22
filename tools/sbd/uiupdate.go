package main

import (
	"fmt"
	"slices"
	"strings"
)

// The dashboard's u key (owner, 2026-12-22): update a service from the dashboard to the newest of the
// version this repo pins (sample.env, after a git pull) and the latest release (SBD_UI_CHECK_RELEASES=1).
// The user picks what to update, since an API release sometimes has to go before stacks-core's (ahead of
// a hard fork); "all" does everything in one plan, so stacks-core restarts once. It runs sbd update.

// updateOffer is one choice: the sbd update arguments, a short label, and what the y/N prompt says.
type updateOffer struct {
	label  string
	args   []string
	prompt string
}

// upgrade is one service's way up: from the running version to the target, and where the target is from.
type upgrade struct {
	short, have, to, from string
}

// pinKey is the sample.env pin of a service that follows releases.
var pinKey = map[string]string{"stacks-blockchain": "STACKS_CORE_VERSION", "stacks-signer": "STACKS_SIGNER_VERSION",
	"stacks-blockchain-api": "STACKS_BLOCKCHAIN_API_VERSION"}

// target is the newest of the checkout's pin and the latest release, when it's newer than the running
// version. A pin equal to the release says so: it's what this repo has.
func (m *uiModel) target(s uiService) (upgrade, bool) {
	have := imageVersion(s.Image)
	if have == "" {
		return upgrade{}, false
	}
	pin := ""
	if m.c.Sample != nil {
		pin, _ = m.c.Sample.Get(pinKey[s.Service])
	}
	u := upgrade{short: shortName[s.Service], have: have}
	if pin != "" && newer(pin, have) {
		u.to, u.from = pin, "pinned in this repo"
	}
	if rel := m.latest[releaseOf[s.Service]]; rel != "" && newer(rel, have) && newer(rel, u.to) {
		u.to, u.from = rel, "the latest release"
		if pin != "" {
			u.from += "; this repo pins " + pin
		}
	}
	return u, u.to != ""
}

// updateOffers lists what u can update: stacks-core with its signer, the signer alone if it's behind
// stacks-core, the API; and all of them first when there's more than one.
func (m *uiModel) updateOffers() []updateOffer {
	running := map[string]uiService{}
	for _, s := range m.svcs {
		if s.State == "running" && pinKey[s.Service] != "" {
			running[s.Service] = s
		}
	}
	var groups [][]upgrade
	pinFollows := false // the signer isn't running: sbd update moves its pin with stacks-core's
	if core, ok := running["stacks-blockchain"]; ok {
		cu, coreUp := m.target(core)
		coreAfter := imageVersion(core.Image)
		if coreUp {
			coreAfter = cu.to
		}
		var g []upgrade
		if coreUp {
			g = append(g, cu)
		}
		// The signer follows stacks-core's version, and never passes it
		if sg, ok := running["stacks-signer"]; ok {
			if have := imageVersion(sg.Image); have != "" && newer(coreAfter, have) {
				g = append(g, upgrade{short: "signer", have: have, to: coreAfter, from: "stacks-core's version"})
			}
		} else {
			pinFollows = coreUp && pinValue(m.c, "STACKS_SIGNER_VERSION") != cu.to
		}
		if len(g) > 0 {
			groups = append(groups, g)
		}
	}
	if api, ok := running["stacks-blockchain-api"]; ok {
		if u, ok := m.target(api); ok {
			groups = append(groups, []upgrade{u})
		}
	}
	var offers []updateOffer
	for _, g := range groups {
		offers = append(offers, offerFor(g, pinFollows))
	}
	if len(offers) > 1 {
		offers = append([]updateOffer{offerFor(slices.Concat(groups...), pinFollows)}, offers...)
		offers[0].label = "all: " + offers[0].label
	}
	return offers
}

var componentName = map[string]string{"node": "stacks-core", "signer": "the signer", "api": "the API"}

func offerFor(g []upgrade, signerPinFollows bool) updateOffer {
	var o updateOffer
	var labels, lines []string
	restartsCore, restartsAPI := false, false
	for _, u := range g {
		o.args = append(o.args, u.short+"="+u.to)
		labels = append(labels, fmt.Sprintf("%s %s", componentName[u.short], u.to))
		lines = append(lines, fmt.Sprintf("%s %s -> %s (%s)", componentName[u.short], u.have, u.to, u.from))
		restartsCore = restartsCore || u.short == "node"
		restartsAPI = restartsAPI || u.short == "api"
	}
	o.label = strings.Join(labels, ", ")
	if restartsCore {
		lines = append(lines, "stacks-core stops (up to STACKS_SHUTDOWN_TIMEOUT) and restarts; the API and signer wait for it.")
		if signerPinFollows {
			lines = append(lines, "The signer's pin follows stacks-core's version (it isn't running: nothing restarts).")
		}
	}
	if restartsAPI {
		lines = append(lines, "The API restarts; a database migration on its first start can take a while and can't be undone.")
	}
	for _, u := range g {
		switch u.short {
		case "node":
			lines = append(lines, "Release notes: https://github.com/stacks-network/stacks-core/releases/tag/"+u.to)
		case "api":
			lines = append(lines, "Release notes: https://github.com/hirosystems/stacks-blockchain-api/releases/tag/v"+u.to)
		}
	}
	o.prompt = "Update " + o.label + "?\n" + strings.Join(lines, "\n") + "\ny/N"
	return o
}

// hasAll: the menu starts with "all", picked with a; the others are numbered from 1 either way.
func hasAll(offers []updateOffer) bool {
	return len(offers) > 0 && strings.HasPrefix(offers[0].label, "all: ")
}

// menuKey is the key that picks offer i.
func menuKey(offers []updateOffer, i int) string {
	switch {
	case !hasAll(offers):
		return fmt.Sprint(i + 1)
	case i == 0:
		return "a"
	}
	return fmt.Sprint(i)
}

// chooserLine is the u menu.
func chooserLine(offers []updateOffer) string {
	parts := []string{"Update which?"}
	for i, o := range offers {
		parts = append(parts, menuKey(offers, i)+") "+o.label)
	}
	return strings.Join(append(parts, "esc) cancel"), "   ")
}

// pickOffer maps a key in the u menu to an offer.
func pickOffer(offers []updateOffer, k string) (updateOffer, bool) {
	for i, o := range offers {
		if menuKey(offers, i) == k {
			return o, true
		}
	}
	return updateOffer{}, false
}

// wrapText breaks s into lines of at most w columns, at spaces.
func wrapText(s string, w int) []string {
	var out []string
	for _, para := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(para) {
			if line != "" && len(line)+1+len(word) > w {
				out = append(out, line)
				line = word
				continue
			}
			line = strings.TrimSpace(line + " " + word)
		}
		out = append(out, line)
	}
	return out
}

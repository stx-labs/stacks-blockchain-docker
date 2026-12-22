package main

import (
	"bufio"
	"net/http"
	"regexp"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// sbd ui shows each service's version, from its image tag, and with SBD_UI_CHECK_RELEASES=1 compares
// stacks-core's, the signer's and the API's with their latest releases (owner, 2026-12-04): yellow with ↑
// when one is newer. Opt-in, like SBD_UI_REFERENCE_API: the dashboard makes no outside calls otherwise.
// A check that fails (no internet, a firewall) changes nothing: the versions just show uncoloured.

const releasesKey = "SBD_UI_CHECK_RELEASES"

// releaseSource is where a component's releases are tagged, and what a release tag looks like.
type releaseSource struct {
	repo   string
	tag    *regexp.Regexp
	prefix string
}

var releaseSources = map[string]releaseSource{
	"core": {"https://github.com/stacks-network/stacks-core", regexp.MustCompile(`^[0-9]+(\.[0-9]+)+$`), ""},
	"api":  {"https://github.com/hirosystems/stacks-blockchain-api", regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`), "v"},
}

// releaseOf is the component whose releases a service follows; the signer is released with stacks-core.
var releaseOf = map[string]string{"stacks-blockchain": "core", "stacks-signer": "core", "stacks-blockchain-api": "api"}

// releaseName is what a service's releases are called in the dashboard's text.
var releaseName = map[string]string{"stacks-blockchain": "stacks-core", "stacks-signer": "stacks-signer", "stacks-blockchain-api": "the API"}

// shortName is the name sbd update also takes, short enough for a PROBLEMS line.
var shortName = map[string]string{"stacks-blockchain": "node", "stacks-signer": "signer", "stacks-blockchain-api": "api"}

type releasesMsg map[string]string

// checkReleases sends the latest releases now and then hourly. Over git's smart HTTP refs (no token,
// no API rate limit, no git on the host), the same tags tools/check-versions.sh reads.
func checkReleases(p *tea.Program, done <-chan struct{}) {
	client := &http.Client{Timeout: 10 * time.Second}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		latest := releasesMsg{}
		for name, src := range releaseSources {
			if v, err := latestRelease(client, src); err == nil && v != "" {
				latest[name] = v
			}
		}
		p.Send(latest)
		select {
		case <-done:
			return
		case <-t.C:
		}
	}
}

// latestRelease reads a repository's tags and returns the newest release, without the prefix.
func latestRelease(client *http.Client, src releaseSource) (string, error) {
	resp, err := client.Get(src.repo + ".git/info/refs?service=git-upload-pack")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil
	}
	best := ""
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		i := strings.Index(sc.Text(), "refs/tags/")
		if i < 0 {
			continue
		}
		// Nothing usable after refs/tags/ (a proxy's or captive portal's page): skip, don't crash the
		// dashboard (found by review, 2026-12-08)
		fields := strings.FieldsFunc(sc.Text()[i+len("refs/tags/"):], func(r rune) bool { return r <= ' ' })
		if len(fields) == 0 {
			continue
		}
		tag := strings.TrimSuffix(fields[0], "^{}")
		if !src.tag.MatchString(tag) {
			continue
		}
		if v := strings.TrimPrefix(tag, src.prefix); best == "" || newer(v, best) {
			best = v
		}
	}
	return best, sc.Err()
}

// imageVersion is an image's tag, without an -alpine suffix: "ghcr.io/x/stacks-core:4.1.0" -> "4.1.0".
func imageVersion(image string) string {
	i := strings.LastIndex(image, ":")
	if i < 0 || strings.Contains(image[i:], "/") {
		return ""
	}
	return strings.TrimSuffix(image[i+1:], "-alpine")
}

// newerRelease is the release newer than a service's version, or "" (unknown, not checked, current).
func (m *uiModel) newerRelease(s uiService) string {
	comp, ok := releaseOf[s.Service]
	if !ok {
		return ""
	}
	latest, have := m.latest[comp], imageVersion(s.Image)
	if latest == "" || have == "" || !newer(latest, have) {
		return ""
	}
	return latest
}

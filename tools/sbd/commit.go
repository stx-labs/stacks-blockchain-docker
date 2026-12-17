package main

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// sbd ui shows the commit the stack runs from (owner, 2026-12-10): not every change to the branch is a
// release, so the checkout's short hash says exactly which compose.yaml, templates and jobs are in use.
// It also warns when sbd was built from another commit than the checkout's, the usual state after a
// git pull without ./scripts/build-sbd.sh.

// repoCommit is the checkout's short HEAD, or "" without git or a repository (a tarball install).
func repoCommit(dir string) string {
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var hashRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// buildCommit is the commit in sbd's version as build-sbd.sh stamps it (git describe --tags --always):
// "v0.1.0-rc2-97-g51aac3f" or a bare "51aac3f", maybe with -dirty. "" for a release tag or "dev".
func buildCommit(v string) string {
	v = strings.TrimSuffix(v, "-dirty")
	if i := strings.LastIndex(v, "-g"); i >= 0 && hashRe.MatchString(v[i+2:]) {
		return v[i+2:]
	}
	if hashRe.MatchString(v) {
		return v
	}
	return ""
}

// sameCommit compares short hashes of possibly different lengths.
func sameCommit(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

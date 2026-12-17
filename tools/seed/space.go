package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// The seed checks the space it needs before it downloads anything (owner, 2026-12-03): without a
// check, a short disk failed the downloads after an hour of retries, or the restore after hours,
// filling the filesystem on the way.

// restoreRatio estimates a component's size on disk from its archive's: measured on mainnet (2026-11:
// 278 GiB of chainstate archive -> 740 GB, a 102 GiB dump -> 533 GB) and testnet, rounded up.
var restoreRatio = map[string]struct{ chain, dump float64 }{
	"mainnet": {2.8, 5.5},
	"testnet": {4.0, 9.5},
}

// spaceNeed is what one filesystem has to hold at the seed's peak: the downloads still to fetch and
// the restored data. Old data being replaced is already on disk, so it is in the free space already.
type spaceNeed struct {
	dir   string // one directory on the filesystem, for messages
	need  int64
	parts []string
}

// planSpace adds up, per filesystem, what the seed will write.
func planSpace(network string, chain, dump fileJob, devOf func(string) string) []*spaceNeed {
	r, ok := restoreRatio[network]
	if !ok {
		r = restoreRatio["mainnet"]
	}
	byFS := map[string]*spaceNeed{}
	var order []*spaceNeed
	add := func(dir string, n int64, what string) {
		if n <= 0 {
			return
		}
		key := devOf(dir)
		s := byFS[key]
		if s == nil {
			s = &spaceNeed{dir: dir}
			byFS[key] = s
			order = append(order, s)
		}
		s.need += n
		s.parts = append(s.parts, fmt.Sprintf("%s %s", what, human(n)))
	}
	for _, f := range []fileJob{chain, dump} {
		if !f.local {
			add(downloadDir, remaining(f.path, f.size), "download")
		}
	}
	add(chainDir, int64(float64(chain.size)*r.chain), "chainstate")
	add(pgDir, int64(float64(dump.size)*r.dump), "database")
	return order
}

// remaining is what is left to download of a file: its size less what is on disk (a resumed download
// may be a sparse file of the full size, so the allocated blocks count, not its length).
func remaining(path string, size int64) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return size
	}
	have := fi.Size()
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		have = min(have, st.Blocks*512)
	}
	return max(size-have, 0)
}

// deviceOf names the filesystem a path is on (its nearest existing ancestor's).
func deviceOf(path string) string {
	for p := path; ; {
		if fi, err := os.Stat(p); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				return fmt.Sprint(st.Dev)
			}
			return p
		}
		parent := p[:max(strings.LastIndex(p, "/"), 1)]
		if parent == p {
			return p
		}
		p = parent
	}
}

// checkSpace reports each filesystem's need against its free space. short: some filesystem has less
// free than the estimate; tight: less than the estimate plus 20%.
func checkSpace(needs []*spaceNeed, freeOf func(string) int64) (lines []string, short, tight bool) {
	for _, s := range needs {
		free := freeOf(s.dir)
		mark := "ok"
		switch {
		case free < s.need:
			mark, short = "NOT ENOUGH", true
		case free < s.need*6/5:
			mark, tight = "tight", true
		}
		lines = append(lines, fmt.Sprintf("needs about %s (%s) on the filesystem of %s, %s free: %s",
			human(s.need), strings.Join(s.parts, " + "), s.dir, human(free), mark))
	}
	return lines, short, tight
}

// noSpace: a full disk won't clear up on a retry.
func noSpace(err error) bool { return errors.Is(err, syscall.ENOSPC) }

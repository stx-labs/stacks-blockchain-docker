package main

import (
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// ANSI styles for sbd init and sbd doctor in a terminal (owner, 2026-11-29). Plain text otherwise:
// piped or redirected output, NO_COLOR (https://no-color.org) or TERM=dumb.
const (
	ansiBold, ansiDim, ansiReset             = "\x1b[1m", "\x1b[2m", "\x1b[0m"
	ansiRed, ansiGreen, ansiYellow, ansiCyan = "\x1b[31m", "\x1b[32m", "\x1b[33m", "\x1b[36m"
)

// colorOut reports whether w is the terminal's stdout and color is wanted there.
func colorOut(w io.Writer) bool {
	return w == io.Writer(os.Stdout) && term.IsTerminal(int(os.Stdout.Fd())) &&
		os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// paint wraps s in the codes when on is set.
func paint(on bool, s string, codes ...string) string {
	if !on || s == "" {
		return s
	}
	return strings.Join(codes, "") + s + ansiReset
}

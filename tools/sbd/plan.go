package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A Plan is what a command does, as steps a user could perform by hand: .env edits and `docker
// compose` commands. `sbd plan <cmd>` / `--dry-run` prints it, and running the
// command executes exactly these steps.
type Plan []Step

type Step struct {
	CreateEnv bool     `json:"create_env,omitempty"` // cp sample.env .env
	SetKey    string   `json:"set_key,omitempty"`    // edit .env: KEY=VALUE
	SetValue  string   `json:"set_value,omitempty"`  //
	RenameKey string   `json:"rename_key,omitempty"` // edit .env: rename RenameKey to RenameTo, keeping the value
	RenameTo  string   `json:"rename_to,omitempty"`  //
	Docker    []string `json:"docker,omitempty"`     // docker <args>
	Stdout    string   `json:"stdout,omitempty"`     // redirect docker's stdout to this file (relative to the project)
	Gzip      bool     `json:"gzip,omitempty"`       // gzip the redirected output
	List      string   `json:"list,omitempty"`       // list this directory's files and sizes (ls -lh)
	AppendEnv []string `json:"append_env,omitempty"` // append these lines to .env (commented-out settings)
	Note      string   `json:"note,omitempty"`       // information for the user; changes nothing
}

func compose(args ...string) Step { return Step{Docker: append([]string{"compose"}, args...)} }

// String renders a step as the shell command (or edit) a user would type.
func (s Step) String() string {
	switch {
	case s.Note != "":
		return "# " + s.Note
	case s.CreateEnv:
		return "cp sample.env .env"
	case s.SetKey != "":
		return fmt.Sprintf("edit .env: %s=%s", s.SetKey, shown(s.SetKey, s.SetValue))
	case s.RenameKey != "":
		return fmt.Sprintf("edit .env: rename %s to %s", s.RenameKey, s.RenameTo)
	case s.List != "":
		return "ls -lh " + shellQuote(s.List)
	case len(s.AppendEnv) > 0:
		var keys []string
		for _, l := range s.AppendEnv {
			if m := commentedKeyRe.FindStringSubmatch(l); m != nil {
				keys = append(keys, m[1])
			}
		}
		return fmt.Sprintf("append to .env, commented out (from sample.env): %s", strings.Join(keys, " "))
	}
	parts := []string{"docker"}
	for _, a := range s.Docker {
		parts = append(parts, shellQuote(a))
	}
	if s.Stdout != "" && s.Gzip {
		parts = append(parts, "|", "gzip", ">", shellQuote(s.Stdout))
	} else if s.Stdout != "" {
		parts = append(parts, ">", shellQuote(s.Stdout))
	}
	return strings.Join(parts, " ")
}

// secretKey matches settings whose values must not be printed (passwords, private keys, tokens).
var secretKey = regexp.MustCompile(`(?i)(PASS|PRIVATE_KEY|TOKEN|SECRET)`)

// shown is the value as printed: secrets are replaced, so plans and edits can be shared or logged.
func shown(key, value string) string {
	if value != "" && secretKey.MatchString(key) {
		return "<hidden>"
	}
	return quote(value)
}

func shellQuote(a string) string {
	if a != "" && strings.IndexFunc(a, func(r rune) bool { return strings.ContainsRune(" *'\"$\\|&;<>(){}[]?!#~`", r) }) < 0 {
		return a
	}
	return `'` + strings.ReplaceAll(a, `'`, `'\''`) + `'`
}

func (p Plan) Print(w io.Writer, asJSON bool) error {
	if asJSON {
		steps := p
		if steps == nil {
			steps = Plan{}
		}
		masked := make(Plan, len(steps))
		for i, st := range steps {
			if st.SetKey != "" && secretKey.MatchString(st.SetKey) && st.SetValue != "" {
				st.SetValue = "<hidden>"
			}
			masked[i] = st
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"steps": masked})
	}
	for _, s := range p {
		fmt.Fprintln(w, s.String())
	}
	return nil
}

// Execute runs the steps in order and stops at the first failure. It returns the exit code of a
// failed docker command (or 1 for any other failure).
func (p Plan) Execute(dir string, d Docker) (int, error) {
	backedUp := false
	for _, s := range p {
		switch {
		case s.Note != "":
			fmt.Fprintln(os.Stderr, "sbd:", s.Note)
		case s.CreateEnv:
			b, err := os.ReadFile(filepath.Join(dir, "sample.env"))
			if err != nil {
				return 1, err
			}
			if err := os.WriteFile(filepath.Join(dir, ".env"), b, 0o600); err != nil {
				return 1, err
			}
			fmt.Fprintln(os.Stderr, "sbd: created .env from sample.env")
		case s.SetKey != "":
			env, err := LoadEnv(filepath.Join(dir, ".env"))
			if err != nil {
				return 1, err
			}
			if env.Set(s.SetKey, s.SetValue) {
				if err := env.Save(!backedUp); err != nil {
					return 1, err
				}
				note := ""
				if !backedUp {
					note = " (previous .env in .env.save)"
				}
				backedUp = true
				fmt.Fprintf(os.Stderr, "sbd: .env: %s=%s%s\n", s.SetKey, shown(s.SetKey, s.SetValue), note)
			}
		case s.RenameKey != "":
			env, err := LoadEnv(filepath.Join(dir, ".env"))
			if err != nil {
				return 1, err
			}
			if env.Rename(s.RenameKey, s.RenameTo) {
				if err := env.Save(!backedUp); err != nil {
					return 1, err
				}
				backedUp = true
				fmt.Fprintf(os.Stderr, "sbd: .env: renamed %s to %s\n", s.RenameKey, s.RenameTo)
			}
		case s.List != "":
			if err := listFiles(projectPath(dir, s.List)); err != nil {
				return 1, err
			}
		case len(s.AppendEnv) > 0:
			env, err := LoadEnv(filepath.Join(dir, ".env"))
			if err != nil {
				return 1, err
			}
			env.lines = append(env.lines, s.AppendEnv...)
			if err := env.Save(!backedUp); err != nil {
				return 1, err
			}
			backedUp = true
			fmt.Fprintln(os.Stderr, "sbd: .env: added the settings it didn't list yet, commented out (previous .env in .env.save)")
		default:
			code, err := runToOutput(dir, s, d)
			if err != nil {
				return max(code, 1), err
			}
			if code != 0 {
				return code, fmt.Errorf("`%s` exited %d", s, code)
			}
		}
	}
	return 0, nil
}

// runToOutput runs a docker step to stdout, or to its file (gzipped with Gzip). The file is closed
// before it returns, and a failed flush or close is an error (found by review, 2026-12-08: closing
// only when the whole plan ended listed the files before their data was written, and lost a full
// disk's error).
func runToOutput(dir string, s Step, d Docker) (int, error) {
	if s.Stdout == "" {
		return d.Run(s.Docker, os.Stdout)
	}
	path := projectPath(dir, s.Stdout)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 1, err
	}
	f, err := os.Create(path)
	if err != nil {
		return 1, err
	}
	var out io.Writer = f
	var zw *gzip.Writer
	if s.Gzip {
		zw = gzip.NewWriter(f)
		out = zw
	}
	code, runErr := d.Run(s.Docker, out)
	var closeErr error
	if zw != nil {
		closeErr = zw.Close()
	}
	if err := f.Close(); closeErr == nil {
		closeErr = err
	}
	if runErr != nil {
		return 1, runErr
	}
	if closeErr != nil {
		return 1, fmt.Errorf("writing %s: %w", s.Stdout, closeErr)
	}
	return code, nil
}

// projectPath resolves a plan's path: relative ones are in the project dir.
func projectPath(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

// listFiles prints each file in dir with its size, and the total.
func listFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			total += info.Size()
			fmt.Fprintf(os.Stderr, "sbd:   %-48s %s\n", e.Name(), bytesIEC(uint64(info.Size())))
		}
	}
	fmt.Fprintf(os.Stderr, "sbd: %d files, %s in %s\n", len(entries), bytesIEC(uint64(total)), dir)
	return nil
}

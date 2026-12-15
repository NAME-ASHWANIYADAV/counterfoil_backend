// Package proof runs the repository's drill, fault-count and metric tests
// with `go test -json` and turns their results into tables and the metrics
// document. The scenarios stay where they are tested; a test reports what
// it measured as a marker line (t.Logf of MarkerLine), and this package
// reads the markers back. Nothing here talks to an outside system.
package proof

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// Test outcomes.
const (
	StatusPass = "pass"
	StatusFail = "fail"
	StatusSkip = "skip"
)

// Result is one top-level test's outcome and everything it printed
// (its subtests' output included).
type Result struct {
	Package string
	Name    string
	Status  string
	Elapsed float64
	Output  []string
}

// Key names a test by package and name.
func Key(pkg, name string) string { return pkg + "." + name }

type event struct {
	Action  string
	Package string
	Test    string
	Output  string
	Elapsed float64
}

// ParseEvents reads a `go test -json` stream. Subtests fold into their
// top-level test: their output is kept, their outcome is not (the parent's
// own pass or fail already accounts for them). Lines that are not JSON
// (build output) are ignored.
func ParseEvents(r io.Reader) (map[string]*Result, error) {
	out := map[string]*Result{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev event
		if err := json.Unmarshal(line, &ev); err != nil || ev.Test == "" {
			continue
		}
		top, sub, _ := strings.Cut(ev.Test, "/")
		k := Key(ev.Package, top)
		res := out[k]
		if res == nil {
			res = &Result{Package: ev.Package, Name: top}
			out[k] = res
		}
		switch ev.Action {
		case "output":
			res.Output = append(res.Output, ev.Output)
		case "pass", "fail", "skip":
			if sub == "" {
				res.Status, res.Elapsed = ev.Action, ev.Elapsed
			}
		}
	}
	return out, sc.Err()
}

// MarkerLine formats a marker a test logs: the prefix, then key=value
// pairs in key order, values path-escaped so they carry no spaces.
func MarkerLine(prefix string, kv map[string]string) string {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(prefix)
	for _, k := range keys {
		b.WriteString(" " + k + "=" + url.PathEscape(kv[k]))
	}
	return b.String()
}

// Markers returns the key=value maps of every output line carrying the
// marker prefix as a word of its own.
func Markers(output []string, prefix string) []map[string]string {
	var out []map[string]string
	for _, line := range output {
		i := strings.Index(line, prefix+" ")
		if i < 0 {
			continue
		}
		m := map[string]string{}
		for _, f := range strings.Fields(line[i+len(prefix):]) {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				continue
			}
			if u, err := url.PathUnescape(v); err == nil {
				v = u
			}
			m[k] = v
		}
		out = append(out, m)
	}
	return out
}

// childEnv is the environment for the test run: no Counterfoil or model
// variables (so no test can reach a real system or a model with a key
// that .env happened to hold) and no inherited GOFLAGS.
func childEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		ku := strings.ToUpper(k)
		if strings.HasPrefix(ku, "CFOIL_") || strings.HasPrefix(ku, "ANTHROPIC_") || ku == "GOFLAGS" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// RunGoTest runs `go test -json -v -count=1 -run pattern pkgs...` in dir
// and returns the parsed results. Failing tests are results, not an
// error; a run that produced no test at all (a build failure) is an error
// carrying the tail of what go printed.
func RunGoTest(ctx context.Context, dir, pattern string, pkgs ...string) (map[string]*Result, error) {
	args := append([]string{"test", "-json", "-v", "-count=1", "-run", pattern}, pkgs...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = childEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	res, err := ParseEvents(bytes.NewReader(stdout.Bytes()))
	if err != nil {
		return nil, err
	}
	if len(res) == 0 {
		tail := stderr.String() + stdout.String()
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return nil, fmt.Errorf("go test ran no test (%v): %s", runErr, strings.TrimSpace(tail))
	}
	return res, nil
}

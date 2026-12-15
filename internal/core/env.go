package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LoadDotEnv reads KEY=VALUE lines from path into the process environment.
// A variable that is already set in the environment is never overwritten —
// the file fills gaps, it does not replace configuration. Values are never
// logged or printed anywhere. A missing file is not an error: the product
// runs whole without one.
func LoadDotEnv(path string) (loaded int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		// Strip one pair of surrounding quotes, if present.
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		if k == "" || v == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); exists {
			continue
		}
		if os.Setenv(k, v) == nil {
			loaded++
		}
	}
	return loaded
}

// SetDotEnv sets one KEY=VALUE line in the env file at path: it replaces
// the key's existing line, or appends one, and keeps every other line as
// it was. The file is written with mode 0600 through a temporary file and
// a rename. The value is never printed or logged; an error names the path
// only.
func SetDotEnv(path, key, value string) error {
	if key == "" || strings.ContainsAny(key, "= \t\r\n") || strings.ContainsAny(value, "\r\n") {
		return errors.New("env: a key or value that cannot be one line")
	}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("env: read %s", path)
	}
	var out []string
	done := false
	for _, line := range strings.Split(strings.TrimRight(string(b), "\r\n"), "\n") {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimSuffix(line, "\r")), "export "))
		if k, _, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == key && !strings.HasPrefix(t, "#") {
			if !done {
				out = append(out, key+"="+value)
				done = true
			}
			continue
		}
		if line != "" || len(out) > 0 {
			out = append(out, strings.TrimSuffix(line, "\r"))
		}
	}
	if !done {
		out = append(out, key+"="+value)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".env-*")
	if err != nil {
		return fmt.Errorf("env: write beside %s", path)
	}
	defer os.Remove(tmp.Name())
	_ = tmp.Chmod(0o600)
	if _, err := tmp.WriteString(strings.Join(out, "\n") + "\n"); err != nil {
		tmp.Close()
		return fmt.Errorf("env: write %s", path)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("env: write %s", path)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("env: replace %s", path)
	}
	return nil
}

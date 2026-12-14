package kernel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/darwinbox"
	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/adapters/mynd_payroll"
	"counterfoil/internal/adapters/standin"
)

// integrationsDir is where bindings.json and contracts/ live. By default it
// sits beside the extensions directory.
func integrationsDir(cfg Config) string {
	if cfg.IntegrationsDir != "" {
		return cfg.IntegrationsDir
	}
	return filepath.Join(filepath.Dir(cfg.ExtDir), "integrations")
}

// buildRegistry loads the bindings and every contract, builds one adapter
// per contract and wraps each in a fault injector. The injectors are
// returned by adapter name.
func buildRegistry(cfg Config) (*adapters.Registry, map[string]*fault.Injector, error) {
	dir := integrationsDir(cfg)
	b, err := adapters.LoadBindings(filepath.Join(dir, "bindings.json"))
	if err != nil {
		return nil, nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "contracts", "*.json"))
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(paths)
	reg := adapters.NewRegistry(b)
	faults := map[string]*fault.Injector{}
	for _, p := range paths {
		c, err := adapters.LoadContract(p)
		if err != nil {
			return nil, nil, err
		}
		var ad adapters.Adapter
		switch c.Adapter {
		case "standin":
			ad = standin.New(cfg.MocksURL, c, &http.Client{Timeout: cfg.DispatchTimeout})
		case "esign_standin":
			// The e-signature stand-in in the mock server; documents are
			// read from the kernel's store by the hash HR Admin approved.
			docs := DocStore{Dir: filepath.Join(cfg.DataDir, "documents")}
			ad = esign.New(strings.TrimRight(cfg.MocksURL, "/")+"/esign/restapi", "standin-account", c,
				&http.Client{Timeout: cfg.DispatchTimeout}, docs.Get)
		case "mynd_payroll":
			// Stand-in mode only (D-10): MYND publishes no API, so the
			// adapter talks to the MYND-shaped stand-in in the mock server.
			if c.Mode != adapters.ModeStandin {
				return nil, nil, fmt.Errorf("contract %s: mynd_payroll runs in stand-in mode only", p)
			}
			ad = mynd_payroll.New(strings.TrimRight(cfg.MocksURL, "/")+"/mynd/v1", c, &http.Client{Timeout: cfg.DispatchTimeout})
		case "darwinbox_standin":
			// The Darwinbox stand-in the intake poller reads (HRISURL).
			ad = darwinbox.New(cfg.HRISURL, cfg.HRISKey, c, &http.Client{Timeout: cfg.DispatchTimeout})
		default:
			return nil, nil, fmt.Errorf("contract %s: no adapter implementation for %q", p, c.Adapter)
		}
		inj := fault.Wrap(ad)
		if err := reg.Register(inj); err != nil {
			return nil, nil, err
		}
		faults[inj.Name()] = inj
	}
	return reg, faults, nil
}

// BindingResolver loads the bindings and contracts in dir and returns a
// function that reports whether an action resolves to a bound contract. It
// sends nothing anywhere; `cfoil check` uses it.
func BindingResolver(dir string) (func(action string) error, error) {
	reg, _, err := buildRegistry(Config{IntegrationsDir: dir})
	if err != nil {
		return nil, err
	}
	if err := reg.Validate(); err != nil {
		return nil, err
	}
	return registryResolver(reg), nil
}

func registryResolver(reg *adapters.Registry) func(string) error {
	return func(action string) error {
		_, _, err := reg.Resolve(action)
		return err
	}
}

// Adapters returns the registry effects are dispatched through.
func (a *App) Adapters() *adapters.Registry { return a.adapters }

// Fault returns the fault injector wrapping the named adapter. A registry
// supplied through Config.Registry has none.
func (a *App) Fault(name string) (*fault.Injector, bool) {
	f, ok := a.faults[name]
	return f, ok
}

// opCtx bounds one adapter call. Adapters may retry internally (the
// stand-in reads back up to three times), so allow several timeouts.
func (a *App) opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 4*a.cfg.DispatchTimeout)
}

// refusalReason turns a CheckArgs error into a sentence for people.
func refusalReason(err error, adapter string) string {
	var fe *adapters.FieldError
	if errors.As(err, &fe) {
		noun, verb := "field", "is"
		if len(fe.Refused) > 1 {
			noun, verb = "fields", "are"
		}
		return fmt.Sprintf("%s %s %s outside the %s contract", noun, strings.Join(fe.Refused, ", "), verb, adapter)
	}
	return err.Error()
}

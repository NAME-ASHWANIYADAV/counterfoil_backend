package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"counterfoil/internal/hris"
	"counterfoil/internal/kernel"
	"counterfoil/internal/seed"
)

// seedEntraMain creates test accounts in the test tenant through the
// entra adapter: everyone on notice in the HRIS workbook and a few active
// associates (O3). A dry run unless -apply; a dummy domain only; finds
// before it creates. It prints associate IDs only.
func seedEntraMain(args []string) error {
	fs := flag.NewFlagSet("seed-entra", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "create the accounts (default: dry run, nothing is written)")
	active := fs.Int("active", 3, "how many active associates to add besides everyone on notice")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := os.Getenv("CFOIL_HRIS_XLSX")
	if fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	if path == "" {
		return fmt.Errorf("usage: cfoil seed-entra [-apply] [-active N] <xlsx> (or set CFOIL_HRIS_XLSX)")
	}
	domain := os.Getenv("CFOIL_ENTRA_DOMAIN")
	if !seed.DummyDomain(domain) {
		return fmt.Errorf("seed-entra: CFOIL_ENTRA_DOMAIN=%q is not a dummy domain (.example, .test, .invalid, .localhost or name.onmicrosoft.com); nothing was done", domain)
	}
	assocs, _, err := hris.LoadWorkbook(path)
	if err != nil {
		return err
	}
	root := repoRoot()
	cfg := defaultCfg(root, filepath.Join(root, "data"))
	ad, err := kernel.BuildRealAdapter(cfg, "entra")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	all := make([]hris.Associate, 0, len(assocs))
	for _, a := range assocs {
		all = append(all, a)
	}
	people := seed.Pick(all, *active)
	lines, err := seed.Run(ctx, ad, people, domain, *apply)
	if err != nil {
		return err
	}
	mode := "dry run (nothing written; -apply to create)"
	if *apply {
		mode = "applied"
	}
	fmt.Printf("seed-entra: %d associates, domain %s, %s\n", len(people), domain, mode)
	for _, l := range lines {
		fmt.Println("  " + l.String())
	}
	return nil
}

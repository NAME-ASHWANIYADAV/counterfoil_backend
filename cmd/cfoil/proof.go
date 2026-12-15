package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"counterfoil/internal/proof"
)

// drillsMain runs every drill (the A–G, I and canary tests) with go test
// on the stand-ins and httptest doubles, and prints the table: case,
// journey, result, evidence and what the drill proves. Nothing reaches an
// outside system: the run drops CFOIL_* and model keys from its
// environment.
func drillsMain(args []string) error {
	fs := flag.NewFlagSet("drills", flag.ContinueOnError)
	md := fs.String("md", "", "also write the table as markdown to this file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	fmt.Fprintln(os.Stderr, "cfoil drills: running the drill tests (go test -json, stand-ins and httptest doubles only)...")
	rep, err := proof.RunDrills(ctx, repoRoot())
	if err != nil {
		return err
	}
	fmt.Print(rep.Text())
	if *md != "" {
		if err := os.WriteFile(*md, []byte(rep.Markdown()), 0o644); err != nil {
			return err
		}
	}
	if rep.Passed() < rep.Total() {
		return fmt.Errorf("%d of %d drilled cases did not pass", rep.Total()-rep.Passed(), rep.Total())
	}
	return nil
}

// faultsMain runs the fault-injection counts (TestFaultCounts in every
// adapter package) and prints them with their method.
func faultsMain(args []string) error {
	fs := flag.NewFlagSet("faults", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	fmt.Fprintln(os.Stderr, "cfoil faults: running the fault-injection counts (stand-ins and httptest doubles only)...")
	rep, err := proof.RunFaults(ctx, repoRoot())
	if err != nil {
		return err
	}
	fmt.Print(rep.Text())
	return nil
}

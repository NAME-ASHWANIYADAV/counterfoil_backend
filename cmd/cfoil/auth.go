package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
	"counterfoil/internal/kernel"
)

// authMain signs the Microsoft 365 service user in once, with the device
// code flow and the delegated scopes Teams and the Admin sheet need, and
// writes the refresh token to the local .env only (git-ignored). The token
// is never printed or logged; the team copies it to Render's environment.
func authMain(args []string) error {
	if len(args) == 0 || args[0] != "m365" {
		return errors.New("usage: cfoil auth m365 [-env path/to/.env]")
	}
	fs := flag.NewFlagSet("auth m365", flag.ContinueOnError)
	envPath := fs.String("env", filepath.Join(repoRoot(), ".env"), "the local env file the refresh token is written to")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if filepath.Base(*envPath) != ".env" {
		return errors.New("auth m365: the token is written only to a file named .env (git-ignored)")
	}
	var missing []string
	for _, k := range []string{"CFOIL_ENTRA_TENANT_ID", "CFOIL_M365_CLIENT_ID"} {
		if strings.TrimSpace(os.Getenv(k)) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("auth m365 needs %s (see .env.example)", strings.Join(missing, ", "))
	}
	login := os.Getenv("CFOIL_ENTRA_LOGIN_URL")
	if login == "" {
		login = "https://login.microsoftonline.com"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
	defer cancel()
	rt, err := oauth.DeviceCodeFlow{
		LoginBase: login, Tenant: os.Getenv("CFOIL_ENTRA_TENANT_ID"), ClientID: os.Getenv("CFOIL_M365_CLIENT_ID"),
		Scope: kernel.M365Scopes(), Client: &http.Client{Timeout: 15 * time.Second},
		Show: func(msg string) { fmt.Println(msg) },
	}.Run(ctx)
	if err != nil {
		return err
	}
	if err := core.SetDotEnv(*envPath, "CFOIL_M365_REFRESH_TOKEN", rt); err != nil {
		return err
	}
	fmt.Printf("Signed in. CFOIL_M365_REFRESH_TOKEN was written to %s (the value is not shown).\n", *envPath)
	fmt.Println("Copy it to Render's environment from that file; never commit it.")
	return nil
}

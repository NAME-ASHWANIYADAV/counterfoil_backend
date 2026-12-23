// cfoil is Counterfoil's binary. One executable, several roles:
//
//	cfoil demo              start signer + stand-ins + the product (the judge's command)
//	cfoil serve             the product alone
//	cfoil signer            the separate signing process
//	cfoil mocks             the target stand-ins
//	cfoil check <dir>       the package admission check
//	cfoil verify -dir <d>   the offline audit verifier
//	cfoil hris-check <xlsx> data-quality summary of an HRIS workbook
//	cfoil auth m365         device code sign-in of the Microsoft 365 service user
//	cfoil drills            every drill on the stand-ins, as a table
//	cfoil faults            fault-injection duplicate counts per adapter
//	cfoil metrics           measured figures, each with its method -> docs/METRICS.md
//
// cmd/cfoil-signer, cmd/cfoil-mocks and cmd/verify-audit are thin wrappers
// over the same roles, for running them as visibly separate binaries.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"counterfoil/internal/audit"
	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/kernel"
	"counterfoil/internal/mocksrv"
	"counterfoil/internal/signersrv"
	"counterfoil/internal/webapp"
)

func main() {
	// Secrets and model configuration come from the environment; a .env
	// at the repo root fills what is not already set (and never
	// overwrites what is). Values are never printed. Child processes
	// spawned by `demo` inherit the result.
	core.LoadDotEnv(filepath.Join(repoRoot(), ".env"))
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = serveMain(args)
	case "demo":
		err = demoMain(args)
	case "signer":
		err = SignerMain(args)
	case "mocks":
		err = MocksMain(args)
	case "check":
		err = checkMain(args)
	case "verify":
		err = VerifyMain(args)
	case "hris-check":
		err = hrisCheckMain(args)
	case "personas":
		err = personasMain(args)
	case "auth":
		err = authMain(args)
	case "seed-entra":
		err = seedEntraMain(args)
	case "drills":
		err = drillsMain(args)
	case "faults":
		err = faultsMain(args)
	case "metrics":
		err = metricsMain(args)
	case "version":
		fmt.Println("counterfoil 0.1.0 (prototype)")
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cfoil:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  cfoil demo    [-reset]        one command: signer + stand-ins + product
  cfoil serve   [flags]         the product alone
  cfoil signer  [-listen :7071] the separate signing process
  cfoil mocks   [-listen :7072] the target stand-ins
  cfoil check   <package dir>   admission check for a service package
  cfoil verify  -dir export     offline audit verifier
  cfoil hris-check [xlsx]       HRIS workbook summary (default $CFOIL_HRIS_XLSX)
  cfoil personas [xlsx]         suggest rules/personas.json from the workbook (IDs only)
  cfoil auth m365 [-env .env]   sign the service user in (device code); refresh token to .env only
  cfoil seed-entra [-apply] [-active N] [xlsx]
                                test accounts for people on notice + N active (dry run unless -apply)
  cfoil drills  [-md file]      run every drill on the stand-ins and print the table
  cfoil faults                  fault-injection duplicate counts per adapter, with the method
  cfoil metrics [-o file]       drills + fault counts + metric scenarios -> docs/METRICS.md`)
}

func repoRoot() string {
	// The repo root holds extensions/, policy/, rules/. Walk up from the
	// working directory until they are found (so `go run ./cmd/cfoil`
	// works from the root and from subdirectories).
	dir, _ := os.Getwd()
	for i := 0; i < 5; i++ {
		if _, err := os.Stat(filepath.Join(dir, "extensions")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	d, _ := os.Getwd()
	return d
}

func defaultCfg(root, dataRoot string) kernel.Config {
	return kernel.Config{
		DataDir:         filepath.Join(dataRoot, "cfoil"),
		MocksURL:        "http://127.0.0.1:7072",
		SignerURL:       "http://127.0.0.1:7071",
		ExtDir:          filepath.Join(root, "extensions"),
		IntegrationsDir: filepath.Join(root, "integrations"),
		PolicyPath:      filepath.Join(root, "policy", "reserved.json"),
		RulesPath:       filepath.Join(root, "rules", "rulepack.json"),
		UsersPath:       filepath.Join(root, "rules", "users.json"),
		EmployeesPath:   filepath.Join(root, "rules", "employees.json"),
	}
}

func serveMain(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:7070", "listen address")
	dataRoot := fs.String("data", "", "data directory (default <repo>/data)")
	mocks := fs.String("mocks", "http://127.0.0.1:7072", "target stand-ins base URL")
	signer := fs.String("signer", "http://127.0.0.1:7071", "signer base URL")
	hrisURL := fs.String("hris", "http://127.0.0.1:7072/darwinbox", "HRIS API root (empty: no HRIS polling)")
	hrisPoll := fs.Duration("hris-poll", 5*time.Minute, "HRIS poll interval")
	_ = fs.Parse(args)
	today, err := core.DemoToday()
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	// Hosted platforms (Render, Railway, …) inject PORT and route external
	// traffic to it; honour it unless -listen was set explicitly.
	listenSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			listenSet = true
		}
	})
	if !listenSet {
		if p := os.Getenv("PORT"); p != "" {
			*listen = "0.0.0.0:" + p
		}
	}
	if h, _, err := net.SplitHostPort(*listen); err == nil &&
		h != "127.0.0.1" && h != "localhost" && h != "::1" && h != "" {
		log.Printf("serve: binding %s — publicly reachable. This demo signs in by persona, without passwords, over synthetic data by design; set CFOIL_SIGNER_TOKEN in any shared deployment.", *listen)
	}
	root := repoRoot()
	if *dataRoot == "" {
		*dataRoot = filepath.Join(root, "data")
	}
	cfg := defaultCfg(root, *dataRoot)
	cfg.MocksURL, cfg.SignerURL = *mocks, *signer
	cfg.HRISURL, cfg.HRISKey, cfg.HRISPollEvery = *hrisURL, hrisAPIKey(), *hrisPoll
	app, err := kernel.New(cfg)
	if err != nil {
		return err
	}
	app.Start()
	web, err := webapp.New(app)
	if err != nil {
		return err
	}
	fmt.Printf("cfoil serve: http://%s  (data %s, demo date %s)\n", *listen, cfg.DataDir, today.Format(time.DateOnly))
	startKeepalive()
	return http.ListenAndServe(*listen, web.Handler())
}

// startKeepalive pings the service's own public URL so a free-tier host
// (for example Render) never idles it to sleep. It is off unless
// CFOIL_KEEPALIVE_URL — or the RENDER_EXTERNAL_URL that Render injects —
// is set, so local runs are untouched. The ping must go through the
// host's public edge: idle detection counts proxied requests, so hitting
// localhost would not keep the instance awake.
func startKeepalive() {
	base := os.Getenv("CFOIL_KEEPALIVE_URL")
	if base == "" {
		base = os.Getenv("RENDER_EXTERNAL_URL")
	}
	if base == "" {
		return
	}
	url := strings.TrimRight(base, "/") + "/healthz"
	every := 60 * time.Second
	if s := os.Getenv("CFOIL_KEEPALIVE_SECONDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 20 {
			every = time.Duration(n) * time.Second
		}
	}
	log.Printf("keepalive: pinging %s every %s", url, every)
	go func() {
		client := &http.Client{Timeout: 10 * time.Second}
		fails, announced := 0, false
		for {
			time.Sleep(every)
			resp, err := client.Get(url)
			if err != nil {
				fails++
				if fails <= 3 || fails%30 == 0 {
					log.Printf("keepalive: ping failed (%d in a row): %v", fails, err)
				}
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if !announced {
				log.Printf("keepalive: first ping ok (%s)", resp.Status)
				announced = true
			}
			fails = 0
		}
	}()
}

func SignerMain(args []string) error {
	fs := flag.NewFlagSet("signer", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:7071", "listen address")
	dataRoot := fs.String("data", "", "data directory (default <repo>/data)")
	_ = fs.Parse(args)
	root := repoRoot()
	if *dataRoot == "" {
		*dataRoot = filepath.Join(root, "data")
	}
	s, err := signersrv.New(filepath.Join(*dataRoot, "signer"))
	if err != nil {
		return err
	}
	fmt.Printf("cfoil-signer: http://%s  (keys stay in this process)\n", *listen)
	return http.ListenAndServe(*listen, s.Handler())
}

func MocksMain(args []string) error {
	fs := flag.NewFlagSet("mocks", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:7072", "listen address")
	dataRoot := fs.String("data", "", "data directory (default <repo>/data)")
	_ = fs.Parse(args)
	root := repoRoot()
	if *dataRoot == "" {
		*dataRoot = filepath.Join(root, "data")
	}
	s, err := mocksrv.New(filepath.Join(*dataRoot, "mocks"), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		return err
	}
	connectStandin(s)
	mux := http.NewServeMux()
	// The Darwinbox stand-in, mounted ahead of the other stand-ins.
	assocs, quality := map[string]hris.Associate{}, []hris.Issue(nil)
	if path := os.Getenv("CFOIL_HRIS_XLSX"); path != "" {
		if assocs, quality, err = hris.LoadWorkbook(path); err != nil {
			return fmt.Errorf("CFOIL_HRIS_XLSX: %w", err)
		}
		fmt.Printf("cfoil-mocks: Darwinbox stand-in seeded with %d associates (%d data-quality issues)\n", len(assocs), len(quality))
		var accts []mocksrv.DirectoryAccount
		for _, as := range assocs {
			if as.Status == "Active" || as.Status == "Inactive" {
				accts = append(accts, mocksrv.DirectoryAccount{Email: as.WorkEmail, Name: as.Name, EmployeeID: as.ID, Enabled: as.Status == "Active"})
			}
		}
		if n := s.SeedDirectory(accts); n > 0 {
			fmt.Printf("cfoil-mocks: directory stand-in given %d mailboxes from the workbook\n", n)
		}
	} else {
		mux.HandleFunc("GET /darwinbox/_standin/quality", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":1,"data":[],"stand_in":true,"note":"no workbook configured"}`)
		})
		fmt.Println("cfoil-mocks: Darwinbox stand-in is empty (no workbook configured; set CFOIL_HRIS_XLSX)")
	}
	mux.Handle("/darwinbox/", hris.NewServer(hris.NewStore(assocs, nil), hrisAPIKey(), quality))
	mux.Handle("/", s.Handler())
	fmt.Printf("cfoil-mocks: http://%s  (the other teams' systems, stand-ins)\n", *listen)
	return http.ListenAndServe(*listen, mux)
}

// connectStandin points the e-signature stand-in's Connect webhooks at the
// product, signed with CFOIL_DOCUSIGN_CONNECT_HMAC. With no key it sends
// none (the product would refuse them all).
func connectStandin(s *mocksrv.Server) {
	key := os.Getenv("CFOIL_DOCUSIGN_CONNECT_HMAC")
	url := os.Getenv("CFOIL_ESIGN_CONNECT_URL")
	if url == "" {
		url = "http://127.0.0.1:7070/hooks/docusign"
	}
	if key == "" {
		fmt.Println("cfoil-mocks: e-signature stand-in sends no Connect webhooks (CFOIL_DOCUSIGN_CONNECT_HMAC is not set)")
		return
	}
	s.SetConnect(url, key)
	fmt.Printf("cfoil-mocks: e-signature stand-in sends Connect webhooks to %s\n", url)
}

// hrisAPIKey is the Darwinbox stand-in's API key. The default is a
// stand-in value only; it unlocks nothing real.
func hrisAPIKey() string {
	if k := os.Getenv("CFOIL_HRIS_API_KEY"); k != "" {
		return k
	}
	return "standin-key"
}

// hrisCheckMain summarises an HRIS workbook: counts and data-quality
// findings by column and problem. It prints IDs, never names or values.
func hrisCheckMain(args []string) error {
	path := os.Getenv("CFOIL_HRIS_XLSX")
	if len(args) > 0 {
		path = args[0]
	}
	if path == "" {
		return fmt.Errorf("usage: cfoil hris-check <xlsx> (or set CFOIL_HRIS_XLSX)")
	}
	today, err := core.DemoToday()
	if err != nil {
		return err
	}
	_, rows, err := hris.ReadSheet(path, hris.MasterSheet)
	if err != nil {
		return err
	}
	assocs, issues, err := hris.LoadWorkbook(path)
	if err != nil {
		return err
	}
	fmt.Printf("hris-check: %d rows, %d associates loaded\n", len(rows), len(assocs))

	byStatus := map[string]int{}
	missingDOB, leap := 0, 0
	for _, a := range assocs {
		byStatus[a.Status]++
		if a.DOB.Month() == time.February && a.DOB.Day() == 29 {
			leap++
		}
	}
	for _, is := range issues {
		if is.Column == hris.ColDOB && is.Problem == "missing" {
			missingDOB++
		}
	}
	fmt.Println("by status:")
	for _, k := range sortedKeys(byStatus) {
		fmt.Printf("  %-10s %d\n", k, byStatus[k])
	}
	fmt.Printf("missing date of birth: %d\n", missingDOB)
	fmt.Printf("born on 29 February:   %d\n", leap)

	groups := map[string]int{}
	for _, is := range issues {
		groups[is.Column+" | "+is.Problem]++
	}
	fmt.Printf("issues: %d\n", len(issues))
	for _, k := range sortedKeys(groups) {
		fmt.Printf("  %4d  %s\n", groups[k], k)
	}
	stale := hris.StaleReport(assocs, today)
	fmt.Printf("stale or contradictory as of %s: %d\n", today.Format(time.DateOnly), len(stale))
	for _, is := range stale {
		fmt.Printf("  %s  %s\n", is.AssociateID, is.Problem)
	}
	return nil
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func demoMain(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	reset := fs.Bool("reset", false, "wipe the data directory first (fresh demo)")
	_ = fs.Parse(args)
	root := repoRoot()
	dataRoot := filepath.Join(root, "data")
	if *reset {
		if err := os.RemoveAll(dataRoot); err != nil {
			return err
		}
		fmt.Println("demo: data wiped for a fresh run")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	port := "7070"
	if p := os.Getenv("PORT"); p != "" {
		port = p
	}
	// The demo's Connect HMAC key and reference key, used only when none
	// is set: random per data directory, kept in it (0600) so a restart
	// still finds the records it made, and shared with the stand-ins
	// through the environment. Every other command needs them from the
	// environment.
	keys, err := demoKeys(dataRoot)
	if err != nil {
		return err
	}
	for name, v := range keys {
		if os.Getenv(name) == "" {
			_ = os.Setenv(name, v)
		}
	}
	if os.Getenv("CFOIL_ESIGN_CONNECT_URL") == "" {
		_ = os.Setenv("CFOIL_ESIGN_CONNECT_URL", "http://127.0.0.1:"+port+"/hooks/docusign")
	}
	// The signer and the stand-ins run as genuinely separate processes.
	for _, role := range []string{"signer", "mocks"} {
		c := exec.Command(self, role)
		c.Dir = root
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		if err := c.Start(); err != nil {
			return fmt.Errorf("start %s: %w", role, err)
		}
		defer func(p *os.Process) { _ = p.Kill() }(c.Process)
	}
	for _, u := range []string{"http://127.0.0.1:7071/healthz", "http://127.0.0.1:7072/healthz"} {
		if err := waitUp(u, 6*time.Second); err != nil {
			return err
		}
	}
	fmt.Println("demo: signer and stand-ins are up")
	fmt.Printf("demo: product  http://localhost:%s   stand-ins  http://localhost:7072\n", port)
	return serveMain([]string{"-hris-poll", "30s"})
}

func waitUp(url string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("%s did not come up", url)
}

func checkMain(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: cfoil check <package dir>")
	}
	root := repoRoot()
	m, err := kernel.LoadManifest(args[0])
	if err != nil {
		return err
	}
	floor, err := kernel.LoadReserved(filepath.Join(root, "policy", "reserved.json"))
	if err != nil {
		return err
	}
	resolve, err := kernel.BindingResolver(filepath.Join(root, "integrations"))
	if err != nil {
		return err
	}
	res := kernel.CheckManifestWith(m, func(action string) (kernel.ReservedDef, bool) {
		for _, r := range floor {
			if r.Action == action && r.Action != "" {
				return r, true
			}
		}
		return kernel.ReservedDef{}, false
	}, resolve)
	fmt.Printf("cfoil check — package %q v%s (%d steps)\n", m.Name, m.Version, len(m.Steps))
	fmt.Println("stages: schema + lint + bindings (crash test, Cedar and SymCC stages: design, not built)")
	for _, f := range res.Findings {
		tag := "REFUSED"
		if f.Severity == "warning" {
			tag = "warn   "
		}
		fmt.Printf("  %s  [%s] %s: %s\n", tag, f.Rule, f.Where, f.Message)
	}
	if res.Errors > 0 {
		fmt.Printf("RESULT: REFUSED — %d error(s), %d warning(s). Not certifiable; nothing is loaded.\n", res.Errors, res.Warnings)
		os.Exit(1)
	}
	fmt.Printf("RESULT: PASS — 0 errors, %d warning(s). Certificate sha256:%s…\n", res.Warnings, core.Short(res.Cert))
	fmt.Println("        (inactive until two named people activate exactly this hash)")
	return nil
}

func VerifyMain(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	dir := fs.String("dir", "export", "bundle directory (receipts.jsonl + checkpoints.jsonl)")
	pub := fs.String("pub", "", "pin the signer public key (hex); overrides signer_pub.txt")
	_ = fs.Parse(args)
	checks, err := audit.Run(*dir, *pub)
	if err != nil {
		return err
	}
	pass := 0
	fmt.Printf("verify-audit — offline checks on %s (no network, no database)\n", *dir)
	for _, c := range checks {
		tag := "FAIL"
		if c.Pass {
			tag, pass = "pass", pass+1
		}
		fmt.Printf("  %2d %s  %s\n       %s\n", c.N, tag, c.Title, c.Detail)
	}
	fmt.Printf("RESULT: %d of %d checks pass\n", pass, len(checks))
	if pass != len(checks) {
		os.Exit(1)
	}
	return nil
}

// personasMain suggests rules/personas.json: a workbook row for each
// persona in rules/users.json, by associate ID only. It prints IDs, never
// names or other values.
func personasMain(args []string) error {
	path := os.Getenv("CFOIL_HRIS_XLSX")
	if len(args) > 0 {
		path = args[0]
	}
	if path == "" {
		return fmt.Errorf("usage: cfoil personas <xlsx> (or set CFOIL_HRIS_XLSX)")
	}
	assocs, _, err := hris.LoadWorkbook(path)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(repoRoot(), "rules", "users.json"))
	if err != nil {
		return err
	}
	var users []core.User
	if err := json.Unmarshal(b, &users); err != nil {
		return err
	}
	byRole := hris.SuggestPersonas(assocs)
	rows := map[string]string{}
	for _, u := range users {
		if id := byRole[u.Role]; id != "" {
			rows[u.ID] = id
			delete(byRole, u.Role)
		}
	}
	out, _ := json.MarshalIndent(map[string]any{
		"format": "counterfoil.personas/v1",
		"note":   "Each demo persona's row in the HRIS file, by associate ID only. The row is read at run time from CFOIL_HRIS_XLSX; no row data is kept here. Suggested by `cfoil personas`.",
		"rows":   rows,
	}, "", "  ")
	fmt.Println(string(out))
	return nil
}

// demoKeys returns the demo's random keys for this data directory,
// creating them on first use.
func demoKeys(dataRoot string) (map[string]string, error) {
	path := filepath.Join(dataRoot, "demo-keys.json")
	keys := map[string]string{}
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &keys) == nil &&
		keys["CFOIL_DOCUSIGN_CONNECT_HMAC"] != "" && keys["CFOIL_REF_HMAC_KEY"] != "" {
		return keys, nil
	}
	for _, name := range []string{"CFOIL_DOCUSIGN_CONNECT_HMAC", "CFOIL_REF_HMAC_KEY"} {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		keys[name] = hex.EncodeToString(b)
	}
	if err := os.MkdirAll(dataRoot, 0o700); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(keys)
	return keys, os.WriteFile(path, b, 0o600)
}

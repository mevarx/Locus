package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mevarx/locus/daemon/internal/autonomy"
	"github.com/mevarx/locus/daemon/internal/browser"
	"github.com/mevarx/locus/daemon/internal/desktop"
	"github.com/mevarx/locus/daemon/internal/ipc"
	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/tools"
	"github.com/mevarx/locus/daemon/internal/transport"
	"github.com/mevarx/locus/daemon/internal/tui"
	"github.com/mevarx/locus/daemon/internal/vault"
	"github.com/mevarx/locus/daemon/internal/webui"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "serve":
		err = cmdServe(args)
	case "tui":
		err = cmdTUI(args)
	case "doctor":
		err = cmdDoctor(args)
	case "pair":
		err = cmdPair(args)
	case "devices":
		err = cmdDevices(args)
	case "vault":
		err = cmdVault(args)
	case "auth":
		err = cmdAuth(args)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", sub)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "locus %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Println("Usage: locus <command> [flags]")
	fmt.Println("Commands: serve, tui, doctor, pair, devices, vault, auth")
}

func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "/var/lib/locus"
	}
	return filepath.Join(home, ".local", "share", "locus")
}

func defaultDBPath() string {
	return filepath.Join(defaultDataDir(), "locus.db")
}

func defaultVaultPath(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "vault.enc")
}

func defaultWorkspaceRoot() string {
	return filepath.Join(defaultDataDir(), "bots")
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func parseResolution(s string) (int, int) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(s)), "x")
	if len(parts) != 2 {
		return 1280, 720
	}
	var w, h int
	if _, err := fmt.Sscanf(parts[0], "%d", &w); err != nil || w < 320 {
		w = 1280
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &h); err != nil || h < 240 {
		h = 720
	}
	return w, h
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	vaultPath := fs.String("vault", "", "Encrypted vault path (defaults alongside --db)")
	sockFlag := fs.String("socket", "", "Unix domain socket path")
	wsRoot := fs.String("workspace-root", defaultWorkspaceRoot(), "Root directory for bot workspaces")
	llmMode := fs.String("llm", "", "LLM backend: openai or demo (defaults to openai if LLM_API_KEY is set, else demo)")
	model := fs.String("model", "gpt-4o-mini", "Default LLM model")
	mcpConfigPath := fs.String("mcp-config", "", "Optional JSON file listing MCP servers")
	ocURL := fs.String("openconnector-url", os.Getenv("OPEN_CONNECTOR_MCP_URL"), "Primary Open Connector MCP endpoint URL (e.g. https://api.openconnector.dev/mcp or http://localhost:3000/mcp)")
	ocAuthHeader := fs.String("openconnector-auth-header", os.Getenv("OPEN_CONNECTOR_AUTH_HEADER"), "Header name for Open Connector API key (default: x-api-key)")
	noOC := fs.Bool("no-openconnector", strings.TrimSpace(os.Getenv("LOCUS_DISABLE_OPENCONNECTOR")) == "1", "Disable primary Open Connector MCP gateway")
	enableNativeGmail := fs.Bool("enable-native-gmail", false, "Register direct native Gmail tools even when Open Connector primary MCP is configured")
	listenAddr := fs.String("listen", os.Getenv("LOCUS_LISTEN"), "Optional HTTP/WS listen address for /v1/ws (e.g. 127.0.0.1:8787)")
	notifyURL := fs.String("notify-url", os.Getenv("LOCUS_NOTIFY_URL"), "Optional UnifiedPush/ntfy zero-payload webhook URL")
	enableDesktop := fs.Bool("enable-desktop", strings.TrimSpace(os.Getenv("LOCUS_ENABLE_DESKTOP")) == "1", "Enable opt-in desktopd full-computer GUI worker (virtual Xvfb or attach)")
	desktopMode := fs.String("desktop-mode", envOrDefault("LOCUS_DESKTOP_MODE", "virtual"), "Desktop mode: virtual (Xvfb+openbox) or attach (existing DISPLAY)")
	desktopDisplay := fs.String("desktop-display", os.Getenv("LOCUS_DESKTOP_DISPLAY"), "X11 DISPLAY for desktopd (default :99 for virtual, :0 for attach)")
	desktopRes := fs.String("desktop-resolution", envOrDefault("LOCUS_DESKTOP_RESOLUTION", "1280x720"), "Virtual desktop resolution (WxH)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if _, err := st.EnsureDefaultBot(ctx, *wsRoot); err != nil {
		return fmt.Errorf("ensure default bot: %w", err)
	}
	if err := st.EnsureTeamBots(ctx, *wsRoot); err != nil {
		return fmt.Errorf("ensure team bots: %w", err)
	}

	vp := strings.TrimSpace(*vaultPath)
	if vp == "" {
		vp = defaultVaultPath(*dbPath)
	}
	vt, err := vault.Open(vp, "")
	if err != nil {
		return fmt.Errorf("open vault: %w", err)
	}

	runner, probe := sandbox.NewRunner(ctx, logger)
	logger.Info("sandbox initialized", "mode", probe.Mode, "bwrap_available", probe.BwrapAvailable)

	mode := strings.ToLower(strings.TrimSpace(*llmMode))
	if mode == "" {
		if strings.TrimSpace(os.Getenv("LLM_API_KEY")) != "" {
			mode = "openai"
		} else {
			mode = "demo"
			logger.Info("LLM_API_KEY unset; running in deterministic demo LLM mode")
		}
	}

	var llmClient runtime.LLMClient
	var reviewer policy.AutoReviewer = policy.DeterministicAutoReviewer{}
	switch mode {
	case "demo":
		llmClient = &runtime.DemoLLMClient{}
	case "openai":
		c, err := runtime.NewOpenAICompatClientFromEnv(*model)
		if err != nil {
			return err
		}
		llmClient = c
		reviewer = &policy.LLMAutoReviewer{Complete: c.CompleteText}
	default:
		return fmt.Errorf("invalid --llm mode %q (want openai or demo)", mode)
	}

	reg := runtime.NewRegistry()
	runtime.RegisterBuiltinTools(reg, runner)
	reg.Register(tools.NewWebReadTool())

	// Plane 4 primary MCP gateway (Open Connector) eliminates per-app OAuth setup (including Gmail, Slack, Linear, Notion).
	mcpMgr := tools.NewMCPManager()
	mcpMgr.SetSecretResolver(vt.Get)
	defer mcpMgr.Close()

	ocCfg, ocConfigured := tools.ResolveOpenConnectorConfig(tools.OpenConnectorOptions{
		Endpoint:   *ocURL,
		AuthHeader: *ocAuthHeader,
		Disabled:   *noOC,
	}, vt.Get)
	if ocConfigured {
		mcpMgr.TrackConfig(ocCfg)
		connectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		names, err := mcpMgr.ConnectAndRegister(connectCtx, ocCfg, reg)
		cancel()
		if err != nil {
			logger.Warn("primary mcp (openconnector) deferred; run mcp.refresh when reachable", "endpoint", ocCfg.Endpoint, "err", err)
		} else {
			logger.Info("primary mcp (openconnector) registered", "endpoint", ocCfg.Endpoint, "tools", len(names))
		}
	}

	// Plane 2 native connectors (credentials read exclusively from vault or host env inside locusd).
	tools.RegisterGitHubTools(reg, tools.GitHubConfig{
		TokenProvider: func(_ context.Context) (string, error) {
			if tok, err := vt.Get("github_token"); err == nil && tok != "" {
				return tok, nil
			}
			if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
				return tok, nil
			}
			return "", errors.New("github_token not configured")
		},
	})
	hasVaultGmailToken := false
	if tok, err := vt.Get("gmail_access_token"); err == nil && strings.TrimSpace(tok) != "" {
		hasVaultGmailToken = true
	}
	if !ocConfigured || *enableNativeGmail || hasVaultGmailToken {
		tools.RegisterGmailTools(reg, tools.GmailConfig{
			TokenProvider: func(_ context.Context) (string, error) {
				if tok, err := vt.Get("gmail_access_token"); err == nil && tok != "" {
					return tok, nil
				}
				return "", errors.New("gmail_access_token not configured")
			},
		})
	} else {
		logger.Info("native gmail tools skipped; served via primary Open Connector MCP gateway")
	}
	tools.RegisterDelegateTool(reg, sandbox.NewDelegateRunner(sandbox.DelegateConfig{}))

	// Plane 3 browserd (Camoucat) supervisor + single-slot mutex + recorder.
	browserSup := browser.NewSupervisor(browser.Config{
		Vault:  vt,
		Logger: logger,
	})
	defer browserSup.Close()
	browser.RegisterTools(reg, browserSup, st)

	// Additional MCP servers from optional JSON config.
	if cfgPath := strings.TrimSpace(*mcpConfigPath); cfgPath != "" {
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			return fmt.Errorf("read mcp-config: %w", err)
		}
		var servers []tools.MCPServerConfig
		if err := json.Unmarshal(raw, &servers); err != nil {
			return fmt.Errorf("parse mcp-config: %w", err)
		}
		for _, sc := range servers {
			names, err := mcpMgr.ConnectAndRegister(ctx, sc, reg)
			if err != nil {
				logger.Warn("mcp server connect failed", "server", sc.Name, "err", err)
				continue
			}
			logger.Info("mcp server registered", "server", sc.Name, "tools", len(names))
		}
	}

	eng := runtime.NewEngine(st, llmClient, reg, reviewer, runtime.Config{
		Workers: 2,
		Logger:  logger,
	})
	// Defense-in-depth secret scrubber (in-memory strings.Replacer; never logs raw secrets).
	redactor := policy.NewRedactor(policy.DefaultMinSecretLength)
	redactor.AddEnv("LLM_API_KEY", "GITHUB_TOKEN", "OPEN_CONNECTOR_API_KEY", vault.KeyEnvVar)
	for _, name := range vt.ListNames() {
		if val, gErr := vt.Get(name); gErr == nil {
			redactor.Add(val)
		}
	}
	eng.SetRedactor(redactor)
	eng.SetDiffProvider(tools.GitDiffStat)
	runtime.RegisterMilestone4Tools(reg, st, eng)
	if err := eng.Start(ctx); err != nil {
		return fmt.Errorf("start engine: %w", err)
	}
	defer eng.Stop()

	autonomyRunner := autonomy.NewRunner(st, autonomy.NewEngineExecutor(st, eng), autonomy.RunnerConfig{
		Logger: logger,
	})
	if err := autonomyRunner.Start(ctx); err != nil {
		return fmt.Errorf("start autonomy runner: %w", err)
	}
	defer autonomyRunner.Stop()

	notifier := transport.NewNotifier(st, *notifyURL, logger)
	notifier.Start(ctx)
	defer notifier.Stop()

	var desktopSup *desktop.Supervisor
	desktopStatusFn := func() map[string]any {
		return map[string]any{"enabled": false, "state": "disabled"}
	}
	if *enableDesktop {
		dw, dh := parseResolution(*desktopRes)
		desktopSup = desktop.NewSupervisor(desktop.Config{
			Mode:    *desktopMode,
			Display: *desktopDisplay,
			Width:   dw,
			Height:  dh,
			Logger:  logger,
		})
		defer desktopSup.Close()
		desktop.RegisterTools(reg, desktopSup)
		desktopStatusFn = desktopSup.Status
		logger.Info("desktopd enabled", "mode", desktopSup.Mode(), "display", desktopSup.Display(), "resolution", fmt.Sprintf("%dx%d", dw, dh))
	}

	if addr := strings.TrimSpace(*listenAddr); addr != "" {
		idPath := filepath.Join(filepath.Dir(*dbPath), "vm_identity.json")
		vmID, err := transport.LoadOrCreateVMIdentity(idPath)
		if err != nil {
			return fmt.Errorf("load vm identity: %w", err)
		}
		wsSrv := transport.NewWSServer(vmID, st, eng, logger)
		wsSrv.SetBrowser(browserSup)
		wsSrv.SetDesktop(desktopSup)
		wsSrv.SetAutonomy(autonomyRunner)
		wsSrv.SetMCP(mcpMgr, reg)
		wsSrv.SetVault(vt)
		healthCfg := transport.HealthConfig{
			Store:         st,
			SandboxMode:   probe.Mode,
			SandboxReason: probe.Reason,
			LLMMode:       mode,
			BrowserStatus: browserSup.Status,
			DesktopStatus: desktopStatusFn,
			MCPStatus: func() map[string]any {
				statuses := mcpMgr.Status()
				connected := 0
				toolCount := 0
				for _, st := range statuses {
					if st.Connected {
						connected++
					}
					toolCount += st.ToolCount
				}
				return map[string]any{
					"configured": len(statuses),
					"connected":  connected,
					"tool_count": toolCount,
				}
			},
			StartTime: time.Now().UTC(),
			WSServer:  wsSrv,
			WebUI:     webui.Handler(),
		}
		wsSrv.SetStatusProvider(func() map[string]any {
			return transport.BuildHealthSnapshot(healthCfg)
		})
		httpSrv := &http.Server{
			Addr:    addr,
			Handler: transport.NewHealthMux(nil, healthCfg),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()
		go func() {
			logger.Info("locusd web & ws listening", "addr", addr, "web_url", "http://"+addr, "vm_pubkey", vmID.PubkeyBase64())
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("ws server failed", "err", err)
			}
		}()
	}

	sockPath := ipc.ResolveSocketPath(*sockFlag)
	srv := ipc.NewServer(sockPath, st, eng, logger)
	srv.SetBrowser(browserSup)
	srv.SetAutonomy(autonomyRunner)
	srv.SetMCP(mcpMgr, reg)
	if err := srv.Listen(); err != nil {
		return err
	}
	logger.Info("locusd listening", "socket", sockPath, "db", *dbPath, "llm", mode)

	if err := srv.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	logger.Info("locusd stopped cleanly")
	return nil
}

func cmdTUI(args []string) error {
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	sockFlag := fs.String("socket", "", "Unix domain socket path")
	threadID := fs.String("thread", "default", "Thread ID to view")
	botID := fs.String("bot", store.DefaultBotID, "Bot ID to target")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sockPath := ipc.ResolveSocketPath(*sockFlag)
	return tui.Run(sockPath, *threadID, *botID)
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path to test")
	sockFlag := fs.String("socket", "", "Unix socket path whose parent directory is checked")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	healthy := true

	// 1. Bubblewrap probe.
	runner, probe := sandbox.NewRunner(ctx, nil)
	if probe.BwrapAvailable {
		fmt.Printf("[OK] bwrap: available (%s)\n", probe.BwrapPath)
	} else {
		fmt.Printf("[WARN] bwrap: unavailable (%s); using restricted subprocess fallback\n", probe.Reason)
	}

	// 2. Secret isolation check.
	if err := sandbox.CheckSecretIsolation(ctx, runner); err != nil {
		fmt.Printf("[FAIL] secret_isolation: %v\n", err)
		healthy = false
	} else {
		fmt.Println("[OK] secret_isolation: host canary stripped from sandbox")
	}

	// 3. SQLite WAL read/write check.
	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		fmt.Printf("[FAIL] sqlite_wal: open failed: %v\n", err)
		healthy = false
	} else {
		mode, mErr := st.JournalMode(ctx)
		_, eErr := st.AppendEvent(ctx, "doctor.check", "doctor", map[string]any{"ts": time.Now().UTC().Format(time.RFC3339)})
		_ = st.Close()
		if mErr != nil || mode != "wal" || eErr != nil {
			fmt.Printf("[FAIL] sqlite_wal: mode=%q mErr=%v eErr=%v\n", mode, mErr, eErr)
			healthy = false
		} else {
			fmt.Printf("[OK] sqlite_wal: journal_mode=%s (%s)\n", mode, *dbPath)
		}
	}

	// 4. Socket directory permissions check.
	sockPath := ipc.ResolveSocketPath(*sockFlag)
	sockDir := filepath.Dir(sockPath)
	if err := os.MkdirAll(sockDir, 0o750); err != nil {
		fmt.Printf("[FAIL] socket_dir: %v\n", err)
		healthy = false
	} else {
		f, err := os.CreateTemp(sockDir, ".locus-doc-*")
		if err != nil {
			fmt.Printf("[FAIL] socket_dir: %s not writable: %v\n", sockDir, err)
			healthy = false
		} else {
			_ = f.Close()
			_ = os.Remove(f.Name())
			fmt.Printf("[OK] socket_dir: writable (%s)\n", sockDir)
		}
	}

	// 5. Memory usage check.
	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)
	rssLine := ""
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				rssLine = strings.TrimSpace(strings.TrimPrefix(line, "VmRSS:"))
				break
			}
		}
	}
	fmt.Printf("[OK] memory: go_alloc_mib=%.2f vm_rss=%s\n", float64(ms.Alloc)/(1024*1024), rssLine)

	// 6. Primary MCP gateway (Open Connector) check.
	if vt, err := vault.Open(defaultVaultPath(*dbPath), ""); err != nil {
		fmt.Printf("[WARN] primary_mcp (openconnector): vault unavailable: %v\n", err)
	} else {
		ocCfg, configured := tools.ResolveOpenConnectorConfig(tools.OpenConnectorOptions{}, vt.Get)
		if !configured {
			fmt.Println("[INFO] primary_mcp (openconnector): not configured (run 'locus auth openconnector' to enable Gmail, GitHub, Slack, Linear, Notion via one MCP gateway)")
		} else {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			discovered, pErr := tools.ProbeOpenConnector(probeCtx, ocCfg, vt.Get)
			cancel()
			if pErr != nil {
				fmt.Printf("[WARN] primary_mcp (openconnector): configured (%s) but unreachable: %v\n", ocCfg.Endpoint, pErr)
			} else {
				fmt.Printf("[OK] primary_mcp (openconnector): connected (%s, %d tools)\n", ocCfg.Endpoint, len(discovered))
			}
		}
	}

	if !healthy {
		return errors.New("doctor checks failed")
	}
	return nil
}

func cmdPair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path (identity stored alongside)")
	transportURL := fs.String("transport", "wss://vm.tailnet.ts.net/v1/ws", "Public WSS transport URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	idPath := filepath.Join(filepath.Dir(*dbPath), "vm_identity.json")
	vmID, err := transport.LoadOrCreateVMIdentity(idPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	qr, err := transport.CreatePairToken(ctx, st, vmID, *transportURL)
	if err != nil {
		return err
	}
	payload, _ := json.MarshalIndent(qr, "", "  ")
	fmt.Println(string(payload))
	return nil
}

func cmdDevices(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: locus devices <list|revoke <device_id>> [--db <path>]")
	}
	action := args[0]
	fs := flag.NewFlagSet("devices", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")

	var targetID string
	rest := args[1:]
	if action == "revoke" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		targetID = rest[0]
		rest = rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}

	ctx := context.Background()
	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	switch action {
	case "list":
		devs, err := st.ListPairedDevices(ctx)
		if err != nil {
			return err
		}
		if len(devs) == 0 {
			fmt.Println("No paired devices.")
			return nil
		}
		for _, d := range devs {
			state := "active"
			if d.RevokedAt != nil {
				state = "revoked at " + d.RevokedAt.UTC().Format(time.RFC3339)
			}
			fmt.Printf("%s\t%s\t%s\n", d.DeviceID, d.Name, state)
		}
		return nil
	case "revoke":
		if targetID == "" {
			return errors.New("usage: locus devices revoke <device_id> [--db <path>]")
		}
		if err := st.RevokePairedDevice(ctx, targetID); err != nil {
			return err
		}
		fmt.Printf("Revoked device %s\n", targetID)
		return nil
	default:
		return fmt.Errorf("unknown devices action %q (want list or revoke)", action)
	}
}

func cmdVault(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: locus vault <list|set <name>|delete <name>> [--vault <path>] [--db <path>]")
	}
	action := args[0]
	fs := flag.NewFlagSet("vault", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path (vault defaults alongside)")
	vaultPath := fs.String("vault", "", "Encrypted vault file path")

	var target string
	rest := args[1:]
	if (action == "set" || action == "delete") && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		target = rest[0]
		rest = rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	vp := strings.TrimSpace(*vaultPath)
	if vp == "" {
		vp = defaultVaultPath(*dbPath)
	}
	vt, err := vault.Open(vp, "")
	if err != nil {
		return err
	}

	switch action {
	case "list":
		names := vt.ListNames()
		if len(names) == 0 {
			fmt.Println("Vault is empty.")
			return nil
		}
		for _, n := range names {
			fmt.Println(n)
		}
		return nil
	case "set":
		if strings.TrimSpace(target) == "" {
			return errors.New("usage: locus vault set <name> [--vault <path>] (reads value from stdin)")
		}
		var val string
		if _, err := fmt.Fscanln(os.Stdin, &val); err != nil && strings.TrimSpace(val) == "" {
			return fmt.Errorf("read secret value from stdin: %w", err)
		}
		if err := vt.Set(target, strings.TrimSpace(val)); err != nil {
			return err
		}
		fmt.Printf("Stored secret %q in vault (value not logged).\n", target)
		return nil
	case "delete":
		if strings.TrimSpace(target) == "" {
			return errors.New("usage: locus vault delete <name> [--vault <path>]")
		}
		if err := vt.Delete(target); err != nil {
			return err
		}
		fmt.Printf("Deleted secret %q from vault.\n", target)
		return nil
	default:
		return fmt.Errorf("unknown vault action %q (want list, set, or delete)", action)
	}
}

func cmdAuth(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: locus auth <openconnector|gmail> [flags]")
	}
	switch args[0] {
	case "openconnector":
		return cmdAuthOpenConnector(args[1:])
	case "gmail":
		return cmdAuthGmail(args[1:])
	default:
		return fmt.Errorf("unknown auth target %q (want openconnector or gmail)", args[0])
	}
}

func cmdAuthOpenConnector(args []string) error {
	fs := flag.NewFlagSet("auth openconnector", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path (vault defaults alongside)")
	vaultPath := fs.String("vault", "", "Encrypted vault file path")
	endpoint := fs.String("url", "", "Open Connector MCP endpoint URL")
	cloud := fs.Bool("cloud", false, "Use Open Connector Cloud ("+tools.OpenConnectorCloudEndpoint+")")
	selfHosted := fs.Bool("self-hosted", false, "Use local self-hosted Open Connector ("+tools.OpenConnectorLocalEndpoint+")")
	authHeader := fs.String("auth-header", "x-api-key", "API key header name for headless MCP authentication")
	apiKeyStdin := fs.Bool("api-key-stdin", false, "Read Open Connector Project API key from stdin into encrypted vault")
	verify := fs.Bool("verify", false, "Probe the configured Open Connector MCP endpoint and report discovered tool count")
	clear := fs.Bool("clear", false, "Remove stored Open Connector settings from the encrypted vault")
	if err := fs.Parse(args); err != nil {
		return err
	}
	vp := strings.TrimSpace(*vaultPath)
	if vp == "" {
		vp = defaultVaultPath(*dbPath)
	}
	vt, err := vault.Open(vp, "")
	if err != nil {
		return err
	}

	if *clear {
		for _, k := range []string{tools.VaultKeyOpenConnectorURL, tools.VaultKeyOpenConnectorAPIKey, tools.VaultKeyOpenConnectorAuthHeader} {
			_ = vt.Delete(k)
		}
		fmt.Println("Cleared Open Connector configuration from vault.")
		return nil
	}

	targetURL := strings.TrimSpace(*endpoint)
	if *cloud && *selfHosted {
		return errors.New("cannot specify both --cloud and --self-hosted")
	}
	if *cloud {
		targetURL = tools.OpenConnectorCloudEndpoint
	} else if *selfHosted {
		targetURL = tools.OpenConnectorLocalEndpoint
	}

	changed := false
	if targetURL != "" {
		if err := vt.Set(tools.VaultKeyOpenConnectorURL, targetURL); err != nil {
			return err
		}
		fmt.Printf("Stored %s=%s in encrypted vault.\n", tools.VaultKeyOpenConnectorURL, targetURL)
		changed = true
	}

	hdr := strings.TrimSpace(*authHeader)
	if hdr != "" && (changed || *apiKeyStdin || hdr != "x-api-key") {
		if err := vt.Set(tools.VaultKeyOpenConnectorAuthHeader, hdr); err != nil {
			return err
		}
	}

	if *apiKeyStdin {
		var apiKey string
		if _, err := fmt.Fscanln(os.Stdin, &apiKey); err != nil && strings.TrimSpace(apiKey) == "" {
			return fmt.Errorf("read API key from stdin: %w", err)
		}
		if err := vt.Set(tools.VaultKeyOpenConnectorAPIKey, strings.TrimSpace(apiKey)); err != nil {
			return err
		}
		fmt.Printf("Stored %s in encrypted vault (header: %s, value not logged).\n", tools.VaultKeyOpenConnectorAPIKey, hdr)
		changed = true
	}

	if *verify {
		cfg, ok := tools.ResolveOpenConnectorConfig(tools.OpenConnectorOptions{}, vt.Get)
		if !ok {
			return errors.New("openconnector is not configured; pass --cloud, --self-hosted, or --url")
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		discovered, err := tools.ProbeOpenConnector(probeCtx, cfg, vt.Get)
		if err != nil {
			return fmt.Errorf("verify %s: %w", cfg.Endpoint, err)
		}
		fmt.Printf("Verified Open Connector MCP gateway (%s): %d tools discovered.\n", cfg.Endpoint, len(discovered))
		return nil
	}

	if !changed {
		fmt.Println("Configure Open Connector as Locus's primary MCP gateway (one connection for Gmail, GitHub, Slack, Linear, Notion, and more):")
		fmt.Printf("  Cloud:       locus auth openconnector --cloud --api-key-stdin\n")
		fmt.Printf("  Self-hosted: locus auth openconnector --self-hosted --api-key-stdin\n")
		fmt.Printf("  Custom URL:  locus auth openconnector --url https://your-host/mcp --api-key-stdin\n")
		fmt.Printf("  Verify:      locus auth openconnector --verify\n")
		fmt.Println("Link apps once in Open Connector (e.g. `oc link gmail`, `oc link github`, `oc link slack`), then run `mcp.refresh` or restart locusd.")
		return nil
	}

	fmt.Println("Next: link apps once in Open Connector (`oc link gmail`, `oc link github`, `oc link slack`) and verify with `locus auth openconnector --verify`.")
	return nil
}

func cmdAuthGmail(args []string) error {
	fs := flag.NewFlagSet("auth gmail", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path (vault defaults alongside)")
	vaultPath := fs.String("vault", "", "Encrypted vault file path")
	tokenStdin := fs.Bool("token-stdin", false, "Read Gmail OAuth access token from stdin and save directly into encrypted vault")
	clientID := fs.String("client-id", os.Getenv("GMAIL_CLIENT_ID"), "Google OAuth client ID")
	redirectURI := fs.String("redirect-uri", "http://127.0.0.1:8765/callback", "OAuth redirect URI")
	if err := fs.Parse(args); err != nil {
		return err
	}
	vp := strings.TrimSpace(*vaultPath)
	if vp == "" {
		vp = defaultVaultPath(*dbPath)
	}
	vt, err := vault.Open(vp, "")
	if err != nil {
		return err
	}

	if *tokenStdin {
		var tok string
		if _, err := fmt.Fscanln(os.Stdin, &tok); err != nil && strings.TrimSpace(tok) == "" {
			return fmt.Errorf("read token from stdin: %w", err)
		}
		if err := vt.Set("gmail_access_token", strings.TrimSpace(tok)); err != nil {
			return err
		}
		fmt.Printf("Stored gmail_access_token in encrypted vault (scope: %s).\n", tools.GmailModifyScope)
		return nil
	}

	if strings.TrimSpace(*clientID) == "" {
		fmt.Printf("Gmail OAuth scope: %s (Trash only; no permanent delete).\n", tools.GmailModifyScope)
		fmt.Println("Tip: use `locus auth openconnector` to manage Gmail and all other apps through one MCP gateway.")
		fmt.Println("Or provide --client-id (or GMAIL_CLIENT_ID) to print an authorization URL, or pipe an access token with --token-stdin.")
		return nil
	}

	authURL := fmt.Sprintf(
		"https://accounts.google.com/o/oauth2/v2/auth?response_type=code&access_type=offline&prompt=consent&client_id=%s&redirect_uri=%s&scope=%s",
		strings.TrimSpace(*clientID),
		strings.TrimSpace(*redirectURI),
		tools.GmailModifyScope,
	)
	fmt.Printf("Authorize Locus with scope %s:\n%s\n", tools.GmailModifyScope, authURL)
	fmt.Println("After exchanging the code, store the token directly via: locus auth gmail --token-stdin")
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/server"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/tools"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

// WebIO configures streams and optional test overrides for `--web` panel server mode.
type WebIO struct {
	Stdout           io.Writer
	Stderr           io.Writer
	WorkingDir       string
	ConfigDir        string
	PublicDir        string
	PanelHTML        []byte
	Protector        vault.KeyProtector
	DisableProtector bool
	Factories        map[string]provider.ProviderFactory
	OnReady          func(url string)
}

func defaultWebIO(stdout, stderr io.Writer) WebIO {
	wd, err := os.Getwd()
	if err != nil {
		wd = "."
	}
	return WebIO{
		Stdout:     stdout,
		Stderr:     stderr,
		WorkingDir: wd,
	}
}

// RunWebCommand starts the loopback HTTP/SSE panel server and waits for ctx cancellation or SIGINT/SIGTERM.
func RunWebCommand(ctx context.Context, args rootCLIArgs, wio WebIO) int {
	fail := func(msg string, code int) int {
		_, _ = fmt.Fprintf(wio.Stderr, "albiagent: %s\n", msg)
		return code
	}
	note := func(msg string) {
		_, _ = fmt.Fprintf(wio.Stderr, "albiagent: %s\n", msg)
	}

	port, err := ParsePort(args.port)
	if err != nil {
		return fail(err.Error(), 2)
	}

	rawCwd := args.cwd
	if rawCwd == "" {
		rawCwd = wio.WorkingDir
	}
	cwd, err := server.CheckWorkspace(rawCwd)
	if err != nil {
		return fail(err.Error(), 1)
	}

	configDir := args.configDir
	if configDir == "" {
		configDir = wio.ConfigDir
	}
	if configDir == "" {
		configDir = fsutil.DefaultConfigDir()
	}

	vstore, err := vault.Open(ctx, vault.VaultStoreOptions{
		Dir:              configDir,
		Protector:        wio.Protector,
		DisableProtector: wio.DisableProtector,
	})
	if err != nil {
		return fail(err.Error(), 1)
	}
	defer vstore.Lock()

	cfg := vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: configDir})
	reg := provider.CreateVaultRegistry(vstore, wio.Factories, cfg)

	ss := store.NewSessionStore(fsutil.DefaultSessionsDir(configDir))
	resumed, choiceNote, err := ChooseSession(ss, args.continueLast, args.resume, cwd)
	if err != nil {
		var se *store.Error
		if errors.As(err, &se) {
			return fail(se.Message, 1)
		}
		return fail("could not read the saved sessions", 1)
	}
	if choiceNote != "" {
		note(choiceNote)
	}
	if resumed != nil {
		if resumed.Skipped > 0 {
			note(fmt.Sprintf("%d unreadable line(s) in the saved session were skipped", resumed.Skipped))
		}
		if !store.SameDir(resumed.Meta.Cwd, cwd) {
			note(fmt.Sprintf("that session ran in %s; tools now work in %s (change it with --cwd)", resumed.Meta.Cwd, cwd))
		}
	}

	providerID := args.provider
	if providerID == "" {
		providerID = defaultProviderID
	}
	modelID := args.model
	if resumed != nil {
		var rNote string
		providerID, modelID, rNote = ResumeChoice(resumed.Meta, reg, defaultProviderID, args.provider, args.model)
		if rNote != "" {
			note(rNote)
		}
	}

	if !cfg.Has(providerID) {
		extra := ""
		if cfgErr := cfg.Error(); cfgErr != "" {
			extra = fmt.Sprintf(" (%s)", cfgErr)
		}
		return fail(fmt.Sprintf("unknown provider %q. Available: %s%s", providerID, strings.Join(cfg.IDs(), ", "), extra), 1)
	}

	autoApprove := []core.Risk{core.RiskRead}
	if args.yolo {
		autoApprove = []core.Risk{core.RiskRead, core.RiskWrite, core.RiskExec}
	}

	vaultSecrets, err := vault.NewSecretResolver(vstore)
	if err != nil {
		return fail(err.Error(), 1)
	}

	var reportedSaveErr atomic.Bool
	saveEnabled := !args.noSave
	manager := server.NewSessionManager(server.ManagerOptions{
		Registry:      reg,
		Tools:         tools.BuiltinTools(),
		AutoApprove:   autoApprove,
		Store:         ss,
		Save:          &saveEnabled,
		Provider:      providerID,
		Cwd:           cwd,
		Artifacts:     store.NewFileArtifactStore(fsutil.DefaultArtifactsDir(configDir)),
		SkillsDir:     fsutil.DefaultSkillsDir(configDir),
		McpConfigFile: fsutil.DefaultMcpConfigFile(configDir),
		Secrets:       vaultSecrets,
		OnPackError: func(id string, perr error) {
			note(fmt.Sprintf("could not load %s (%s)", id, perr.Error()))
		},
		OnSaveError: func(serr error) {
			if reportedSaveErr.CompareAndSwap(false, true) {
				note(fmt.Sprintf("could not save the conversation (%s); it continues unsaved", serr.Error()))
			}
		},
	})

	var managed *server.ManagedSession
	if resumed != nil {
		managed, err = manager.Open(ctx, resumed.Meta.ID, server.OpenOverrides{
			Cwd:      cwd,
			Provider: providerID,
			Model:    modelID,
		})
	} else {
		managed, err = manager.Create(ctx, server.CreateSessionOptions{
			Cwd:      cwd,
			Provider: providerID,
			Model:    modelID,
		})
	}
	if err != nil {
		_ = manager.Dispose(context.Background())
		return fail(err.Error(), 1)
	}
	sess := managed.Session

	secretMgr := vault.NewSecretManager(vault.SecretManagerOptions{
		Vault:  vstore,
		Config: cfg,
		Hook:   server.NewSecretSyncHook(manager, reg, wio.Factories),
	})
	untrackSecrets := server.TrackSecrets(manager, secretMgr)
	defer func() {
		untrackSecrets()
		secretMgr.Dispose()
	}()

	unwatchLog := manager.Each(func(s *core.Session, _ string) func() {
		where := func() string {
			if len(manager.Sessions()) > 1 {
				return fmt.Sprintf(" [%s]", filepath.Base(s.Cwd()))
			}
			return ""
		}
		return s.On(func(ev core.LoggedEvent) {
			switch ev.Type {
			case core.EventToolCall:
				_, _ = fmt.Fprintf(wio.Stderr, "[tool]%s %s\n", where(), ev.Name)
			case core.EventApprovalRequest:
				_, _ = fmt.Fprintf(wio.Stderr, "[approval needed]%s %s (%s) — answer it in the panel\n", where(), ev.Name, ev.Risk)
			case core.EventError:
				_, _ = fmt.Fprintf(wio.Stderr, "[error]%s %s\n", where(), ev.Message)
			}
		})
	})
	defer unwatchLog()

	panel, err := server.StartPanelServer(manager, server.PanelServerOptions{
		Port:      port,
		PublicDir: wio.PublicDir,
		PanelHTML: wio.PanelHTML,
		Secrets:   secretMgr,
	})
	if err != nil {
		_ = manager.Dispose(context.Background())
		return fail(err.Error(), 1)
	}

	vaultLine := formatWebVaultLine(vstore, cfg, sess.ProviderID())
	configLine := ""
	if cfgErr := cfg.Error(); cfgErr != "" {
		configLine = fmt.Sprintf("Providers: %s\n", cfgErr)
	}
	var sessionLine string
	switch {
	case args.noSave:
		sessionLine = "Session: not saved (--no-save)"
	case resumed != nil:
		sessionLine = fmt.Sprintf("Session: %s (continued, %d messages so far)", managed.ID, resumed.Meta.MessageCount)
	default:
		sessionLine = fmt.Sprintf("Session: %s (saved from your first message)", managed.ID)
	}

	_, _ = fmt.Fprintf(
		wio.Stdout,
		"Albiagent kernel running (%s · %s)\n%s\n%s%s\nGUI panel: %s\nPress Ctrl+C to stop.\n",
		sess.ProviderID(), sess.Model(), vaultLine, configLine, sessionLine, panel.URL,
	)
	if wio.OnReady != nil {
		wio.OnReady(panel.URL)
	}

	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	<-sigCtx.Done()

	shutCtx, cancelShut := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelShut()
	_ = panel.Close(shutCtx)
	_ = manager.Dispose(shutCtx)
	return 0
}

func formatWebVaultLine(v *vault.VaultStore, cfg *vault.ProviderConfigStore, providerID string) string {
	if verr := v.Error(); verr != "" {
		return "Vault: " + verr
	}
	def, hasDef := cfg.Get(providerID)
	if hasDef && def.Auth == types.AuthModeNone && v.State() != vault.StateUnlocked {
		return fmt.Sprintf("Vault: %s (%s requires no API key)", v.State(), providerID)
	}
	switch v.State() {
	case vault.StateUninitialized:
		return `Vault: empty — add API keys under "API Keys" in the panel`
	case vault.StateLocked:
		return `Vault: locked — unlock it under "API Keys" in the panel`
	}
	if hasDef {
		if prob := vault.ProviderProblemFor(v, def); prob != nil {
			if prob.Cause == vault.ProblemCauseBaseURL {
				return "Vault: " + prob.Message
			}
			return fmt.Sprintf("Vault: no %s key — add it in the panel", providerID)
		}
	}
	return fmt.Sprintf("Vault: unlocked (%s)", v.Protection())
}

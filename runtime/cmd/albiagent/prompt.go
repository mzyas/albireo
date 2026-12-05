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
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/provider"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"github.com/mzyas/albiagent/runtime/internal/tools"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
	"golang.org/x/term"
)

const defaultProviderID = "anthropic"

type rootCLIArgs struct {
	provider     string
	model        string
	cwd          string
	configDir    string
	tui          bool
	web          bool
	port         *string
	noPanel      bool
	yolo         bool
	prompt       *string
	continueLast bool
	resume       *string
	noSave       bool
	help         bool
	version      bool
	positionals  []string
}

func parseRootArgs(argv []string) (rootCLIArgs, error) {
	var out rootCLIArgs
	stopFlags := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if stopFlags || !strings.HasPrefix(arg, "-") || arg == "-" {
			out.positionals = append(out.positionals, arg)
			continue
		}
		if arg == "--" {
			stopFlags = true
			continue
		}
		switch {
		case arg == "-h" || arg == "--help":
			out.help = true
		case arg == "-v" || arg == "--version":
			out.version = true
		case arg == "--tui":
			out.tui = true
		case arg == "--web":
			out.web = true
		case arg == "--no-panel":
			out.noPanel = true
		case arg == "--yolo":
			out.yolo = true
		case arg == "-c" || arg == "--continue":
			out.continueLast = true
		case arg == "--no-save":
			out.noSave = true
		case arg == "-p" || arg == "--provider":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `%s <id>` argument missing", arg)
			}
			i++
			out.provider = argv[i]
		case strings.HasPrefix(arg, "--provider="):
			out.provider = strings.TrimPrefix(arg, "--provider=")
		case arg == "-m" || arg == "--model":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `%s <id>` argument missing", arg)
			}
			i++
			out.model = argv[i]
		case strings.HasPrefix(arg, "--model="):
			out.model = strings.TrimPrefix(arg, "--model=")
		case arg == "--cwd":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `--cwd <dir>` argument missing")
			}
			i++
			out.cwd = argv[i]
		case strings.HasPrefix(arg, "--cwd="):
			out.cwd = strings.TrimPrefix(arg, "--cwd=")
		case arg == "--config-dir":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `--config-dir <dir>` argument missing")
			}
			i++
			out.configDir = argv[i]
		case strings.HasPrefix(arg, "--config-dir="):
			out.configDir = strings.TrimPrefix(arg, "--config-dir=")
		case arg == "--port":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `--port <n>` argument missing")
			}
			i++
			v := argv[i]
			out.port = &v
		case strings.HasPrefix(arg, "--port="):
			v := strings.TrimPrefix(arg, "--port=")
			out.port = &v
		case arg == "--prompt":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `--prompt <text>` argument missing")
			}
			i++
			v := argv[i]
			out.prompt = &v
		case strings.HasPrefix(arg, "--prompt="):
			v := strings.TrimPrefix(arg, "--prompt=")
			out.prompt = &v
		case arg == "--resume":
			if i+1 >= len(argv) {
				return rootCLIArgs{}, fmt.Errorf("option `--resume <id>` argument missing")
			}
			i++
			v := argv[i]
			out.resume = &v
		case strings.HasPrefix(arg, "--resume="):
			v := strings.TrimPrefix(arg, "--resume=")
			out.resume = &v
		default:
			name, _, _ := strings.Cut(arg, "=")
			return rootCLIArgs{}, fmt.Errorf("unknown option `%s`", name)
		}
	}
	return out, nil
}

// PromptIO configures streams and optional test overrides for headless `--prompt` execution.
type PromptIO struct {
	Stdout           io.Writer
	Stderr           io.Writer
	Interactive      bool
	PromptHidden     func(question string) (string, error)
	WorkingDir       string
	ConfigDir        string
	Protector        vault.KeyProtector
	DisableProtector bool
	Tools            []*core.Tool
	SkillsDir        string
	McpConfigFile    string
}

func hasToolNamed(list []*core.Tool, name string) bool {
	for _, t := range list {
		if t != nil && t.Name == name {
			return true
		}
	}
	return false
}

func defaultPromptIO(stdout, stderr io.Writer) PromptIO {
	wd, err := os.Getwd()
	if err != nil {
		wd = "."
	}
	return PromptIO{
		Stdout:       stdout,
		Stderr:       stderr,
		Interactive:  term.IsTerminal(int(os.Stdin.Fd())),
		PromptHidden: promptHiddenStdin,
		WorkingDir:   wd,
	}
}

func checkWorkspace(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", errors.New("invalid workspace directory")
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", errors.New("workspace directory does not exist")
	}
	if !info.IsDir() {
		return "", errors.New("workspace path is not a directory")
	}
	if filepath.Dir(abs) == abs {
		return "", errors.New("workspace cannot be a filesystem root")
	}
	return abs, nil
}

// RunPromptCommand executes headless `--prompt` mode end-to-end and returns an exit code.
func RunPromptCommand(ctx context.Context, args rootCLIArgs, pio PromptIO) int {
	fail := func(msg string, code int) int {
		_, _ = fmt.Fprintf(pio.Stderr, "albiagent: %s\n", msg)
		return code
	}
	note := func(msg string) {
		_, _ = fmt.Fprintf(pio.Stderr, "albiagent: %s\n", msg)
	}

	rawCwd := args.cwd
	if rawCwd == "" {
		rawCwd = pio.WorkingDir
	}
	cwd, err := checkWorkspace(rawCwd)
	if err != nil {
		return fail(err.Error(), 1)
	}

	configDir := args.configDir
	if configDir == "" {
		configDir = pio.ConfigDir
	}
	if configDir == "" {
		configDir = fsutil.DefaultConfigDir()
	}

	vstore, err := vault.Open(ctx, vault.VaultStoreOptions{
		Dir:              configDir,
		Protector:        pio.Protector,
		DisableProtector: pio.DisableProtector,
	})
	if err != nil {
		return fail(err.Error(), 1)
	}
	defer vstore.Lock()

	cfg := vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: configDir})
	reg := provider.CreateVaultRegistry(vstore, nil, cfg)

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

	def, ok := cfg.Get(providerID)
	if !ok {
		extra := ""
		if cfgErr := cfg.Error(); cfgErr != "" {
			extra = fmt.Sprintf(" (%s)", cfgErr)
		}
		return fail(fmt.Sprintf("unknown provider %q. Available: %s%s", providerID, strings.Join(cfg.IDs(), ", "), extra), 1)
	}

	if def.Auth != types.AuthModeNone && vstore.State() == vault.StateLocked && vstore.Protection() == vault.ProtectionPassphrase {
		if !pio.Interactive {
			return fail("the vault is locked and stdin is not a terminal; unlock it with `albiagent keys` or without --prompt", 1)
		}
		pass, perr := pio.PromptHidden("Vault passphrase: ")
		if perr != nil {
			if errors.Is(perr, errCancelled) {
				return fail("cancelled", 130)
			}
			return fail(perr.Error(), 1)
		}
		if uerr := vstore.Unlock(ctx, &pass); uerr != nil {
			var ve *vault.Error
			if errors.As(uerr, &ve) {
				return fail(ve.Message, 1)
			}
			return fail("could not unlock the vault", 1)
		}
		provider.RegisterVaultProviders(reg, vstore, nil, cfg)
	}

	if prob := vault.ProviderProblemFor(vstore, def); prob != nil {
		return fail(prob.Message, 1)
	}

	autoApprove := []core.Risk{core.RiskRead}
	if args.yolo {
		autoApprove = []core.Risk{core.RiskRead, core.RiskWrite, core.RiskExec}
	}

	artifacts := store.NewFileArtifactStore(fsutil.DefaultArtifactsDir(configDir))
	activeTools := pio.Tools
	if activeTools == nil {
		activeTools = tools.CreateCodingTools(tools.CodingOptions{Cwd: cwd})
	}

	var packs []*core.CapabilityPack
	if !hasToolNamed(activeTools, "read_artifact") {
		packs = append(packs, core.CreateArtifactPack(artifacts))
	}
	if !hasToolNamed(activeTools, "spawn_subagent") {
		packs = append(packs, core.CreateSubagentPack())
	}

	instructions := core.LoadInstructions(cwd)
	skillsDir := pio.SkillsDir
	if skillsDir == "" {
		skillsDir = fsutil.DefaultSkillsDir(configDir)
	}
	skills := core.DiscoverSkills(core.DefaultWorkspaceSkillRoots(cwd, skillsDir))

	secrets, err := vault.NewSecretResolver(vstore)
	if err != nil {
		return fail(err.Error(), 1)
	}

	mcpFile := pio.McpConfigFile
	if mcpFile == "" {
		mcpFile = fsutil.DefaultMcpConfigFile(configDir)
	}
	var mcpPacks []*core.CapabilityPack
	mcpConfigs, mcpLoadErr := tools.LoadMcpConfig(mcpFile)
	if mcpLoadErr != nil {
		note(fmt.Sprintf("could not load mcp (%s)", mcpLoadErr.Error()))
	} else if len(mcpConfigs) > 0 {
		mcpResults := make([]*core.CapabilityPack, len(mcpConfigs))
		mcpErrs := make([]error, len(mcpConfigs))
		var wg sync.WaitGroup
		wg.Add(len(mcpConfigs))
		for i, cfg := range mcpConfigs {
			go func(idx int, serverCfg tools.McpServerConfig) {
				defer wg.Done()
				mcpResults[idx], mcpErrs[idx] = tools.CreateMcpPack(ctx, serverCfg, tools.McpPackOptions{Secrets: secrets})
			}(i, cfg)
		}
		wg.Wait()
		for i, cfg := range mcpConfigs {
			if mcpErrs[i] != nil {
				note(fmt.Sprintf("could not load mcp:%s (%s)", cfg.ID, mcpErrs[i].Error()))
			} else if mcpResults[i] != nil {
				mcpPacks = append(mcpPacks, mcpResults[i])
			}
		}
	}
	packs = append(packs, mcpPacks...)

	var tree *types.SessionTreeState
	if resumed != nil {
		tree = resumed.Tree
	}

	sess, err := core.NewSession(core.SessionOptions{
		Providers:    reg,
		Provider:     providerID,
		Model:        modelID,
		Tools:        activeTools,
		Packs:        packs,
		Cwd:          cwd,
		Instructions: instructions,
		AutoApprove:  autoApprove,
		Artifacts:    artifacts,
		Skills:       skills,
		Secrets:      secrets,
		Tree:         tree,
	})
	if err != nil {
		for _, mp := range mcpPacks {
			if mp.Dispose != nil {
				_ = mp.Dispose(context.Background())
			}
		}
		return fail(err.Error(), 1)
	}
	defer func() {
		_ = sess.Dispose(context.Background())
	}()

	var rec *store.Recording
	if !args.noSave {
		var reportedSaveErr atomic.Bool
		recOpts := store.RecordingOptions{
			OnError: func(saveErr error) {
				if reportedSaveErr.CompareAndSwap(false, true) {
					note(fmt.Sprintf("could not save the conversation (%s); it continues unsaved", saveErr.Error()))
				}
			},
		}
		if resumed != nil {
			rec, err = ss.Resume(sess.ProviderID(), sess.Model(), resumed.Meta, len(sess.History()), recOpts)
			if err != nil {
				return fail(err.Error(), 1)
			}
		} else {
			rec = ss.Record(sess.ProviderID(), sess.Model(), cwd, recOpts)
		}
		offHist := sess.OnHistoryEvent(func(ev types.HistoryEvent) {
			rec.RecordEvent(ev, len(sess.History()))
		})
		defer offHist()
	}

	var hadTurnErr atomic.Bool
	offEv := sess.On(func(ev core.LoggedEvent) {
		switch ev.Type {
		case core.EventTextDelta:
			_, _ = io.WriteString(pio.Stdout, ev.Text)
		case core.EventToolCall:
			_, _ = fmt.Fprintf(pio.Stderr, "\n[tool] %s %s\n", ev.Name, string(ev.Input))
		case core.EventApprovalRequest:
			sess.Approve(ev.ID, core.ApprovalResponse{Allow: false})
		case core.EventProviderChanged:
			if rec != nil {
				rec.UpdateProvider(ev.Provider, ev.Model)
			}
		case core.EventError:
			hadTurnErr.Store(true)
			_, _ = fmt.Fprintf(pio.Stderr, "\n[error] %s\n", ev.Message)
		}
	})
	defer offEv()

	runCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if err := sess.Send(runCtx, *args.prompt); err != nil {
		if rec != nil {
			rec.Stop()
		}
		return fail(err.Error(), 1)
	}
	_, _ = io.WriteString(pio.Stdout, "\n")

	if rec != nil {
		rec.Stop()
	}
	if hadTurnErr.Load() {
		return 1
	}
	return 0
}

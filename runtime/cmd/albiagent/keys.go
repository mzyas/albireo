package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
	"golang.org/x/term"
)

var errCancelled = errors.New("cancelled")

const keysHelpTemplate = `albiagent keys — manage the API keys in the encrypted vault without the panel

Usage:
  albiagent keys [status]            show the vault and what is stored per provider
  albiagent keys set <provider>      store the API key for %s or any custom provider in providers.json
      --base-url <url>             custom endpoint ("" goes back to the default)
      --model <id>                 default model ("" goes back to the provider default)
      --keep-key                   leave the key alone; change only --base-url / --model
  albiagent keys clear <provider>    remove the stored key (base URL and model stay)
  albiagent keys --help

The key is never taken as an argument, which would leave it in shell history and the
process list: ` + "`set`" + ` asks for it without echo, or reads it from stdin when stdin is not
a terminal (albiagent keys set openai < key.txt). A passphrase-protected vault needs a
terminal to enter the passphrase. A kernel that is already running picks up changes
after a restart.
`

func keysHelp() string {
	return fmt.Sprintf(keysHelpTemplate, strings.Join(vault.BuiltinProviderIDs, " | "))
}

// KeysIO abstracts terminal/stream I/O for `albiagent keys` so tests can drive it cleanly.
type KeysIO struct {
	Stdout       func(text string)
	Stderr       func(text string)
	Interactive  bool
	PromptHidden func(question string) (string, error)
	ReadStdin    func() (string, error)
}

// ProcessKeysIO returns a KeysIO wired to the current process's stdin/stdout/stderr.
func ProcessKeysIO() KeysIO {
	return KeysIO{
		Stdout:       func(text string) { _, _ = io.WriteString(os.Stdout, text) },
		Stderr:       func(text string) { _, _ = io.WriteString(os.Stderr, text) },
		Interactive:  term.IsTerminal(int(os.Stdin.Fd())),
		PromptHidden: promptHiddenStdin,
		ReadStdin:    func() (string, error) { return readLimitedStdin(64 * 1024) },
	}
}

func promptHiddenStdin(question string) (string, error) {
	_, _ = io.WriteString(os.Stderr, question)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	_, _ = io.WriteString(os.Stderr, "\n")
	if err != nil {
		return "", errCancelled
	}
	defer fsutil.ZeroBytes(b)
	return string(b), nil
}

func readLimitedStdin(limit int) (string, error) {
	lr := io.LimitReader(os.Stdin, int64(limit)+1)
	b, err := io.ReadAll(lr)
	if err != nil {
		fsutil.ZeroBytes(b)
		return "", err
	}
	if len(b) > limit {
		fsutil.ZeroBytes(b)
		return "", fmt.Errorf("stdin is larger than %d bytes", limit)
	}
	defer fsutil.ZeroBytes(b)
	return string(b), nil
}

type keysArgs struct {
	baseURL     *string
	model       *string
	keepKey     bool
	help        bool
	positionals []string
}

type usageErr struct{ msg string }

func (e *usageErr) Error() string { return e.msg }

type failureErr struct{ msg string }

func (e *failureErr) Error() string { return e.msg }

func parseKeysArgs(argv []string) (keysArgs, error) {
	var out keysArgs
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
		if arg == "-h" || arg == "--help" {
			out.help = true
			continue
		}
		if arg == "--keep-key" {
			out.keepKey = true
			continue
		}
		if strings.HasPrefix(arg, "--keep-key=") {
			return keysArgs{}, &usageErr{"option `--keep-key` does not take an argument"}
		}
		if arg == "--base-url" || arg == "--model" {
			if i+1 >= len(argv) {
				return keysArgs{}, &usageErr{fmt.Sprintf("option `%s <value>` argument missing", arg)}
			}
			i++
			val := argv[i]
			if arg == "--base-url" {
				out.baseURL = &val
			} else {
				out.model = &val
			}
			continue
		}
		if strings.HasPrefix(arg, "--base-url=") {
			val := strings.TrimPrefix(arg, "--base-url=")
			out.baseURL = &val
			continue
		}
		if strings.HasPrefix(arg, "--model=") {
			val := strings.TrimPrefix(arg, "--model=")
			out.model = &val
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, _, _ := strings.Cut(arg, "=")
			return keysArgs{}, &usageErr{fmt.Sprintf("unknown option `%s`", name)}
		}
		return keysArgs{}, &usageErr{fmt.Sprintf("unknown option `%s`", arg)}
	}
	return out, nil
}

// RunKeysCommand executes `albiagent keys ...` and returns the process exit code.
func RunKeysCommand(
	argv []string,
	io KeysIO,
	openVault func(context.Context) (*vault.VaultStore, error),
	openConfig func(dir string) *vault.ProviderConfigStore,
) int {
	ctx := context.Background()
	if openVault == nil {
		openVault = func(c context.Context) (*vault.VaultStore, error) {
			return vault.Open(c, vault.VaultStoreOptions{})
		}
	}
	if openConfig == nil {
		openConfig = func(dir string) *vault.ProviderConfigStore {
			return vault.OpenProviderConfig(vault.ProviderConfigStoreOptions{Dir: dir})
		}
	}

	var vstore *vault.VaultStore
	defer func() {
		if vstore != nil {
			vstore.Lock()
		}
	}()

	err := func() error {
		parsed, err := parseKeysArgs(argv)
		if err != nil {
			return err
		}
		command := "status"
		var provider *string
		var extra []string
		if len(parsed.positionals) > 0 {
			command = parsed.positionals[0]
		}
		if len(parsed.positionals) > 1 {
			provider = &parsed.positionals[1]
		}
		if len(parsed.positionals) > 2 {
			extra = parsed.positionals[2:]
		}

		if parsed.help || command == "help" {
			io.Stdout(keysHelp())
			return nil
		}
		// Never echo extra arguments: the most likely one is a key pasted onto the command line.
		if len(extra) > 0 {
			return &usageErr{"too many arguments (the API key is not taken as an argument; see --help)"}
		}
		setOnly := parsed.baseURL != nil || parsed.model != nil || parsed.keepKey
		if command != "set" && setOnly {
			return &usageErr{"--base-url, --model and --keep-key only apply to `set`"}
		}

		if command == "status" {
			if provider != nil {
				return &usageErr{"`status` takes no provider"}
			}
			vstore, err = openVault(ctx)
			if err != nil {
				return err
			}
			cfg := openConfig(vstore.Dir())
			mgr := vault.NewSecretManager(vault.SecretManagerOptions{Vault: vstore, Config: cfg})
			return keysStatus(ctx, mgr, io)
		}

		if command != "set" && command != "clear" {
			return &usageErr{fmt.Sprintf("unknown command %q", command)}
		}
		if provider == nil {
			return &usageErr{fmt.Sprintf("`%s` needs a provider", command)}
		}
		if command == "set" && parsed.keepKey && parsed.baseURL == nil && parsed.model == nil {
			return &usageErr{"--keep-key leaves nothing to change without --base-url or --model"}
		}

		vstore, err = openVault(ctx)
		if err != nil {
			return err
		}
		cfg := openConfig(vstore.Dir())
		if !cfg.Has(*provider) {
			extraMsg := ""
			if cfgErr := cfg.Error(); cfgErr != "" {
				extraMsg = fmt.Sprintf(" (%s)", cfgErr)
			}
			return &usageErr{fmt.Sprintf("unknown provider %q (expected %s)%s", *provider, strings.Join(cfg.IDs(), " | "), extraMsg)}
		}
		mgr := vault.NewSecretManager(vault.SecretManagerOptions{Vault: vstore, Config: cfg})
		if command == "set" {
			return keysSet(ctx, mgr, io, *provider, parsed.baseURL, parsed.model, parsed.keepKey)
		}
		return keysClear(ctx, mgr, io, *provider)
	}()

	if err == nil {
		return 0
	}
	var uerr *usageErr
	if errors.As(err, &uerr) {
		io.Stderr(fmt.Sprintf("albiagent keys: %s\nRun \"albiagent keys --help\" for usage.\n", uerr.msg))
		return 2
	}
	if errors.Is(err, errCancelled) {
		io.Stderr("albiagent keys: cancelled\n")
		return 130
	}
	var ferr *failureErr
	var verr *vault.Error
	if errors.As(err, &ferr) || errors.As(err, &verr) {
		io.Stderr(fmt.Sprintf("albiagent keys: %s\n", err.Error()))
		return 1
	}
	io.Stderr(fmt.Sprintf("albiagent keys: %s\n", err.Error()))
	return 1
}

func keysStatus(ctx context.Context, mgr *vault.SecretManager, io KeysIO) error {
	v := mgr.Vault
	if v.State() == vault.StateLocked && v.Protection() == vault.ProtectionPassphrase && v.Error() == "" && io.Interactive {
		if err := keysUnlock(ctx, mgr, io); err != nil {
			return err
		}
	}
	io.Stdout(formatVaultStatus(mgr.Status(), v.File()))
	return nil
}

func keysSet(
	ctx context.Context,
	mgr *vault.SecretManager,
	io KeysIO,
	provider string,
	baseURL *string,
	model *string,
	keepKey bool,
) error {
	if err := prepareVaultWrite(ctx, mgr, io); err != nil {
		return err
	}
	var apiKeyPtr *string
	if !keepKey {
		rawKey, err := readAPIKeyInput(io, provider)
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(rawKey)
		if trimmed == "" {
			return &failureErr{"no API key given; nothing was changed"}
		}
		apiKeyPtr = &trimmed
	}
	st, err := mgr.SetProvider(ctx, vault.ProviderUpdate{
		Provider: provider,
		APIKey:   apiKeyPtr,
		BaseURL:  baseURL,
		Model:    model,
	})
	if err != nil {
		return err
	}
	if view, ok := st.Providers[provider]; ok {
		io.Stdout(fmt.Sprintf("Saved. %s\n", formatProviderLine(provider, view, len(provider))))
	}
	return nil
}

func keysClear(ctx context.Context, mgr *vault.SecretManager, io KeysIO, provider string) error {
	if mgr.Vault.State() != vault.StateUninitialized {
		if err := prepareVaultWrite(ctx, mgr, io); err != nil {
			return err
		}
	}
	if !mgr.Status().Providers[provider].HasKey {
		io.Stdout(fmt.Sprintf("No %s key is stored.\n", provider))
		return nil
	}
	if _, err := mgr.SetProvider(ctx, vault.ProviderUpdate{Provider: provider, ClearAPIKey: true}); err != nil {
		return err
	}
	io.Stdout(fmt.Sprintf("Removed the %s key.\n", provider))
	return nil
}

func prepareVaultWrite(ctx context.Context, mgr *vault.SecretManager, io KeysIO) error {
	v := mgr.Vault
	if errMsg := v.Error(); errMsg != "" {
		return &failureErr{errMsg}
	}
	if v.State() == vault.StateUnlocked {
		return nil
	}
	if v.State() == vault.StateUninitialized && v.Protection() == vault.ProtectionOSKeychain {
		return nil
	}
	if !io.Interactive {
		if v.State() == vault.StateUninitialized {
			return &failureErr{"no OS credential store is available, so the new vault needs a passphrase; run this in a terminal"}
		}
		return &failureErr{"the vault is protected by a passphrase; run this in a terminal to enter it"}
	}
	return keysUnlock(ctx, mgr, io)
}

func keysUnlock(ctx context.Context, mgr *vault.SecretManager, io KeysIO) error {
	if mgr.Vault.State() == vault.StateUninitialized {
		io.Stderr(fmt.Sprintf(
			"No OS credential store is available here, so the vault will be encrypted with a passphrase (at least %d characters). Albiagent cannot recover it if you forget it.\n",
			vault.MinPassphrase,
		))
		pass1, err := io.PromptHidden("New vault passphrase: ")
		if err != nil {
			return err
		}
		pass2, err := io.PromptHidden("Repeat the passphrase: ")
		if err != nil {
			return err
		}
		if pass1 != pass2 {
			return &failureErr{"the passphrases do not match; nothing was changed"}
		}
		_, err = mgr.Unlock(ctx, pass1)
		return err
	}
	pass, err := io.PromptHidden("Vault passphrase: ")
	if err != nil {
		return err
	}
	_, err = mgr.Unlock(ctx, pass)
	return err
}

func readAPIKeyInput(io KeysIO, provider string) (string, error) {
	if io.Interactive {
		return io.PromptHidden(fmt.Sprintf("API key for %s: ", provider))
	}
	io.Stderr(fmt.Sprintf("Reading the %s API key from stdin…\n", provider))
	val, err := io.ReadStdin()
	if err != nil {
		return "", &failureErr{fmt.Sprintf("could not read the API key from stdin: %s", err.Error())}
	}
	return val, nil
}

func formatVaultStatus(s vault.SecretsStatus, file string) string {
	lines := []string{
		fmt.Sprintf("Vault: %s", describeVault(s)),
		fmt.Sprintf("File:  %s", file),
	}
	if s.ConfigError != "" {
		lines = append(lines, fmt.Sprintf("Providers: %s", s.ConfigError))
	}
	if s.State == vault.StateUnlocked {
		width := 1
		for _, id := range s.ProviderOrder {
			if len(id) > width {
				width = len(id)
			}
		}
		for _, id := range s.ProviderOrder {
			if view, ok := s.Providers[id]; ok {
				lines = append(lines, "  "+formatProviderLine(id, view, width))
			}
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func describeVault(s vault.SecretsStatus) string {
	if s.Error != "" {
		return fmt.Sprintf("cannot be opened. %s", s.Error)
	}
	holder := "encrypted with a passphrase"
	if s.Protection == vault.ProtectionOSKeychain {
		kc := "the OS credential store"
		if s.Keychain != nil {
			kc = *s.Keychain
		}
		holder = fmt.Sprintf("master key held by %s", kc)
	}
	switch s.State {
	case vault.StateUninitialized:
		return fmt.Sprintf("not created yet; `albiagent keys set <provider>` creates it (%s)", holder)
	case vault.StateLocked:
		return fmt.Sprintf("locked, %s", holder)
	default:
		return fmt.Sprintf("unlocked, %s", holder)
	}
}

func formatProviderLine(id string, p vault.ProviderSecretView, width int) string {
	keyState := "no key"
	if p.HasKey && p.KeyHint != nil {
		keyState = "key " + *p.KeyHint
	} else if p.Auth == types.AuthModeNone {
		keyState = "no key needed"
	}
	parts := []string{keyState}
	if p.BaseURL != "" {
		parts = append(parts, "base URL "+p.BaseURL)
	}
	if p.Model != "" {
		parts = append(parts, "model "+p.Model)
	}
	if p.Problem != "" {
		parts = append(parts, "unusable: "+p.Problem)
	}
	paddedID := id
	if len(id) < width {
		paddedID += strings.Repeat(" ", width-len(id))
	}
	return fmt.Sprintf("%s  %s", paddedID, strings.Join(parts, " · "))
}

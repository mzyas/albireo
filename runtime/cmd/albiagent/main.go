package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/store"
	"golang.org/x/term"
)

const version = "0.0.1-go-phase5"

const rootHelp = `albiagent — provider-neutral coding agent (Go runtime, Phase 5)

Usage: albiagent [options]
       albiagent keys [status | set <provider> | clear <provider>]   (see albiagent keys --help)
       albiagent sessions [list | delete <id>]                      (see albiagent sessions --help)
  In an interactive terminal (TTY), starts the terminal UI (TUI) by default.
  With --web (or when not a TTY), starts the kernel and prints the URL of the GUI panel.

API keys live in an encrypted vault in your user config dir; custom provider endpoints
live in providers.json beside it. Manage both under "API Keys" in the panel or with
` + "`albiagent keys`" + `. Environment variables are not read for credentials.
Conversations are saved there too (never inside a workspace).

  -p, --provider <id>   anthropic | openai | <custom> (default: anthropic, or the resumed session's)
  -m, --model <id>      model id                      (default: provider default, or the resumed session's)
      --cwd <dir>       workspace root                (default: current dir)
      --tui             start the interactive terminal UI (requires a TTY)
      --web             start the browser GUI panel server instead of the TUI
      --port <n>        panel port (with --web)       (default: random free port)
      --no-panel        with --prompt: do not start the panel server
      --yolo            auto-approve write + exec tools (use with care)
      --prompt <text>   run one prompt headlessly, print the result, exit
  -c, --continue        continue the latest saved session of this workspace
      --resume <id>     continue a saved session (ids: albiagent sessions)
      --no-save         do not save this conversation (it can still continue a saved one without changing it)
  -h, --help
  -v, --version
`

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "keys":
			return RunKeysCommand(args[1:], ProcessKeysIO(), nil, nil)
		case "sessions":
			cwd, err := os.Getwd()
			if err != nil {
				cwd = "."
			}
			ioWrap := SessionsIO{
				Stdout: func(text string) { _, _ = io.WriteString(stdout, text) },
				Stderr: func(text string) { _, _ = io.WriteString(stderr, text) },
			}
			return RunSessionsCommand(args[1:], ioWrap, store.NewSessionStore(fsutil.DefaultSessionsDir()), cwd)
		}
	}

	parsed, err := parseRootArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "albiagent: %s\n", err.Error())
		return 2
	}
	if parsed.help {
		_, _ = io.WriteString(stdout, rootHelp)
		return 0
	}
	if parsed.version {
		_, _ = fmt.Fprintf(stdout, "albiagent %s\n", version)
		return 0
	}
	if parsed.continueLast && parsed.resume != nil {
		_, _ = io.WriteString(stderr, "albiagent: --continue and --resume cannot be used together\n")
		return 2
	}

	isTTY := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	mode, err := ResolveCLIMode(parsed, isTTY)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "albiagent: %s\n", err.Error())
		return 2
	}

	switch mode {
	case ModePrompt:
		return RunPromptCommand(context.Background(), parsed, defaultPromptIO(stdout, stderr))
	case ModeWeb:
		return RunWebCommand(context.Background(), parsed, defaultWebIO(stdout, stderr))
	case ModeTUI:
		return RunTuiCommand(context.Background(), parsed, defaultTuiIO(stderr))
	default:
		_, _ = fmt.Fprintf(stderr, "albiagent: unsupported mode %q\n", mode)
		return 2
	}
}

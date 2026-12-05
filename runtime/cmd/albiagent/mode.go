package main

import (
	"fmt"
	"strconv"
	"strings"
)

// CLIMode selects which execution mode `albiagent` enters.
type CLIMode string

const (
	ModePrompt CLIMode = "prompt"
	ModeTUI    CLIMode = "tui"
	ModeWeb    CLIMode = "web"
)

// ResolveCLIMode resolves the execution mode from CLI flags and terminal interactivity.
func ResolveCLIMode(args rootCLIArgs, isTTY bool) (CLIMode, error) {
	if args.tui && args.web {
		return "", fmt.Errorf("--tui and --web cannot be used together")
	}
	if args.prompt != nil && args.tui {
		return "", fmt.Errorf("--tui cannot be used together with --prompt")
	}
	if args.prompt != nil && args.web {
		return "", fmt.Errorf("--web cannot be used together with --prompt")
	}
	if args.noPanel && args.web {
		return "", fmt.Errorf("--no-panel and --web cannot be used together")
	}
	if args.noPanel && args.prompt == nil {
		return "", fmt.Errorf("--no-panel only makes sense together with --prompt (otherwise there is nothing to serve)")
	}
	if args.tui && !isTTY {
		return "", fmt.Errorf("--tui requires an interactive terminal (TTY)")
	}

	var mode CLIMode
	switch {
	case args.prompt != nil:
		mode = ModePrompt
	case args.web:
		mode = ModeWeb
	case args.tui:
		mode = ModeTUI
	case isTTY:
		mode = ModeTUI
	default:
		mode = ModeWeb
	}

	if mode == ModeTUI && args.port != nil {
		return "", fmt.Errorf("--port cannot be used in TUI mode (pass --web to start the browser panel server)")
	}
	return mode, nil
}

// ParsePort parses an optional --port argument, accepting integers in [0, 65535].
func ParsePort(raw *string) (int, error) {
	if raw == nil {
		return 0, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return 0, fmt.Errorf("--port must be an integer between 0 and 65535")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 65535 {
		return 0, fmt.Errorf("--port must be an integer between 0 and 65535")
	}
	return n, nil
}

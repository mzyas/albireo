package tui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// CommandSpec describes a local slash command handled directly by TUI.
type CommandSpec struct {
	Name    string
	Summary string
	Usage   string
}

// Commands lists all supported local slash commands in display order.
var Commands = []CommandSpec{
	{Name: "model", Usage: "/model [provider] [model]", Summary: "Show or switch provider / model"},
	{Name: "new", Summary: "Start a new session"},
	{Name: "retry", Summary: "Run the last turn again"},
	{Name: "compact", Usage: "/compact [instructions]", Summary: "Compact earlier conversation history"},
	{Name: "clear", Summary: "Clear the active conversation branch"},
	{Name: "context", Summary: "Show workspace, instructions, skills, and token usage"},
	{Name: "help", Summary: "List slash commands and keyboard shortcuts"},
	{Name: "exit", Summary: "Exit Albiagent TUI (alias: /quit)"},
}

var commandAliases = map[string]string{
	"quit": "exit",
}

var commandPattern = regexp.MustCompile(`(?is)^/([a-z]+)(?:\s+(.*))?$`)

// ParsedCommand is a validated local slash command and its arguments.
type ParsedCommand struct {
	Name    string
	Args    []string
	RawArgs string
}

// ParseCommand parses a local slash command or returns nil for ordinary messages (such as /usr/bin/env).
func ParseCommand(text string) *ParsedCommand {
	m := commandPattern.FindStringSubmatch(strings.TrimSpace(text))
	if len(m) == 0 {
		return nil
	}
	rawName := strings.ToLower(m[1])
	name := rawName
	if alias, ok := commandAliases[rawName]; ok {
		name = alias
	}
	if !slices.ContainsFunc(Commands, func(c CommandSpec) bool { return c.Name == name }) {
		return nil
	}
	rawArgs := ""
	if len(m) > 2 {
		rawArgs = strings.TrimSpace(m[2])
	}
	var args []string
	if rawArgs != "" {
		args = strings.Fields(rawArgs)
	}
	return &ParsedCommand{
		Name:    name,
		Args:    args,
		RawArgs: rawArgs,
	}
}

// MatchCommands returns commands matching query, ordering prefix matches first.
func MatchCommands(query string) []CommandSpec {
	q := strings.ToLower(query)
	var starts, contains []CommandSpec
	for _, c := range Commands {
		if strings.HasPrefix(c.Name, q) {
			starts = append(starts, c)
		} else if strings.Contains(c.Name, q) {
			contains = append(contains, c)
		}
	}
	return append(starts, contains...)
}

// ModelRequest represents the parsed outcome of `/model [provider] [model]`.
type ModelRequest struct {
	Show     bool
	Provider string
	Model    string
	Error    string
}

// ResolveModelArgs parses arguments to `/model`.
func ResolveModelArgs(args []string, providers []string, current string) ModelRequest {
	if len(args) == 0 {
		return ModelRequest{Show: true}
	}
	if len(args) > 2 {
		return ModelRequest{Error: "Usage: /model [provider] [model]"}
	}
	first := args[0]
	if len(args) == 2 {
		if !slices.Contains(providers, first) {
			return ModelRequest{
				Error: fmt.Sprintf(`Unknown provider %q. Available: %s`, first, strings.Join(providers, ", ")),
			}
		}
		return ModelRequest{Provider: first, Model: args[1]}
	}
	if slices.Contains(providers, first) {
		return ModelRequest{Provider: first}
	}
	return ModelRequest{Provider: current, Model: first}
}

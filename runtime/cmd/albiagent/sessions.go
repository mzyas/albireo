package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/store"
)

const sessionsHelp = `albiagent sessions — list and delete saved conversations

Usage: albiagent sessions [list] [--all] [--cwd <dir>]
       albiagent sessions delete <id>

Conversations are saved automatically, in your user config dir (outside every workspace).
Continue one with ` + "`albiagent --continue`" + ` (the latest of this workspace) or ` + "`albiagent --resume <id>`" + `.

  list              show saved sessions of this workspace, newest first (the default command)
      --all         show the sessions of every workspace
      --cwd <dir>   the workspace to list         (default: current dir)
  delete <id>       delete a saved session for good
  -h, --help
`

// SessionsIO captures output streams for `albiagent sessions`.
type SessionsIO struct {
	Stdout func(text string)
	Stderr func(text string)
}

type sessionsArgs struct {
	all         bool
	cwd         *string
	help        bool
	positionals []string
}

func parseSessionsArgs(argv []string) (sessionsArgs, error) {
	var out sessionsArgs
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
		case arg == "--all":
			out.all = true
		case arg == "--cwd":
			if i+1 >= len(argv) {
				return sessionsArgs{}, fmt.Errorf("option `--cwd <dir>` argument missing")
			}
			i++
			v := argv[i]
			out.cwd = &v
		case strings.HasPrefix(arg, "--cwd="):
			v := strings.TrimPrefix(arg, "--cwd=")
			out.cwd = &v
		default:
			name, _, _ := strings.Cut(arg, "=")
			return sessionsArgs{}, fmt.Errorf("unknown option `%s`", name)
		}
	}
	return out, nil
}

// FormatTime formats epoch milliseconds as local `YYYY-MM-DD HH:MM`.
func FormatTime(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format("2006-01-02 15:04")
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// FormatSessionList renders saved sessions as an aligned table.
func FormatSessionList(sessions []store.SessionMeta, showWorkspace bool) string {
	idWidth := 2
	for _, s := range sessions {
		if len(s.ID) > idWidth {
			idWidth = len(s.ID)
		}
	}
	row := func(id, tm, count, workspace, title string) string {
		paddedID := id
		if len(id) < idWidth {
			paddedID += strings.Repeat(" ", idWidth-len(id))
		}
		paddedTime := tm
		if len(tm) < 16 {
			paddedTime += strings.Repeat(" ", 16-len(tm))
		}
		paddedCount := count
		if len(count) < 4 {
			paddedCount = strings.Repeat(" ", 4-len(count)) + count
		}
		wsPart := ""
		if showWorkspace {
			wsPart = workspace + "  "
		}
		return strings.TrimRight(fmt.Sprintf("%s  %s  %s  %s%s", paddedID, paddedTime, paddedCount, wsPart, title), " \t")
	}

	lines := []string{row("ID", "UPDATED", "MSGS", "WORKSPACE", "TITLE")}
	for _, s := range sessions {
		title := s.Title
		if title == "" {
			title = "(untitled)"
		}
		lines = append(lines, row(s.ID, FormatTime(s.UpdatedAt), strconv.Itoa(s.MessageCount), s.Cwd, clipRunes(title, 60)))
	}
	return strings.Join(lines, "\n") + "\n"
}

// RunSessionsCommand executes `albiagent sessions ...` and returns the exit code.
func RunSessionsCommand(argv []string, io SessionsIO, st *store.SessionStore, defaultCwd string) int {
	parsed, err := parseSessionsArgs(argv)
	if err != nil {
		io.Stderr(fmt.Sprintf("albiagent: %s\n", err.Error()))
		return 2
	}
	if parsed.help {
		io.Stdout(sessionsHelp)
		return 0
	}
	command := "list"
	var rest []string
	if len(parsed.positionals) > 0 {
		command = parsed.positionals[0]
		rest = parsed.positionals[1:]
	}

	switch command {
	case "list":
		if len(rest) > 0 {
			io.Stderr("albiagent: sessions list takes no arguments\n")
			return 2
		}
		rawCwd := defaultCwd
		if parsed.cwd != nil {
			rawCwd = *parsed.cwd
		}
		cwd, err := filepath.Abs(rawCwd)
		if err != nil {
			cwd = filepath.Clean(rawCwd)
		}
		var filter store.ListFilter
		if !parsed.all {
			filter.Cwd = cwd
		}
		sessions, err := st.List(filter)
		if err != nil {
			io.Stderr(fmt.Sprintf("albiagent: %s\n", storeErrMessage(err)))
			return 1
		}
		if len(sessions) == 0 {
			if parsed.all {
				io.Stdout("No saved sessions.\n")
			} else {
				io.Stdout(fmt.Sprintf("No saved sessions for %s. Use --all to see every workspace.\n", cwd))
			}
			return 0
		}
		io.Stdout(FormatSessionList(sessions, parsed.all))
		return 0

	case "delete":
		if len(rest) != 1 {
			io.Stderr("albiagent: usage: albiagent sessions delete <id>\n")
			return 2
		}
		id := rest[0]
		if err := st.Delete(id); err != nil {
			io.Stderr(fmt.Sprintf("albiagent: %s\n", storeErrMessage(err)))
			return 1
		}
		io.Stdout(fmt.Sprintf("Deleted session %s.\n", id))
		return 0

	default:
		io.Stderr(fmt.Sprintf("albiagent: unknown sessions command %q (see albiagent sessions --help)\n", command))
		return 2
	}
}

func storeErrMessage(err error) string {
	var se *store.Error
	if errors.As(err, &se) {
		return se.Message
	}
	return "could not read the saved sessions"
}

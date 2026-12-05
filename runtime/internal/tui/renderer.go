package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// CursorPos specifies a zero-based physical row and column inside the live region.
type CursorPos struct {
	Row int
	Col int
}

// RenderFrame describes one screen update for ScreenRenderer.
type RenderFrame struct {
	CommitLines []string
	LiveLines   []string
	Cursor      *CursorPos
}

// ScreenRenderer renders committed history into the terminal's primary scrollback
// buffer and updates the bounded bottom live region via line-level ANSI diffs.
type ScreenRenderer struct {
	terminal      TerminalIO
	prevLines     []string
	prevCursorRow int
	prevWidth     int
	prevRows      int
}

// NewScreenRenderer binds a ScreenRenderer to terminal.
func NewScreenRenderer(terminal TerminalIO) *ScreenRenderer {
	return &ScreenRenderer{terminal: terminal}
}

func flattenInlineLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// liveRegionRows is the most rows the bottom region may take; anything above that is cut off.
func liveRegionRows(rows int) int {
	return max(4, max(4, rows)-1)
}

// Render writes the minimal terminal control sequences required to transition to frame.
func (r *ScreenRenderer) Render(frame RenderFrame) {
	width := max(10, r.terminal.Columns())
	rows := max(4, r.terminal.Rows())
	maxLive := liveRegionRows(rows)

	commits := make([]string, len(frame.CommitLines))
	for i, line := range frame.CommitLines {
		commits[i] = TruncateWidth(flattenInlineLine(line), width)
	}

	live := make([]string, len(frame.LiveLines))
	for i, line := range frame.LiveLines {
		live[i] = TruncateWidth(flattenInlineLine(line), width)
	}

	var cursor *CursorPos
	if frame.Cursor != nil {
		cp := *frame.Cursor
		cursor = &cp
	}

	if len(live) > maxLive {
		dropped := len(live) - maxLive
		kept := make([]string, len(live)-dropped)
		copy(kept, live[dropped:])
		kept[0] = TruncateWidth(fmt.Sprintf("… (%d lines above)", dropped+1), width)
		live = kept
		if cursor != nil {
			cursor.Row -= dropped
			if cursor.Row <= 0 || cursor.Row >= len(live) {
				cursor = nil
			}
		}
	}

	var out strings.Builder
	out.WriteString(BSU)
	out.WriteString(HIDE_CURSOR)

	sizeChanged := (r.prevWidth != 0 && r.prevWidth != width) || (r.prevRows != 0 && r.prevRows != rows)
	curRow := r.prevCursorRow

	if len(commits) > 0 || len(r.prevLines) == 0 || sizeChanged {
		up := min(curRow, max(0, rows-1))
		if len(r.prevLines) > 0 && up > 0 {
			out.WriteString("\x1b[" + strconv.Itoa(up) + "A")
		}
		out.WriteString("\r\x1b[J")
		if len(commits) > 0 {
			out.WriteString(strings.Join(commits, "\n"))
			out.WriteByte('\n')
		}
		if len(live) > 0 {
			out.WriteString(strings.Join(live, "\n"))
		}
		curRow = max(0, len(live)-1)
	} else {
		pLen := len(r.prevLines)
		lLen := len(live)
		if !slices.Equal(r.prevLines, live) {
			allocatedBottom := pLen - 1
			moveTo := func(target int) {
				if target == curRow {
					return
				}
				if target < curRow {
					out.WriteString("\x1b[" + strconv.Itoa(curRow-target) + "A")
					curRow = target
					return
				}
				if target <= allocatedBottom {
					out.WriteString("\x1b[" + strconv.Itoa(target-curRow) + "B")
					curRow = target
					return
				}
				if curRow < allocatedBottom {
					out.WriteString("\x1b[" + strconv.Itoa(allocatedBottom-curRow) + "B")
				}
				out.WriteString(strings.Repeat("\n", target-allocatedBottom))
				allocatedBottom = target
				curRow = target
			}

			for i := 0; i < lLen; i++ {
				if i < pLen && r.prevLines[i] == live[i] {
					continue
				}
				moveTo(i)
				out.WriteByte('\r')
				out.WriteString(live[i])
				out.WriteString("\x1b[K")
			}
			if lLen < pLen {
				moveTo(lLen)
				out.WriteString("\r\x1b[J")
			}
		}
	}

	nextCursorRow := max(0, len(live)-1)
	if cursor != nil && len(live) > 0 {
		targetRow := max(0, min(len(live)-1, cursor.Row))
		targetCol := max(0, min(width-1, cursor.Col))
		if targetRow < curRow {
			out.WriteString("\x1b[" + strconv.Itoa(curRow-targetRow) + "A")
		} else if targetRow > curRow {
			out.WriteString("\x1b[" + strconv.Itoa(targetRow-curRow) + "B")
		}
		out.WriteByte('\r')
		if targetCol > 0 {
			out.WriteString("\x1b[" + strconv.Itoa(targetCol) + "C")
		}
		out.WriteString(SHOW_CURSOR)
		nextCursorRow = targetRow
	} else {
		endRow := max(0, len(live)-1)
		if endRow < curRow {
			out.WriteString("\x1b[" + strconv.Itoa(curRow-endRow) + "A")
		} else if endRow > curRow {
			out.WriteString("\x1b[" + strconv.Itoa(endRow-curRow) + "B")
		}
		out.WriteByte('\r')
		nextCursorRow = endRow
	}

	out.WriteString(ESU)
	r.terminal.Write(out.String())

	r.prevLines = live
	r.prevCursorRow = nextCursorRow
	r.prevWidth = width
	r.prevRows = rows
}

// Finalize moves past the live zone onto a clean new line so the shell prompt never overwrites TUI output.
func (r *ScreenRenderer) Finalize() {
	if len(r.prevLines) > 0 {
		tail := len(r.prevLines) - 1
		down := tail - r.prevCursorRow
		move := ""
		if down > 0 {
			move = "\x1b[" + strconv.Itoa(down) + "B"
		}
		r.terminal.Write(move + "\r\n" + SHOW_CURSOR + RESET)
	} else {
		r.terminal.Write(SHOW_CURSOR + RESET)
	}
	r.prevLines = nil
	r.prevCursorRow = 0
	r.prevWidth = 0
	r.prevRows = 0
}

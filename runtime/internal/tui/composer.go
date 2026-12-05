package tui

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TriggerKind distinguishes `@file` mentions from leading `/command` triggers.
type TriggerKind string

const (
	TriggerMention TriggerKind = "mention"
	TriggerCommand TriggerKind = "command"
)

// Trigger locates a completion token under the composer caret.
type Trigger struct {
	Kind  TriggerKind
	Query string
	Start int
	End   int
}

// ActiveTrigger returns the `@file` or `/command` token under caret, or nil if none.
func ActiveTrigger(text string, caret int) *Trigger {
	if caret < 0 {
		caret = 0
	}
	if caret > len(text) {
		caret = len(text)
	}
	start := caret
	for start > 0 {
		r, w := utf8.DecodeLastRuneInString(text[:start])
		if w == 0 || unicode.IsSpace(r) {
			break
		}
		start -= w
	}
	end := caret
	for end < len(text) {
		r, w := utf8.DecodeRuneInString(text[end:])
		if w == 0 || unicode.IsSpace(r) {
			break
		}
		end += w
	}
	word := text[start:caret]
	if strings.HasPrefix(word, "@") {
		return &Trigger{
			Kind:  TriggerMention,
			Query: strings.TrimPrefix(word[1:], `"`),
			Start: start,
			End:   end,
		}
	}
	if strings.HasPrefix(word, "/") && start == 0 {
		return &Trigger{
			Kind:  TriggerCommand,
			Query: word[1:],
			Start: start,
			End:   end,
		}
	}
	return nil
}

// ApplyCompletion replaces the triggered token and ensures a trailing space separator.
func ApplyCompletion(text string, trigger Trigger, replacement string) (nextText string, nextCaret int) {
	after := text[trigger.End:]
	space := " "
	if strings.HasPrefix(after, " ") {
		space = ""
	}
	next := text[:trigger.Start] + replacement + space + after
	return next, trigger.Start + len(replacement) + 1
}

// FormatMention formats a workspace relative path for `@` insertion, quoting paths with spaces.
func FormatMention(filePath string) string {
	if strings.IndexFunc(filePath, unicode.IsSpace) >= 0 {
		return `@"` + filePath + `"`
	}
	return "@" + filePath
}

type caretPos struct {
	offset int
	col    int
}

type visualRow struct {
	logicalIndex int
	text         string
	positions    []caretPos
}

type byteRange struct {
	start int
	end   int
}

func graphemeRanges(text string) []byteRange {
	if text == "" {
		return nil
	}
	segs := SegmentGraphemes(text)
	ranges := make([]byteRange, 0, len(segs))
	offset := 0
	for _, g := range segs {
		ranges = append(ranges, byteRange{start: offset, end: offset + len(g)})
		offset += len(g)
	}
	return ranges
}

func buildVisualRows(text string, prefixWidth, contentWidth int) []visualRow {
	safeW := max(2, contentWidth)
	logical := strings.Split(text, "\n")
	rows := make([]visualRow, 0, len(logical))
	lineStartOffset := 0

	for li, line := range logical {
		graphemes := SegmentGraphemes(line)
		var rowText strings.Builder
		rowW := 0
		positions := []caretPos{{offset: lineStartOffset, col: prefixWidth}}
		offset := lineStartOffset

		for _, g := range graphemes {
			gw := GraphemeWidth(g)
			if rowW > 0 && rowW+gw > safeW {
				rows = append(rows, visualRow{
					logicalIndex: li,
					text:         rowText.String(),
					positions:    positions,
				})
				rowText.Reset()
				rowW = 0
				positions = []caretPos{{offset: offset, col: prefixWidth}}
			}
			rowText.WriteString(g)
			rowW += gw
			offset += len(g)
			positions = append(positions, caretPos{offset: offset, col: prefixWidth + rowW})
		}

		rows = append(rows, visualRow{
			logicalIndex: li,
			text:         rowText.String(),
			positions:    positions,
		})
		lineStartOffset += len(line) + 1
	}
	return rows
}

func findCursorInRows(rows []visualRow, caret int) CursorPos {
	for r := len(rows) - 1; r >= 0; r-- {
		for _, p := range rows[r].positions {
			if p.offset == caret {
				return CursorPos{Row: r, Col: p.col}
			}
		}
	}
	if len(rows) == 0 {
		return CursorPos{}
	}
	lastRow := len(rows) - 1
	lastPositions := rows[lastRow].positions
	if len(lastPositions) == 0 {
		return CursorPos{Row: lastRow, Col: 0}
	}
	return CursorPos{Row: lastRow, Col: lastPositions[len(lastPositions)-1].col}
}

func closestOffsetInRow(row visualRow, targetCol int) int {
	if len(row.positions) == 0 {
		return 0
	}
	best := row.positions[0].offset
	bestDist := math.MaxInt
	for _, p := range row.positions {
		dist := p.col - targetCol
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			bestDist = dist
			best = p.offset
		}
	}
	return best
}

const maxComposerHistory = 200

// ComposerLayout holds wrapped visual lines and cursor location for rendering.
type ComposerLayout struct {
	Lines  []string
	Cursor CursorPos
}

// Composer manages multi-line, grapheme-aware input editing, prompt history, and per-session drafts.
type Composer struct {
	text         string
	caret        int
	history      []string
	historyIndex int
	stashDraft   string
	drafts       map[string]string
}

// NewComposer creates an empty Composer.
func NewComposer() *Composer {
	return &Composer{
		historyIndex: -1,
		drafts:       make(map[string]string),
	}
}

func (c *Composer) Text() string { return c.text }
func (c *Composer) Caret() int   { return c.caret }

// SetText sets sanitized text and optionally moves caret (defaulting to end of text).
func (c *Composer) SetText(text string, caret ...int) {
	clean := SanitizeTerminalText(text)
	target := len(clean)
	if len(caret) > 0 {
		target = max(0, min(len(clean), caret[0]))
	}
	c.text = clean
	c.caret = c.clampToGraphemeBoundary(target)
	c.historyIndex = -1
}

func (c *Composer) Clear() {
	c.text = ""
	c.caret = 0
	c.historyIndex = -1
}

func (c *Composer) Insert(raw string) {
	clean := SanitizeTerminalText(raw)
	if clean == "" {
		return
	}
	c.text = c.text[:c.caret] + clean + c.text[c.caret:]
	c.caret += len(clean)
	c.historyIndex = -1
}

func (c *Composer) Newline() {
	c.Insert("\n")
}

func (c *Composer) Backspace() {
	if c.caret == 0 {
		return
	}
	ranges := graphemeRanges(c.text)
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		if r.end <= c.caret {
			c.text = c.text[:r.start] + c.text[c.caret:]
			c.caret = r.start
			c.historyIndex = -1
			return
		}
	}
	c.text = c.text[c.caret:]
	c.caret = 0
	c.historyIndex = -1
}

func (c *Composer) DeleteForward() {
	if c.caret >= len(c.text) {
		return
	}
	ranges := graphemeRanges(c.text)
	for _, r := range ranges {
		if r.start >= c.caret {
			c.text = c.text[:c.caret] + c.text[r.end:]
			c.historyIndex = -1
			return
		}
	}
}

func (c *Composer) MoveLeft() {
	if c.caret == 0 {
		return
	}
	ranges := graphemeRanges(c.text)
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		if r.start < c.caret {
			c.caret = r.start
			return
		}
	}
	c.caret = 0
}

func (c *Composer) MoveRight() {
	if c.caret >= len(c.text) {
		return
	}
	ranges := graphemeRanges(c.text)
	for _, r := range ranges {
		if r.end > c.caret {
			c.caret = r.end
			return
		}
	}
	c.caret = len(c.text)
}

func (c *Composer) currentLineStart() int {
	if c.caret == 0 {
		return 0
	}
	prevNl := strings.LastIndexByte(c.text[:c.caret], '\n')
	if prevNl >= 0 {
		return prevNl + 1
	}
	return 0
}

func (c *Composer) MoveHome() {
	c.caret = c.currentLineStart()
}

func (c *Composer) MoveEnd() {
	rel := strings.IndexByte(c.text[c.caret:], '\n')
	if rel >= 0 {
		c.caret += rel
	} else {
		c.caret = len(c.text)
	}
}

func (c *Composer) DeleteWordBack() {
	if c.caret == 0 {
		return
	}
	lineStart := c.currentLineStart()
	pos := c.caret
	if pos == lineStart {
		c.Backspace()
		return
	}
	for pos > lineStart {
		b := c.text[pos-1]
		if b != ' ' && b != '\t' {
			break
		}
		pos--
	}
	for pos > lineStart {
		b := c.text[pos-1]
		if b == ' ' || b == '\t' {
			break
		}
		_, w := utf8.DecodeLastRuneInString(c.text[lineStart:pos])
		if w <= 0 {
			pos--
		} else {
			pos -= w
		}
	}
	pos = c.clampToGraphemeBoundary(pos)
	c.text = c.text[:pos] + c.text[c.caret:]
	c.caret = pos
	c.historyIndex = -1
}

func (c *Composer) DeleteToStart() {
	lineStart := c.currentLineStart()
	if c.caret == lineStart {
		return
	}
	c.text = c.text[:lineStart] + c.text[c.caret:]
	c.caret = lineStart
	c.historyIndex = -1
}

func (c *Composer) DeleteToEnd() {
	lineEnd := len(c.text)
	if rel := strings.IndexByte(c.text[c.caret:], '\n'); rel >= 0 {
		lineEnd = c.caret + rel
	}
	if c.caret == lineEnd {
		return
	}
	c.text = c.text[:c.caret] + c.text[lineEnd:]
	c.historyIndex = -1
}

func (c *Composer) MoveUp(width, prefixWidth int) {
	contentWidth := max(2, width-prefixWidth-1)
	rows := buildVisualRows(c.text, prefixWidth, contentWidth)
	cur := findCursorInRows(rows, c.caret)
	if cur.Row > 0 {
		c.caret = closestOffsetInRow(rows[cur.Row-1], cur.Col)
		return
	}
	c.HistoryPrev()
}

func (c *Composer) MoveDown(width, prefixWidth int) {
	contentWidth := max(2, width-prefixWidth-1)
	rows := buildVisualRows(c.text, prefixWidth, contentWidth)
	cur := findCursorInRows(rows, c.caret)
	if cur.Row < len(rows)-1 {
		c.caret = closestOffsetInRow(rows[cur.Row+1], cur.Col)
		return
	}
	c.HistoryNext()
}

func (c *Composer) PushHistory(entry string) {
	if strings.TrimSpace(entry) == "" {
		return
	}
	if len(c.history) == 0 || c.history[len(c.history)-1] != entry {
		c.history = append(c.history, entry)
		if len(c.history) > maxComposerHistory {
			c.history = c.history[1:]
		}
	}
	c.historyIndex = -1
	c.stashDraft = ""
}

func (c *Composer) HistoryPrev() {
	if len(c.history) == 0 {
		return
	}
	if c.historyIndex == -1 {
		c.stashDraft = c.text
		c.historyIndex = len(c.history) - 1
	} else if c.historyIndex > 0 {
		c.historyIndex--
	} else {
		return
	}
	c.text = c.history[c.historyIndex]
	c.caret = len(c.text)
}

func (c *Composer) HistoryNext() {
	if c.historyIndex == -1 {
		return
	}
	if c.historyIndex < len(c.history)-1 {
		c.historyIndex++
		c.text = c.history[c.historyIndex]
	} else {
		c.historyIndex = -1
		c.text = c.stashDraft
	}
	c.caret = len(c.text)
}

func (c *Composer) SaveDraft(sessionID string) {
	if c.text != "" {
		c.drafts[sessionID] = c.text
	} else {
		delete(c.drafts, sessionID)
	}
}

func (c *Composer) LoadDraft(sessionID string) {
	saved := c.drafts[sessionID]
	c.SetText(saved, len(saved))
}

// Layout returns visible lines capped to maxLines around the cursor, plus relative cursor coordinates.
func (c *Composer) Layout(width int, firstPrefix, contPrefix string, prefixWidth, maxLines int, placeholder string) ComposerLayout {
	contentWidth := max(2, width-prefixWidth-1)
	if c.text == "" && placeholder != "" {
		return ComposerLayout{
			Lines:  []string{firstPrefix + placeholder},
			Cursor: CursorPos{Row: 0, Col: prefixWidth},
		}
	}
	rows := buildVisualRows(c.text, prefixWidth, contentWidth)
	cur := findCursorInRows(rows, c.caret)
	capRows := max(1, maxLines)
	start := 0
	if len(rows) > capRows {
		start = max(0, min(len(rows)-capRows, cur.Row-capRows+1))
	}
	end := min(len(rows), start+capRows)
	lines := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		prefix := contPrefix
		if i == 0 {
			prefix = firstPrefix
		}
		lines = append(lines, prefix+rows[i].text)
	}
	return ComposerLayout{
		Lines: lines,
		Cursor: CursorPos{
			Row: cur.Row - start,
			Col: min(max(0, width-1), cur.Col),
		},
	}
}

func (c *Composer) clampToGraphemeBoundary(pos int) int {
	for _, r := range graphemeRanges(c.text) {
		if pos == r.start || pos == r.end {
			return pos
		}
		if pos > r.start && pos < r.end {
			return r.start
		}
	}
	return len(c.text)
}

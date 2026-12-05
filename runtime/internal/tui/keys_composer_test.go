package tui

import (
	"slices"
	"sync"
	"testing"
	"time"
)

func TestKeyParserSplitChunksPasteAndLoneEsc(t *testing.T) {
	var mu sync.Mutex
	var events []KeyEvent
	pop := func() KeyEvent {
		mu.Lock()
		defer mu.Unlock()
		if len(events) == 0 {
			t.Fatal("expected an event, got none")
		}
		ev := events[len(events)-1]
		events = events[:len(events)-1]
		return ev
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(events)
	}

	parser := NewKeyParser(func(ev KeyEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, 15*time.Millisecond)
	defer parser.Dispose()

	// Split arrow-up across two chunks
	parser.Feed("\x1b[")
	parser.Feed("A")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "up"}) {
		t.Fatalf("unexpected arrow-up: %+v", got)
	}

	// Shift+Enter (CSI u), Alt+Enter, Ctrl+J, Enter
	parser.Feed("\x1b[13;2u")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "enter", Shift: true}) {
		t.Fatalf("unexpected Shift+Enter: %+v", got)
	}

	parser.Feed("\x1b\r")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "enter", Alt: true}) {
		t.Fatalf("unexpected Alt+Enter: %+v", got)
	}

	parser.Feed("\n")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "j", Ctrl: true}) {
		t.Fatalf("unexpected Ctrl+J: %+v", got)
	}

	parser.Feed("\r")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "enter"}) {
		t.Fatalf("unexpected Enter: %+v", got)
	}

	// Bracketed paste split across chunks
	parser.Feed("\x1b[200~line1\r\n")
	parser.Feed("line2\x1b[201~")
	if got := pop(); got != (KeyEvent{Type: KeyEventPaste, Text: "line1\r\nline2"}) {
		t.Fatalf("unexpected paste: %+v", got)
	}

	// Split UTF-8 multi-byte rune across chunks
	parser.Feed("\xe4\xb8")
	if count() != 0 {
		t.Fatalf("partial UTF-8 sequence should wait, got %d", count())
	}
	parser.Feed("\xad")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "char", Text: "中"}) {
		t.Fatalf("unexpected split UTF-8 rune: %+v", got)
	}

	// Kitty key-release events (:3) are skipped while press (:1) passes through
	parser.Feed("\x1b[97;1:3u")
	parser.Feed("\x1b[1;1:3A")
	if count() != 0 {
		t.Fatalf("expected release events ignored, got %d", count())
	}
	parser.Feed("\x1b[97;1:1u")
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "char", Text: "a"}) {
		t.Fatalf("unexpected key press: %+v", got)
	}

	// Lone Escape resolves after timeout
	parser.Feed("\x1b")
	if count() != 0 {
		t.Fatalf("lone Esc fired prematurely")
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	for count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if count() == 0 {
		t.Fatal("lone Esc did not fire after timeout")
	}
	if got := pop(); got != (KeyEvent{Type: KeyEventKey, Name: "escape"}) {
		t.Fatalf("unexpected lone Esc: %+v", got)
	}
}

func TestComposerGraphemesMultilineHistoryCompletions(t *testing.T) {
	c := NewComposer()
	c.Insert("你好👨\u200d👩\u200d👧a")
	if c.Text() != "你好👨\u200d👩\u200d👧a" {
		t.Fatalf("unexpected text: %q", c.Text())
	}

	// Backspace deletes whole ASCII and Emoji ZWJ grapheme cleanly
	c.Backspace()
	if c.Text() != "你好👨\u200d👩\u200d👧" {
		t.Fatalf("after ASCII backspace: %q", c.Text())
	}
	c.Backspace()
	if c.Text() != "你好" {
		t.Fatalf("after ZWJ emoji backspace: %q", c.Text())
	}

	// Multi-line editing + cursor width calculation
	c.SetText("first\n第二行")
	laid := c.Layout(20, "> ", "  ", 2, 6, "")
	if !slices.Equal(laid.Lines, []string{"> first", "  第二行"}) {
		t.Fatalf("unexpected layout lines: %v", laid.Lines)
	}
	if laid.Cursor != (CursorPos{Row: 1, Col: 8}) {
		t.Fatalf("unexpected cursor pos: %+v", laid.Cursor)
	}

	// MoveUp moves to line 0 first; MoveUp again accesses history
	c.PushHistory("older prompt")
	c.SetText("top\nbottom")
	c.MoveUp(40, 2)
	if c.Caret() != 3 {
		t.Fatalf("expected caret 3 (end of top), got %d", c.Caret())
	}
	c.MoveUp(40, 2)
	if c.Text() != "older prompt" {
		t.Fatalf("expected history prev, got %q", c.Text())
	}
	c.MoveDown(40, 2)
	if c.Text() != "top\nbottom" {
		t.Fatalf("expected stash restored, got %q", c.Text())
	}

	// Triggers & completion replacement
	mentionText := "inspect @src/ap"
	trig := ActiveTrigger(mentionText, len(mentionText))
	if trig == nil || *trig != (Trigger{Kind: TriggerMention, Query: "src/ap", Start: 8, End: 15}) {
		t.Fatalf("unexpected mention trigger: %+v", trig)
	}
	applied, caret := ApplyCompletion(mentionText, *trig, FormatMention("src/my app.ts"))
	if applied != `inspect @"src/my app.ts" ` || caret != len(applied) {
		t.Fatalf("unexpected applied completion: %q caret=%d", applied, caret)
	}

	cmdTrig := ActiveTrigger("/mo", 3)
	if cmdTrig == nil || *cmdTrig != (Trigger{Kind: TriggerCommand, Query: "mo", Start: 0, End: 3}) {
		t.Fatalf("unexpected command trigger: %+v", cmdTrig)
	}
	if ActiveTrigger("hello /mo", 9) != nil {
		t.Fatal("command trigger should only match at offset 0")
	}

	// Leading newline at caret === 0 stays at 0 for MoveHome and DeleteToStart
	c.SetText("\nabc", 0)
	c.MoveHome()
	if c.Caret() != 0 {
		t.Fatalf("expected caret 0 after MoveHome on leading newline, got %d", c.Caret())
	}
	c.DeleteToStart()
	if c.Text() != "\nabc" || c.Caret() != 0 {
		t.Fatalf("expected unchanged leading newline after DeleteToStart, got %q caret=%d", c.Text(), c.Caret())
	}
}

func TestCommandsParseMatchAndResolveModelArgs(t *testing.T) {
	if ParseCommand("/usr/bin/env") != nil {
		t.Fatal("file path starting with slash must not parse as command")
	}
	cmd := ParseCommand("/quit")
	if cmd == nil || cmd.Name != "exit" {
		t.Fatalf("expected /quit alias to map to exit, got %+v", cmd)
	}
	compact := ParseCommand("/compact keep code\nblocks")
	if compact == nil || compact.Name != "compact" || compact.RawArgs != "keep code\nblocks" {
		t.Fatalf("expected multiline compact args, got %+v", compact)
	}

	matched := MatchCommands("co")
	if len(matched) == 0 || (matched[0].Name != "compact" && matched[0].Name != "context") {
		t.Fatalf("unexpected MatchCommands('co'): %+v", matched)
	}

	if req := ResolveModelArgs(nil, []string{"anthropic", "openai"}, "anthropic"); !req.Show {
		t.Fatalf("expected Show=true for empty args, got %+v", req)
	}
	if req := ResolveModelArgs([]string{"openai", "gpt-5"}, []string{"anthropic", "openai"}, "anthropic"); req.Provider != "openai" || req.Model != "gpt-5" {
		t.Fatalf("unexpected 2-arg ResolveModelArgs: %+v", req)
	}
	if req := ResolveModelArgs([]string{"unknown", "m"}, []string{"anthropic"}, "anthropic"); req.Error == "" {
		t.Fatalf("expected error for unknown provider, got %+v", req)
	}
	if req := ResolveModelArgs([]string{"claude-custom"}, []string{"anthropic", "openai"}, "anthropic"); req.Provider != "anthropic" || req.Model != "claude-custom" {
		t.Fatalf("expected model under current provider, got %+v", req)
	}
}

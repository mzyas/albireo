package tui

import (
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// KeyEventType distinguishes decoded key presses from bracketed paste blocks.
type KeyEventType string

const (
	KeyEventKey   KeyEventType = "key"
	KeyEventPaste KeyEventType = "paste"
)

// KeyEvent is one decoded terminal key press or bracketed paste payload.
type KeyEvent struct {
	Type  KeyEventType
	Name  string
	Ctrl  bool
	Alt   bool
	Shift bool
	Text  string
}

const (
	pasteStart     = "\x1b[200~"
	pasteEnd       = "\x1b[201~"
	defaultEscWait = 25 * time.Millisecond
)

type keyMods struct {
	shift bool
	alt   bool
	ctrl  bool
}

func decodeModifiers(mod int) keyMods {
	mask := max(0, mod-1)
	return keyMods{
		shift: mask&1 != 0,
		alt:   mask&2 != 0,
		ctrl:  mask&4 != 0,
	}
}

func makeKey(name string, mods keyMods, text string) KeyEvent {
	return KeyEvent{
		Type:  KeyEventKey,
		Name:  name,
		Ctrl:  mods.ctrl,
		Alt:   mods.alt,
		Shift: mods.shift,
		Text:  text,
	}
}

func keyFromCodepoint(cp int, mods keyMods) *KeyEvent {
	switch cp {
	case 13:
		ev := makeKey("enter", mods, "")
		return &ev
	case 9:
		ev := makeKey("tab", mods, "")
		return &ev
	case 27:
		ev := makeKey("escape", mods, "")
		return &ev
	case 127, 8:
		ev := makeKey("backspace", mods, "")
		return &ev
	}
	if cp >= 32 && cp <= 0x10FFFF {
		r := rune(cp)
		if !utf8.ValidRune(r) {
			return nil
		}
		if !mods.ctrl && !mods.alt {
			ev := makeKey("char", keyMods{shift: mods.shift}, string(r))
			return &ev
		}
		ev := makeKey(strings.ToLower(string(r)), mods, "")
		return &ev
	}
	return nil
}

func parseModParam(param string) (mods keyMods, release bool) {
	if param == "" {
		return decodeModifiers(1), false
	}
	modRaw, eventType, _ := strings.Cut(param, ":")
	mod := 1
	if modRaw != "" {
		if n, err := strconv.Atoi(modRaw); err == nil {
			mod = n
		}
	}
	return decodeModifiers(mod), eventType == "3"
}

func parseCSI(params string, final byte) *KeyEvent {
	var navName string
	switch final {
	case 'A':
		navName = "up"
	case 'B':
		navName = "down"
	case 'C':
		navName = "right"
	case 'D':
		navName = "left"
	case 'H':
		navName = "home"
	case 'F':
		navName = "end"
	}
	if navName != "" {
		parts := strings.Split(params, ";")
		var modParam string
		if len(parts) > 1 {
			modParam = parts[1]
		}
		mods, release := parseModParam(modParam)
		if release {
			return nil
		}
		ev := makeKey(navName, mods, "")
		return &ev
	}
	if final == 'Z' {
		ev := makeKey("tab", keyMods{shift: true}, "")
		return &ev
	}

	if final == 'u' {
		cpRaw, modRaw, _ := strings.Cut(params, ";")
		cpHead, _, _ := strings.Cut(cpRaw, ":")
		cp, err := strconv.Atoi(cpHead)
		if err != nil {
			return nil
		}
		mods, release := parseModParam(modRaw)
		if release {
			return nil
		}
		return keyFromCodepoint(cp, mods)
	}

	if final == '~' {
		parts := strings.Split(params, ";")
		code, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil
		}
		if code == 27 && len(parts) >= 3 {
			mods, release := parseModParam(parts[1])
			cp, err := strconv.Atoi(parts[2])
			if err != nil || release {
				return nil
			}
			return keyFromCodepoint(cp, mods)
		}
		var modParam string
		if len(parts) > 1 {
			modParam = parts[1]
		}
		mods, release := parseModParam(modParam)
		if release {
			return nil
		}
		switch code {
		case 1, 7:
			ev := makeKey("home", mods, "")
			return &ev
		case 3:
			ev := makeKey("delete", mods, "")
			return &ev
		case 4, 8:
			ev := makeKey("end", mods, "")
			return &ev
		case 5:
			ev := makeKey("pageup", mods, "")
			return &ev
		case 6:
			ev := makeKey("pagedown", mods, "")
			return &ev
		}
	}
	return nil
}

// KeyParser incrementally decodes raw terminal input chunks into KeyEvents.
// It handles split CSI/SS3 sequences, lone-Escape timeout disambiguation,
// CSI u / modifyOtherKeys newlines, split UTF-8 bytes, and Bracketed Paste.
type KeyParser struct {
	mu         sync.Mutex
	onEvent    func(KeyEvent)
	escTimeout time.Duration
	buf        string
	inPaste    bool
	timer      *time.Timer
	timerGen   uint64
	disposed   bool
}

// NewKeyParser constructs a KeyParser dispatching decoded events to onEvent.
func NewKeyParser(onEvent func(KeyEvent), escTimeout ...time.Duration) *KeyParser {
	wait := defaultEscWait
	if len(escTimeout) > 0 && escTimeout[0] > 0 {
		wait = escTimeout[0]
	}
	return &KeyParser{
		onEvent:    onEvent,
		escTimeout: wait,
	}
}

// Feed appends raw input bytes and emits all immediately complete events.
func (p *KeyParser) Feed(chunk string) {
	if chunk == "" {
		return
	}
	p.mu.Lock()
	if p.disposed {
		p.mu.Unlock()
		return
	}
	p.clearTimerLocked()
	p.buf += chunk
	events := p.drainLocked()
	cb := p.onEvent
	p.mu.Unlock()

	p.dispatch(cb, events)
}

// Dispose cancels pending Escape timers and clears internal parser state.
func (p *KeyParser) Dispose() {
	p.mu.Lock()
	p.disposed = true
	p.clearTimerLocked()
	p.buf = ""
	p.inPaste = false
	p.mu.Unlock()
}

func (p *KeyParser) dispatch(cb func(KeyEvent), events []KeyEvent) {
	if cb == nil || len(events) == 0 {
		return
	}
	for _, ev := range events {
		p.mu.Lock()
		disposed := p.disposed
		p.mu.Unlock()
		if disposed {
			return
		}
		cb(ev)
	}
}

func (p *KeyParser) clearTimerLocked() {
	p.timerGen++
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

func (p *KeyParser) scheduleIncompleteFlushLocked() {
	p.clearTimerLocked()
	gen := p.timerGen
	p.timer = time.AfterFunc(p.escTimeout, func() {
		p.mu.Lock()
		if p.disposed || p.timerGen != gen || len(p.buf) == 0 {
			p.mu.Unlock()
			return
		}
		p.timer = nil
		var events []KeyEvent
		if p.buf == "\x1b" {
			p.buf = ""
			events = append(events, makeKey("escape", keyMods{}, ""))
		} else {
			p.buf = p.buf[1:]
			events = p.drainLocked()
		}
		cb := p.onEvent
		p.mu.Unlock()

		p.dispatch(cb, events)
	})
}

func (p *KeyParser) drainLocked() []KeyEvent {
	var events []KeyEvent
	for len(p.buf) > 0 && !p.disposed {
		if p.inPaste {
			endIdx := strings.Index(p.buf, pasteEnd)
			if endIdx < 0 {
				return events
			}
			pasted := p.buf[:endIdx]
			p.buf = p.buf[endIdx+len(pasteEnd):]
			p.inPaste = false
			events = append(events, KeyEvent{Type: KeyEventPaste, Text: pasted})
			continue
		}

		if strings.HasPrefix(p.buf, pasteStart) {
			p.buf = p.buf[len(pasteStart):]
			p.inPaste = true
			continue
		}

		first := p.buf[0]
		if first == '\x1b' {
			if len(p.buf) == 1 {
				p.scheduleIncompleteFlushLocked()
				return events
			}
			second := p.buf[1]
			if second == '[' {
				if strings.HasPrefix(pasteStart, p.buf) {
					p.scheduleIncompleteFlushLocked()
					return events
				}
				end := 2
				for end < len(p.buf) && end < 40 {
					c := p.buf[end]
					if c >= 0x40 && c <= 0x7E {
						break
					}
					end++
				}
				if end >= len(p.buf) {
					if len(p.buf) < 40 {
						p.scheduleIncompleteFlushLocked()
						return events
					}
					p.buf = p.buf[2:]
					continue
				}
				params := p.buf[2:end]
				final := p.buf[end]
				p.buf = p.buf[end+1:]
				if ev := parseCSI(params, final); ev != nil {
					events = append(events, *ev)
				}
				continue
			}
			if second == 'O' {
				if len(p.buf) < 3 {
					p.scheduleIncompleteFlushLocked()
					return events
				}
				code := p.buf[2]
				p.buf = p.buf[3:]
				var name string
				switch code {
				case 'A':
					name = "up"
				case 'B':
					name = "down"
				case 'C':
					name = "right"
				case 'D':
					name = "left"
				case 'H':
					name = "home"
				case 'F':
					name = "end"
				}
				if name != "" {
					events = append(events, makeKey(name, keyMods{}, ""))
				}
				continue
			}
			if second == '\r' || second == '\n' {
				p.buf = p.buf[2:]
				events = append(events, makeKey("enter", keyMods{alt: true}, ""))
				continue
			}
			if second == 0x7F || second == 0x08 {
				p.buf = p.buf[2:]
				events = append(events, makeKey("backspace", keyMods{alt: true}, ""))
				continue
			}
			if second == '\x1b' {
				p.buf = p.buf[1:]
				events = append(events, makeKey("escape", keyMods{}, ""))
				continue
			}

			if second >= 0x80 && !utf8.FullRuneInString(p.buf[1:]) && len(p.buf[1:]) < 4 {
				p.scheduleIncompleteFlushLocked()
				return events
			}
			r, w := utf8.DecodeRuneInString(p.buf[1:])
			p.buf = p.buf[1+w:]
			if r >= 1 && r <= 26 {
				events = append(events, makeKey(string(rune('a'+r-1)), keyMods{alt: true, ctrl: true}, ""))
			} else if r != utf8.RuneError || w > 1 {
				events = append(events, makeKey(strings.ToLower(string(unicode.ToLower(r))), keyMods{alt: true}, ""))
			}
			continue
		}

		switch {
		case first == '\r':
			p.buf = p.buf[1:]
			events = append(events, makeKey("enter", keyMods{}, ""))
		case first == '\n':
			p.buf = p.buf[1:]
			events = append(events, makeKey("j", keyMods{ctrl: true}, ""))
		case first == '\t':
			p.buf = p.buf[1:]
			events = append(events, makeKey("tab", keyMods{}, ""))
		case first == 0x7F || first == 0x08:
			p.buf = p.buf[1:]
			events = append(events, makeKey("backspace", keyMods{}, ""))
		case first >= 1 && first <= 26:
			p.buf = p.buf[1:]
			events = append(events, makeKey(string(rune('a'+first-1)), keyMods{ctrl: true}, ""))
		case first >= 0x20:
			if first >= 0x80 && !utf8.FullRuneInString(p.buf) && len(p.buf) < 4 && utf8.RuneStart(first) {
				return events
			}
			r, w := utf8.DecodeRuneInString(p.buf)
			p.buf = p.buf[w:]
			if r != utf8.RuneError {
				events = append(events, makeKey("char", keyMods{}, string(r)))
			}
		default:
			p.buf = p.buf[1:]
		}
	}
	return events
}

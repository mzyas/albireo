package tui

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	oscRe   = regexp.MustCompile("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?")
	dcsRe   = regexp.MustCompile(`(?s)\x1b[PX^_].*?(?:\x1b\\|\x07|\z)`)
	csiRe   = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]?")
	c1CsiRe = regexp.MustCompile(`\x{009b}[0-?]*[ -/]*[@-~]?`)
	escRe   = regexp.MustCompile("\x1b(?:[ -/]*[@-~])?")
	ctrlRe  = regexp.MustCompile(`[\x00-\x09\x0b-\x1f\x7f-\x{009f}]`)
	nlRunRe = regexp.MustCompile("\n+")
	sgrRe   = regexp.MustCompile("\x1b\\[([0-9;]*)m")
)

// SanitizeTerminalText removes all untrusted terminal escape sequences and control
// characters before styling or printing (preventing OSC 52, cursor hijacking, etc.).
func SanitizeTerminalText(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\t", "  ")
	s = oscRe.ReplaceAllString(s, "")
	s = dcsRe.ReplaceAllString(s, "")
	s = csiRe.ReplaceAllString(s, "")
	s = c1CsiRe.ReplaceAllString(s, "")
	s = escRe.ReplaceAllString(s, "")
	s = ctrlRe.ReplaceAllString(s, "")
	return s
}

// SanitizeInlineText sanitizes untrusted text for single-line slots by collapsing newlines to spaces.
func SanitizeInlineText(raw string) string {
	return nlRunRe.ReplaceAllString(SanitizeTerminalText(raw), " ")
}

func isRegionalIndicator(r rune) bool {
	return r >= 0x1F1E6 && r <= 0x1F1FF
}

func isGraphemeExtender(r rune) bool {
	return unicode.Is(unicode.Mn, r) ||
		unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Mc, r) ||
		(r >= 0xFE00 && r <= 0xFE0F) ||
		(r >= 0xE0100 && r <= 0xE01EF) ||
		(r >= 0x1F3FB && r <= 0x1F3FF) ||
		(r >= 0xE0020 && r <= 0xE007F) ||
		r == 0x20E3
}

// SegmentGraphemes splits UTF-8 text into user-perceived extended grapheme clusters.
func SegmentGraphemes(text string) []string {
	if text == "" {
		return nil
	}
	var out []string
	start := 0
	i := 0
	n := len(text)

	for i < n {
		r, w := utf8.DecodeRuneInString(text[i:])
		start = i
		i += w

		if r == '\r' && i < n && text[i] == '\n' {
			i++
			out = append(out, text[start:i])
			continue
		}

		if r == '\r' || r == '\n' {
			out = append(out, text[start:i])
			continue
		}

		riCount := 0
		if isRegionalIndicator(r) {
			riCount = 1
		}
		joinNext := r == 0x200D

		for i < n {
			nextR, nextW := utf8.DecodeRuneInString(text[i:])
			if nextR == '\r' || nextR == '\n' {
				break
			}
			if joinNext {
				i += nextW
				joinNext = nextR == 0x200D
				if isRegionalIndicator(nextR) {
					riCount++
				}
				continue
			}
			if nextR == 0x200D {
				i += nextW
				joinNext = true
				continue
			}
			if isGraphemeExtender(nextR) {
				i += nextW
				continue
			}
			if isRegionalIndicator(nextR) && riCount%2 == 1 {
				i += nextW
				riCount++
				continue
			}
			break
		}
		out = append(out, text[start:i])
	}
	return out
}

func isWideCodePoint(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) ||
		r == 0x2329 ||
		r == 0x232A ||
		(r >= 0x2E80 && r <= 0x303E) ||
		(r >= 0x3040 && r <= 0x3247) ||
		(r >= 0x3250 && r <= 0x4DBF) ||
		(r >= 0x4E00 && r <= 0xA4C6) ||
		(r >= 0xA960 && r <= 0xA97F) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0xFE30 && r <= 0xFE6B) ||
		(r >= 0xFF01 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1B000 && r <= 0x1B12F) ||
		(r >= 0x1B170 && r <= 0x1B2FF) ||
		(r >= 0x1F200 && r <= 0x1F2FF) ||
		(r >= 0x20000 && r <= 0x2FFFD) ||
		(r >= 0x30000 && r <= 0x3FFFD)
}

func isExtendedPictographic(r rune) bool {
	if r >= 0x1F300 && r <= 0x1FAFF {
		return true
	}
	if r >= 0x2600 && r <= 0x27BF {
		switch {
		case (r >= 0x2600 && r <= 0x2604) || r == 0x260E || r == 0x2611 || r == 0x2614 || r == 0x2615 ||
			r == 0x2618 || r == 0x261D || r == 0x2620 || r == 0x2622 || r == 0x2623 || r == 0x2626 ||
			r == 0x262A || r == 0x262E || r == 0x262F || (r >= 0x2638 && r <= 0x263A) || r == 0x2640 ||
			r == 0x2642 || (r >= 0x2648 && r <= 0x2653) || r == 0x265F || r == 0x2660 || r == 0x2663 ||
			r == 0x2665 || r == 0x2666 || r == 0x2668 || r == 0x267B || r == 0x267E || r == 0x267F ||
			(r >= 0x2692 && r <= 0x2697) || r == 0x2699 || r == 0x269B || r == 0x269C || r == 0x26A0 ||
			r == 0x26A1 || r == 0x26A7 || r == 0x26AA || r == 0x26AB || r == 0x26B0 || r == 0x26B1 ||
			r == 0x26BD || r == 0x26BE || r == 0x26C4 || r == 0x26C5 || r == 0x26C8 || r == 0x26CE ||
			r == 0x26CF || r == 0x26D1 || r == 0x26D3 || r == 0x26D4 || r == 0x26E9 || r == 0x26EA ||
			(r >= 0x26F0 && r <= 0x26F5) || (r >= 0x26F7 && r <= 0x26FA) || r == 0x26FD:
			return true
		case r == 0x2702 || r == 0x2705 || (r >= 0x2708 && r <= 0x270D) || r == 0x270F || r == 0x2712 ||
			r == 0x2714 || r == 0x2716 || r == 0x271D || r == 0x2721 || r == 0x2728 || r == 0x2733 ||
			r == 0x2734 || r == 0x2744 || r == 0x2747 || r == 0x274C || r == 0x274E ||
			(r >= 0x2753 && r <= 0x2755) || r == 0x2757 || r == 0x2763 || r == 0x2764 ||
			(r >= 0x2795 && r <= 0x2797) || r == 0x27A1 || r == 0x27B0 || r == 0x27BF:
			return true
		}
		return false
	}
	return r == 0x203C || r == 0x2049 || r == 0x2122 || r == 0x2139 ||
		(r >= 0x2194 && r <= 0x2199) || r == 0x21A9 || r == 0x21AA ||
		r == 0x231A || r == 0x231B || r == 0x2328 || r == 0x23CF ||
		(r >= 0x23E9 && r <= 0x23F3) || (r >= 0x23F8 && r <= 0x23FA) ||
		r == 0x24C2 || r == 0x25AA || r == 0x25AB || r == 0x25B6 || r == 0x25C0 ||
		(r >= 0x25FB && r <= 0x25FE) || r == 0x2934 || r == 0x2935 ||
		(r >= 0x2B05 && r <= 0x2B07) || r == 0x2B1B || r == 0x2B1C ||
		r == 0x2B50 || r == 0x2B55 || r == 0x3030 || r == 0x303D ||
		r == 0x3297 || r == 0x3299 || r == 0x1F004 || r == 0x1F0CF ||
		r == 0x1F170 || r == 0x1F171 || r == 0x1F17E || r == 0x1F17F ||
		r == 0x1F18E || (r >= 0x1F191 && r <= 0x1F19A) || (r >= 0x1F201 && r <= 0x1F251)
}

func isZeroWidthRune(r rune) bool {
	return r < 0x20 ||
		(r >= 0x7F && r <= 0x9F) ||
		r == 0x200B ||
		r == 0x200C ||
		r == 0x200D ||
		(r >= 0xFE00 && r <= 0xFE0F) ||
		(r >= 0xE0100 && r <= 0xE01EF) ||
		(r >= 0x2060 && r <= 0x206F) ||
		unicode.Is(unicode.Mn, r) ||
		unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Cf, r)
}

// GraphemeWidth returns the display cell width (0, 1, or 2) of a single grapheme cluster.
func GraphemeWidth(grapheme string) int {
	if grapheme == "" {
		return 0
	}
	if len(grapheme) == 1 {
		b := grapheme[0]
		if b >= 0x20 && b <= 0x7E {
			return 1
		}
		if b < 0x20 || b == 0x7F {
			return 0
		}
	}
	for _, r := range grapheme {
		if r == 0x20E3 || isRegionalIndicator(r) || isExtendedPictographic(r) {
			return 2
		}
	}
	hasBase := false
	for _, r := range grapheme {
		if isZeroWidthRune(r) {
			continue
		}
		hasBase = true
		if isWideCodePoint(r) {
			return 2
		}
	}
	if hasBase {
		return 1
	}
	return 0
}

// StripSGR removes SGR styling sequences (`ESC[...m`).
func StripSGR(text string) string {
	return sgrRe.ReplaceAllString(text, "")
}

// VisibleWidth returns the terminal column width of text excluding SGR styling escapes.
func VisibleWidth(text string) int {
	width := 0
	for _, g := range SegmentGraphemes(StripSGR(text)) {
		width += GraphemeWidth(g)
	}
	return width
}

type sgrState struct {
	boldDim string
	italic  string
	inverse string
	fg      string
	bg      string
}

func (s *sgrState) applyParams(paramsText string) {
	var parts []int
	if paramsText == "" {
		parts = []int{0}
	} else {
		rawParts := strings.Split(paramsText, ";")
		parts = make([]int, len(rawParts))
		for i, p := range rawParts {
			if p == "" {
				parts[i] = 0
				continue
			}
			v, err := strconv.Atoi(p)
			if err != nil {
				parts[i] = 0
			} else {
				parts[i] = v
			}
		}
	}

	for i := 0; i < len(parts); i++ {
		code := parts[i]
		switch {
		case code == 0:
			*s = sgrState{}
		case code == 1 || code == 2:
			s.boldDim = strconv.Itoa(code)
		case code == 22:
			s.boldDim = ""
		case code == 3:
			s.italic = "3"
		case code == 23:
			s.italic = ""
		case code == 7:
			s.inverse = "7"
		case code == 27:
			s.inverse = ""
		case (code >= 30 && code <= 37) || (code >= 90 && code <= 97):
			s.fg = strconv.Itoa(code)
		case code == 39:
			s.fg = ""
		case (code >= 40 && code <= 47) || (code >= 100 && code <= 107):
			s.bg = strconv.Itoa(code)
		case code == 49:
			s.bg = ""
		case code == 38 || code == 48:
			mode := -1
			if i+1 < len(parts) {
				mode = parts[i+1]
			}
			sliceLen := 1
			if mode == 5 {
				sliceLen = 3
			} else if mode == 2 {
				sliceLen = 5
			}
			end := min(len(parts), i+sliceLen)
			segs := make([]string, 0, end-i)
			for j := i; j < end; j++ {
				segs = append(segs, strconv.Itoa(parts[j]))
			}
			seq := strings.Join(segs, ";")
			if code == 38 {
				s.fg = seq
			} else {
				s.bg = seq
			}
			i += sliceLen - 1
		}
	}
}

func (s sgrState) format() string {
	var codes []string
	if s.boldDim != "" {
		codes = append(codes, s.boldDim)
	}
	if s.italic != "" {
		codes = append(codes, s.italic)
	}
	if s.inverse != "" {
		codes = append(codes, s.inverse)
	}
	if s.fg != "" {
		codes = append(codes, s.fg)
	}
	if s.bg != "" {
		codes = append(codes, s.bg)
	}
	if len(codes) == 0 {
		return ""
	}
	return "\x1b[" + strings.Join(codes, ";") + "m"
}

func (s sgrState) active() bool {
	return s.boldDim != "" || s.italic != "" || s.inverse != "" || s.fg != "" || s.bg != ""
}

// TruncateWidth truncates an SGR-styled single line so its visible width never exceeds maxWidth.
// Appends RESET if any styling was present before truncation.
func TruncateWidth(text string, maxWidth int, customEllipsis ...string) string {
	capW := max(0, maxWidth)
	if capW == 0 {
		return ""
	}
	if VisibleWidth(text) <= capW {
		return text
	}
	ellipsis := "…"
	if len(customEllipsis) > 0 {
		ellipsis = customEllipsis[0]
	}
	ellipsisW := VisibleWidth(ellipsis)
	target := capW
	keepEllipsis := false
	if ellipsisW <= capW {
		target = capW - ellipsisW
		keepEllipsis = true
	}

	var out strings.Builder
	w := 0
	sawSgr := false
	lastIdx := 0

	for _, loc := range sgrRe.FindAllStringIndex(text, -1) {
		chunk := text[lastIdx:loc[0]]
		for _, g := range SegmentGraphemes(chunk) {
			gw := GraphemeWidth(g)
			if w+gw > target {
				if keepEllipsis {
					out.WriteString(ellipsis)
				}
				if sawSgr {
					out.WriteString(RESET)
				}
				return out.String()
			}
			out.WriteString(g)
			w += gw
		}
		out.WriteString(text[loc[0]:loc[1]])
		sawSgr = true
		lastIdx = loc[1]
	}

	tail := text[lastIdx:]
	for _, g := range SegmentGraphemes(tail) {
		gw := GraphemeWidth(g)
		if w+gw > target {
			if keepEllipsis {
				out.WriteString(ellipsis)
			}
			if sawSgr {
				out.WriteString(RESET)
			}
			return out.String()
		}
		out.WriteString(g)
		w += gw
	}
	if sawSgr {
		out.WriteString(RESET)
	}
	return out.String()
}

// WrapStyledLine wraps a single SGR-styled line (no newlines) into physical lines
// whose visible width never exceeds width, carrying active SGR styles cleanly across breaks.
func WrapStyledLine(line string, width int) []string {
	maxW := max(1, width)
	if line == "" {
		return []string{""}
	}

	var out []string
	var sgr sgrState
	var cur strings.Builder
	curW := 0
	lineHasSgr := false

	pushLine := func() {
		if lineHasSgr && sgr.active() {
			out = append(out, cur.String()+RESET)
		} else {
			out = append(out, cur.String())
		}
		reopen := sgr.format()
		cur.Reset()
		cur.WriteString(reopen)
		curW = 0
		lineHasSgr = reopen != ""
	}

	consumePlain := func(plain string) {
		for _, g := range SegmentGraphemes(plain) {
			gw := GraphemeWidth(g)
			if curW > 0 && curW+gw > maxW {
				pushLine()
			}
			cur.WriteString(g)
			curW += gw
		}
	}

	lastIdx := 0
	for _, sub := range sgrRe.FindAllStringSubmatchIndex(line, -1) {
		if sub[0] > lastIdx {
			consumePlain(line[lastIdx:sub[0]])
		}
		sgr.applyParams(line[sub[2]:sub[3]])
		cur.WriteString(line[sub[0]:sub[1]])
		lineHasSgr = true
		lastIdx = sub[1]
	}
	if lastIdx < len(line) {
		consumePlain(line[lastIdx:])
	}

	if cur.Len() > 0 || len(out) == 0 {
		if lineHasSgr && sgr.active() {
			out = append(out, cur.String()+RESET)
		} else {
			out = append(out, cur.String())
		}
	}
	return out
}

// WrapStyledText wraps multi-line SGR-styled text to width.
func WrapStyledText(text string, width int) []string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, WrapStyledLine(line, width)...)
	}
	return out
}

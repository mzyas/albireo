package tui

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	openFenceRe  = regexp.MustCompile("^(`{3,})(.*)$")
	closeFenceRe = regexp.MustCompile("^`+$")
	headingRe    = regexp.MustCompile(`^(#{1,6})\s+(.+)$`)
	quoteRe      = regexp.MustCompile(`^>\s?(.*)$`)
	ulRe         = regexp.MustCompile(`^(\s*)[-*]\s+(.+)$`)
	olRe         = regexp.MustCompile(`^(\s*)(\d+\.)\s+(.+)$`)
)

func isWordOrPathRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '/' || r == '\\'
}

func isHorizontalRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	for i := 1; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func styleInline(text string, style Style) string {
	var out strings.Builder
	out.Grow(len(text))
	i := 0
	for i < len(text) {
		if text[i] == '`' {
			rel := strings.IndexByte(text[i+1:], '`')
			if rel > 0 {
				end := i + 1 + rel
				out.WriteString(style.Cyan(text[i+1 : end]))
				i = end + 1
				continue
			}
		}
		if strings.HasPrefix(text[i:], "**") {
			rel := strings.Index(text[i+2:], "**")
			if rel > 0 {
				end := i + 2 + rel
				out.WriteString(style.Bold(text[i+2 : end]))
				i = end + 2
				continue
			}
		}
		if text[i] == '*' && (i+1 >= len(text) || (text[i+1] != '*' && text[i+1] != ' ')) {
			prevOK := true
			if i > 0 {
				prevR, _ := utf8.DecodeLastRuneInString(text[:i])
				prevOK = !isWordOrPathRune(prevR)
			}
			if prevOK && i+1 < len(text) {
				rel := strings.IndexByte(text[i+1:], '*')
				if rel > 0 {
					end := i + 1 + rel
					nextOK := true
					if end+1 < len(text) {
						if text[end+1] == '*' {
							nextOK = false
						} else {
							nextR, _ := utf8.DecodeRuneInString(text[end+1:])
							nextOK = !isWordOrPathRune(nextR)
						}
					}
					if text[end-1] != ' ' && nextOK {
						out.WriteString(style.Italic(text[i+1 : end]))
						i = end + 1
						continue
					}
				}
			}
		}
		_, w := utf8.DecodeRuneInString(text[i:])
		if w <= 0 {
			w = 1
		}
		out.WriteString(text[i : i+w])
		i += w
	}
	return out.String()
}

// RenderMarkdown formats sanitized Markdown blocks for terminal display,
// preserving globs and math while wrapping every physical line to width.
func RenderMarkdown(raw string, width int, style Style) []string {
	clean := SanitizeTerminalText(raw)
	if clean == "" {
		return nil
	}
	maxW := max(4, width)
	lines := strings.Split(clean, "\n")
	var out []string
	fenceLen := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fenceLen == 0 {
			if m := openFenceRe.FindStringSubmatch(trimmed); len(m) > 0 {
				fenceLen = len(m[1])
				lang := strings.TrimSpace(m[2])
				label := "┌─ code"
				if lang != "" {
					label = "┌─ " + lang
				}
				out = append(out, WrapStyledLine(style.Dim(label), maxW)...)
				continue
			}
		} else {
			if closeFenceRe.MatchString(trimmed) && len(trimmed) >= fenceLen {
				out = append(out, WrapStyledLine(style.Dim("└─"), maxW)...)
				fenceLen = 0
			} else {
				out = append(out, WrapStyledLine(style.Dim("│ ")+line, maxW)...)
			}
			continue
		}

		if trimmed == "" {
			out = append(out, "")
			continue
		}

		if isHorizontalRule(trimmed) {
			out = append(out, style.Dim(strings.Repeat("─", min(40, maxW))))
			continue
		}

		if m := headingRe.FindStringSubmatch(trimmed); len(m) > 0 {
			out = append(out, WrapStyledLine(style.Bold(styleInline(m[2], style)), maxW)...)
			continue
		}

		if m := quoteRe.FindStringSubmatch(line); len(m) > 0 {
			out = append(out, WrapStyledLine(style.Dim("│ ")+style.Italic(styleInline(m[1], style)), maxW)...)
			continue
		}

		if m := ulRe.FindStringSubmatch(line); len(m) > 0 {
			out = append(out, WrapStyledLine(m[1]+style.Blue("•")+" "+styleInline(m[2], style), maxW)...)
			continue
		}

		if m := olRe.FindStringSubmatch(line); len(m) > 0 {
			out = append(out, WrapStyledLine(m[1]+style.Blue(m[2])+" "+styleInline(m[3], style), maxW)...)
			continue
		}

		out = append(out, WrapStyledLine(styleInline(line, style), maxW)...)
	}

	return out
}

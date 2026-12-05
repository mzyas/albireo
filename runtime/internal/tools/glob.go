// Package tools implements Albiagent's workspace coding tools (including multi-core
// RE2 grep and OS-native process-tree run_command) and pure Go stdio / Streamable HTTP
// MCP client adapters.
package tools

import (
	"fmt"
	"regexp"
	"strings"
)

// GlobToRegExp compiles a compact glob into a RegExp over `/`-separated paths.
// Supports `*` (single segment), `**` (across segments), `?`, and `{a,b}` alternatives;
// all other characters are matched literally.
func GlobToRegExp(glob string) (*regexp.Regexp, error) {
	var re strings.Builder
	re.WriteByte('^')
	depth := 0
	for i := 0; i < len(glob); i++ {
		c := glob[i]
		switch c {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				i++
				if i+1 < len(glob) && glob[i+1] == '/' {
					i++
					re.WriteString("(?:.*/)?")
				} else {
					re.WriteString(".*")
				}
			} else {
				re.WriteString("[^/]*")
			}
		case '?':
			re.WriteString("[^/]")
		case '{':
			depth++
			re.WriteString("(?:")
		case '}':
			if depth > 0 {
				depth--
				re.WriteByte(')')
			} else {
				re.WriteString(`\}`)
			}
		case ',':
			if depth > 0 {
				re.WriteByte('|')
			} else {
				re.WriteByte(',')
			}
		case '.', '+', '^', '$', '|', '(', ')', '[', ']', '\\':
			re.WriteByte('\\')
			re.WriteByte(c)
		default:
			re.WriteByte(c)
		}
	}
	if depth > 0 {
		return nil, fmt.Errorf("Invalid glob %q: unclosed \"{\"", glob)
	}
	re.WriteByte('$')
	return regexp.Compile(re.String())
}

// MatchesGlob checks whether a `/`-separated relPath matches the compiled glob.
// Globs without `/` match the basename at any depth; globs with `/` match the whole path.
func MatchesGlob(re *regexp.Regexp, hasSlash bool, relPath string) bool {
	if hasSlash {
		return re.MatchString(relPath)
	}
	if idx := strings.LastIndexByte(relPath, '/'); idx >= 0 {
		return re.MatchString(relPath[idx+1:])
	}
	return re.MatchString(relPath)
}

package tools

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// EditOutcome describes a completed literal text replacement.
type EditOutcome struct {
	Text  string
	Count int
	Line  int // 1-based line number of the first replaced occurrence
}

func lineOfOffset(text string, byteIdx int) int {
	line := 1
	for i := 0; i < byteIdx; {
		rel := strings.IndexByte(text[i:byteIdx], '\n')
		if rel < 0 {
			break
		}
		line++
		i += rel + 1
	}
	return line
}

func occurrences(text, needle string) []int {
	var at []int
	for pos := 0; pos <= len(text); {
		rel := strings.Index(text[pos:], needle)
		if rel < 0 {
			break
		}
		idx := pos + rel
		at = append(at, idx)
		pos = idx + len(needle)
	}
	return at
}

func toCRLF(s string) string {
	// Normalize any existing CRLF to LF first, then expand every LF to CRLF.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\n", "\r\n")
}

// ApplyEdit replaces oldString with newString in text literally.
// Without replaceAll, oldString must appear exactly once. If text uses CRLF and
// oldString contains no \r, line endings are adapted automatically so files keep CRLF.
func ApplyEdit(text, oldString, newString string, replaceAll bool) (EditOutcome, error) {
	if oldString == "" {
		return EditOutcome{}, errors.New("old_string must not be empty. Use write_file to create or overwrite a file.")
	}
	if oldString == newString {
		return EditOutcome{}, errors.New("old_string and new_string are identical, so there is nothing to change.")
	}

	if strings.Contains(text, "\r\n") && !strings.Contains(oldString, "\r") {
		oldString = strings.ReplaceAll(oldString, "\n", "\r\n")
		newString = toCRLF(newString)
	}

	at := occurrences(text, oldString)
	if len(at) == 0 {
		return EditOutcome{}, errors.New(
			"old_string was not found in the file. It must match exactly, including whitespace and indentation; read the file again and copy the text.",
		)
	}
	if len(at) > 1 && !replaceAll {
		limit := min(len(at), 8)
		lines := make([]string, limit)
		for i := 0; i < limit; i++ {
			lines[i] = strconv.Itoa(lineOfOffset(text, at[i]))
		}
		suffix := ""
		if len(at) > limit {
			suffix = ", …"
		}
		return EditOutcome{}, fmt.Errorf(
			"old_string appears %d times (lines %s%s). Include more surrounding context to make it unique, or set replace_all to change every occurrence.",
			len(at), strings.Join(lines, ", "), suffix,
		)
	}

	first := at[0]
	targets := at
	if !replaceAll {
		targets = at[:1]
	}

	var out strings.Builder
	out.Grow(len(text) + len(targets)*(len(newString)-len(oldString)))
	from := 0
	for _, idx := range targets {
		out.WriteString(text[from:idx])
		out.WriteString(newString)
		from = idx + len(oldString)
	}
	out.WriteString(text[from:])

	return EditOutcome{
		Text:  out.String(),
		Count: len(targets),
		Line:  lineOfOffset(text, first),
	}, nil
}

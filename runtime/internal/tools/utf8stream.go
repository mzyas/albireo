package tools

import "unicode/utf8"

// utf8StreamDecoder buffers incomplete trailing UTF-8 byte sequences (up to 3 bytes)
// across pipe Read() boundaries so streaming chunks never split multi-byte runes into U+FFFD.
type utf8StreamDecoder struct {
	pend [utf8.UTFMax]byte
	n    int
}

func (d *utf8StreamDecoder) Write(chunk []byte) string {
	if len(chunk) == 0 {
		return ""
	}
	var buf []byte
	if d.n > 0 {
		buf = make([]byte, d.n+len(chunk))
		copy(buf, d.pend[:d.n])
		copy(buf[d.n:], chunk)
		d.n = 0
	} else {
		buf = chunk
	}

	split := len(buf)
	for split > 0 && !utf8.FullRune(buf[split-min(split, utf8.UTFMax):split]) {
		// Walk backward at most 3 bytes to check for an incomplete trailing sequence.
		foundIncomplete := false
		for back := 1; back <= min(3, len(buf)); back++ {
			tail := buf[len(buf)-back:]
			if utf8.RuneStart(tail[0]) {
				if !utf8.FullRune(tail) {
					split = len(buf) - back
					foundIncomplete = true
				}
				break
			}
		}
		if !foundIncomplete {
			break
		}
		break
	}

	if split < len(buf) {
		rem := len(buf) - split
		copy(d.pend[:rem], buf[split:])
		d.n = rem
	}
	if split == 0 {
		return ""
	}
	return string(buf[:split])
}

func (d *utf8StreamDecoder) Flush() string {
	if d.n == 0 {
		return ""
	}
	s := string(d.pend[:d.n])
	d.n = 0
	return s
}

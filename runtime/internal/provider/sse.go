package provider

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// DefaultMaxSSEEventBytes limits buffered single SSE events to 16 MiB.
const DefaultMaxSSEEventBytes = 16 * 1024 * 1024

// ParseSSEData reads an SSE stream line-by-line (supporting lines larger than 64 KB),
// dispatching each non-empty `data:` event to onEvent.
func ParseSSEData(ctx context.Context, r io.Reader, maxEventBytes int, onEvent func(eventType, data string) error) error {
	if maxEventBytes <= 0 {
		maxEventBytes = DefaultMaxSSEEventBytes
	}
	br := bufio.NewReaderSize(r, 64*1024)

	var eventType string
	var dataLines []string
	dataBytes := 0

	flush := func() error {
		if len(dataLines) == 0 {
			eventType = ""
			return nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		ev := eventType
		dataLines = nil
		dataBytes = 0
		eventType = ""
		if payload == "" {
			return nil
		}
		return onEvent(ev, payload)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		lineBytes, err := readLineLimited(br, maxEventBytes)
		if err != nil && err != io.EOF {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if len(lineBytes) > 0 || err != io.EOF {
			line := strings.TrimRight(string(lineBytes), "\r\n")
			switch {
			case line == "":
				if ferr := flush(); ferr != nil {
					return ferr
				}
			case strings.HasPrefix(line, ":"):
				// SSE comment / keepalive
			case strings.HasPrefix(line, "event:"):
				eventType = strings.TrimSpace(line[len("event:"):])
			case strings.HasPrefix(line, "data:"):
				piece := strings.TrimLeft(line[len("data:"):], " \t")
				sep := 0
				if len(dataLines) > 0 {
					sep = 1
				}
				dataBytes += len(piece) + sep
				if dataBytes > maxEventBytes {
					return fmt.Errorf("SSE event exceeded %d byte limit.", maxEventBytes)
				}
				dataLines = append(dataLines, piece)
			}
		}
		if err == io.EOF {
			return flush()
		}
	}
}

// truncatedStreamError reports a response stream that closed before its protocol marked it finished.
// A proxy or server can end such a stream cleanly, so a clean EOF alone says nothing about completeness.
// An aborted request is still reported as an abort. Rules and wording follow the TS adapters.
func truncatedStreamError(ctx context.Context, stream, marker string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("%s stream ended without %s; the response is incomplete.", stream, marker)
}

func readLineLimited(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > maxBytes {
			return nil, fmt.Errorf("SSE event exceeded %d byte limit.", maxBytes)
		}
		line = append(line, frag...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}

func applyHeaders(dst http.Header, sources ...types.ProviderHeaders) {
	for _, src := range sources {
		for name, val := range src {
			if val == nil {
				dst.Del(name)
			} else {
				dst.Set(name, *val)
			}
		}
	}
}

func joinEndpointURL(baseURL, suffix string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	basePath := strings.TrimRight(u.Path, "/")
	if !strings.HasPrefix(suffix, "/") {
		suffix = "/" + suffix
	}
	u.Path = basePath + suffix
	return u.String(), nil
}

func readErrorSnippet(r io.Reader, maxRunes int) string {
	b, err := io.ReadAll(io.LimitReader(r, 16*1024))
	if err != nil {
		return ""
	}
	trimmed := strings.TrimSpace(string(b))
	runes := []rune(trimmed)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return trimmed
}

func httpClientOrDefault(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return http.DefaultClient
}

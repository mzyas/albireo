package provider

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// MaxImageBytes caps decoded raster image payloads at 10 MiB.
const MaxImageBytes = 10 * 1024 * 1024

// AllowedImageMIMETypes lists raster MIME types forwarded natively to model endpoints (excludes SVG).
var AllowedImageMIMETypes = []string{"image/png", "image/jpeg", "image/webp", "image/gif"}

var (
	allowedImageSet = map[string]struct{}{
		"image/png":  {},
		"image/jpeg": {},
		"image/webp": {},
		"image/gif":  {},
	}
	base64ImagePattern = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
	remoteOrDataURIRe  = regexp.MustCompile(`(?i)^(?:https?:|data:)`)
)

// ValidatedImage represents a verified raster image safe to pass to providers.
type ValidatedImage struct {
	MimeType string
	Data     string
}

// ValidateImagePart checks MIME allowlist, rejects URLs/data URIs, and validates base64 size <= MaxImageBytes.
func ValidateImagePart(mimeType, data string) (ValidatedImage, string, bool) {
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if _, ok := allowedImageSet[mime]; !ok {
		return ValidatedImage{}, fmt.Sprintf(`unsupported MIME type "%s"`, mimeType), false
	}
	raw := strings.TrimSpace(data)
	if remoteOrDataURIRe.MatchString(raw) {
		return ValidatedImage{}, "remote URLs and data URIs are not allowed; provide raw base64", false
	}
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, raw)
	if cleaned == "" || len(cleaned)%4 != 0 || !base64ImagePattern.MatchString(cleaned) {
		return ValidatedImage{}, "invalid base64 payload", false
	}
	padding := 0
	if strings.HasSuffix(cleaned, "==") {
		padding = 2
	} else if strings.HasSuffix(cleaned, "=") {
		padding = 1
	}
	decodedBytes := (len(cleaned)*3)/4 - padding
	if decodedBytes <= 0 {
		return ValidatedImage{}, "empty image payload", false
	}
	if decodedBytes > MaxImageBytes {
		return ValidatedImage{}, fmt.Sprintf("image exceeds %d bytes", MaxImageBytes), false
	}
	return ValidatedImage{MimeType: mime, Data: cleaned}, "", true
}

// ExtractToolResultImages validates image parts embedded in tool_result.parts.
func ExtractToolResultImages(parts []types.ToolResultPart) (images []ValidatedImage, rejectedNotes []string) {
	for _, part := range parts {
		if part.Type != "image" {
			continue
		}
		img, reason, ok := ValidateImagePart(part.MimeType, part.Data)
		if ok {
			images = append(images, img)
		} else {
			rejectedNotes = append(rejectedNotes, fmt.Sprintf("[omitted image: %s]", reason))
		}
	}
	return images, rejectedNotes
}

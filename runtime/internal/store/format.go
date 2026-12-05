package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

const (
	FormatVersion = 2
	titleMaxRunes = 80
)

var (
	idPattern  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]{0,62}[A-Za-z0-9_-])?$`)
	deviceName = regexp.MustCompile(`^(?i)(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\..*)?$`)
	wsRunRe    = regexp.MustCompile(`\s+`)
)

// SessionMeta holds cached summary metadata about a saved session.
type SessionMeta struct {
	ID           string `json:"id"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	Cwd          string `json:"cwd"`
	Title        string `json:"title"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	MessageCount int    `json:"messageCount"`
}

// IsValidID validates a session or artifact identifier for safe cross-platform file names.
func IsValidID(id string) bool {
	return idPattern.MatchString(id) && !deviceName.MatchString(id)
}

// AssertValidID returns ErrInvalidID if id is unsafe as a filename.
func AssertValidID(id string) error {
	if !IsValidID(id) {
		return NewError(ErrInvalidID, "Invalid session id.")
	}
	return nil
}

// NewSessionID generates a sortable UTC timestamp + random hex session ID.
func NewSessionID(now ...time.Time) string {
	t := time.Now().UTC()
	if len(now) > 0 {
		t = now[0].UTC()
	}
	var rnd [3]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s-%s", t.Format("20060102-150405"), hex.EncodeToString(rnd[:]))
}

// HeaderRecord is line 1 of a <id>.jsonl file.
type HeaderRecord struct {
	Type      string `json:"type"`
	V         int    `json:"v"`
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	Cwd       string `json:"cwd"`
}

// MessageRecord appends one message node to <id>.jsonl.
type MessageRecord struct {
	Type        string        `json:"type"`
	At          int64         `json:"at"`
	ID          string        `json:"id,omitempty"`
	ParentID    *string       `json:"parentId"`
	HasParentID bool          `json:"-"`
	Message     types.Message `json:"message"`
}

// KeptNode is one preserved post-compaction message inside CompactionRecord.
type KeptNode struct {
	ID      string        `json:"id"`
	At      int64         `json:"at"`
	Message types.Message `json:"message"`
}

// CompactionRecord appends a compaction summary root plus kept trailing messages.
type CompactionRecord struct {
	Type     string        `json:"type"`
	At       int64         `json:"at"`
	ID       string        `json:"id"`
	ParentID *string       `json:"parentId"`
	Summary  string        `json:"summary"`
	Message  types.Message `json:"message"`
	Kept     []KeptNode    `json:"kept"`
}

// ClearRecord records a /clear branch reset.
type ClearRecord struct {
	Type     string  `json:"type"`
	At       int64   `json:"at"`
	ID       string  `json:"id"`
	ParentID *string `json:"parentId"`
}

// BranchRecord switches the active branch head pointer.
type BranchRecord struct {
	Type     string  `json:"type"`
	At       int64   `json:"at"`
	TargetID *string `json:"targetId"`
}

// EncodeRecord serializes a record as a single LF-terminated JSON line without HTML escaping.
func EncodeRecord(record any) ([]byte, error) {
	raw, err := fsutil.MarshalJSONNoEscape(record)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// ParseHeader validates line 1 of a session JSONL file.
func ParseHeader(line, expectedID string) (HeaderRecord, error) {
	obj, ok := decodeJSONObject(line)
	if !ok {
		return HeaderRecord{}, NewError(ErrCorrupt, "The session file does not start with a valid header.")
	}
	typ, _ := obj["type"].(string)
	v, okV := jsonStrictInt(obj["v"])
	if typ != "session" || !okV {
		return HeaderRecord{}, NewError(ErrCorrupt, "The session file does not start with a valid header.")
	}
	if v < 1 {
		return HeaderRecord{}, NewError(ErrCorrupt, "The session file does not start with a valid header.")
	}
	if v > FormatVersion {
		return HeaderRecord{}, NewError(ErrUnsupported, "This session was saved by a newer version of Albiagent.")
	}
	id, okID := obj["id"].(string)
	createdAt, okCreated := jsonInt64(obj["createdAt"])
	cwd, okCwd := obj["cwd"].(string)
	if !okID || id != expectedID || !okCreated || !okCwd {
		return HeaderRecord{}, NewError(ErrCorrupt, "The session file does not match its name.")
	}
	return HeaderRecord{
		Type:      "session",
		V:         v,
		ID:        id,
		CreatedAt: createdAt,
		Cwd:       cwd,
	}, nil
}

// ParseRecord parses and validates one non-header record line; returns ok=false for corrupt/truncated lines.
func ParseRecord(line string) (any, bool) {
	obj, ok := decodeJSONObject(line)
	if !ok {
		return nil, false
	}
	at, okAt := jsonInt64(obj["at"])
	if !okAt {
		return nil, false
	}
	typ, _ := obj["type"].(string)
	switch typ {
	case "message":
		msgObj, ok := obj["message"].(map[string]any)
		if !ok {
			return nil, false
		}
		msg, ok := validateMessage(msgObj)
		if !ok {
			return nil, false
		}
		rec := MessageRecord{
			Type:    "message",
			At:      at,
			Message: msg,
		}
		if rawID, hasID := obj["id"]; hasID {
			s, ok := rawID.(string)
			if !ok {
				return nil, false
			}
			rec.ID = s
		}
		if rawParent, hasParent := obj["parentId"]; hasParent {
			rec.HasParentID = true
			if rawParent == nil {
				rec.ParentID = nil
			} else if s, ok := rawParent.(string); ok {
				rec.ParentID = &s
			} else {
				return nil, false
			}
		}
		return rec, true

	case "compaction":
		id, okID := obj["id"].(string)
		summary, okSum := obj["summary"].(string)
		msgObj, okMsg := obj["message"].(map[string]any)
		keptArr, okKept := obj["kept"].([]any)
		if !okID || !okSum || !okMsg || !okKept {
			return nil, false
		}
		var parentID *string
		if rawParent, hasParent := obj["parentId"]; hasParent && rawParent != nil {
			s, ok := rawParent.(string)
			if !ok {
				return nil, false
			}
			parentID = &s
		} else if !hasParent {
			return nil, false
		}
		msg, ok := validateMessage(msgObj)
		if !ok {
			return nil, false
		}
		kept := make([]KeptNode, 0, len(keptArr))
		for _, itemAny := range keptArr {
			itemObj, ok := itemAny.(map[string]any)
			if !ok || itemObj == nil {
				return nil, false
			}
			kid, okKID := itemObj["id"].(string)
			kat, okKAt := jsonInt64(itemObj["at"])
			kmsgObj, okKMsg := itemObj["message"].(map[string]any)
			if !okKID || !okKAt || !okKMsg {
				return nil, false
			}
			kmsg, ok := validateMessage(kmsgObj)
			if !ok {
				return nil, false
			}
			kept = append(kept, KeptNode{ID: kid, At: kat, Message: kmsg})
		}
		return CompactionRecord{
			Type:     "compaction",
			At:       at,
			ID:       id,
			ParentID: parentID,
			Summary:  summary,
			Message:  msg,
			Kept:     kept,
		}, true

	case "clear":
		id, okID := obj["id"].(string)
		if !okID {
			return nil, false
		}
		rawParent, hasParent := obj["parentId"]
		if !hasParent {
			return nil, false
		}
		var parentID *string
		if rawParent != nil {
			s, ok := rawParent.(string)
			if !ok {
				return nil, false
			}
			parentID = &s
		}
		return ClearRecord{
			Type:     "clear",
			At:       at,
			ID:       id,
			ParentID: parentID,
		}, true

	case "branch":
		rawTarget, hasTarget := obj["targetId"]
		if !hasTarget {
			return nil, false
		}
		var targetID *string
		if rawTarget != nil {
			s, ok := rawTarget.(string)
			if !ok {
				return nil, false
			}
			targetID = &s
		}
		return BranchRecord{
			Type:     "branch",
			At:       at,
			TargetID: targetID,
		}, true

	default:
		return nil, false
	}
}

// ParseMeta validates a cached <id>.json metadata file.
func ParseMeta(data []byte, id string) (SessionMeta, bool) {
	obj, ok := decodeJSONObject(string(data))
	if !ok {
		return SessionMeta{}, false
	}
	gotID, okID := obj["id"].(string)
	createdAt, okCreated := jsonInt64(obj["createdAt"])
	updatedAt, okUpdated := jsonInt64(obj["updatedAt"])
	cwd, okCwd := obj["cwd"].(string)
	title, okTitle := obj["title"].(string)
	provider, okProv := obj["provider"].(string)
	model, okModel := obj["model"].(string)
	msgCount, okCount := jsonStrictInt(obj["messageCount"])
	if !okID || gotID != id || !okCreated || !okUpdated || !okCwd || !okTitle || !okProv || !okModel || !okCount {
		return SessionMeta{}, false
	}
	return SessionMeta{
		ID:           id,
		CreatedAt:    createdAt,
		UpdatedAt:    updatedAt,
		Cwd:          cwd,
		Title:        title,
		Provider:     provider,
		Model:        model,
		MessageCount: msgCount,
	}, true
}

// TitleFromMessage derives a short single-line title from the first non-empty line of a user message.
func TitleFromMessage(msg types.Message) string {
	if msg.Role != "user" || msg.Kind == "compaction" || msg.Kind == "notice" {
		return ""
	}
	var textParts []string
	for _, p := range msg.Content {
		if p.Type == "text" {
			textParts = append(textParts, p.Text)
		}
	}
	joined := strings.Join(textParts, "\n")
	var firstLine string
	for _, line := range strings.Split(joined, "\n") {
		if strings.TrimSpace(line) != "" {
			firstLine = line
			break
		}
	}
	squeezed := strings.TrimSpace(wsRunRe.ReplaceAllString(firstLine, " "))
	runes := []rune(squeezed)
	if len(runes) > titleMaxRunes {
		return string(runes[:titleMaxRunes-1]) + "…"
	}
	return squeezed
}

// SameDir compares two workspace paths (case-insensitively on Windows).
func SameDir(a, b string) bool {
	norm := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = filepath.Clean(p)
		}
		if runtime.GOOS == "windows" {
			return strings.ToLower(abs)
		}
		return abs
	}
	return norm(a) == norm(b)
}

func validateMessage(obj map[string]any) (types.Message, bool) {
	if obj == nil {
		return types.Message{}, false
	}
	var msg types.Message
	if rawID, exists := obj["id"]; exists {
		s, ok := rawID.(string)
		if !ok {
			return types.Message{}, false
		}
		msg.ID = s
	}
	if rawKind, exists := obj["kind"]; exists {
		k, ok := rawKind.(string)
		if !ok || (k != "message" && k != "compaction" && k != "notice") {
			return types.Message{}, false
		}
		msg.Kind = k
	}
	role, okRole := obj["role"].(string)
	if !okRole || (role != "user" && role != "assistant") {
		return types.Message{}, false
	}
	msg.Role = role

	contentArr, okContent := obj["content"].([]any)
	if !okContent {
		return types.Message{}, false
	}
	parts := make([]types.ContentPart, 0, len(contentArr))
	for _, pAny := range contentArr {
		pObj, ok := pAny.(map[string]any)
		if !ok || pObj == nil {
			return types.Message{}, false
		}
		part, ok := validateContentPart(pObj)
		if !ok {
			return types.Message{}, false
		}
		parts = append(parts, part)
	}
	msg.Content = parts

	if rawNative, exists := obj["native"]; exists {
		nObj, ok := rawNative.(map[string]any)
		if !ok || nObj == nil {
			return types.Message{}, false
		}
		prov, okProv := nObj["provider"].(string)
		mod, okMod := nObj["model"].(string)
		if !okProv || !okMod {
			return types.Message{}, false
		}
		np := &types.NativePayload{Provider: prov, Model: mod}
		if apiVal, hasAPI := nObj["api"]; hasAPI {
			apiStr, ok := apiVal.(string)
			if !ok {
				return types.Message{}, false
			}
			np.API = apiStr
		}
		if payloadVal, hasPayload := nObj["payload"]; hasPayload {
			rawPayload, err := fsutil.MarshalJSONNoEscape(payloadVal)
			if err != nil {
				return types.Message{}, false
			}
			np.Payload = rawPayload
		}
		msg.Native = np
	}

	if rawMeta, exists := obj["meta"]; exists {
		mObj, ok := rawMeta.(map[string]any)
		if !ok || mObj == nil {
			return types.Message{}, false
		}
		metaBytes, err := fsutil.MarshalJSONNoEscape(mObj)
		if err != nil {
			return types.Message{}, false
		}
		var meta types.MessageMeta
		if err := json.Unmarshal(metaBytes, &meta); err != nil {
			return types.Message{}, false
		}
		msg.Meta = &meta
	}

	return msg, true
}

func validateContentPart(obj map[string]any) (types.ContentPart, bool) {
	typ, _ := obj["type"].(string)
	switch typ {
	case "text":
		text, ok := obj["text"].(string)
		if !ok {
			return types.ContentPart{}, false
		}
		return types.ContentPart{Type: "text", Text: text}, true
	case "image":
		mime, okM := obj["mimeType"].(string)
		data, okD := obj["data"].(string)
		if !okM || !okD {
			return types.ContentPart{}, false
		}
		return types.ContentPart{Type: "image", MimeType: mime, Data: data}, true
	case "tool_call":
		id, okID := obj["id"].(string)
		name, okName := obj["name"].(string)
		if !okID || !okName {
			return types.ContentPart{}, false
		}
		var rawInput json.RawMessage
		if inVal, exists := obj["input"]; exists {
			b, err := fsutil.MarshalJSONNoEscape(inVal)
			if err != nil {
				return types.ContentPart{}, false
			}
			rawInput = b
		}
		return types.ContentPart{Type: "tool_call", ID: id, Name: name, Input: rawInput}, true
	case "tool_result":
		callID, okCall := obj["callId"].(string)
		content, okContent := obj["content"].(string)
		if !okCall || !okContent {
			return types.ContentPart{}, false
		}
		part := types.ContentPart{Type: "tool_result", CallID: callID, Content: content}
		if rawErr, exists := obj["isError"]; exists {
			b, ok := rawErr.(bool)
			if !ok {
				return types.ContentPart{}, false
			}
			part.IsError = &b
		}
		if rawParts, exists := obj["parts"]; exists {
			arr, ok := rawParts.([]any)
			if !ok {
				return types.ContentPart{}, false
			}
			subParts := make([]types.ToolResultPart, 0, len(arr))
			for _, itemAny := range arr {
				itemObj, ok := itemAny.(map[string]any)
				if !ok {
					return types.ContentPart{}, false
				}
				sp, ok := validateToolResultPart(itemObj)
				if !ok {
					return types.ContentPart{}, false
				}
				subParts = append(subParts, sp)
			}
			part.Parts = subParts
		}
		return part, true
	default:
		return types.ContentPart{}, false
	}
}

func validateToolResultPart(obj map[string]any) (types.ToolResultPart, bool) {
	typ, _ := obj["type"].(string)
	switch typ {
	case "text":
		text, ok := obj["text"].(string)
		if !ok {
			return types.ToolResultPart{}, false
		}
		return types.ToolResultPart{Type: "text", Text: text}, true
	case "image":
		mime, okM := obj["mimeType"].(string)
		data, okD := obj["data"].(string)
		if !okM || !okD {
			return types.ToolResultPart{}, false
		}
		return types.ToolResultPart{Type: "image", MimeType: mime, Data: data}, true
	case "artifact_ref":
		id, okID := obj["id"].(string)
		mime, okM := obj["mimeType"].(string)
		sum, okS := obj["summary"].(string)
		if !okID || !okM || !okS {
			return types.ToolResultPart{}, false
		}
		out := types.ToolResultPart{Type: "artifact_ref", ID: id, MimeType: mime, Summary: sum}
		if rawBytes, exists := obj["bytes"]; exists {
			b, ok := jsonInt64(rawBytes)
			if !ok {
				return types.ToolResultPart{}, false
			}
			out.Bytes = &b
		}
		return out, true
	default:
		return types.ToolResultPart{}, false
	}
}

func decodeJSONObject(text string) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewBufferString(text))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, false
	}
	return obj, true
}

func jsonStrictInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		return 0, false
	}
	i, err := num.Int64()
	if err != nil {
		return 0, false
	}
	return int(i), true
}

func jsonInt64(v any) (int64, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := num.Int64(); err == nil {
		return i, true
	}
	if f, err := num.Float64(); err == nil {
		return int64(f), true
	}
	return 0, false
}

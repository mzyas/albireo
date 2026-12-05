package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// NewArtifactID generates an artifact identifier compatible with @albiagent/core.
func NewArtifactID(now ...time.Time) string {
	t := time.Now().UTC()
	if len(now) > 0 {
		t = now[0].UTC()
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("art_%s_%s", t.Format("20060102150405"), hex.EncodeToString(rnd[:]))
}

// SliceArtifactText returns a safe paginated rune slice of an artifact's UTF-8 text.
func SliceArtifactText(full string, meta types.ArtifactMeta, opts types.ArtifactReadOptions) types.ArtifactReadResult {
	offset := 0
	if opts.Offset != nil && *opts.Offset > 0 {
		offset = *opts.Offset
	}
	limit := 8000
	if opts.Limit != nil {
		if *opts.Limit < 1 {
			limit = 1
		} else {
			limit = *opts.Limit
		}
	}
	runes := []rune(full)
	total := len(runes)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return types.ArtifactReadResult{
		Meta:       meta,
		Text:       string(runes[offset:end]),
		TotalChars: total,
		Offset:     offset,
		Truncated:  end < total,
	}
}

// FileArtifactStore persists offloaded artifacts on disk as <id>.blob + <id>.meta.json.
type FileArtifactStore struct {
	Dir string
}

// NewFileArtifactStore creates a FileArtifactStore rooted at dir.
func NewFileArtifactStore(dir string) *FileArtifactStore {
	return &FileArtifactStore{Dir: dir}
}

func (s *FileArtifactStore) file(id, ext string) (string, error) {
	if err := AssertValidID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.Dir, id+"."+ext), nil
}

func (s *FileArtifactStore) Put(_ context.Context, input types.ArtifactPutInput) (types.ArtifactMeta, error) {
	id := NewArtifactID()
	if err := AssertValidID(id); err != nil {
		return types.ArtifactMeta{}, err
	}
	summary := input.Summary
	if summary == "" {
		summary = fmt.Sprintf("%s (%d bytes)", input.MimeType, len(input.Data))
	}
	meta := types.ArtifactMeta{
		ID:        id,
		MimeType:  input.MimeType,
		Bytes:     int64(len(input.Data)),
		Summary:   summary,
		CreatedAt: time.Now().UnixMilli(),
	}
	blobPath, err := s.file(id, "blob")
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	metaPath, err := s.file(id, "meta.json")
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	if err := fsutil.EnsurePrivateDir(s.Dir); err != nil {
		return types.ArtifactMeta{}, err
	}
	if err := fsutil.WriteFileAtomic(blobPath, input.Data); err != nil {
		return types.ArtifactMeta{}, err
	}
	metaBytes, err := fsutil.MarshalJSONIndentNoEscape(meta, "", "  ")
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	if err := fsutil.WriteFileAtomic(metaPath, metaBytes); err != nil {
		return types.ArtifactMeta{}, err
	}
	return meta, nil
}

// PutReader streams up to maxBytes (or unlimited when maxBytes <= 0) directly to <id>.blob
// without buffering the entire payload in memory first.
func (s *FileArtifactStore) PutReader(ctx context.Context, r io.Reader, mimeType, summary string, maxBytes int64) (types.ArtifactMeta, error) {
	if err := ctx.Err(); err != nil {
		return types.ArtifactMeta{}, err
	}
	id := NewArtifactID()
	if err := AssertValidID(id); err != nil {
		return types.ArtifactMeta{}, err
	}
	blobPath, err := s.file(id, "blob")
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	metaPath, err := s.file(id, "meta.json")
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	if err := fsutil.EnsurePrivateDir(s.Dir); err != nil {
		return types.ArtifactMeta{}, err
	}

	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return types.ArtifactMeta{}, err
	}
	tmp := filepath.Join(s.Dir, "."+filepath.Base(blobPath)+"."+hex.EncodeToString(rnd[:])+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes)
	}
	n, err := io.Copy(f, src)
	if err != nil {
		_ = f.Close()
		return types.ArtifactMeta{}, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return types.ArtifactMeta{}, err
	}
	if err := f.Close(); err != nil {
		return types.ArtifactMeta{}, err
	}
	if err := os.Rename(tmp, blobPath); err != nil {
		return types.ArtifactMeta{}, err
	}
	cleanup = false

	if summary == "" {
		summary = fmt.Sprintf("%s (%d bytes)", mimeType, n)
	}
	meta := types.ArtifactMeta{
		ID:        id,
		MimeType:  mimeType,
		Bytes:     n,
		Summary:   summary,
		CreatedAt: time.Now().UnixMilli(),
	}
	metaBytes, err := fsutil.MarshalJSONIndentNoEscape(meta, "", "  ")
	if err != nil {
		return types.ArtifactMeta{}, err
	}
	if err := fsutil.WriteFileAtomic(metaPath, metaBytes); err != nil {
		return types.ArtifactMeta{}, err
	}
	return meta, nil
}

func (s *FileArtifactStore) Get(_ context.Context, id string) (types.ArtifactMeta, []byte, bool, error) {
	metaPath, err := s.file(id, "meta.json")
	if err != nil {
		return types.ArtifactMeta{}, nil, false, err
	}
	blobPath, err := s.file(id, "blob")
	if err != nil {
		return types.ArtifactMeta{}, nil, false, err
	}
	metaRaw, err := os.ReadFile(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return types.ArtifactMeta{}, nil, false, nil
		}
		return types.ArtifactMeta{}, nil, false, err
	}
	blob, err := os.ReadFile(blobPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return types.ArtifactMeta{}, nil, false, nil
		}
		return types.ArtifactMeta{}, nil, false, err
	}
	meta, ok := parseArtifactMeta(metaRaw, id)
	if !ok {
		return types.ArtifactMeta{}, nil, false, nil
	}
	return meta, blob, true, nil
}

func (s *FileArtifactStore) ReadText(ctx context.Context, id string, opts types.ArtifactReadOptions) (types.ArtifactReadResult, bool, error) {
	meta, blob, found, err := s.Get(ctx, id)
	if err != nil || !found {
		return types.ArtifactReadResult{}, false, err
	}
	return SliceArtifactText(string(blob), meta, opts), true, nil
}

func (s *FileArtifactStore) Delete(_ context.Context, id string) error {
	blobPath, err := s.file(id, "blob")
	if err != nil {
		return err
	}
	metaPath, err := s.file(id, "meta.json")
	if err != nil {
		return err
	}
	if err := os.Remove(blobPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(metaPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func parseArtifactMeta(raw []byte, expectedID string) (types.ArtifactMeta, bool) {
	obj, ok := decodeJSONObject(string(raw))
	if !ok {
		return types.ArtifactMeta{}, false
	}
	id, okID := obj["id"].(string)
	mime, okMime := obj["mimeType"].(string)
	bytesVal, okBytes := jsonInt64(obj["bytes"])
	summary, okSum := obj["summary"].(string)
	createdAt, okCreated := jsonInt64(obj["createdAt"])
	if !okID || id != expectedID || !okMime || !okBytes || !okSum || !okCreated {
		return types.ArtifactMeta{}, false
	}
	var m types.ArtifactMeta
	_ = json.Unmarshal(raw, &m)
	m.ID = id
	m.MimeType = mime
	m.Bytes = bytesVal
	m.Summary = summary
	m.CreatedAt = createdAt
	return m, true
}

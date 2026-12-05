package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/types"
)

// LoadedSession contains reconstructed messages, full history tree, and metadata for one session.
type LoadedSession struct {
	Meta     SessionMeta
	Messages []types.Message
	Tree     *types.SessionTreeState
	Skipped  int
}

// ListFilter filters sessions returned by SessionStore.List.
type ListFilter struct {
	Cwd string
}

// SessionStore persists conversations on disk as append-only <id>.jsonl files with <id>.json caches.
type SessionStore struct {
	Dir string
}

// NewSessionStore creates a SessionStore rooted at dir.
func NewSessionStore(dir string) *SessionStore {
	return &SessionStore{Dir: dir}
}

func (s *SessionStore) file(id, ext string) (string, error) {
	if err := AssertValidID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.Dir, id+"."+ext), nil
}

// Record creates a lazy Recording for a new session (writes nothing until the first message).
func (s *SessionStore) Record(providerID, model, cwd string, opts RecordingOptions) *Recording {
	now := time.Now().UnixMilli()
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		absCwd = filepath.Clean(cwd)
	}
	meta := SessionMeta{
		ID:        NewSessionID(),
		CreatedAt: now,
		UpdatedAt: now,
		Cwd:       absCwd,
		Provider:  providerID,
		Model:     model,
	}
	return newRecording(s.Dir, meta, false, 0, opts)
}

// Resume creates a Recording that appends new events to an already-saved session file.
func (s *SessionStore) Resume(providerID, model string, meta SessionMeta, activeCount int, opts RecordingOptions) (*Recording, error) {
	if err := AssertValidID(meta.ID); err != nil {
		return nil, err
	}
	if providerID != "" {
		meta.Provider = providerID
	}
	if model != "" {
		meta.Model = model
	}
	return newRecording(s.Dir, meta, true, activeCount, opts), nil
}

// Load reads and reconstructs a saved session by id.
func (s *SessionStore) Load(id string) (LoadedSession, error) {
	jsonlFile, err := s.file(id, "jsonl")
	if err != nil {
		return LoadedSession{}, err
	}
	rawBytes, err := os.ReadFile(jsonlFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return LoadedSession{}, NewError(ErrNotFound, "No session with that id.")
		}
		return LoadedSession{}, NewError(ErrCorrupt, "The session file could not be read.")
	}

	lines := strings.Split(string(rawBytes), "\n")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	headerLine := ""
	if i < len(lines) {
		headerLine = lines[i]
		i++
	}
	header, err := ParseHeader(headerLine, id)
	if err != nil {
		return LoadedSession{}, err
	}

	nodes := make(map[string]*types.HistoryNode)
	nodeOrder := make([]string, 0)
	var allMessages []types.Message
	var headID *string
	seq := 0
	skipped := 0
	lastAt := header.CreatedAt

	addNode := func(n *types.HistoryNode) {
		if _, exists := nodes[n.ID]; !exists {
			nodeOrder = append(nodeOrder, n.ID)
		}
		nodes[n.ID] = n
	}

	for _, line := range lines[i:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		recAny, ok := ParseRecord(line)
		if !ok {
			skipped++
			continue
		}
		switch rec := recAny.(type) {
		case MessageRecord:
			lastAt = rec.At
			nodeID := rec.ID
			if nodeID == "" {
				nodeID = rec.Message.ID
			}
			if nodeID == "" {
				seq++
				nodeID = fmt.Sprintf("v1_%d", seq)
			}
			var parentID *string
			if rec.HasParentID {
				if rec.ParentID == nil {
					parentID = nil
				} else if _, exists := nodes[*rec.ParentID]; exists {
					p := *rec.ParentID
					parentID = &p
				} else if headID != nil {
					p := *headID
					parentID = &p
				}
			} else if headID != nil {
				p := *headID
				parentID = &p
			}
			addNode(&types.HistoryNode{
				ID:          nodeID,
				ParentID:    parentID,
				At:          rec.At,
				Message:     rec.Message,
				ResetBranch: rec.Message.Kind == "compaction",
			})
			h := nodeID
			headID = &h
			allMessages = append(allMessages, rec.Message)

		case CompactionRecord:
			lastAt = rec.At
			var parentID *string
			if rec.ParentID != nil {
				if _, exists := nodes[*rec.ParentID]; exists {
					p := *rec.ParentID
					parentID = &p
				} else if headID != nil {
					p := *headID
					parentID = &p
				}
			}
			addNode(&types.HistoryNode{
				ID:          rec.ID,
				ParentID:    parentID,
				At:          rec.At,
				Message:     rec.Message,
				ResetBranch: true,
			})
			prev := rec.ID
			for _, k := range rec.Kept {
				p := prev
				addNode(&types.HistoryNode{
					ID:       k.ID,
					ParentID: &p,
					At:       k.At,
					Message:  k.Message,
				})
				prev = k.ID
			}
			h := prev
			headID = &h
			allMessages = append(allMessages, rec.Message)

		case ClearRecord:
			lastAt = rec.At
			headID = nil

		case BranchRecord:
			lastAt = rec.At
			if rec.TargetID == nil {
				headID = nil
			} else if _, exists := nodes[*rec.TargetID]; exists {
				t := *rec.TargetID
				headID = &t
			}
		}
	}

	_, activeMessages := types.ReconstructBranchHistory(nodes, headID)
	treeNodes := make([]types.HistoryNode, 0, len(nodeOrder))
	for _, nid := range nodeOrder {
		if n, ok := nodes[nid]; ok {
			treeNodes = append(treeNodes, *n)
		}
	}
	var headCopy *string
	if headID != nil {
		h := *headID
		headCopy = &h
	}
	tree := &types.SessionTreeState{HeadID: headCopy, Nodes: treeNodes}

	cached, hasCached := s.readMeta(id)
	var lastAssistant *types.Message
	for j := len(activeMessages) - 1; j >= 0; j-- {
		if activeMessages[j].Role == "assistant" {
			lastAssistant = &activeMessages[j]
			break
		}
	}
	if lastAssistant == nil {
		for j := len(allMessages) - 1; j >= 0; j-- {
			if allMessages[j].Role == "assistant" {
				lastAssistant = &allMessages[j]
				break
			}
		}
	}

	title := ""
	if hasCached && cached.Title != "" {
		title = cached.Title
	} else {
		for _, m := range activeMessages {
			if t := TitleFromMessage(m); t != "" {
				title = t
				break
			}
		}
		if title == "" {
			for _, m := range allMessages {
				if t := TitleFromMessage(m); t != "" {
					title = t
					break
				}
			}
		}
	}

	provider := ""
	model := ""
	if hasCached {
		provider = cached.Provider
		model = cached.Model
	}
	if provider == "" && lastAssistant != nil {
		if lastAssistant.Meta != nil && lastAssistant.Meta.Provider != "" {
			provider = lastAssistant.Meta.Provider
		} else if lastAssistant.Native != nil {
			provider = lastAssistant.Native.Provider
		}
	}
	if model == "" && lastAssistant != nil {
		if lastAssistant.Meta != nil && lastAssistant.Meta.Model != "" {
			model = lastAssistant.Meta.Model
		} else if lastAssistant.Native != nil {
			model = lastAssistant.Native.Model
		}
	}

	meta := SessionMeta{
		ID:           id,
		CreatedAt:    header.CreatedAt,
		UpdatedAt:    lastAt,
		Cwd:          header.Cwd,
		Title:        title,
		Provider:     provider,
		Model:        model,
		MessageCount: len(activeMessages),
	}
	return LoadedSession{
		Meta:     meta,
		Messages: activeMessages,
		Tree:     tree,
		Skipped:  skipped,
	}, nil
}

// List returns saved sessions matching filter, sorted newest first.
func (s *SessionStore) List(filter ListFilter) ([]SessionMeta, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SessionMeta{}, nil
		}
		return nil, err
	}

	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(name, ".jsonl")
		if IsValidID(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []SessionMeta{}, nil
	}

	// Bounded concurrent read/load across ids
	const maxWorkers = 8
	workers := min(maxWorkers, len(ids))
	jobs := make(chan string, len(ids))
	for _, id := range ids {
		jobs <- id
	}
	close(jobs)

	var mu sync.Mutex
	results := make([]SessionMeta, 0, len(ids))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				meta, ok := s.readMeta(id)
				if !ok {
					loaded, lerr := s.Load(id)
					if lerr != nil {
						continue
					}
					meta = loaded.Meta
				}
				if filter.Cwd != "" && !SameDir(meta.Cwd, filter.Cwd) {
					continue
				}
				mu.Lock()
				results = append(results, meta)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		if results[i].UpdatedAt != results[j].UpdatedAt {
			return results[i].UpdatedAt > results[j].UpdatedAt
		}
		return results[i].ID > results[j].ID
	})
	return results, nil
}

// Latest returns the most recently updated session for cwd, or nil if none exist.
func (s *SessionStore) Latest(cwd string) (*SessionMeta, error) {
	list, err := s.List(ListFilter{Cwd: cwd})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	top := list[0]
	return &top, nil
}

// Delete removes <id>.jsonl and its cached <id>.json.
func (s *SessionStore) Delete(id string) error {
	jsonlPath, err := s.file(id, "jsonl")
	if err != nil {
		return err
	}
	metaPath, err := s.file(id, "json")
	if err != nil {
		return err
	}
	if err := os.Remove(jsonlPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewError(ErrNotFound, "No session with that id.")
		}
		return err
	}
	if err := os.Remove(metaPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *SessionStore) readMeta(id string) (SessionMeta, bool) {
	metaPath, err := s.file(id, "json")
	if err != nil {
		return SessionMeta{}, false
	}
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return SessionMeta{}, false
	}
	return ParseMeta(data, id)
}

package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
)

// RecordingOptions configures asynchronous session persistence.
type RecordingOptions struct {
	OnError func(error)
}

type recordingTask struct {
	kind  string // "record", "meta", "flush", "stop"
	line  []byte
	reply chan struct{}
}

type metaDiskFile struct {
	V            int    `json:"v"`
	ID           string `json:"id"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	Cwd          string `json:"cwd"`
	Title        string `json:"title"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	MessageCount int    `json:"messageCount"`
}

// Recording persists a live session asynchronously via a dedicated ordered writer goroutine.
type Recording struct {
	ID string

	dir  string
	opts RecordingOptions

	mu               sync.Mutex
	meta             SessionMeta
	headerWritten    bool
	lineStartChecked bool
	metaQueued       bool
	stopped          bool
	activeCount      int

	ch   chan recordingTask
	done chan struct{}
}

func newRecording(dir string, meta SessionMeta, headerWritten bool, activeCount int, opts RecordingOptions) *Recording {
	r := &Recording{
		ID:               meta.ID,
		dir:              dir,
		opts:             opts,
		meta:             meta,
		headerWritten:    headerWritten,
		lineStartChecked: !headerWritten,
		activeCount:      activeCount,
		ch:               make(chan recordingTask, 128),
		done:             make(chan struct{}),
	}
	go r.worker()
	return r
}

// Info returns a snapshot of the recording's current metadata.
func (r *Recording) Info() SessionMeta {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.meta
}

// UpdateProvider records a provider/model change and updates <id>.json if already persisted.
func (r *Recording) UpdateProvider(provider, model string) {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.meta.Provider = provider
	r.meta.Model = model
	shouldQueue := r.meta.MessageCount > 0 || r.headerWritten
	r.mu.Unlock()
	if shouldQueue {
		r.queueMeta()
	}
}

// RecordEvent appends a history event to the recording queue.
// For HistoryEventBranch, pass the resulting active branch length as activeBranchLen.
func (r *Recording) RecordEvent(ev types.HistoryEvent, activeBranchLen ...int) {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}

	var rec any
	switch ev.Type {
	case types.HistoryEventMessage:
		if ev.Node == nil {
			r.mu.Unlock()
			return
		}
		rec = MessageRecord{
			Type:     "message",
			At:       ev.Node.At,
			ID:       ev.Node.ID,
			ParentID: ev.Node.ParentID,
			Message:  ev.Node.Message,
		}
		r.meta.MessageCount++
		r.meta.UpdatedAt = ev.Node.At
		if r.meta.Title == "" {
			r.meta.Title = TitleFromMessage(ev.Node.Message)
		}

	case types.HistoryEventCompaction:
		if ev.Node == nil {
			r.mu.Unlock()
			return
		}
		kept := make([]KeptNode, len(ev.Kept))
		for i, k := range ev.Kept {
			kept[i] = KeptNode{ID: k.ID, At: k.At, Message: k.Message}
		}
		rec = CompactionRecord{
			Type:     "compaction",
			At:       ev.Node.At,
			ID:       ev.Node.ID,
			ParentID: ev.Node.ParentID,
			Summary:  ev.Summary,
			Message:  ev.Node.Message,
			Kept:     kept,
		}
		r.meta.MessageCount = 1 + len(kept)
		r.meta.UpdatedAt = ev.Node.At

	case types.HistoryEventClear:
		if !r.headerWritten && ev.ParentID == nil {
			r.mu.Unlock()
			return
		}
		rec = ClearRecord{
			Type:     "clear",
			At:       ev.At,
			ID:       ev.ID,
			ParentID: ev.ParentID,
		}
		r.meta.MessageCount = 0
		r.meta.UpdatedAt = ev.At

	case types.HistoryEventBranch:
		if !r.headerWritten {
			r.mu.Unlock()
			return
		}
		rec = BranchRecord{
			Type:     "branch",
			At:       ev.At,
			TargetID: ev.TargetID,
		}
		if len(activeBranchLen) > 0 {
			r.meta.MessageCount = activeBranchLen[0]
		}
		r.meta.UpdatedAt = ev.At

	default:
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	line, err := EncodeRecord(rec)
	if err != nil {
		r.reportErr(err)
		return
	}
	r.ch <- recordingTask{kind: "record", line: line}
	r.queueMeta()
}

// Flush waits until all previously queued writes have completed.
func (r *Recording) Flush() {
	select {
	case <-r.done:
		return
	default:
	}
	reply := make(chan struct{})
	select {
	case r.ch <- recordingTask{kind: "flush", reply: reply}:
		select {
		case <-reply:
		case <-r.done:
		}
	case <-r.done:
	}
}

// Stop stops accepting new events; pending writes still finish before the worker exits.
func (r *Recording) Stop() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	r.mu.Unlock()
	r.ch <- recordingTask{kind: "stop"}
	<-r.done
}

func (r *Recording) queueMeta() {
	r.mu.Lock()
	if r.metaQueued || r.stopped {
		r.mu.Unlock()
		return
	}
	r.metaQueued = true
	r.mu.Unlock()
	r.ch <- recordingTask{kind: "meta"}
}

func (r *Recording) worker() {
	defer close(r.done)
	for task := range r.ch {
		switch task.kind {
		case "record":
			if err := r.appendLine(task.line); err != nil {
				r.reportErr(err)
			}
		case "meta":
			r.mu.Lock()
			r.metaQueued = false
			m := r.meta
			r.mu.Unlock()
			if err := r.writeMeta(m); err != nil {
				r.reportErr(err)
			}
		case "flush":
			if task.reply != nil {
				close(task.reply)
			}
		case "stop":
			return
		}
	}
}

func (r *Recording) appendLine(line []byte) error {
	if err := r.ensureHeader(); err != nil {
		return err
	}
	if err := r.ensureLineStart(); err != nil {
		return err
	}
	return appendBytes(r.file("jsonl"), line)
}

func (r *Recording) ensureHeader() error {
	r.mu.Lock()
	written := r.headerWritten
	meta := r.meta
	r.mu.Unlock()
	if written {
		return nil
	}
	if err := fsutil.EnsurePrivateDir(r.dir); err != nil {
		return err
	}
	headerLine, err := EncodeRecord(HeaderRecord{
		Type:      "session",
		V:         FormatVersion,
		ID:        meta.ID,
		CreatedAt: meta.CreatedAt,
		Cwd:       meta.Cwd,
	})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(r.file("jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(headerLine)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	r.mu.Lock()
	r.headerWritten = true
	r.mu.Unlock()
	return nil
}

func (r *Recording) ensureLineStart() error {
	r.mu.Lock()
	checked := r.lineStartChecked
	r.mu.Unlock()
	if checked {
		return nil
	}
	path := r.file("jsonl")
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return statErr
	}
	needsNewline := false
	if info.Size() > 0 {
		if _, err := f.Seek(-1, io.SeekEnd); err != nil {
			_ = f.Close()
			return err
		}
		var b [1]byte
		if _, err := io.ReadFull(f, b[:]); err != nil {
			_ = f.Close()
			return err
		}
		if b[0] != '\n' {
			needsNewline = true
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if needsNewline {
		if err := appendBytes(path, []byte("\n")); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.lineStartChecked = true
	r.mu.Unlock()
	return nil
}

func (r *Recording) writeMeta(meta SessionMeta) error {
	disk := metaDiskFile{
		V:            FormatVersion,
		ID:           meta.ID,
		CreatedAt:    meta.CreatedAt,
		UpdatedAt:    meta.UpdatedAt,
		Cwd:          meta.Cwd,
		Title:        meta.Title,
		Provider:     meta.Provider,
		Model:        meta.Model,
		MessageCount: meta.MessageCount,
	}
	encoded, err := fsutil.MarshalJSONIndentNoEscape(disk, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(r.file("json"), encoded)
}

func (r *Recording) file(ext string) string {
	return filepath.Join(r.dir, r.ID+"."+ext)
}

func (r *Recording) reportErr(err error) {
	if r.opts.OnError != nil {
		r.opts.OnError(err)
	}
}

func appendBytes(file string, data []byte) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if errors.Is(cerr, os.ErrClosed) {
		return nil
	}
	return cerr
}

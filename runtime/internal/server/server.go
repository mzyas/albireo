package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mzyas/albiagent/runtime/internal/core"
	"github.com/mzyas/albiagent/runtime/internal/fsutil"
	"github.com/mzyas/albiagent/runtime/internal/types"
	"github.com/mzyas/albiagent/runtime/internal/vault"
)

const (
	maxBodyBytes     = 1_000_000
	sseKeepaliveTick = 15 * time.Second
	// maxSSEBacklogBytes bounds what one event stream may hold for a client that is not keeping up.
	maxSSEBacklogBytes = 32 << 20
)

var vaultHTTPStatus = map[vault.ErrorCode]int{
	vault.ErrInvalid:       http.StatusBadRequest,
	vault.ErrBadKey:        http.StatusUnauthorized,
	vault.ErrUninitialized: http.StatusConflict,
	vault.ErrLocked:        http.StatusConflict,
	vault.ErrCorrupt:       http.StatusConflict,
	vault.ErrUnavailable:   http.StatusServiceUnavailable,
}

var sessionHTTPStatus = map[ManagerErrorCode]int{
	ManagerErrInvalid:     http.StatusBadRequest,
	ManagerErrNotFound:    http.StatusNotFound,
	ManagerErrUnsupported: http.StatusConflict,
}

// PanelServerOptions configures StartPanelServer and StartSingleSessionServer.
type PanelServerOptions struct {
	Port      int                  // 0 picks an ephemeral free loopback port
	PublicDir string               // optional directory overriding panel_dist/monorepo index.html
	PanelHTML []byte               // optional in-memory HTML override (for tests/embedding)
	Secrets   *vault.SecretManager // optional Vault SecretManager backing /secrets and /providers
}

// PanelServer is a running loopback HTTP/SSE server bridging GUI/panel clients to SessionManager.
type PanelServer struct {
	URL   string
	Addr  string
	Token string

	manager    *SessionManager
	opts       PanelServerOptions
	httpServer *http.Server
	listener   net.Listener

	wsMu       sync.Mutex
	workspaces map[string]*Workspace

	streamMu sync.Mutex
	streams  map[int64]*sseClient
	nextCID  atomic.Int64

	unsubscribes []func()
	closeOnce    sync.Once
}

type sseClient struct {
	id        int64
	sessionID string
	wake      chan struct{} // capacity 1: something is queued
	closeCh   chan struct{}
	closed    atomic.Bool

	mu      sync.Mutex
	queue   [][]byte // events not yet picked up by the writer
	backlog int      // their total size
}

func newSSEClient(id int64, sessionID string) *sseClient {
	return &sseClient{id: id, sessionID: sessionID, wake: make(chan struct{}, 1), closeCh: make(chan struct{})}
}

// push queues an event without ever blocking the session that emits it. A stream never skips events:
// a client that falls further behind than maxSSEBacklogBytes is disconnected instead, and its
// reconnection starts from a fresh snapshot.
func (c *sseClient) push(payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return
	}
	// A single event over the limit (a large history_reset) still goes out when nothing is waiting.
	if len(c.queue) > 0 && c.backlog+len(payload) > maxSSEBacklogBytes {
		c.queue, c.backlog = nil, 0
		c.terminate()
		return
	}
	c.queue = append(c.queue, payload)
	c.backlog += len(payload)
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// take removes and returns everything queued.
func (c *sseClient) take() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	queued := c.queue
	c.queue, c.backlog = nil, 0
	return queued
}

func (c *sseClient) terminate() {
	if c.closed.CompareAndSwap(false, true) {
		close(c.closeCh)
	}
}

// StartSingleSessionServer exposes a single pre-built Session behind a single-session SessionManager.
func StartSingleSessionServer(sess *core.Session, opts PanelServerOptions) (*PanelServer, error) {
	return StartPanelServer(SingleSessionManager(sess), opts)
}

// StartPanelServer binds to 127.0.0.1 and serves the Web panel, SSE streams, and control API.
func StartPanelServer(manager *SessionManager, opts PanelServerOptions) (*PanelServer, error) {
	if manager == nil {
		return nil, errors.New("SessionManager is required.")
	}
	var tokRaw [24]byte
	if _, err := rand.Read(tokRaw[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tokRaw[:])

	s := &PanelServer{
		Token:      token,
		manager:    manager,
		opts:       opts,
		workspaces: make(map[string]*Workspace),
		streams:    make(map[int64]*sseClient),
	}

	if opts.Secrets != nil {
		off := opts.Secrets.OnChange(func() {
			s.broadcastEvent("secrets_changed")
		})
		s.unsubscribes = append(s.unsubscribes, off)
	}
	offChange := manager.OnChange(func() {
		s.broadcastEvent("sessions_changed")
	})
	offRemoved := manager.OnRemoved(func(ms *ManagedSession) {
		s.closeSessionStreams(ms.ID)
	})
	s.unsubscribes = append(s.unsubscribes, offChange, offRemoved)

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opts.Port))
	if err != nil {
		s.unsubscribeAll()
		return nil, err
	}
	s.listener = ln
	port := ln.Addr().(*net.TCPAddr).Port
	s.Addr = fmt.Sprintf("127.0.0.1:%d", port)
	s.URL = fmt.Sprintf("http://%s/?token=%s", s.Addr, token)

	allowedHosts := map[string]struct{}{
		fmt.Sprintf("127.0.0.1:%d", port): {},
		fmt.Sprintf("localhost:%d", port): {},
		fmt.Sprintf("[::1]:%d", port):     {},
	}

	s.httpServer = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.serveHTTP(w, r, allowedHosts)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = s.httpServer.Serve(ln)
	}()

	return s, nil
}

// Close unsubscribes manager/vault listeners, closes SSE streams, and shuts down the HTTP listener.
func (s *PanelServer) Close(ctx context.Context) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.unsubscribeAll()
		s.closeAllStreams()
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
		}
		if s.httpServer != nil {
			closeErr = s.httpServer.Shutdown(ctx)
			if closeErr != nil {
				_ = s.httpServer.Close()
			}
		}
	})
	return closeErr
}

func (s *PanelServer) unsubscribeAll() {
	for _, fn := range s.unsubscribes {
		if fn != nil {
			fn()
		}
	}
	s.unsubscribes = nil
}

func (s *PanelServer) broadcastEvent(eventType string) {
	payload, err := fsutil.MarshalJSONNoEscape(map[string]string{"type": eventType})
	if err != nil {
		return
	}
	s.streamMu.Lock()
	clients := make([]*sseClient, 0, len(s.streams))
	for _, c := range s.streams {
		clients = append(clients, c)
	}
	s.streamMu.Unlock()
	for _, c := range clients {
		c.push(payload)
	}
}

func (s *PanelServer) closeSessionStreams(sessionID string) {
	s.streamMu.Lock()
	var targets []*sseClient
	for _, c := range s.streams {
		if c.sessionID == sessionID {
			targets = append(targets, c)
		}
	}
	s.streamMu.Unlock()
	for _, c := range targets {
		c.terminate()
	}
}

func (s *PanelServer) closeAllStreams() {
	s.streamMu.Lock()
	targets := make([]*sseClient, 0, len(s.streams))
	for _, c := range s.streams {
		targets = append(targets, c)
	}
	s.streamMu.Unlock()
	for _, c := range targets {
		c.terminate()
	}
}

func (s *PanelServer) workspaceOf(ms *ManagedSession) *Workspace {
	cwd := ms.Session.Cwd()
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if ws, ok := s.workspaces[cwd]; ok {
		return ws
	}
	ws := NewWorkspace(cwd)
	s.workspaces[cwd] = ws
	return ws
}

func (s *PanelServer) targetSession(id string) *ManagedSession {
	if id != "" {
		return s.manager.Get(id)
	}
	return s.manager.Primary()
}

func (s *PanelServer) serveHTTP(w http.ResponseWriter, r *http.Request, allowedHosts map[string]struct{}) {
	// Security gate: check loopback Host header + constant-time token before any route dispatch.
	if _, ok := allowedHosts[r.Host]; !ok {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "forbidden host")
		return
	}
	q := r.URL.Query()
	var provided string
	if _, hasQuery := q["token"]; hasQuery {
		provided = q.Get("token")
	} else {
		provided = r.Header.Get("X-Albiagent-Token")
	}
	if !safeTokenEqual(provided, s.Token) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "unauthorized")
		return
	}

	escapedPath := r.URL.EscapedPath()
	if escapedPath == "" {
		escapedPath = "/"
	}

	if r.Method == http.MethodGet && escapedPath == "/" {
		html, found, err := loadPanelHTML(s.opts.PublicDir, s.opts.PanelHTML)
		if err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		if !found {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "The panel has not been built. Run `pnpm build` and reload.")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(html)
		return
	}

	if r.Method == http.MethodGet && escapedPath == "/events" {
		s.handleEvents(w, r, q.Get("session"))
		return
	}

	if escapedPath == "/sessions" || strings.HasPrefix(escapedPath, "/sessions/") {
		s.handleSessions(w, r, escapedPath)
		return
	}

	if escapedPath == "/secrets" || strings.HasPrefix(escapedPath, "/secrets/") ||
		escapedPath == "/providers" || strings.HasPrefix(escapedPath, "/providers/") {
		s.handleSecrets(w, r, escapedPath)
		return
	}

	if r.Method == http.MethodGet && escapedPath == "/checkpoints" {
		ms := s.targetSession(q.Get("session"))
		if ms == nil {
			noSuchSession(w)
			return
		}
		tree := ms.Session.TreeState()
		cps := ms.Session.Checkpoints()
		if cps == nil {
			cps = []types.CheckpointInfo{}
		}
		replyJSON(w, http.StatusOK, CheckpointsResponse{
			HeadID:      tree.HeadID,
			Checkpoints: cps,
		})
		return
	}

	if r.Method == http.MethodGet && escapedPath == "/tasks" {
		ms := s.targetSession(q.Get("session"))
		if ms == nil {
			noSuchSession(w)
			return
		}
		tasks := ms.Session.Tasks()
		replyJSON(w, http.StatusOK, TasksResponse{Tasks: tasks})
		return
	}

	if r.Method == http.MethodGet && strings.HasPrefix(escapedPath, "/workspace/") {
		ms := s.targetSession(q.Get("session"))
		if ms == nil {
			noSuchSession(w)
			return
		}
		s.handleWorkspace(w, r, escapedPath, s.workspaceOf(ms))
		return
	}

	if r.Method == http.MethodPost && escapedPath == "/command" {
		s.handleCommand(w, r)
		return
	}

	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "not found")
}

func (s *PanelServer) handleEvents(w http.ResponseWriter, r *http.Request, sessionID string) {
	ms := s.targetSession(sessionID)
	if ms == nil {
		noSuchSession(w)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	cid := s.nextCID.Add(1)
	client := newSSEClient(cid, ms.ID)

	s.streamMu.Lock()
	s.streams[cid] = client
	s.streamMu.Unlock()
	defer func() {
		client.terminate()
		s.streamMu.Lock()
		delete(s.streams, cid)
		s.streamMu.Unlock()
	}()

	snap, offSession := ms.Session.SnapshotAndSubscribe(func(ev core.LoggedEvent) {
		raw, err := fsutil.MarshalJSONNoEscape(ev)
		if err != nil {
			return
		}
		client.push(raw)
	})
	defer offSession()

	rc := http.NewResponseController(w)
	if snapBytes, err := marshalSnapshotEvent(snap); err == nil {
		if _, werr := fmt.Fprintf(w, "data: %s\n\n", snapBytes); werr != nil {
			return
		}
		_ = rc.Flush()
	}

	ticker := time.NewTicker(sseKeepaliveTick)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-client.closeCh:
			return
		case <-client.wake:
			for _, payload := range client.take() {
				if _, werr := fmt.Fprintf(w, "data: %s\n\n", payload); werr != nil {
					return
				}
			}
			_ = rc.Flush()
		case <-ticker.C:
			if _, werr := io.WriteString(w, ": ping\n\n"); werr != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

func marshalSnapshotEvent(snap core.Snapshot) ([]byte, error) {
	raw, err := fsutil.MarshalJSONNoEscape(snap)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		m = make(map[string]any)
	}
	m["type"] = "snapshot"
	return fsutil.MarshalJSONNoEscape(m)
}

func (s *PanelServer) handleSessions(w http.ResponseWriter, r *http.Request, escapedPath string) {
	rawParts := strings.Split(escapedPath, "/")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}

	replyErr := func(err error) {
		var me *ManagerError
		if errors.As(err, &me) {
			status, ok := sessionHTTPStatus[me.Code]
			if !ok {
				status = http.StatusBadRequest
			}
			replyJSON(w, status, map[string]any{"error": me.Message, "code": me.Code})
			return
		}
		replyJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}

	if len(parts) == 1 && r.Method == http.MethodGet {
		res, err := s.manager.List()
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, res)
		return
	}

	if len(parts) == 1 && r.Method == http.MethodPost {
		raw, err := readBodyLimited(r.Body, maxBodyBytes)
		if err != nil {
			replyJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "code": ManagerErrInvalid})
			return
		}
		var body map[string]any
		if strings.TrimSpace(raw) != "" {
			body, err = parseJSONObject(raw)
			if err != nil {
				replyJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "code": ManagerErrInvalid})
				return
			}
		} else {
			body = map[string]any{}
		}
		cwd, err := optionalString(body, "cwd")
		if err != nil {
			replyErr(err)
			return
		}
		prov, err := optionalString(body, "provider")
		if err != nil {
			replyErr(err)
			return
		}
		model, err := optionalString(body, "model")
		if err != nil {
			replyErr(err)
			return
		}
		ms, err := s.manager.Create(r.Context(), CreateSessionOptions{
			Cwd:      cwd,
			Provider: prov,
			Model:    model,
		})
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, map[string]any{"session": s.manager.Summarize(ms)})
		return
	}

	if len(parts) < 2 {
		replyJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id, err := url.PathUnescape(parts[1])
	if err != nil {
		replyJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid session id.", "code": ManagerErrInvalid})
		return
	}

	if len(parts) == 3 && parts[2] == "open" && r.Method == http.MethodPost {
		ms, oerr := s.manager.Open(r.Context(), id, OpenOverrides{})
		if oerr != nil {
			replyErr(oerr)
			return
		}
		replyJSON(w, http.StatusOK, map[string]any{"session": s.manager.Summarize(ms)})
		return
	}

	if len(parts) == 2 && r.Method == http.MethodDelete {
		if derr := s.manager.Delete(r.Context(), id); derr != nil {
			replyErr(derr)
			return
		}
		replyJSON(w, http.StatusOK, map[string]any{})
		return
	}

	replyJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

func (s *PanelServer) handleSecrets(w http.ResponseWriter, r *http.Request, escapedPath string) {
	secrets := s.opts.Secrets

	replyErr := func(err error) {
		var ve *vault.Error
		if errors.As(err, &ve) {
			status, ok := vaultHTTPStatus[ve.Code]
			if !ok {
				status = http.StatusInternalServerError
			}
			replyJSON(w, status, map[string]any{"error": ve.Message, "code": ve.Code})
			return
		}
		replyJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}

	if r.Method == http.MethodGet && escapedPath == "/secrets" {
		if secrets == nil {
			replyJSON(w, http.StatusOK, map[string]bool{"enabled": false})
			return
		}
		replyJSON(w, http.StatusOK, secrets.ReloadProviderConfig())
		return
	}
	if secrets == nil {
		replyJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	if r.Method == http.MethodDelete && strings.HasPrefix(escapedPath, "/secrets/service/") {
		rest := strings.TrimPrefix(escapedPath, "/secrets/service/")
		segs := strings.Split(rest, "/")
		if len(segs) != 2 || segs[0] == "" || segs[1] == "" {
			replyErr(vault.NewError(vault.ErrInvalid, "Expected /secrets/service/<scope>/<name>."))
			return
		}
		scope, err1 := url.PathUnescape(segs[0])
		name, err2 := url.PathUnescape(segs[1])
		if err1 != nil || err2 != nil {
			replyErr(vault.NewError(vault.ErrInvalid, "Invalid service secret path."))
			return
		}
		status, err := secrets.DeleteServiceSecret(r.Context(), scope, name)
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, status)
		return
	}

	if r.Method == http.MethodDelete && strings.HasPrefix(escapedPath, "/providers/") {
		rawID := strings.TrimPrefix(escapedPath, "/providers/")
		id, err := url.PathUnescape(rawID)
		if err != nil {
			replyErr(vault.NewError(vault.ErrInvalid, "Invalid provider id."))
			return
		}
		status, err := secrets.DeleteCustomProvider(r.Context(), id)
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, status)
		return
	}

	if r.Method != http.MethodPost {
		replyJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	body, err := readJSONObject(r.Body)
	if err != nil {
		replyErr(vault.NewError(vault.ErrInvalid, err.Error()))
		return
	}

	switch escapedPath {
	case "/secrets/unlock":
		pass, _ := body["passphrase"].(string)
		status, err := secrets.Unlock(r.Context(), pass)
		if err != nil {
			replyErr(err)
			return
		}
		out, err := marshalWithExtra(status, map[string]any{"ok": true})
		if err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		replyRawJSON(w, http.StatusOK, out)
		return

	case "/secrets/provider":
		upd, uerr := parseProviderUpdateBody(body)
		if uerr != nil {
			replyErr(uerr)
			return
		}
		status, err := secrets.SetProvider(r.Context(), upd)
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, status)
		return

	case "/secrets/service":
		upd, serr := parseServiceSecretUpdateBody(body)
		if serr != nil {
			replyErr(serr)
			return
		}
		status, err := secrets.SetServiceSecret(r.Context(), upd)
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, status)
		return

	case "/secrets/lock":
		status, err := secrets.Lock()
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, status)
		return

	case "/providers":
		idStr, _ := body["id"].(string)
		entry := make(map[string]any, len(body))
		for k, v := range body {
			if k != "id" {
				entry[k] = v
			}
		}
		if _, isStr := body["id"].(string); !isStr && body["id"] != nil {
			idStr = fmt.Sprint(body["id"])
		}
		status, err := secrets.UpsertProviderConfig(r.Context(), idStr, entry)
		if err != nil {
			replyErr(err)
			return
		}
		replyJSON(w, http.StatusOK, status)
		return

	default:
		replyJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func parseProviderUpdateBody(body map[string]any) (vault.ProviderUpdate, error) {
	var upd vault.ProviderUpdate
	if p, ok := body["provider"].(string); ok {
		upd.Provider = p
	}
	for _, field := range []string{"apiKey", "baseURL", "model"} {
		raw, exists := body[field]
		if !exists {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return vault.ProviderUpdate{}, vault.NewError(vault.ErrInvalid, field+" must be a string.")
		}
		cp := s
		switch field {
		case "apiKey":
			upd.APIKey = &cp
		case "baseURL":
			upd.BaseURL = &cp
		case "model":
			upd.Model = &cp
		}
	}
	if rawClear, exists := body["clearApiKey"]; exists {
		b, ok := rawClear.(bool)
		if !ok {
			return vault.ProviderUpdate{}, vault.NewError(vault.ErrInvalid, "clearApiKey must be a boolean.")
		}
		upd.ClearAPIKey = b
	}
	return upd, nil
}

func parseServiceSecretUpdateBody(body map[string]any) (vault.ServiceSecretUpdate, error) {
	var upd vault.ServiceSecretUpdate
	if sc, ok := body["scope"].(string); ok {
		upd.Scope = sc
	} else if body["scope"] != nil {
		upd.Scope = fmt.Sprint(body["scope"])
	}
	if nm, ok := body["name"].(string); ok {
		upd.Name = nm
	} else if body["name"] != nil {
		upd.Name = fmt.Sprint(body["name"])
	}
	if rawClear, exists := body["clear"]; exists {
		b, ok := rawClear.(bool)
		if !ok {
			return vault.ServiceSecretUpdate{}, vault.NewError(vault.ErrInvalid, "clear must be a boolean.")
		}
		upd.Clear = b
	}
	if !upd.Clear {
		val, ok := body["value"].(string)
		if !ok {
			return vault.ServiceSecretUpdate{}, vault.NewError(vault.ErrInvalid, "value must be a non-empty string.")
		}
		upd.Value = &val
	}
	return upd, nil
}

func (s *PanelServer) handleWorkspace(w http.ResponseWriter, r *http.Request, escapedPath string, ws *Workspace) {
	q := r.URL.Query()
	var (
		res any
		err error
	)
	switch escapedPath {
	case "/workspace/changes":
		res, err = ws.Changes(r.Context())
	case "/workspace/diff":
		res, err = ws.Diff(r.Context(), q.Get("path"), q.Get("from"))
	case "/workspace/files":
		limit := 50
		if rawLim := q.Get("limit"); rawLim != "" {
			if parsed, perr := strconv.Atoi(rawLim); perr == nil {
				limit = parsed
			}
		}
		res, err = ws.Files(r.Context(), q.Get("q"), limit)
	case "/workspace/file":
		res, err = ws.Preview(r.Context(), q.Get("path"))
	default:
		replyJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	if err != nil {
		var we *WorkspaceError
		if errors.As(err, &we) {
			status := http.StatusBadRequest
			if we.Code == WorkspaceErrNotFound {
				status = http.StatusNotFound
			}
			replyJSON(w, status, map[string]any{"error": we.Message, "code": we.Code})
			return
		}
		replyJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	replyJSON(w, http.StatusOK, res)
}

func (s *PanelServer) handleCommand(w http.ResponseWriter, r *http.Request) {
	fail := func(msg string) {
		replyJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
	}

	cmd, err := readJSONObject(r.Body)
	if err != nil {
		fail(err.Error())
		return
	}
	sessParam, _ := cmd["session"].(string)
	ms := s.targetSession(sessParam)
	if ms == nil {
		noSuchSession(w)
		return
	}
	sess := ms.Session

	replyBody := map[string]any{}
	cmdType, _ := cmd["type"].(string)
	switch cmdType {
	case "send":
		text, ok := cmd["text"].(string)
		if !ok || strings.TrimSpace(text) == "" {
			fail("text required")
			return
		}
		go func() {
			_ = sess.Send(context.Background(), text)
		}()

	case "steer":
		text, ok := cmd["text"].(string)
		if !ok || strings.TrimSpace(text) == "" {
			fail("text required")
			return
		}
		q, qerr := sess.Steer(text)
		if qerr != nil {
			fail(qerr.Error())
			return
		}
		replyBody["queued"] = q

	case "follow_up":
		text, ok := cmd["text"].(string)
		if !ok || strings.TrimSpace(text) == "" {
			fail("text required")
			return
		}
		q, qerr := sess.FollowUp(text)
		if qerr != nil {
			fail(qerr.Error())
			return
		}
		replyBody["queued"] = q

	case "cancel_queued":
		id, ok := cmd["id"].(string)
		if !ok || id == "" {
			fail("id required")
			return
		}
		replyBody["removed"] = sess.CancelQueued(id)

	case "cancel_task":
		id, ok := cmd["id"].(string)
		if !ok || id == "" {
			fail("id required")
			return
		}
		replyBody["cancelled"] = sess.CancelTask(id)

	case "approve":
		id, ok := cmd["id"].(string)
		if !ok {
			fail("id required")
			return
		}
		allow, _ := cmd["allow"].(bool)
		remember := ""
		if rem, _ := cmd["remember"].(string); rem == "session" {
			remember = "session"
		}
		sess.Approve(id, core.ApprovalResponse{Allow: allow, Remember: remember})

	case "abort":
		sess.Abort()

	case "retry":
		go func() {
			_ = sess.Retry(context.Background())
		}()

	case "switch":
		prov, ok := cmd["provider"].(string)
		if !ok {
			fail("provider required")
			return
		}
		model, _ := cmd["model"].(string)
		if err := sess.SwitchProvider(prov, model); err != nil {
			fail(err.Error())
			return
		}

	case "compact":
		var inst string
		if rawInst, exists := cmd["instructions"]; exists {
			sInst, ok := rawInst.(string)
			if !ok {
				fail("instructions must be text")
				return
			}
			inst = sInst
		}
		var keepPtr *int
		if rawKeep, exists := cmd["keepRecent"]; exists {
			k, ok := parseNonNegInt(rawKeep)
			if !ok {
				fail("keepRecent must be a non-negative integer")
				return
			}
			keepPtr = &k
		}
		compRes, cerr := sess.Compact(r.Context(), core.CompactOptions{
			KeepRecent:   keepPtr,
			Instructions: inst,
		})
		if cerr != nil {
			fail(cerr.Error())
			return
		}
		rawComp, merr := fsutil.MarshalJSONNoEscape(compRes)
		if merr != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			return
		}
		replyRawJSON(w, http.StatusAccepted, rawComp)
		return

	case "clear":
		if err := sess.Clear(); err != nil {
			fail(err.Error())
			return
		}

	case "branch":
		rawTarget, exists := cmd["targetId"]
		if !exists {
			fail("targetId must be a checkpoint id or null")
			return
		}
		var targetPtr *string
		if rawTarget != nil {
			strTarget, ok := rawTarget.(string)
			if !ok || strTarget == "" {
				fail("targetId must be a checkpoint id or null")
				return
			}
			targetPtr = &strTarget
		}
		if err := sess.Branch(targetPtr); err != nil {
			fail(err.Error())
			return
		}

	default:
		fail(fmt.Sprintf("unknown command: %v", cmd["type"]))
		return
	}

	replyJSON(w, http.StatusAccepted, replyBody)
}

func safeTokenEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func readBodyLimited(r io.Reader, limit int64) (string, error) {
	if r == nil {
		return "", nil
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > limit {
		return "", errors.New("body too large")
	}
	return string(data), nil
}

func parseJSONObject(text string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, errors.New("The request body must be JSON.")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("The request body must be JSON.")
	}
	obj, ok := value.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("The request body must be an object.")
	}
	return obj, nil
}

func readJSONObject(r io.Reader) (map[string]any, error) {
	raw, err := readBodyLimited(r, maxBodyBytes)
	if err != nil {
		return nil, err
	}
	return parseJSONObject(raw)
}

func optionalString(body map[string]any, key string) (string, error) {
	val, exists := body[key]
	if !exists || val == nil {
		return "", nil
	}
	s, ok := val.(string)
	if !ok {
		return "", &ManagerError{Code: ManagerErrInvalid, Message: key + " must be text."}
	}
	return s, nil
}

func parseNonNegInt(raw any) (int, bool) {
	switch x := raw.(type) {
	case int:
		return x, x >= 0
	case int64:
		return int(x), x >= 0
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return 0, false
		}
		v, err := x.Int64()
		if err != nil || v < 0 {
			return 0, false
		}
		return int(v), true
	case float64:
		if float64(int(x)) == x && x >= 0 {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func marshalWithExtra(base any, extra map[string]any) ([]byte, error) {
	raw, err := fsutil.MarshalJSONNoEscape(base)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		m = make(map[string]any, len(extra))
	}
	for k, v := range extra {
		m[k] = v
	}
	return fsutil.MarshalJSONNoEscape(m)
}

func noSuchSession(w http.ResponseWriter) {
	replyJSON(w, http.StatusNotFound, map[string]any{"error": "No such session.", "code": ManagerErrNotFound})
}

func replyJSON(w http.ResponseWriter, status int, body any) {
	raw, err := fsutil.MarshalJSONNoEscape(body)
	if err != nil {
		replyRawJSON(w, http.StatusInternalServerError, []byte(`{"error":"internal error"}`))
		return
	}
	replyRawJSON(w, status, raw)
}

func replyRawJSON(w http.ResponseWriter, status int, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

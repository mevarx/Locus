package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mevarx/locus/daemon/internal/autonomy"
	"github.com/mevarx/locus/daemon/internal/browser"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/tools"
)

const maxLineBytes = 1024 * 1024

// ResolveSocketPath selects the Unix socket path in priority order:
// flag -> LOCUS_SOCKET -> /run/locusd.sock (if writable) -> $XDG_RUNTIME_DIR/locusd.sock -> ~/.local/share/locus/locusd.sock.
func ResolveSocketPath(flagVal string) string {
	if s := strings.TrimSpace(flagVal); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("LOCUS_SOCKET")); s != "" {
		return s
	}
	if goruntime.GOOS == "windows" {
		// Keep default socket path short (Windows AF_UNIX has a 108-byte sun_path limit).
		return filepath.Join(os.TempDir(), "locusd.sock")
	}
	if goruntime.GOOS != "darwin" && isDirWritable("/run") {
		return "/run/locusd.sock"
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" && isDirWritable(xdg) {
		return filepath.Join(xdg, "locusd.sock")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "locusd.sock")
	}
	return filepath.Join(home, ".local", "share", "locus", "locusd.sock")
}

func isDirWritable(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.CreateTemp(dir, ".locus-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

type Server struct {
	socketPath string
	store      *store.Store
	engine     *runtime.Engine
	browser    *browser.Supervisor
	autonomy   *autonomy.Runner
	mcpMgr     *tools.MCPManager
	registry   *runtime.Registry
	logger     *slog.Logger

	ln     net.Listener
	wg     sync.WaitGroup
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func (s *Server) SetAutonomy(r *autonomy.Runner) {
	s.mu.Lock()
	s.autonomy = r
	s.mu.Unlock()
}

func (s *Server) getAutonomy() *autonomy.Runner {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.autonomy
}

func (s *Server) SetBrowser(sup *browser.Supervisor) {
	s.mu.Lock()
	s.browser = sup
	s.mu.Unlock()
}

func (s *Server) getBrowser() *browser.Supervisor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.browser
}

func (s *Server) SetMCP(mgr *tools.MCPManager, reg *runtime.Registry) {
	s.mu.Lock()
	s.mcpMgr = mgr
	s.registry = reg
	s.mu.Unlock()
}

func (s *Server) getMCP() (*tools.MCPManager, *runtime.Registry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mcpMgr, s.registry
}

func NewServer(socketPath string, st *store.Store, eng *runtime.Engine, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		socketPath: socketPath,
		store:      st,
		engine:     eng,
		logger:     logger,
		conns:      make(map[net.Conn]struct{}),
	}
}

func (s *Server) SocketPath() string {
	return s.socketPath
}

func (s *Server) Listen() error {
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o750); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	if _, err := os.Stat(s.socketPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", s.socketPath, 500*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("another locusd instance is already listening on %s", s.socketPath)
		}
		// Stale socket file left behind by a crash/kill -9.
		if rmErr := os.Remove(s.socketPath); rmErr != nil {
			return fmt.Errorf("remove stale socket %s: %w", s.socketPath, rmErr)
		}
	}

	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", s.socketPath, err)
	}
	if goruntime.GOOS != "windows" {
		if err := os.Chmod(s.socketPath, 0o600); err != nil {
			_ = ln.Close()
			return fmt.Errorf("chmod socket: %w", err)
		}
	}
	s.ln = ln
	return nil
}

func (s *Server) Serve(ctx context.Context) error {
	if s.ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
	}

	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()

	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			return fmt.Errorf("accept unix conn: %w", err)
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()

	var err error
	if ln != nil {
		err = ln.Close()
	}
	_ = os.Remove(s.socketPath)
	return err
}

type connWriter struct {
	mu   sync.Mutex
	conn net.Conn
}

func (w *connWriter) send(env Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = w.conn.Write(b)
	return err
}

func (w *connWriter) sendKind(seq int64, kind string, payload any) error {
	env, err := NewEnvelope(seq, kind, payload)
	if err != nil {
		return err
	}
	return w.send(env)
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
		s.wg.Done()
	}()

	writer := &connWriter{conn: conn}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)

	connID := "conn-" + uuid.NewString()
	var subCancel context.CancelFunc
	var subWG sync.WaitGroup
	var frameCancel context.CancelFunc
	var frameWG sync.WaitGroup
	defer func() {
		if frameCancel != nil {
			frameCancel()
		}
		frameWG.Wait()
		if bc := s.getBrowser(); bc != nil {
			bc.SetStreaming(connID, false, "")
		}
		if subCancel != nil {
			subCancel()
		}
		subWG.Wait()
	}()

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var frame ClientFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			_ = writer.sendKind(0, "error", map[string]any{"error": "invalid json frame: " + err.Error()})
			continue
		}

		switch frame.Kind {
		case "ping":
			_ = writer.sendKind(0, "pong", map[string]any{"ok": true, "ts": time.Now().UTC().Format(time.RFC3339Nano)})

		case "sync.request":
			var req struct {
				LastSeenSeq int64  `json:"last_seen_seq"`
				ThreadID    string `json:"thread_id"`
			}
			_ = json.Unmarshal(frame.Payload, &req)
			if subCancel != nil {
				subCancel()
				subWG.Wait()
			}
			// Subscribe BEFORE reading catch-up events so nothing is missed between snapshot and stream.
			_, evCh, unsub := s.store.Subscribe()
			events, err := s.store.ListEventsSince(ctx, req.LastSeenSeq, 500)
			if err != nil {
				unsub()
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			catchupSeq := req.LastSeenSeq
			eventObjs := make([]map[string]any, 0, len(events))
			for _, ev := range events {
				if ev.Seq > catchupSeq {
					catchupSeq = ev.Seq
				}
				var pObj any = json.RawMessage(ev.PayloadJSON)
				eventObjs = append(eventObjs, map[string]any{
					"seq":       ev.Seq,
					"kind":      ev.Kind,
					"thread_id": ev.ThreadID,
					"ts":        ev.CreatedAt.UTC().Format(time.RFC3339Nano),
					"payload":   pObj,
				})
			}
			bots, _ := s.store.ListBots(ctx)
			tasks, _ := s.store.ListTasks(ctx, req.ThreadID)
			pending, _ := s.store.ListPendingApprovals(ctx)
			var msgs []store.Message
			if req.ThreadID != "" {
				msgs, _ = s.store.ListMessages(ctx, req.ThreadID, 200)
			}

			if err := writer.sendKind(catchupSeq, "sync.catchup", map[string]any{
				"last_seen_seq":     catchupSeq,
				"events":            eventObjs,
				"bots":              bots,
				"tasks":             tasks,
				"pending_approvals": pending,
				"messages":          msgs,
			}); err != nil {
				unsub()
				return
			}

			subCtx, cancel := context.WithCancel(ctx)
			subCancel = cancel
			subWG.Add(1)
			go func(minSeq int64, ch <-chan store.Event, unsubscribe func()) {
				defer subWG.Done()
				defer unsubscribe()
				lastSent := minSeq
				for {
					select {
					case <-subCtx.Done():
						return
					case ev, ok := <-ch:
						if !ok {
							return
						}
						if ev.Seq <= lastSent {
							continue
						}
						lastSent = ev.Seq
						if err := writer.sendKind(ev.Seq, ev.Kind, json.RawMessage(ev.PayloadJSON)); err != nil {
							return
						}
					}
				}
			}(catchupSeq, evCh, unsub)

		case "chat.send":
			var req struct {
				ThreadID string `json:"thread_id"`
				BotID    string `json:"bot_id"`
				Text     string `json:"text"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			task, err := s.engine.SubmitChat(ctx, req.ThreadID, req.BotID, req.Text)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "chat.accepted", map[string]any{
				"task_id":   task.ID,
				"thread_id": task.ThreadID,
				"bot_id":    task.BotID,
			})

		case "approval.decide":
			var req struct {
				ApprovalID string          `json:"approval_id"`
				Decision   string          `json:"decision"`
				EditedArgs json.RawMessage `json:"edited_args"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			edited := ""
			if len(req.EditedArgs) > 0 && string(req.EditedArgs) != "null" {
				edited = string(req.EditedArgs)
			}
			ap, err := s.engine.DecideApproval(ctx, req.ApprovalID, req.Decision, edited)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "approval.decided", map[string]any{
				"approval_id": ap.ID,
				"task_id":     ap.TaskID,
				"status":      ap.Status,
				"decision":    req.Decision,
			})

		case "task.cancel":
			var req struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if err := s.engine.CancelTask(ctx, req.TaskID); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "task.cancelled", map[string]any{"task_id": req.TaskID})

		case "bot.list":
			bots, err := s.store.ListBots(ctx)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "bot.list", map[string]any{"bots": bots})

		case "bot.create":
			var req struct {
				Name         string   `json:"name"`
				SystemPrompt string   `json:"system_prompt"`
				Model        string   `json:"model"`
				AllowedTools []string `json:"allowed_tools"`
				PolicyRules  []any    `json:"policy_rules"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			allowedJSON, _ := json.Marshal(req.AllowedTools)
			rulesJSON, _ := json.Marshal(req.PolicyRules)
			wsRoot := filepath.Join(filepath.Dir(s.socketPath), "bots")
			if bots, err := s.store.ListBots(ctx); err == nil && len(bots) > 0 && bots[0].WorkspacePath != "" {
				wsRoot = filepath.Dir(bots[0].WorkspacePath)
			}
			bot := &store.Bot{
				Name:             req.Name,
				SystemPrompt:     req.SystemPrompt,
				Model:            req.Model,
				AllowedToolsJSON: string(allowedJSON),
				PolicyRulesJSON:  string(rulesJSON),
				WorkspacePath:    filepath.Join(wsRoot, fmt.Sprintf("bot-%d", time.Now().UnixNano())),
			}
			created, err := s.store.CreateBot(ctx, bot)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "bot.created", map[string]any{"bot": created})

		case "task.list":
			var req struct {
				ThreadID string `json:"thread_id"`
			}
			_ = json.Unmarshal(frame.Payload, &req)
			tasks, err := s.store.ListTasks(ctx, req.ThreadID)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "task.list", map[string]any{"tasks": tasks})

		case "approval.list":
			var req struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(frame.Payload, &req)
			aps, err := s.store.ListApprovals(ctx, req.Status)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "approval.list", map[string]any{"approvals": aps})

		case "message.list":
			var req struct {
				ThreadID string `json:"thread_id"`
				Limit    int    `json:"limit"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			msgs, err := s.store.ListMessages(ctx, req.ThreadID, req.Limit)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "message.list", map[string]any{"messages": msgs})

		case "browser.stream":
			bc := s.getBrowser()
			if bc == nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "browser supervisor not configured"})
				continue
			}
			var req struct {
				Enabled bool   `json:"enabled"`
				TaskID  string `json:"task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if req.Enabled {
				if frameCancel == nil {
					_, fCh, fUnsub := bc.SubscribeFrames()
					fCtx, cancel := context.WithCancel(ctx)
					frameCancel = cancel
					frameWG.Add(1)
					go func(ch <-chan browser.Frame, unsubscribe func()) {
						defer frameWG.Done()
						defer unsubscribe()
						for {
							select {
							case <-fCtx.Done():
								return
							case f, ok := <-ch:
								if !ok {
									return
								}
								if err := writer.sendKind(0, "browser.frame", f); err != nil {
									return
								}
							}
						}
					}(fCh, fUnsub)
				}
				bc.SetStreaming(connID, true, req.TaskID)
			} else {
				bc.SetStreaming(connID, false, "")
				if frameCancel != nil {
					frameCancel()
					frameWG.Wait()
					frameCancel = nil
				}
			}
			_ = writer.sendKind(0, "browser.stream.ok", map[string]any{"enabled": req.Enabled})

		case "browser.input":
			bc := s.getBrowser()
			if bc == nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "browser supervisor not configured"})
				continue
			}
			var req browser.InputParams
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			resp, err := bc.ForwardInput(ctx, req)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "browser.input.ok", map[string]any{"url": resp.URL, "title": resp.Title})

		case "browser.record":
			bc := s.getBrowser()
			if bc == nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "browser supervisor not configured"})
				continue
			}
			var req struct {
				Action    string `json:"action"`
				SkillName string `json:"skill_name"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			switch strings.ToLower(strings.TrimSpace(req.Action)) {
			case "start":
				if err := bc.Recorder().Start(req.SkillName); err != nil {
					_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
					continue
				}
				_ = writer.sendKind(0, "browser.record.ok", map[string]any{"recording": true, "skill_name": req.SkillName})
			case "stop":
				sk, err := bc.Recorder().StopAndSave(ctx, s.store)
				if err != nil {
					_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
					continue
				}
				_ = writer.sendKind(0, "browser.record.ok", map[string]any{
					"recording":     false,
					"skill_id":      sk.ID,
					"name":          sk.Name,
					"markdown_spec": sk.MarkdownSpec,
				})
			default:
				_ = writer.sendKind(0, "error", map[string]any{"error": fmt.Sprintf("invalid record action %q (want start or stop)", req.Action)})
			}

		case "secret.submit":
			bc := s.getBrowser()
			if bc == nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "browser supervisor not configured"})
				continue
			}
			var req struct {
				FormID string `json:"form_id"`
				Value  string `json:"value"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "invalid secret.submit frame"})
				continue
			}
			// Invariant 7: never log or echo req.Value.
			if err := bc.SubmitSecret(ctx, req.FormID, req.Value); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "secret.accepted", map[string]any{"form_id": req.FormID, "ok": true})

		case "takeover.resume":
			var req struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if err := s.engine.ResumeTakeover(ctx, req.TaskID); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "takeover.resumed", map[string]any{"task_id": req.TaskID})

		case "skill.list":
			skills, err := s.store.ListSkills(ctx)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "skill.list", map[string]any{"skills": skills})

		case "memory.list":
			var req struct {
				Scope    string `json:"scope"`
				Category string `json:"category"`
			}
			_ = json.Unmarshal(frame.Payload, &req)
			mems, err := s.store.ListMemoriesFiltered(ctx, req.Scope, req.Category)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "memory.list", map[string]any{"memories": mems})

		case "memory.upsert":
			var req struct {
				Scope        string `json:"scope"`
				Category     string `json:"category"`
				Key          string `json:"key"`
				Value        string `json:"value"`
				SourceTaskID string `json:"source_task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			m, err := s.store.UpsertMemory(ctx, &store.Memory{
				Scope:        req.Scope,
				Category:     req.Category,
				Key:          req.Key,
				Value:        req.Value,
				SourceTaskID: req.SourceTaskID,
			})
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "memory.upserted", map[string]any{"memory": m})

		case "memory.delete":
			var req struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if err := s.store.DeleteMemory(ctx, req.ID); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "memory.deleted", map[string]any{"deleted": true, "id": req.ID})

		case "routine.list":
			var req struct {
				EnabledOnly bool `json:"enabled_only"`
			}
			_ = json.Unmarshal(frame.Payload, &req)
			rts, err := s.store.ListRoutines(ctx, req.EnabledOnly)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "routine.list", map[string]any{"routines": rts})

		case "routine.create":
			var req struct {
				BotID        string `json:"bot_id"`
				TriggerType  string `json:"trigger_type"`
				ScheduleExpr string `json:"schedule_expr"`
				SkillID      string `json:"skill_id"`
				Enabled      *bool  `json:"enabled"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if err := autonomy.ValidateSchedule(req.ScheduleExpr); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			enabled := true
			if req.Enabled != nil {
				enabled = *req.Enabled
			}
			botID := req.BotID
			if strings.TrimSpace(botID) == "" {
				botID = store.DefaultBotID
			}
			rt, err := s.store.CreateRoutine(ctx, &store.Routine{
				BotID:        botID,
				TriggerType:  req.TriggerType,
				ScheduleExpr: req.ScheduleExpr,
				SkillID:      req.SkillID,
				Enabled:      enabled,
			})
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "routine.created", map[string]any{"routine": rt})

		case "routine.run":
			ar := s.getAutonomy()
			if ar == nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "autonomy runner not configured"})
				continue
			}
			var req struct {
				RoutineID string `json:"routine_id"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			outcome, err := ar.RunRoutineNow(ctx, req.RoutineID)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "routine.run.ok", map[string]any{"outcome": outcome})

		case "bot.handoff":
			var req struct {
				FromBotID    string `json:"from_bot_id"`
				ToBotID      string `json:"to_bot_id"`
				ThreadID     string `json:"thread_id"`
				Prompt       string `json:"prompt"`
				InheritTaint bool   `json:"inherit_taint"`
			}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			child, err := s.engine.SubmitHandoff(ctx, req.FromBotID, req.ToBotID, req.ThreadID, req.Prompt, req.InheritTaint)
			if err != nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = writer.sendKind(0, "bot.handoff.ok", map[string]any{"task_id": child.ID, "tainted": child.Tainted})

		case "mcp.status":
			mgr, _ := s.getMCP()
			if mgr == nil {
				_ = writer.sendKind(0, "mcp.status", map[string]any{"servers": []tools.MCPServerStatus{}})
				continue
			}
			_ = writer.sendKind(0, "mcp.status", map[string]any{"servers": mgr.Status()})

		case "mcp.refresh":
			mgr, reg := s.getMCP()
			if mgr == nil || reg == nil {
				_ = writer.sendKind(0, "error", map[string]any{"error": "mcp manager not configured"})
				continue
			}
			refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			statuses, err := mgr.Refresh(refreshCtx, reg)
			cancel()
			payload := map[string]any{"servers": statuses}
			if err != nil {
				payload["error"] = err.Error()
			}
			_ = writer.sendKind(0, "mcp.refreshed", payload)

		default:
			_ = writer.sendKind(0, "error", map[string]any{"error": fmt.Sprintf("unknown frame kind %q", frame.Kind)})
		}
	}
}

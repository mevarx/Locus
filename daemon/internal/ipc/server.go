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
	"strings"
	"sync"
	"time"

	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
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
	if isDirWritable("/run") {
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
	logger     *slog.Logger

	ln     net.Listener
	wg     sync.WaitGroup
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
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
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod socket: %w", err)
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

	var subCancel context.CancelFunc
	var subWG sync.WaitGroup
	defer func() {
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

		default:
			_ = writer.sendKind(0, "error", map[string]any{"error": fmt.Sprintf("unknown frame kind %q", frame.Kind)})
		}
	}
}

package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/mevarx/locus/daemon/internal/autonomy"
	"github.com/mevarx/locus/daemon/internal/browser"
	"github.com/mevarx/locus/daemon/internal/desktop"
	"github.com/mevarx/locus/daemon/internal/ipc"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/tools"
	"github.com/mevarx/locus/daemon/internal/vault"
)

const PairTokenTTL = 120 * time.Second

// PairingQR matches protocol/schemas/pairing_qr.schema.json.
type PairingQR struct {
	V         string `json:"v"`
	Transport string `json:"transport"`
	VMPubkey  string `json:"vm_pubkey"`
	PairToken string `json:"pair_token"`
}

type handshakeReqPayload struct {
	DeviceName    string `json:"device_name"`
	Ed25519Pubkey string `json:"ed25519_pubkey"`
	PairToken     string `json:"pair_token,omitempty"`
}

type handshakeRespPayload struct {
	OK       bool   `json:"ok"`
	DeviceID string `json:"device_id"`
	VMPubkey string `json:"vm_pubkey"`
	Error    string `json:"error,omitempty"`
}

func HashPairToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreatePairToken generates a 120-second single-use pairing token and stores only its SHA-256 hash.
func CreatePairToken(ctx context.Context, st *store.Store, id *VMIdentity, transportURL string) (PairingQR, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return PairingQR{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	if err := st.CreatePairToken(ctx, HashPairToken(token), time.Now().UTC().Add(PairTokenTTL)); err != nil {
		return PairingQR{}, err
	}
	return PairingQR{
		V:         "locus.v1",
		Transport: transportURL,
		VMPubkey:  id.PubkeyBase64(),
		PairToken: token,
	}, nil
}

type activeWSConn struct {
	deviceID string
	cancel   context.CancelFunc
	conn     *websocket.Conn
}

// WSServer serves `/v1/ws` inside a Noise_IK_25519_ChaChaPoly_SHA256 E2EE tunnel.
type WSServer struct {
	identity *VMIdentity
	store    *store.Store
	engine   *runtime.Engine
	browser  *browser.Supervisor
	desktop  *desktop.Supervisor
	autonomy *autonomy.Runner
	mcpMgr   *tools.MCPManager
	registry *runtime.Registry
	vault    *vault.Vault
	statusFn func() map[string]any
	logger   *slog.Logger

	mu                 sync.Mutex
	active             map[string][]*activeWSConn // deviceID -> active sessions
	webSessions        map[string]webSession      // SHA-256(token) -> cached browser session
	webauthnChallenges map[string]webauthnChallenge
}

func NewWSServer(id *VMIdentity, st *store.Store, eng *runtime.Engine, logger *slog.Logger) *WSServer {
	if logger == nil {
		logger = slog.Default()
	}
	return &WSServer{
		identity:           id,
		store:              st,
		engine:             eng,
		logger:             logger,
		active:             make(map[string][]*activeWSConn),
		webSessions:        make(map[string]webSession),
		webauthnChallenges: make(map[string]webauthnChallenge),
	}
}

func (s *WSServer) SetBrowser(sup *browser.Supervisor) {
	s.mu.Lock()
	s.browser = sup
	s.mu.Unlock()
}

func (s *WSServer) SetDesktop(sup *desktop.Supervisor) {
	s.mu.Lock()
	s.desktop = sup
	s.mu.Unlock()
}

func (s *WSServer) SetAutonomy(ar *autonomy.Runner) {
	s.mu.Lock()
	s.autonomy = ar
	s.mu.Unlock()
}

func (s *WSServer) SetMCP(mgr *tools.MCPManager, reg *runtime.Registry) {
	s.mu.Lock()
	s.mcpMgr = mgr
	s.registry = reg
	s.mu.Unlock()
}

func (s *WSServer) SetVault(v *vault.Vault) {
	s.mu.Lock()
	s.vault = v
	s.mu.Unlock()
}

// SetStatusProvider supplies a secret-free telemetry snapshot for the daemon.status WS frame.
func (s *WSServer) SetStatusProvider(fn func() map[string]any) {
	s.mu.Lock()
	s.statusFn = fn
	s.mu.Unlock()
}

// RevokeDevice marks deviceID revoked in SQLite and immediately terminates all live WebSockets for it.
func (s *WSServer) RevokeDevice(ctx context.Context, deviceID string) error {
	if err := s.store.RevokePairedDevice(ctx, deviceID); err != nil {
		return err
	}
	_ = s.store.DeleteWebSessionsForDevice(ctx, deviceID)
	s.mu.Lock()
	conns := s.active[deviceID]
	delete(s.active, deviceID)
	for tok, sess := range s.webSessions {
		if sess.deviceID == deviceID {
			delete(s.webSessions, tok)
		}
	}
	s.mu.Unlock()

	for _, c := range conns {
		c.cancel()
		_ = c.conn.Close(websocket.StatusPolicyViolation, "device revoked")
	}
	return nil
}

func (s *WSServer) Handler() http.Handler {
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"v":"locus.v1"}`))
	})
	return mux
}

// RegisterRoutes mounts the Noise_IK /v1/ws transport and self-hosted Web PWA auth/WS endpoints on mux.
func (s *WSServer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/ws", s.handleWS)
	mux.HandleFunc("/v1/web/ws", s.handleWebWS)
	mux.HandleFunc("/api/web/pair", s.handleWebPair)
	mux.HandleFunc("/api/web/session", s.handleWebSession)
	mux.HandleFunc("/api/web/logout", s.handleWebLogout)
	mux.HandleFunc("/api/web/passkey/register/options", s.handlePasskeyRegisterOptions)
	mux.HandleFunc("/api/web/passkey/register/verify", s.handlePasskeyRegisterVerify)
	mux.HandleFunc("/api/web/passkey/login/options", s.handlePasskeyLoginOptions)
	mux.HandleFunc("/api/web/passkey/login/verify", s.handlePasskeyLoginVerify)
	mux.HandleFunc("/api/web/passkey/list", s.handlePasskeyList)
	mux.HandleFunc("/api/web/passkey/delete", s.handlePasskeyDelete)
	mux.HandleFunc("/api/web/voice/status", s.handleVoiceStatus)
	mux.HandleFunc("/api/web/voice/transcribe", s.handleVoiceTranscribe)
}

func (s *WSServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // E2EE authentication is enforced by Noise_IK.
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(12 * 1024 * 1024)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer conn.CloseNow()

	// 1. Noise_IK handshake Message 1 (client -> server).
	hsCtx, hsCancel := context.WithTimeout(ctx, 15*time.Second)
	_, msg1, err := conn.Read(hsCtx)
	if err != nil {
		hsCancel()
		return
	}
	nr := NewNoiseResponder(s.identity.X25519Priv, s.identity.X25519Pub)
	pt1, clientXPub, err := nr.ReadMessage1(msg1)
	if err != nil {
		hsCancel()
		_ = conn.Close(websocket.StatusPolicyViolation, "noise handshake failed")
		return
	}

	var req handshakeReqPayload
	if err := json.Unmarshal(pt1, &req); err != nil {
		hsCancel()
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid handshake payload")
		return
	}

	// Authenticate client Ed25519 key matches Noise_IK static X25519 key.
	clientEdBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Ed25519Pubkey))
	if err != nil || len(clientEdBytes) != ed25519.PublicKeySize {
		hsCancel()
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid ed25519_pubkey")
		return
	}
	derivedXPub, err := Ed25519PubToX25519(clientEdBytes)
	if err != nil || derivedXPub != clientXPub {
		hsCancel()
		_ = conn.Close(websocket.StatusPolicyViolation, "identity key mismatch")
		return
	}

	// Authenticate via single-use pair_token (initial TOFU) OR existing non-revoked paired_devices row.
	var dev *store.PairedDevice
	if tok := strings.TrimSpace(req.PairToken); tok != "" {
		ok, err := s.store.ConsumePairToken(hsCtx, HashPairToken(tok))
		if err != nil || !ok {
			hsCancel()
			_ = conn.Close(websocket.StatusPolicyViolation, "invalid or expired pair_token")
			return
		}
		existing, gErr := s.store.GetPairedDeviceByPubkey(hsCtx, req.Ed25519Pubkey)
		if gErr == nil {
			if existing.RevokedAt != nil {
				hsCancel()
				_ = conn.Close(websocket.StatusPolicyViolation, "device revoked")
				return
			}
			dev = existing
		} else {
			name := strings.TrimSpace(req.DeviceName)
			if name == "" {
				name = "Remote Device"
			}
			dev, err = s.store.AddPairedDevice(hsCtx, &store.PairedDevice{
				Name:          name,
				Ed25519Pubkey: req.Ed25519Pubkey,
			})
			if err != nil {
				hsCancel()
				_ = conn.Close(websocket.StatusInternalError, "failed to record device")
				return
			}
		}
	} else {
		existing, gErr := s.store.GetPairedDeviceByPubkey(hsCtx, req.Ed25519Pubkey)
		if gErr != nil || existing.RevokedAt != nil {
			hsCancel()
			_ = conn.Close(websocket.StatusPolicyViolation, "unauthorized or revoked device")
			return
		}
		dev = existing
	}

	// 2. Noise_IK handshake Message 2 (server -> client).
	respBytes, _ := json.Marshal(handshakeRespPayload{
		OK:       true,
		DeviceID: dev.DeviceID,
		VMPubkey: s.identity.PubkeyBase64(),
	})
	msg2, session, err := nr.WriteMessage2(respBytes)
	if err != nil {
		hsCancel()
		_ = conn.Close(websocket.StatusInternalError, "noise msg2 failed")
		return
	}
	if err := conn.Write(hsCtx, websocket.MessageBinary, msg2); err != nil {
		hsCancel()
		return
	}
	hsCancel()

	readFrame := func(rCtx context.Context) ([]byte, error) {
		_, ct, err := conn.Read(rCtx)
		if err != nil {
			return nil, err
		}
		plain, err := session.DecryptFrame(ct)
		if err != nil {
			_ = conn.Close(websocket.StatusPolicyViolation, "decrypt error")
			return nil, err
		}
		return plain, nil
	}
	writeFrame := func(wCtx context.Context, plain []byte) error {
		ct, err := session.EncryptFrame(plain)
		if err != nil {
			return err
		}
		return conn.Write(wCtx, websocket.MessageBinary, ct)
	}
	s.runSession(ctx, cancel, dev, conn, readFrame, writeFrame)
}

func (s *WSServer) runSession(
	ctx context.Context,
	cancel context.CancelFunc,
	dev *store.PairedDevice,
	conn *websocket.Conn,
	readFrame func(context.Context) ([]byte, error),
	writeFrame func(context.Context, []byte) error,
) {
	// Track live session so revocation terminates it immediately.
	entry := &activeWSConn{deviceID: dev.DeviceID, cancel: cancel, conn: conn}
	s.mu.Lock()
	s.active[dev.DeviceID] = append(s.active[dev.DeviceID], entry)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		list := s.active[dev.DeviceID]
		for i, item := range list {
			if item == entry {
				s.active[dev.DeviceID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(s.active[dev.DeviceID]) == 0 {
			delete(s.active, dev.DeviceID)
		}
		s.mu.Unlock()
	}()

	var writeMu sync.Mutex
	sendEnv := func(seq int64, kind string, payload any) error {
		env, err := ipc.NewEnvelope(seq, kind, payload)
		if err != nil {
			return err
		}
		plain, err := json.Marshal(env)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wCtx, wCancel := context.WithTimeout(ctx, 5*time.Second)
		defer wCancel()
		return writeFrame(wCtx, plain)
	}

	connID := "ws-" + uuid.NewString()
	var subCancel, frameCancel, desktopFrameCancel context.CancelFunc
	var subWG, frameWG, desktopFrameWG sync.WaitGroup
	defer func() {
		if frameCancel != nil {
			frameCancel()
		}
		frameWG.Wait()
		if desktopFrameCancel != nil {
			desktopFrameCancel()
		}
		desktopFrameWG.Wait()
		s.mu.Lock()
		bc := s.browser
		dc := s.desktop
		s.mu.Unlock()
		if bc != nil {
			bc.SetStreaming(connID, false, "")
		}
		if dc != nil {
			dc.SetStreaming(connID, false)
		}
		if subCancel != nil {
			subCancel()
		}
		subWG.Wait()
	}()

	for {
		plain, err := readFrame(ctx)
		if err != nil {
			return
		}
		var frame ipc.ClientFrame
		if err := json.Unmarshal(plain, &frame); err != nil {
			_ = sendEnv(0, "error", map[string]any{"error": "invalid json frame"})
			continue
		}

		// Periodically guard against out-of-band CLI revocations.
		if curDev, gErr := s.store.GetPairedDevice(ctx, dev.DeviceID); gErr != nil || curDev.RevokedAt != nil {
			_ = conn.Close(websocket.StatusPolicyViolation, "device revoked")
			return
		}

		s.mu.Lock()
		bc := s.browser
		dc := s.desktop
		ar := s.autonomy
		mcpMgr := s.mcpMgr
		reg := s.registry
		s.mu.Unlock()

		switch frame.Kind {
		case "ping":
			_ = sendEnv(0, "pong", map[string]any{"ok": true, "device_id": dev.DeviceID})

		case "sync.request":
			var reqPayload struct {
				LastSeenSeq int64  `json:"last_seen_seq"`
				ThreadID    string `json:"thread_id"`
			}
			_ = json.Unmarshal(frame.Payload, &reqPayload)
			if subCancel != nil {
				subCancel()
				subWG.Wait()
			}
			_, evCh, unsub := s.store.Subscribe()
			events, err := s.store.ListEventsSince(ctx, reqPayload.LastSeenSeq, 500)
			if err != nil {
				unsub()
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			catchupSeq := reqPayload.LastSeenSeq
			evObjs := make([]map[string]any, 0, len(events))
			for _, ev := range events {
				if ev.Seq > catchupSeq {
					catchupSeq = ev.Seq
				}
				evObjs = append(evObjs, map[string]any{
					"seq":       ev.Seq,
					"kind":      ev.Kind,
					"thread_id": ev.ThreadID,
					"ts":        ev.CreatedAt.UTC().Format(time.RFC3339Nano),
					"payload":   json.RawMessage(ev.PayloadJSON),
				})
			}
			bots, _ := s.store.ListBots(ctx)
			tasks, _ := s.store.ListTasks(ctx, reqPayload.ThreadID)
			pending, _ := s.store.ListPendingApprovals(ctx)
			var msgs []store.Message
			if reqPayload.ThreadID != "" {
				msgs, _ = s.store.ListMessages(ctx, reqPayload.ThreadID, 200)
			}
			if err := sendEnv(catchupSeq, "sync.catchup", map[string]any{
				"last_seen_seq":     catchupSeq,
				"events":            evObjs,
				"bots":              bots,
				"tasks":             tasks,
				"pending_approvals": pending,
				"messages":          msgs,
			}); err != nil {
				unsub()
				return
			}

			subCtx, sc := context.WithCancel(ctx)
			subCancel = sc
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
						if err := sendEnv(ev.Seq, ev.Kind, json.RawMessage(ev.PayloadJSON)); err != nil {
							return
						}
					}
				}
			}(catchupSeq, evCh, unsub)

		case "chat.send":
			var p struct {
				ThreadID string `json:"thread_id"`
				BotID    string `json:"bot_id"`
				Text     string `json:"text"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			tk, err := s.engine.SubmitChat(ctx, p.ThreadID, p.BotID, p.Text)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "chat.accepted", map[string]any{"task_id": tk.ID, "thread_id": tk.ThreadID, "bot_id": tk.BotID})

		case "approval.decide":
			var p struct {
				ApprovalID string          `json:"approval_id"`
				Decision   string          `json:"decision"`
				EditedArgs json.RawMessage `json:"edited_args"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			edited := ""
			if len(p.EditedArgs) > 0 && string(p.EditedArgs) != "null" {
				edited = string(p.EditedArgs)
			}
			ap, err := s.engine.DecideApproval(ctx, p.ApprovalID, p.Decision, edited)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "approval.decided", map[string]any{"approval_id": ap.ID, "task_id": ap.TaskID, "status": ap.Status, "decision": p.Decision})

		case "secret.submit":
			if bc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "browser supervisor unavailable"})
				continue
			}
			var p struct {
				FormID string `json:"form_id"`
				Value  string `json:"value"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "invalid secret.submit"})
				continue
			}
			if err := bc.SubmitSecret(ctx, p.FormID, p.Value); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "secret.accepted", map[string]any{"form_id": p.FormID, "ok": true})

		case "task.cancel":
			var p struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if err := s.engine.CancelTask(ctx, p.TaskID); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "task.cancelled", map[string]any{"task_id": p.TaskID})

		case "takeover.resume":
			var p struct {
				TaskID string `json:"task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if err := s.engine.ResumeTakeover(ctx, p.TaskID); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "takeover.resumed", map[string]any{"task_id": p.TaskID})

		case "browser.stream":
			if bc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "browser supervisor unavailable"})
				continue
			}
			var p struct {
				Enabled bool   `json:"enabled"`
				TaskID  string `json:"task_id"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if p.Enabled {
				if frameCancel == nil {
					_, fCh, fUnsub := bc.SubscribeFrames()
					fCtx, fc := context.WithCancel(ctx)
					frameCancel = fc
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
								if err := sendEnv(0, "browser.frame", f); err != nil {
									return
								}
							}
						}
					}(fCh, fUnsub)
				}
				bc.SetStreaming(connID, true, p.TaskID)
			} else {
				bc.SetStreaming(connID, false, "")
				if frameCancel != nil {
					frameCancel()
					frameWG.Wait()
					frameCancel = nil
				}
			}
			_ = sendEnv(0, "browser.stream.ok", map[string]any{"enabled": p.Enabled})

		case "browser.input":
			if bc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "browser supervisor unavailable"})
				continue
			}
			var p browser.InputParams
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			resp, err := bc.ForwardInput(ctx, p)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "browser.input.ok", map[string]any{"url": resp.URL, "title": resp.Title})

		case "browser.record":
			if bc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "browser supervisor unavailable"})
				continue
			}
			var p struct {
				Action    string `json:"action"`
				SkillName string `json:"skill_name"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			if p.Action == "start" {
				if err := bc.Recorder().Start(p.SkillName); err != nil {
					_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
					continue
				}
				_ = sendEnv(0, "browser.record.ok", map[string]any{"recording": true, "skill_name": p.SkillName})
			} else {
				sk, err := bc.Recorder().StopAndSave(ctx, s.store)
				if err != nil {
					_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
					continue
				}
				_ = sendEnv(0, "browser.record.ok", map[string]any{"recording": false, "skill_id": sk.ID, "name": sk.Name, "markdown_spec": sk.MarkdownSpec})
			}

		case "memory.list":
			var p struct {
				Scope    string `json:"scope"`
				Category string `json:"category"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			mems, err := s.store.ListMemoriesFiltered(ctx, p.Scope, p.Category)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "memory.list", map[string]any{"memories": mems})

		case "memory.upsert":
			var p struct {
				Scope    string `json:"scope"`
				Category string `json:"category"`
				Key      string `json:"key"`
				Value    string `json:"value"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			m, err := s.store.UpsertMemory(ctx, &store.Memory{Scope: p.Scope, Category: p.Category, Key: p.Key, Value: p.Value})
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "memory.upserted", map[string]any{"memory": m})

		case "memory.delete":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			if err := s.store.DeleteMemory(ctx, p.ID); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "memory.deleted", map[string]any{"deleted": true, "id": p.ID})

		case "routine.list":
			rts, err := s.store.ListRoutines(ctx, false)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "routine.list", map[string]any{"routines": rts})

		case "routine.run":
			if ar == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "autonomy unavailable"})
				continue
			}
			var p struct {
				RoutineID string `json:"routine_id"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			out, err := ar.RunRoutineNow(ctx, p.RoutineID)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "routine.run.ok", map[string]any{"outcome": out})

		case "bot.list":
			bots, _ := s.store.ListBots(ctx)
			_ = sendEnv(0, "bot.list", map[string]any{"bots": bots})

		case "skill.list":
			skills, _ := s.store.ListSkills(ctx)
			_ = sendEnv(0, "skill.list", map[string]any{"skills": skills})

		case "device.list":
			devs, _ := s.store.ListPairedDevices(ctx)
			_ = sendEnv(0, "device.list", map[string]any{"devices": devs})

		case "device.revoke":
			var p struct {
				DeviceID string `json:"device_id"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			if err := s.RevokeDevice(ctx, p.DeviceID); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "device.revoked", map[string]any{"device_id": p.DeviceID})

		case "policy.mode.get":
			_ = sendEnv(0, "policy.mode", map[string]any{"mode": s.engine.ApprovalMode()})

		case "policy.mode.set":
			var p struct {
				Mode string `json:"mode"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			norm, err := s.engine.SetApprovalMode(p.Mode)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "policy.mode", map[string]any{"mode": norm})

		case "openconnector.configure":
			// Secrets go straight to vault.enc; never log, emit, or echo api_key.
			var p struct {
				Endpoint   string `json:"endpoint"`
				APIKey     string `json:"api_key"`
				AuthHeader string `json:"auth_header"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "invalid openconnector.configure payload"})
				continue
			}
			s.mu.Lock()
			vt := s.vault
			mgr := s.mcpMgr
			r := s.registry
			s.mu.Unlock()
			if vt == nil || mgr == nil || r == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "openconnector vault/mcp manager not configured"})
				continue
			}
			endpoint := strings.TrimSpace(p.Endpoint)
			if endpoint == "" {
				endpoint = tools.OpenConnectorCloudEndpoint
			}
			authHeader := strings.TrimSpace(p.AuthHeader)
			if authHeader == "" {
				authHeader = "x-api-key"
			}
			if err := vt.Set(tools.VaultKeyOpenConnectorURL, endpoint); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "failed to store openconnector endpoint"})
				continue
			}
			if err := vt.Set(tools.VaultKeyOpenConnectorAuthHeader, authHeader); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "failed to store openconnector auth header"})
				continue
			}
			if key := strings.TrimSpace(p.APIKey); key != "" {
				if err := vt.Set(tools.VaultKeyOpenConnectorAPIKey, key); err != nil {
					_ = sendEnv(0, "error", map[string]any{"error": "failed to store openconnector api key"})
					continue
				}
			}
			ocCfg, ok := tools.ResolveOpenConnectorConfig(tools.OpenConnectorOptions{
				Endpoint:   endpoint,
				AuthHeader: authHeader,
			}, vt.Get)
			if !ok {
				_ = sendEnv(0, "error", map[string]any{"error": "openconnector configuration incomplete"})
				continue
			}
			mgr.TrackConfig(ocCfg)
			refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			statuses, err := mgr.Refresh(refreshCtx, r)
			cancel()
			resp := map[string]any{
				"configured": true,
				"endpoint":   ocCfg.Endpoint,
				"servers":    statuses,
			}
			if err != nil {
				resp["error"] = err.Error()
			}
			_ = sendEnv(0, "openconnector.configured", resp)

		case "mcp.status":
			if mcpMgr == nil {
				_ = sendEnv(0, "mcp.status", map[string]any{"servers": []tools.MCPServerStatus{}})
				continue
			}
			_ = sendEnv(0, "mcp.status", map[string]any{"servers": mcpMgr.Status()})

		case "mcp.refresh":
			if mcpMgr == nil || reg == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "mcp manager not configured"})
				continue
			}
			refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			statuses, err := mcpMgr.Refresh(refreshCtx, reg)
			cancel()
			payload := map[string]any{"servers": statuses}
			if err != nil {
				payload["error"] = err.Error()
			}
			_ = sendEnv(0, "mcp.refreshed", payload)

		case "task.steer":
			var p struct {
				TaskID string `json:"task_id"`
				Text   string `json:"text"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "invalid task.steer payload"})
				continue
			}
			accepted := s.engine.SteerTask(p.TaskID, p.Text)
			_ = sendEnv(0, "task.steered", map[string]any{"task_id": p.TaskID, "accepted": accepted})

		case "thread.list":
			threads, err := s.store.ListThreads(ctx, 100)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "thread.list", map[string]any{"threads": threads})

		case "thread.messages":
			var p struct {
				ThreadID string `json:"thread_id"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			tid := strings.TrimSpace(p.ThreadID)
			if tid == "" {
				tid = "default"
			}
			msgs, err := s.store.ListMessages(ctx, tid, 200)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "thread.messages", map[string]any{"thread_id": tid, "messages": msgs})

		case "llm.config.get":
			_ = sendEnv(0, "llm.config", s.engine.LLMConfig())

		case "llm.config.set":
			// Never log, emit, or echo api_key; keep it strictly in memory/vault.enc.
			var p struct {
				BaseURL string `json:"base_url"`
				Model   string `json:"model"`
				APIKey  string `json:"api_key"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "invalid llm.config.set payload"})
				continue
			}
			cfgSnap, err := s.engine.SetLLMConfig(p.BaseURL, p.Model, p.APIKey)
			if err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "llm.config", cfgSnap)

		case "desktop.status":
			if dc == nil {
				_ = sendEnv(0, "desktop.status", map[string]any{"enabled": false, "state": "disabled"})
				continue
			}
			_ = sendEnv(0, "desktop.status", dc.Status())

		case "desktop.stream":
			if dc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "desktopd is disabled (start locusd with --enable-desktop)"})
				continue
			}
			var p struct {
				Enabled bool `json:"enabled"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if p.Enabled {
				if desktopFrameCancel == nil {
					_, dCh, dUnsub := dc.SubscribeFrames()
					dCtx, dcCancel := context.WithCancel(ctx)
					desktopFrameCancel = dcCancel
					desktopFrameWG.Add(1)
					go func(ch <-chan desktop.Frame, unsubscribe func()) {
						defer desktopFrameWG.Done()
						defer unsubscribe()
						for {
							select {
							case <-dCtx.Done():
								return
							case f, ok := <-ch:
								if !ok {
									return
								}
								if err := sendEnv(0, "desktop.frame", f); err != nil {
									return
								}
							}
						}
					}(dCh, dUnsub)
				}
				dc.SetStreaming(connID, true)
			} else {
				dc.SetStreaming(connID, false)
				if desktopFrameCancel != nil {
					desktopFrameCancel()
					desktopFrameWG.Wait()
					desktopFrameCancel = nil
				}
			}
			_ = sendEnv(0, "desktop.stream.ok", map[string]any{"enabled": p.Enabled})

		case "desktop.input":
			if dc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "desktopd is disabled (start locusd with --enable-desktop)"})
				continue
			}
			var p desktop.InputParams
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			if _, err := dc.ForwardInput(ctx, p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			_ = sendEnv(0, "desktop.input.ok", map[string]any{"ok": true})

		case "desktop.takeover":
			if dc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "desktopd is disabled (start locusd with --enable-desktop)"})
				continue
			}
			var p struct {
				Active bool `json:"active"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": err.Error()})
				continue
			}
			dc.SetHumanTakeover(p.Active)
			_ = sendEnv(0, "desktop.takeover.ok", map[string]any{"active": p.Active})

		case "desktop.secret.type":
			// Invariant 7: Never write secret value to SQLite, logs, or responses.
			if dc == nil {
				_ = sendEnv(0, "error", map[string]any{"error": "desktopd is disabled (start locusd with --enable-desktop)"})
				continue
			}
			var p struct {
				Value string `json:"value"`
			}
			if err := json.Unmarshal(frame.Payload, &p); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "invalid desktop.secret.type payload"})
				continue
			}
			if err := dc.InjectSecret(ctx, p.Value); err != nil {
				_ = sendEnv(0, "error", map[string]any{"error": "failed to type secret into desktop"})
				continue
			}
			_ = sendEnv(0, "desktop.secret.accepted", map[string]any{"ok": true})

		case "daemon.status":
			s.mu.Lock()
			fn := s.statusFn
			s.mu.Unlock()
			var snap map[string]any
			if fn != nil {
				snap = fn()
			} else {
				snap = BuildHealthSnapshot(HealthConfig{Store: s.store})
			}
			ready := "ready"
			if _, err := s.store.ListBots(ctx); err != nil {
				ready = "not_ready"
			}
			snap["readyz"] = ready
			_ = sendEnv(0, "daemon.status", snap)

		default:
			_ = sendEnv(0, "error", map[string]any{"error": fmt.Sprintf("unknown frame kind %q", frame.Kind)})
		}
	}
}

// WSClient is a Go E2EE client implementing Noise_IK over `/v1/ws`.
type WSClient struct {
	conn     *websocket.Conn
	session  *NoiseSession
	deviceID string
	writeMu  sync.Mutex
	readMu   sync.Mutex
}

func DialWS(ctx context.Context, wsURL string, vmEdPubB64 string, clientID *VMIdentity, deviceName, pairToken string) (*WSClient, error) {
	vmEdBytes, err := base64.StdEncoding.DecodeString(vmEdPubB64)
	if err != nil {
		return nil, fmt.Errorf("decode vm_pubkey: %w", err)
	}
	vmXPub, err := Ed25519PubToX25519(vmEdBytes)
	if err != nil {
		return nil, err
	}

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(12 * 1024 * 1024)

	ni := NewNoiseInitiator(clientID.X25519Priv, clientID.X25519Pub, vmXPub)
	payload, _ := json.Marshal(handshakeReqPayload{
		DeviceName:    deviceName,
		Ed25519Pubkey: clientID.PubkeyBase64(),
		PairToken:     pairToken,
	})
	msg1, err := ni.WriteMessage1(payload)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageBinary, msg1); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	_, msg2, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	pt2, sess, err := ni.ReadMessage2(msg2)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	var resp handshakeRespPayload
	if err := json.Unmarshal(pt2, &resp); err != nil || !resp.OK {
		_ = conn.CloseNow()
		return nil, errors.New("server rejected handshake")
	}
	return &WSClient{conn: conn, session: sess, deviceID: resp.DeviceID}, nil
}

func (c *WSClient) DeviceID() string { return c.deviceID }

func (c *WSClient) Send(ctx context.Context, kind string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	frameBytes, err := json.Marshal(ipc.ClientFrame{Kind: kind, Payload: raw})
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ct, err := c.session.EncryptFrame(frameBytes)
	if err != nil {
		return err
	}
	return c.conn.Write(ctx, websocket.MessageBinary, ct)
}

func (c *WSClient) ReadEnvelope(ctx context.Context) (ipc.Envelope, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	_, ct, err := c.conn.Read(ctx)
	if err != nil {
		return ipc.Envelope{}, err
	}
	pt, err := c.session.DecryptFrame(ct)
	if err != nil {
		return ipc.Envelope{}, err
	}
	var env ipc.Envelope
	if err := json.Unmarshal(pt, &env); err != nil {
		return ipc.Envelope{}, err
	}
	return env, nil
}

func (c *WSClient) Close() error {
	return c.conn.Close(websocket.StatusNormalClosure, "bye")
}

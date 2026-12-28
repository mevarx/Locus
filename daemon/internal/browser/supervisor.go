package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mevarx/locus/daemon/internal/vault"
)

const (
	defaultStreamInterval = 500 * time.Millisecond
	maxNDJSONLineBytes    = 8 * 1024 * 1024 // accommodates base64 JPEG frames
)

type Config struct {
	PythonPath     string
	ScriptPath     string
	StreamInterval time.Duration
	Vault          *vault.Vault
	Logger         *slog.Logger
}

type Frame struct {
	TaskID     string `json:"task_id,omitempty"`
	URL        string `json:"url"`
	JPEGBase64 string `json:"jpeg_base64"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	TS         string `json:"ts"`
}

type SecretField struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Selector string `json:"selector,omitempty"`
	Masked   bool   `json:"masked"`
}

type PendingSecretForm struct {
	FormID   string
	TaskID   string
	Label    string
	Selector string
	VaultKey string
	Fields   []SecretField
}

type InteractParams struct {
	Action    string  `json:"action"`
	ElementID string  `json:"element_id,omitempty"`
	Value     string  `json:"value,omitempty"`
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	DX        float64 `json:"dx,omitempty"`
	DY        float64 `json:"dy,omitempty"`
}

type InputParams struct {
	Type string  `json:"type"` // tap | type | scroll
	X    float64 `json:"x,omitempty"`
	Y    float64 `json:"y,omitempty"`
	Text string  `json:"text,omitempty"`
	DX   float64 `json:"dx,omitempty"`
	DY   float64 `json:"dy,omitempty"`
}

type WorkerResponse struct {
	ID           string   `json:"id"`
	OK           bool     `json:"ok"`
	Untrusted    bool     `json:"untrusted"`
	URL          string   `json:"url,omitempty"`
	Title        string   `json:"title,omitempty"`
	Text         string   `json:"text,omitempty"`
	DetectedGate string   `json:"detected_gate,omitempty"`
	Snapshot     string   `json:"snapshot,omitempty"`
	RefCount     int      `json:"ref_count,omitempty"`
	OutFile      string   `json:"out_file,omitempty"`
	Count        int      `json:"count,omitempty"`
	Handoff      bool     `json:"handoff,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	JPEGBase64   string   `json:"jpeg_base64,omitempty"`
	Width        int      `json:"width,omitempty"`
	Height       int      `json:"height,omitempty"`
	Injected     bool     `json:"injected,omitempty"`
	Keys         []string `json:"keys,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// Supervisor manages a single-slot Camoucat browserd child process with stripped env,
// on-demand JPEG streaming (0 FPS when disabled), masked secret injection, and SKILL.md recording.
type Supervisor struct {
	pythonPath     string
	scriptPath     string
	streamInterval time.Duration
	vault          *vault.Vault
	logger         *slog.Logger

	// Invariant 6: Single-slot mutex guarantees max 1 active browserd Camoucat context.
	slotMu        sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	scanner       *bufio.Scanner
	activeWorkers atomic.Int32
	maxWorkers    atomic.Int32

	// On-demand streaming state (0 FPS when no client subscribes).
	streamMu      sync.Mutex
	streamClients map[string]string // clientID -> taskID
	streamStop    chan struct{}
	streamDone    chan struct{}
	frameCount    atomic.Int64

	// In-memory frame pub/sub bus (frames are NEVER persisted to SQLite).
	subMu      sync.RWMutex
	nextSubID  atomic.Uint64
	frameSubs  map[uint64]chan Frame
	closedSubs bool

	// In-memory masked secret forms (Invariant 7: NEVER persisted to SQLite).
	secretMu    sync.Mutex
	secretForms map[string]PendingSecretForm

	// Teach-a-Task recorder.
	recorder *Recorder
}

func resolvePythonPath(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("LOCUS_BROWSERD_PYTHON")); s != "" {
		return s
	}
	if home, err := os.UserHomeDir(); err == nil {
		venvPy := filepath.Join(home, ".local", "venv", "browserd", "bin", "python")
		if _, err := os.Stat(venvPy); err == nil {
			return venvPy
		}
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	if p, err := exec.LookPath("python"); err == nil {
		return p
	}
	return "python3"
}

func resolveScriptPath(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("LOCUS_BROWSERD_SCRIPT")); s != "" {
		return s
	}
	candidates := []string{
		filepath.Join("browserd", "main.py"),
		filepath.Join("..", "browserd", "main.py"),
		filepath.Join("..", "..", "browserd", "main.py"),
		filepath.Join("..", "..", "..", "browserd", "main.py"),
	}
	for _, c := range candidates {
		if abs, err := filepath.Abs(c); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return abs
			}
		}
	}
	return filepath.Join("browserd", "main.py")
}

// SanitizedBrowserEnv returns a stripped environment with non-secret cache paths
// tailored for Windows, macOS, and Linux so Camoucat can locate its browser binary
// without inheriting host secrets (Invariant 2).
func SanitizedBrowserEnv() []string {
	switch goruntime.GOOS {
	case "windows":
		sysRoot := os.Getenv("SystemRoot")
		if strings.TrimSpace(sysRoot) == "" {
			sysRoot = os.Getenv("WINDIR")
		}
		if strings.TrimSpace(sysRoot) == "" {
			sysRoot = `C:\Windows`
		}
		env := []string{
			"SYSTEMROOT=" + sysRoot,
			"WINDIR=" + sysRoot,
			"COMSPEC=" + filepath.Join(sysRoot, "System32", "cmd.exe"),
			"PATHEXT=.COM;.EXE;.BAT;.CMD",
			"PATH=" + filepath.Join(sysRoot, "System32") + ";" + sysRoot,
			"TEMP=" + os.TempDir(),
			"TMP=" + os.TempDir(),
			"PYTHONUNBUFFERED=1",
		}
		if profile := strings.TrimSpace(os.Getenv("USERPROFILE")); profile != "" {
			env = append(env, "USERPROFILE="+profile)
		}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			env = append(env, "LOCALAPPDATA="+localAppData)
		}
		return env
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			home = "/tmp"
		}
		return []string{
			"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
			"HOME=" + home,
			"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
			"TMPDIR=/tmp",
			"LANG=C.UTF-8",
			"PYTHONUNBUFFERED=1",
		}
	default:
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			home = "/tmp"
		}
		return []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + home,
			"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
			"TMPDIR=/tmp",
			"LANG=C.UTF-8",
			"PYTHONUNBUFFERED=1",
		}
	}
}

func NewSupervisor(cfg Config) *Supervisor {
	interval := cfg.StreamInterval
	if interval <= 0 {
		interval = defaultStreamInterval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Supervisor{
		pythonPath:     resolvePythonPath(cfg.PythonPath),
		scriptPath:     resolveScriptPath(cfg.ScriptPath),
		streamInterval: interval,
		vault:          cfg.Vault,
		logger:         logger,
		streamClients:  make(map[string]string),
		frameSubs:      make(map[uint64]chan Frame),
		secretForms:    make(map[string]PendingSecretForm),
		recorder:       NewRecorder(),
	}
}

func (s *Supervisor) MaxConcurrentWorkers() int32 {
	return s.maxWorkers.Load()
}

func (s *Supervisor) FrameCount() int64 {
	return s.frameCount.Load()
}

// Status returns a secret-free snapshot of browserd worker and streaming state for /healthz.
func (s *Supervisor) Status() map[string]any {
	s.streamMu.Lock()
	streamClients := len(s.streamClients)
	s.streamMu.Unlock()
	active := int(s.activeWorkers.Load())
	state := "idle"
	if streamClients > 0 {
		state = "streaming"
	} else if active > 0 {
		state = "active"
	}
	return map[string]any{
		"state":             state,
		"active_workers":    active,
		"streaming_clients": streamClients,
		"frames_emitted":    s.frameCount.Load(),
	}
}

func (s *Supervisor) SubscribeFrames() (uint64, <-chan Frame, func()) {
	id := s.nextSubID.Add(1)
	ch := make(chan Frame, 8)
	s.subMu.Lock()
	if s.closedSubs {
		close(ch)
		s.subMu.Unlock()
		return id, ch, func() {}
	}
	s.frameSubs[id] = ch
	s.subMu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			s.subMu.Lock()
			if c, ok := s.frameSubs[id]; ok {
				delete(s.frameSubs, id)
				close(c)
			}
			s.subMu.Unlock()
		})
	}
	return id, ch, unsub
}

func (s *Supervisor) broadcastFrame(f Frame) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, ch := range s.frameSubs {
		select {
		case ch <- f:
		default:
		}
	}
}

// SetStreaming enables or disables on-demand JPEG frame polling for clientID.
// When zero clients have streaming enabled, the polling goroutine stops synchronously (0 FPS).
func (s *Supervisor) SetStreaming(clientID string, enabled bool, taskID string) {
	var waitCh chan struct{}

	s.streamMu.Lock()
	if enabled {
		s.streamClients[clientID] = taskID
		if s.streamStop == nil {
			stop := make(chan struct{})
			done := make(chan struct{})
			s.streamStop = stop
			s.streamDone = done
			go s.streamLoop(stop, done)
		}
	} else {
		delete(s.streamClients, clientID)
		if len(s.streamClients) == 0 && s.streamStop != nil {
			close(s.streamStop)
			waitCh = s.streamDone
			s.streamStop = nil
			s.streamDone = nil
		}
	}
	s.streamMu.Unlock()

	if waitCh != nil {
		<-waitCh
	}
}

func (s *Supervisor) streamLoop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(s.streamInterval)
	defer ticker.Stop()

	capture := func() {
		s.streamMu.Lock()
		if len(s.streamClients) == 0 {
			s.streamMu.Unlock()
			return
		}
		var taskID string
		for _, tid := range s.streamClients {
			if tid != "" {
				taskID = tid
				break
			}
		}
		s.streamMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		frame, err := s.CaptureFrame(ctx)
		if err != nil {
			s.logger.Debug("browserd frame capture skipped", "err", err)
			return
		}
		frame.TaskID = taskID
		s.broadcastFrame(frame)
	}

	// Emit one frame immediately when streaming is turned on, then follow ticker interval.
	capture()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			select {
			case <-stop:
				return
			default:
				capture()
			}
		}
	}
}

func (s *Supervisor) ensureWorkerLocked() error {
	if s.cmd != nil && s.cmd.Process != nil {
		return nil
	}
	cmd := exec.Command(s.pythonPath, "-u", s.scriptPath)
	// Invariant 2 (SECRET_ISOLATION): browserd gets zero host secrets.
	cmd.Env = SanitizedBrowserEnv()
	setWorkerProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("browserd stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("browserd stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start browserd (%s %s): %w", s.pythonPath, s.scriptPath, err)
	}

	cur := s.activeWorkers.Add(1)
	for {
		prev := s.maxWorkers.Load()
		if cur <= prev || s.maxWorkers.CompareAndSwap(prev, cur) {
			break
		}
	}

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), maxNDJSONLineBytes)
	s.cmd = cmd
	s.stdin = stdin
	s.scanner = sc
	return nil
}

func (s *Supervisor) stopWorkerLocked() {
	if s.cmd == nil {
		return
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	cmd := s.cmd
	s.cmd = nil
	s.stdin = nil
	s.scanner = nil

	terminateWorkerProcessGroup(cmd)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		killWorkerProcessGroup(cmd)
		<-done
	}
	s.activeWorkers.Add(-1)
}

func (s *Supervisor) call(ctx context.Context, req map[string]any) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()

	if err := ctx.Err(); err != nil {
		return WorkerResponse{}, err
	}
	if err := s.ensureWorkerLocked(); err != nil {
		return WorkerResponse{}, err
	}

	reqID := "br-" + uuid.NewString()
	req["id"] = reqID
	line, err := json.Marshal(req)
	if err != nil {
		return WorkerResponse{}, fmt.Errorf("marshal browserd req: %w", err)
	}
	line = append(line, '\n')

	if _, err := s.stdin.Write(line); err != nil {
		s.stopWorkerLocked()
		return WorkerResponse{}, fmt.Errorf("write browserd stdin: %w", err)
	}

	type scanResult struct {
		ok   bool
		data []byte
		err  error
	}
	resCh := make(chan scanResult, 1)
	sc := s.scanner
	go func() {
		ok := sc.Scan()
		var cp []byte
		if ok {
			cp = append([]byte(nil), sc.Bytes()...)
		}
		resCh <- scanResult{ok: ok, data: cp, err: sc.Err()}
	}()

	select {
	case <-ctx.Done():
		s.stopWorkerLocked()
		return WorkerResponse{}, ctx.Err()
	case sr := <-resCh:
		if !sr.ok {
			s.stopWorkerLocked()
			if sr.err != nil {
				return WorkerResponse{}, fmt.Errorf("browserd read error: %w", sr.err)
			}
			return WorkerResponse{}, errors.New("browserd closed stdout unexpectedly")
		}
		var resp WorkerResponse
		if err := json.Unmarshal(sr.data, &resp); err != nil {
			return WorkerResponse{}, fmt.Errorf("decode browserd response: %w", err)
		}
		if !resp.OK {
			msg := resp.Error
			if msg == "" {
				msg = "browserd op failed"
			}
			return resp, errors.New(msg)
		}
		return resp, nil
	}
}

func (s *Supervisor) Ping(ctx context.Context) (WorkerResponse, error) {
	return s.call(ctx, map[string]any{"op": "ping"})
}

func (s *Supervisor) EnvKeys(ctx context.Context) ([]string, error) {
	resp, err := s.call(ctx, map[string]any{"op": "env_keys"})
	if err != nil {
		return nil, err
	}
	return resp.Keys, nil
}

func (s *Supervisor) Open(ctx context.Context, targetURL string) (WorkerResponse, error) {
	resp, err := s.call(ctx, map[string]any{"op": "open", "url": targetURL})
	if err == nil {
		s.recorder.RecordStep(RecordedStep{Op: "open", URL: targetURL})
	}
	return resp, err
}

func (s *Supervisor) Snapshot(ctx context.Context) (WorkerResponse, error) {
	return s.call(ctx, map[string]any{"op": "snapshot"})
}

func (s *Supervisor) Interact(ctx context.Context, p InteractParams) (WorkerResponse, error) {
	req := map[string]any{
		"op":         "interact",
		"action":     p.Action,
		"element_id": p.ElementID,
		"value":      p.Value,
		"x":          p.X,
		"y":          p.Y,
		"dx":         p.DX,
		"dy":         p.DY,
	}
	resp, err := s.call(ctx, req)
	if err == nil {
		s.recorder.RecordStep(RecordedStep{
			Op:        "interact",
			Action:    p.Action,
			ElementID: p.ElementID,
			Value:     p.Value,
			X:         p.X,
			Y:         p.Y,
			DX:        p.DX,
			DY:        p.DY,
		})
	}
	return resp, err
}

func (s *Supervisor) Collect(ctx context.Context, schema map[string]any, absOutFile string) (WorkerResponse, error) {
	return s.call(ctx, map[string]any{
		"op":       "collect",
		"schema":   schema,
		"out_file": absOutFile,
	})
}

func (s *Supervisor) Handoff(ctx context.Context, reason string) (WorkerResponse, error) {
	return s.call(ctx, map[string]any{
		"op":     "handoff",
		"reason": reason,
	})
}

func (s *Supervisor) ForwardInput(ctx context.Context, p InputParams) (WorkerResponse, error) {
	req := map[string]any{
		"op":   "input",
		"type": p.Type,
		"x":    p.X,
		"y":    p.Y,
		"text": p.Text,
		"dx":   p.DX,
		"dy":   p.DY,
	}
	resp, err := s.call(ctx, req)
	if err == nil {
		s.recorder.RecordStep(RecordedStep{
			Op:   "input",
			Type: p.Type,
			X:    p.X,
			Y:    p.Y,
			Text: p.Text,
			DX:   p.DX,
			DY:   p.DY,
		})
	}
	return resp, err
}

func (s *Supervisor) CaptureFrame(ctx context.Context) (Frame, error) {
	resp, err := s.call(ctx, map[string]any{"op": "frame", "quality": 60})
	if err != nil {
		return Frame{}, err
	}
	s.frameCount.Add(1)
	return Frame{
		URL:        resp.URL,
		JPEGBase64: resp.JPEGBase64,
		Width:      resp.Width,
		Height:     resp.Height,
		TS:         time.Now().UTC().Format(time.RFC3339Nano),
	}, nil
}

// RegisterSecretForm registers an in-memory masked secret form metadata entry.
// No secret values are ever stored in SQLite or logged.
func (s *Supervisor) RegisterSecretForm(taskID, label, selector, vaultKey string, fields []SecretField) PendingSecretForm {
	if len(fields) == 0 {
		fields = []SecretField{{Name: "secret", Label: label, Selector: selector, Masked: true}}
	}
	form := PendingSecretForm{
		FormID:   "sf-" + uuid.NewString(),
		TaskID:   taskID,
		Label:    label,
		Selector: selector,
		VaultKey: vaultKey,
		Fields:   fields,
	}
	s.secretMu.Lock()
	s.secretForms[form.FormID] = form
	s.secretMu.Unlock()
	return form
}

// SubmitSecret consumes formID and injects value directly into browserd (and vault if configured).
// Invariant 7: value is NEVER logged or written to SQLite/messages/task_steps/skills.
func (s *Supervisor) SubmitSecret(ctx context.Context, formID, value string) error {
	s.secretMu.Lock()
	form, ok := s.secretForms[formID]
	if ok {
		delete(s.secretForms, formID)
	}
	s.secretMu.Unlock()
	if !ok {
		return fmt.Errorf("unknown or already-consumed secret form %q", formID)
	}

	if form.VaultKey != "" && s.vault != nil {
		if err := s.vault.Set(form.VaultKey, value); err != nil {
			return fmt.Errorf("store secret in vault: %w", err)
		}
	}

	selector := form.Selector
	if selector == "" && len(form.Fields) > 0 {
		selector = form.Fields[0].Selector
	}
	if _, err := s.call(ctx, map[string]any{
		"op":       "inject_secret",
		"selector": selector,
		"value":    value,
	}); err != nil {
		return errors.New("secret injection failed")
	}
	// Record only a redacted placeholder step if Teach-a-Task recording is active.
	s.recorder.RecordStep(RecordedStep{
		Op:        "secret_placeholder",
		ElementID: selector,
		Label:     form.Label,
	})
	return nil
}

func (s *Supervisor) Recorder() *Recorder {
	return s.recorder
}

func (s *Supervisor) Close() error {
	// Stop streaming ticker synchronously before terminating worker.
	var waitCh chan struct{}
	s.streamMu.Lock()
	s.streamClients = make(map[string]string)
	if s.streamStop != nil {
		close(s.streamStop)
		waitCh = s.streamDone
		s.streamStop = nil
		s.streamDone = nil
	}
	s.streamMu.Unlock()
	if waitCh != nil {
		<-waitCh
	}

	s.subMu.Lock()
	s.closedSubs = true
	for id, ch := range s.frameSubs {
		close(ch)
		delete(s.frameSubs, id)
	}
	s.subMu.Unlock()

	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if s.cmd != nil && s.stdin != nil {
		line, _ := json.Marshal(map[string]any{"id": "close", "op": "close"})
		_, _ = s.stdin.Write(append(line, '\n'))
	}
	s.stopWorkerLocked()
	return nil
}

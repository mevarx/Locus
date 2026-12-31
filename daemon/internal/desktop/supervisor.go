package desktop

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
)

const (
	defaultStreamInterval = 500 * time.Millisecond
	maxNDJSONLineBytes    = 8 * 1024 * 1024 // accommodates base64 JPEG frames
)

type Config struct {
	PythonPath     string
	ScriptPath     string
	Mode           string // "virtual" (default) | "attach"
	Display        string // ":99" for virtual, ":0" for attach
	Width          int
	Height         int
	StreamInterval time.Duration
	Logger         *slog.Logger
}

type Frame struct {
	Display    string `json:"display,omitempty"`
	JPEGBase64 string `json:"jpeg_base64"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	TS         string `json:"ts"`
}

type InputParams struct {
	Type    string  `json:"type"` // click | move | drag | scroll | type | key
	X       float64 `json:"x,omitempty"`
	Y       float64 `json:"y,omitempty"`
	X2      float64 `json:"x2,omitempty"`
	Y2      float64 `json:"y2,omitempty"`
	Button  int     `json:"button,omitempty"`
	Clicks  int     `json:"clicks,omitempty"`
	Text    string  `json:"text,omitempty"`
	Combo   string  `json:"combo,omitempty"`
	DX      float64 `json:"dx,omitempty"`
	DY      float64 `json:"dy,omitempty"`
	StateID string  `json:"state_id,omitempty"`
}

type WorkerResponse struct {
	ID              string         `json:"id"`
	OK              bool           `json:"ok"`
	Untrusted       bool           `json:"untrusted"`
	Mode            string         `json:"mode,omitempty"`
	Display         string         `json:"display,omitempty"`
	JPEGBase64      string         `json:"jpeg_base64,omitempty"`
	Width           int            `json:"width,omitempty"`
	Height          int            `json:"height,omitempty"`
	X               int            `json:"x,omitempty"`
	Y               int            `json:"y,omitempty"`
	StateID         string         `json:"state_id,omitempty"`
	ErrorCode       string         `json:"error_code,omitempty"`
	DisplayGeometry map[string]any `json:"display_geometry,omitempty"`
	Cursor          map[string]any `json:"cursor,omitempty"`
	Injected        bool           `json:"injected,omitempty"`
	Keys            []string       `json:"keys,omitempty"`
	Error           string         `json:"error,omitempty"`
}

// Supervisor manages a single-slot optional desktopd child process with a stripped environment,
// on-demand JPEG streaming (0 FPS when idle), human takeover pause, and direct secret typing.
type Supervisor struct {
	pythonPath     string
	scriptPath     string
	mode           string
	display        string
	width          int
	height         int
	streamInterval time.Duration
	logger         *slog.Logger

	// Single-slot mutex guarantees max 1 active desktopd process.
	slotMu        sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	scanner       *bufio.Scanner
	started       bool
	activeWorkers atomic.Int32

	// On-demand streaming state (0 FPS when no client subscribes).
	streamMu      sync.Mutex
	streamClients map[string]struct{}
	streamStop    chan struct{}
	streamDone    chan struct{}
	frameCount    atomic.Int64

	// In-memory frame pub/sub bus (frames are NEVER persisted to SQLite).
	subMu      sync.RWMutex
	nextSubID  atomic.Uint64
	frameSubs  map[uint64]chan Frame
	closedSubs bool

	humanTakeover   atomic.Bool
	hasLastAgentPos bool
	lastAgentX      int
	lastAgentY      int
}

func resolvePythonPath(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("LOCUS_DESKTOPD_PYTHON")); s != "" {
		return s
	}
	if home, err := os.UserHomeDir(); err == nil {
		venvPy := filepath.Join(home, ".local", "venv", "browserd", "bin", "python")
		if _, err := os.Stat(venvPy); err == nil {
			return venvPy
		}
	}
	if _, err := os.Stat("/opt/locus/venv/bin/python"); err == nil {
		return "/opt/locus/venv/bin/python"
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
	if s := strings.TrimSpace(os.Getenv("LOCUS_DESKTOPD_SCRIPT")); s != "" {
		return s
	}
	candidates := []string{
		"/opt/locus/desktopd/main.py",
		filepath.Join("desktopd", "main.py"),
		filepath.Join("..", "desktopd", "main.py"),
		filepath.Join("..", "..", "desktopd", "main.py"),
		filepath.Join("..", "..", "..", "desktopd", "main.py"),
	}
	for _, c := range candidates {
		if abs, err := filepath.Abs(c); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return abs
			}
		}
	}
	return filepath.Join("desktopd", "main.py")
}

// SanitizedDesktopEnv returns a stripped environment containing zero host secrets (Invariant 2)
// tailored for Windows, macOS, and Linux.
func SanitizedDesktopEnv(display string) []string {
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
		return env
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			home = "/tmp"
		}
		return []string{
			"PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
			"HOME=" + home,
			"TMPDIR=/tmp",
			"LANG=C.UTF-8",
			"PYTHONUNBUFFERED=1",
		}
	default:
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			home = "/tmp"
		}
		env := []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=" + home,
			"TMPDIR=/tmp",
			"LANG=C.UTF-8",
			"PYTHONUNBUFFERED=1",
		}
		if strings.TrimSpace(display) != "" {
			env = append(env, "DISPLAY="+strings.TrimSpace(display))
		}
		return env
	}
}

func NewSupervisor(cfg Config) *Supervisor {
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if goruntime.GOOS == "windows" || goruntime.GOOS == "darwin" {
		if mode == "" || mode == "virtual" {
			mode = "native"
		}
	} else if mode != "attach" {
		mode = "virtual"
	}
	display := strings.TrimSpace(cfg.Display)
	if display == "" {
		switch mode {
		case "native":
			display = "native"
		case "attach":
			display = ":0"
		default:
			display = ":99"
		}
	}
	w, h := cfg.Width, cfg.Height
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 720
	}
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
		mode:           mode,
		display:        display,
		width:          w,
		height:         h,
		streamInterval: interval,
		logger:         logger,
		streamClients:  make(map[string]struct{}),
		frameSubs:      make(map[uint64]chan Frame),
	}
}

func (s *Supervisor) Mode() string    { return s.mode }
func (s *Supervisor) Display() string { return s.display }
func (s *Supervisor) FrameCount() int64 {
	return s.frameCount.Load()
}

func (s *Supervisor) SetHumanTakeover(active bool) {
	s.humanTakeover.Store(active)
}

func (s *Supervisor) IsHumanTakeover() bool {
	return s.humanTakeover.Load()
}

// Status returns a secret-free snapshot of desktopd state for /healthz and desktop.status.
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
		"enabled":           true,
		"state":             state,
		"mode":              s.mode,
		"display":           s.display,
		"resolution":        fmt.Sprintf("%dx%d", s.width, s.height),
		"human_takeover":    s.IsHumanTakeover(),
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

// SetStreaming enables or disables on-demand JPEG polling for clientID.
// When zero clients are subscribed, the polling goroutine stops synchronously (0 FPS).
func (s *Supervisor) SetStreaming(clientID string, enabled bool) {
	var waitCh chan struct{}

	s.streamMu.Lock()
	if enabled {
		s.streamClients[clientID] = struct{}{}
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
		s.streamMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		frame, err := s.captureFrame(ctx)
		if err != nil {
			s.logger.Debug("desktopd frame capture skipped", "err", err)
			return
		}
		s.broadcastFrame(frame)
	}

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
	// Invariant 2 (SECRET_ISOLATION): desktopd gets zero host secrets.
	envDisplay := ""
	if s.mode == "attach" {
		envDisplay = s.display
	}
	cmd.Env = SanitizedDesktopEnv(envDisplay)
	setWorkerProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("desktopd stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("desktopd stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start desktopd (%s %s): %w", s.pythonPath, s.scriptPath, err)
	}

	s.activeWorkers.Add(1)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), maxNDJSONLineBytes)
	s.cmd = cmd
	s.stdin = stdin
	s.scanner = sc
	s.started = false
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
	s.started = false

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

func (s *Supervisor) callLocked(ctx context.Context, req map[string]any) (WorkerResponse, error) {
	if err := ctx.Err(); err != nil {
		return WorkerResponse{}, err
	}
	if err := s.ensureWorkerLocked(); err != nil {
		return WorkerResponse{}, err
	}

	reqID := "dt-" + uuid.NewString()
	req["id"] = reqID
	line, err := json.Marshal(req)
	if err != nil {
		return WorkerResponse{}, fmt.Errorf("marshal desktopd req: %w", err)
	}
	line = append(line, '\n')

	if _, err := s.stdin.Write(line); err != nil {
		s.stopWorkerLocked()
		return WorkerResponse{}, fmt.Errorf("write desktopd stdin: %w", err)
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
	case res := <-resCh:
		if !res.ok {
			s.stopWorkerLocked()
			if res.err != nil {
				return WorkerResponse{}, fmt.Errorf("read desktopd stdout: %w", res.err)
			}
			return WorkerResponse{}, errors.New("desktopd closed stdout unexpectedly")
		}
		var resp WorkerResponse
		if err := json.Unmarshal(res.data, &resp); err != nil {
			return WorkerResponse{}, fmt.Errorf("decode desktopd response: %w", err)
		}
		if !resp.OK {
			msg := resp.Error
			if msg == "" {
				msg = "desktopd operation failed"
			}
			if resp.ErrorCode != "" {
				return resp, fmt.Errorf("%s: %s", resp.ErrorCode, msg)
			}
			return resp, errors.New(msg)
		}
		return resp, nil
	}
}

func (s *Supervisor) call(ctx context.Context, req map[string]any) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	return s.callLocked(ctx, req)
}

func (s *Supervisor) ensureStartedLocked(ctx context.Context) error {
	if s.started && s.cmd != nil {
		return nil
	}
	_, err := s.callLocked(ctx, map[string]any{
		"op":      "start",
		"mode":    s.mode,
		"display": s.display,
		"width":   s.width,
		"height":  s.height,
	})
	if err != nil {
		return err
	}
	s.started = true
	return nil
}

func (s *Supervisor) EnsureStarted(ctx context.Context) error {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	return s.ensureStartedLocked(ctx)
}

func (s *Supervisor) EnvKeys(ctx context.Context) ([]string, error) {
	resp, err := s.call(ctx, map[string]any{"op": "env_keys"})
	if err != nil {
		return nil, err
	}
	return resp.Keys, nil
}

func (s *Supervisor) Screenshot(ctx context.Context) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	resp, err := s.callLocked(ctx, map[string]any{"op": "screenshot", "quality": 70})
	if err != nil {
		return WorkerResponse{}, err
	}
	resp.Untrusted = true
	return resp, nil
}

func (s *Supervisor) captureFrame(ctx context.Context) (Frame, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return Frame{}, err
	}
	resp, err := s.callLocked(ctx, map[string]any{"op": "frame", "quality": 70})
	if err != nil {
		return Frame{}, err
	}
	s.frameCount.Add(1)
	return Frame{
		Display:    s.display,
		JPEGBase64: resp.JPEGBase64,
		Width:      resp.Width,
		Height:     resp.Height,
		TS:         time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func (s *Supervisor) pointerLocked(ctx context.Context) (int, int, error) {
	resp, err := s.callLocked(ctx, map[string]any{"op": "pointer"})
	if err != nil {
		return 0, 0, err
	}
	return resp.X, resp.Y, nil
}

// Pointer returns the current cursor position in screen pixels.
func (s *Supervisor) Pointer(ctx context.Context) (int, int, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return 0, 0, err
	}
	return s.pointerLocked(ctx)
}

// checkMouseYieldLocked enforces opendive-inspired mouse-yield: if the user moved the mouse
// more than 3px since the last agent pointer action, wait briefly for rest and force a fresh look.
func (s *Supervisor) checkMouseYieldLocked(ctx context.Context) error {
	if !s.hasLastAgentPos {
		return nil
	}
	curX, curY, err := s.pointerLocked(ctx)
	if err != nil {
		// Gracefully skip if pointer op is unavailable on the host.
		return nil
	}
	if absInt(curX-s.lastAgentX) <= 3 && absInt(curY-s.lastAgentY) <= 3 {
		return nil
	}
	s.hasLastAgentPos = false
	prevX, prevY := curX, curY
	stable := 0
	for i := 0; i < 4; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		nx, ny, pErr := s.pointerLocked(ctx)
		if pErr != nil {
			break
		}
		if nx == prevX && ny == prevY {
			stable++
			if stable >= 2 {
				break
			}
		} else {
			prevX, prevY = nx, ny
			stable = 0
		}
	}
	return errors.New("user moved mouse; re-capture screen before acting")
}

func (s *Supervisor) recordAgentPosLocked(ctx context.Context) {
	if x, y, err := s.pointerLocked(ctx); err == nil {
		s.lastAgentX, s.lastAgentY = x, y
		s.hasLastAgentPos = true
	}
}

func (s *Supervisor) Click(ctx context.Context, x, y float64, button, clicks int) (WorkerResponse, error) {
	return s.ClickWithState(ctx, x, y, button, clicks, "")
}

func (s *Supervisor) ClickWithState(ctx context.Context, x, y float64, button, clicks int, stateID string) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	if err := s.checkMouseYieldLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	req := map[string]any{"op": "click", "x": x, "y": y, "button": button, "clicks": clicks}
	if sid := strings.TrimSpace(stateID); sid != "" {
		req["state_id"] = sid
	}
	resp, err := s.callLocked(ctx, req)
	if err == nil {
		s.recordAgentPosLocked(ctx)
	}
	return resp, err
}

func (s *Supervisor) Move(ctx context.Context, x, y float64) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	if err := s.checkMouseYieldLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	resp, err := s.callLocked(ctx, map[string]any{"op": "move", "x": x, "y": y})
	if err == nil {
		s.recordAgentPosLocked(ctx)
	}
	return resp, err
}

func (s *Supervisor) Drag(ctx context.Context, x1, y1, x2, y2 float64, button int) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	if err := s.checkMouseYieldLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	resp, err := s.callLocked(ctx, map[string]any{"op": "drag", "x1": x1, "y1": y1, "x2": x2, "y2": y2, "button": button})
	if err == nil {
		s.recordAgentPosLocked(ctx)
	}
	return resp, err
}

func (s *Supervisor) Scroll(ctx context.Context, dx, dy float64) (WorkerResponse, error) {
	return s.ScrollWithState(ctx, dx, dy, "")
}

func (s *Supervisor) ScrollWithState(ctx context.Context, dx, dy float64, stateID string) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	req := map[string]any{"op": "scroll", "dx": dx, "dy": dy}
	if sid := strings.TrimSpace(stateID); sid != "" {
		req["state_id"] = sid
	}
	return s.callLocked(ctx, req)
}

func (s *Supervisor) Type(ctx context.Context, text string) (WorkerResponse, error) {
	return s.TypeWithState(ctx, text, "")
}

func (s *Supervisor) TypeWithState(ctx context.Context, text, stateID string) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	req := map[string]any{"op": "type", "text": text}
	if sid := strings.TrimSpace(stateID); sid != "" {
		req["state_id"] = sid
	}
	return s.callLocked(ctx, req)
}

func (s *Supervisor) Key(ctx context.Context, combo string) (WorkerResponse, error) {
	return s.KeyWithState(ctx, combo, "")
}

func (s *Supervisor) KeyWithState(ctx context.Context, combo, stateID string) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	req := map[string]any{"op": "key", "combo": combo}
	if sid := strings.TrimSpace(stateID); sid != "" {
		req["state_id"] = sid
	}
	return s.callLocked(ctx, req)
}

func (s *Supervisor) Launch(ctx context.Context, app string, args []string) (WorkerResponse, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return WorkerResponse{}, err
	}
	return s.callLocked(ctx, map[string]any{"op": "launch", "app": app, "args": args})
}

func (s *Supervisor) ForwardInput(ctx context.Context, p InputParams) (WorkerResponse, error) {
	switch strings.ToLower(strings.TrimSpace(p.Type)) {
	case "click", "tap":
		btn := p.Button
		if btn <= 0 {
			btn = 1
		}
		clicks := p.Clicks
		if clicks <= 0 {
			clicks = 1
		}
		return s.ClickWithState(ctx, p.X, p.Y, btn, clicks, p.StateID)
	case "move":
		return s.Move(ctx, p.X, p.Y)
	case "drag":
		btn := p.Button
		if btn <= 0 {
			btn = 1
		}
		return s.Drag(ctx, p.X, p.Y, p.X2, p.Y2, btn)
	case "scroll":
		return s.ScrollWithState(ctx, p.DX, p.DY, p.StateID)
	case "type":
		return s.TypeWithState(ctx, p.Text, p.StateID)
	case "key":
		return s.KeyWithState(ctx, p.Combo, p.StateID)
	default:
		return WorkerResponse{}, fmt.Errorf("unknown desktop input type %q", p.Type)
	}
}

// InjectSecret sends a secret directly to desktopd for typing (Invariant 7: never logged or persisted).
func (s *Supervisor) InjectSecret(ctx context.Context, value string) error {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if err := s.ensureStartedLocked(ctx); err != nil {
		return err
	}
	_, err := s.callLocked(ctx, map[string]any{"op": "inject_secret", "value": value})
	return err
}

func (s *Supervisor) Close() error {
	var waitCh chan struct{}
	s.streamMu.Lock()
	s.streamClients = make(map[string]struct{})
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
	if s.cmd != nil {
		_, _ = s.callLocked(context.Background(), map[string]any{"op": "close"})
		s.stopWorkerLocked()
	}
	return nil
}

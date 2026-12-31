package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	pulse "github.com/mevarx/Pulse"
	"github.com/mevarx/Pulse/gfx"
	"github.com/mevarx/Pulse/term"
	"github.com/mevarx/Pulse/theme"
	"github.com/mevarx/locus/daemon/internal/ipc"
	"github.com/mevarx/locus/daemon/internal/store"
)

type Tab int

const (
	TabChat Tab = iota
	TabApprovals
)

type PendingApprovalView struct {
	ID            string          `json:"id"`
	TaskID        string          `json:"task_id"`
	StepIndex     int             `json:"step_index"`
	ToolName      string          `json:"tool_name"`
	ArgsJSON      string          `json:"args_json"`
	Tainted       bool            `json:"tainted"`
	ReviewVerdict *string         `json:"review_verdict,omitempty"`
	ReviewNote    *string         `json:"review_note,omitempty"`
	DiffStat      string          `json:"diff_stat,omitempty"`
	RawArgs       json.RawMessage `json:"-"`
}

type ConnectedMsg struct {
	Client *ipc.Client
}

type DisconnectedMsg struct {
	Err error
}

type EnvelopeMsg struct {
	Env ipc.Envelope
}

type ActionErrMsg struct {
	Err error
}

type ReconnectTickMsg time.Time

type Model struct {
	SocketPath  string
	ThreadID    string
	BotID       string
	Connected   bool
	LastSeenSeq int64
	ActiveTab   Tab

	Messages    []store.Message
	Activities  []string
	Approvals   []PendingApprovalView
	SelectedIdx int
	Input       string
	LastError   string

	width  int
	height int
	client *ipc.Client
}

func NewModel(socketPath, threadID, botID string) Model {
	if threadID == "" {
		threadID = "default"
	}
	if botID == "" {
		botID = store.DefaultBotID
	}
	return Model{
		SocketPath: socketPath,
		ThreadID:   threadID,
		BotID:      botID,
		ActiveTab:  TabChat,
		width:      100,
		height:     30,
	}
}

func locusTheme() theme.Theme {
	t := theme.Midnight()
	t.Name = "locus"
	t.Label = "Locus AMOLED"
	t.Tokens.BgBase = theme.MustHex("#000000")
	t.Tokens.BgSubtle = theme.MustHex("#070707")
	t.Tokens.BgElevated = theme.MustHex("#0C0C0C")
	t.Tokens.BgSurface = theme.MustHex("#161616")
	t.Tokens.Primary = theme.MustHex("#F06019")
	t.Tokens.BorderFocused = theme.MustHex("#F06019")
	t.Tokens.Separator = theme.MustHex("#1B1B1B")
	t.Tokens.Border = theme.MustHex("#242424")
	return t
}

func (m Model) Init() pulse.Cmd {
	return pulse.Batch(m.ConnectCmd(), reconnectTickCmd())
}

func reconnectTickCmd() pulse.Cmd {
	return func() pulse.Msg {
		time.Sleep(time.Second)
		return ReconnectTickMsg(time.Now())
	}
}

func (m Model) ConnectCmd() pulse.Cmd {
	sock := m.SocketPath
	lastSeq := m.LastSeenSeq
	threadID := m.ThreadID
	return func() pulse.Msg {
		c, err := ipc.Dial(sock, 2*time.Second)
		if err != nil {
			return DisconnectedMsg{Err: err}
		}
		if err := c.Send("sync.request", map[string]any{
			"last_seen_seq": lastSeq,
			"thread_id":     threadID,
		}); err != nil {
			_ = c.Close()
			return DisconnectedMsg{Err: err}
		}
		return ConnectedMsg{Client: c}
	}
}

func readNextEnvelopeCmd(c *ipc.Client) pulse.Cmd {
	return func() pulse.Msg {
		env, err := c.NextEnvelope()
		if err != nil {
			return DisconnectedMsg{Err: err}
		}
		return EnvelopeMsg{Env: env}
	}
}

func sendFrameCmd(c *ipc.Client, kind string, payload any) pulse.Cmd {
	return func() pulse.Msg {
		if c == nil {
			return DisconnectedMsg{Err: fmt.Errorf("not connected")}
		}
		if err := c.Send(kind, payload); err != nil {
			return DisconnectedMsg{Err: err}
		}
		return nil
	}
}

func (m Model) Client() *ipc.Client {
	return m.client
}

func (m Model) Update(msg pulse.Msg, ctx pulse.FrameContext) (pulse.Model, pulse.Cmd) {
	if ctx.Width > 0 {
		m.width = ctx.Width
	}
	if ctx.Height > 0 {
		m.height = ctx.Height
	}

	switch msg := msg.(type) {
	case pulse.ResizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case ReconnectTickMsg:
		if !m.Connected {
			return m, pulse.Batch(m.ConnectCmd(), reconnectTickCmd())
		}
		return m, reconnectTickCmd()

	case pulse.TickMsg:
		return m, nil

	case ConnectedMsg:
		if m.client != nil && m.client != msg.Client {
			_ = m.client.Close()
		}
		m.client = msg.Client
		m.Connected = true
		m.LastError = ""
		return m, readNextEnvelopeCmd(m.client)

	case DisconnectedMsg:
		if m.client != nil {
			_ = m.client.Close()
			m.client = nil
		}
		m.Connected = false
		if msg.Err != nil {
			m.LastError = msg.Err.Error()
		}
		return m, nil

	case ActionErrMsg:
		if msg.Err != nil {
			m.LastError = msg.Err.Error()
		}
		return m, nil

	case EnvelopeMsg:
		m.applyEnvelope(msg.Env)
		if m.client != nil {
			return m, readNextEnvelopeCmd(m.client)
		}
		return m, nil

	case pulse.PasteMsg:
		if m.ActiveTab == TabChat && msg.Text != "" {
			m.Input += msg.Text
		}
		return m, nil

	case pulse.KeyMsg:
		if msg.Mod.Has(term.ModCtrl) && (msg.Rune == 'c' || msg.Rune == 'C') {
			if m.client != nil {
				_ = m.client.Close()
			}
			return m, pulse.Quit()
		}
		if msg.Mod.Has(term.ModCtrl) && (msg.Rune == 'r' || msg.Rune == 'R') {
			return m, m.ConnectCmd()
		}
		if msg.Key == term.KeyTab || msg.Key == term.KeyBackTab {
			if m.ActiveTab == TabChat {
				m.ActiveTab = TabApprovals
			} else {
				m.ActiveTab = TabChat
			}
			return m, nil
		}

		if m.ActiveTab == TabApprovals {
			switch {
			case msg.String() == "q":
				if m.client != nil {
					_ = m.client.Close()
				}
				return m, pulse.Quit()
			case msg.String() == "r":
				return m, m.ConnectCmd()
			case msg.String() == "j" || msg.Key == term.KeyDown:
				if m.SelectedIdx < len(m.Approvals)-1 {
					m.SelectedIdx++
				}
				return m, nil
			case msg.String() == "k" || msg.Key == term.KeyUp:
				if m.SelectedIdx > 0 {
					m.SelectedIdx--
				}
				return m, nil
			case msg.String() == "a":
				return m.decideSelected(store.DecisionAllowOnce)
			case msg.String() == "A":
				return m.decideSelected(store.DecisionAlwaysAllow)
			case msg.String() == "x":
				return m.decideSelected(store.DecisionReject)
			}
			return m, nil
		}

		// TabChat input handling.
		switch msg.Key {
		case term.KeyEnter:
			text := strings.TrimSpace(m.Input)
			if text == "" {
				return m, nil
			}
			m.Input = ""
			m.Messages = append(m.Messages, store.Message{
				ThreadID: m.ThreadID,
				BotID:    m.BotID,
				Role:     "user",
				Content:  text,
			})
			return m, sendFrameCmd(m.client, "chat.send", map[string]any{
				"thread_id": m.ThreadID,
				"bot_id":    m.BotID,
				"text":      text,
			})
		case term.KeyBackspace, term.KeyDelete:
			if len(m.Input) > 0 {
				r := []rune(m.Input)
				m.Input = string(r[:len(r)-1])
			}
			return m, nil
		case term.KeyRune:
			if !msg.Mod.Has(term.ModCtrl) && !msg.Mod.Has(term.ModAlt) && msg.Rune != 0 {
				m.Input += string(msg.Rune)
			}
			return m, nil
		}
	}
	return m, nil
}

func (m Model) decideSelected(decision string) (pulse.Model, pulse.Cmd) {
	if len(m.Approvals) == 0 || m.SelectedIdx < 0 || m.SelectedIdx >= len(m.Approvals) {
		return m, nil
	}
	ap := m.Approvals[m.SelectedIdx]
	return m, sendFrameCmd(m.client, "approval.decide", map[string]any{
		"approval_id": ap.ID,
		"decision":    decision,
	})
}

func (m *Model) applyEnvelope(env ipc.Envelope) {
	if env.Seq > m.LastSeenSeq {
		m.LastSeenSeq = env.Seq
	}
	switch env.Kind {
	case "sync.catchup":
		var payload struct {
			LastSeenSeq int64 `json:"last_seen_seq"`
			Events      []struct {
				Seq     int64           `json:"seq"`
				Kind    string          `json:"kind"`
				Payload json.RawMessage `json:"payload"`
			} `json:"events"`
			PendingApprovals []store.Approval `json:"pending_approvals"`
			Messages         []store.Message  `json:"messages"`
		}
		if err := json.Unmarshal(env.Payload, &payload); err != nil {
			m.LastError = "bad sync.catchup: " + err.Error()
			return
		}
		if payload.LastSeenSeq > m.LastSeenSeq {
			m.LastSeenSeq = payload.LastSeenSeq
		}
		if len(payload.Messages) > 0 {
			m.Messages = payload.Messages
		}
		m.Approvals = make([]PendingApprovalView, 0, len(payload.PendingApprovals))
		for _, ap := range payload.PendingApprovals {
			m.Approvals = append(m.Approvals, PendingApprovalView{
				ID:            ap.ID,
				TaskID:        ap.TaskID,
				StepIndex:     ap.StepIndex,
				ToolName:      ap.ToolName,
				ArgsJSON:      ap.ArgsJSON,
				Tainted:       ap.Tainted,
				ReviewVerdict: ap.ReviewVerdict,
				ReviewNote:    ap.ReviewNote,
			})
		}
		m.clampSelection()
		for _, ev := range payload.Events {
			m.appendActivity(ev.Seq, ev.Kind, ev.Payload)
		}

	case "approval.request":
		var p struct {
			ApprovalID    string          `json:"approval_id"`
			TaskID        string          `json:"task_id"`
			StepIndex     int             `json:"step_index"`
			ToolName      string          `json:"tool_name"`
			Args          json.RawMessage `json:"args"`
			Tainted       bool            `json:"tainted"`
			ReviewVerdict *string         `json:"review_verdict"`
			ReviewNote    *string         `json:"review_note"`
		}
		if err := json.Unmarshal(env.Payload, &p); err == nil {
			m.upsertApproval(PendingApprovalView{
				ID:            p.ApprovalID,
				TaskID:        p.TaskID,
				StepIndex:     p.StepIndex,
				ToolName:      p.ToolName,
				ArgsJSON:      string(p.Args),
				Tainted:       p.Tainted,
				ReviewVerdict: p.ReviewVerdict,
				ReviewNote:    p.ReviewNote,
			})
		}
		m.appendActivity(env.Seq, env.Kind, env.Payload)

	case "approval.decided":
		var p struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal(env.Payload, &p); err == nil {
			m.removeApproval(p.ApprovalID)
		}

	case "chat.chunk":
		var p struct {
			ThreadID string `json:"thread_id"`
			BotID    string `json:"bot_id"`
			TaskID   string `json:"task_id"`
			Text     string `json:"text"`
			Done     bool   `json:"done"`
		}
		if err := json.Unmarshal(env.Payload, &p); err == nil && p.Done && p.Text != "" {
			m.Messages = append(m.Messages, store.Message{
				ThreadID: p.ThreadID,
				BotID:    p.BotID,
				TaskID:   p.TaskID,
				Role:     "assistant",
				Content:  p.Text,
			})
		}
		m.appendActivity(env.Seq, env.Kind, env.Payload)

	case "task.state", "step.event":
		m.appendActivity(env.Seq, env.Kind, env.Payload)

	case "error":
		var p struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(env.Payload, &p); err == nil && p.Error != "" {
			m.LastError = p.Error
		}
	}
}

func (m *Model) upsertApproval(ap PendingApprovalView) {
	for i := range m.Approvals {
		if m.Approvals[i].ID == ap.ID {
			m.Approvals[i] = ap
			return
		}
	}
	m.Approvals = append(m.Approvals, ap)
	m.clampSelection()
}

func (m *Model) removeApproval(id string) {
	for i := range m.Approvals {
		if m.Approvals[i].ID == id {
			m.Approvals = append(m.Approvals[:i], m.Approvals[i+1:]...)
			m.clampSelection()
			return
		}
	}
}

func (m *Model) clampSelection() {
	if len(m.Approvals) == 0 {
		m.SelectedIdx = 0
		return
	}
	if m.SelectedIdx >= len(m.Approvals) {
		m.SelectedIdx = len(m.Approvals) - 1
	}
	if m.SelectedIdx < 0 {
		m.SelectedIdx = 0
	}
}

func (m *Model) appendActivity(seq int64, kind string, payload json.RawMessage) {
	line := fmt.Sprintf("#%d %s", seq, kind)
	var obj map[string]any
	if err := json.Unmarshal(payload, &obj); err == nil {
		if status, ok := obj["status"].(string); ok {
			line += " [" + status + "]"
		}
		if tool, ok := obj["tool_name"].(string); ok {
			line += " tool=" + tool
		}
		if sk, ok := obj["kind"].(string); ok && kind == "step.event" {
			line += " " + sk
		}
		if t, ok := obj["tainted"].(bool); ok && t {
			line += " [TAINTED]"
		}
	}
	m.Activities = append(m.Activities, line)
	if len(m.Activities) > 100 {
		m.Activities = m.Activities[len(m.Activities)-100:]
	}
}

func (m Model) View(ctx pulse.FrameContext) pulse.View {
	w := ctx.Width
	if w <= 0 {
		w = max(m.width, 80)
	}
	h := ctx.Height
	if h <= 0 {
		h = max(m.height, 24)
	}

	th := ctx.Theme
	if th.Name == "" {
		th = locusTheme()
	}

	bg := ctx.Color(th.Tokens.BgBase)
	base := gfx.Style{Fg: ctx.Color(th.Tokens.FgBase), Bg: bg}
	dim := gfx.Style{Fg: ctx.Color(th.Tokens.FgSubtle), Bg: bg}
	muted := gfx.Style{Fg: ctx.Color(th.Tokens.FgMuted), Bg: bg}
	accent := gfx.Style{Fg: ctx.Color(th.Tokens.Primary), Bg: bg, Attrs: gfx.AttrBold}
	okSt := gfx.Style{Fg: ctx.Color(th.Tokens.Success), Bg: bg, Attrs: gfx.AttrBold}
	errSt := gfx.Style{Fg: ctx.Color(th.Tokens.Error), Bg: bg, Attrs: gfx.AttrBold}
	activeTabSt := gfx.Style{Fg: ctx.Color(th.Tokens.FgBase), Bg: bg, Attrs: gfx.AttrBold | gfx.AttrUnderline}
	sepSt := gfx.Style{Fg: ctx.Color(th.Tokens.Border), Bg: bg}

	buf := gfx.NewBuffer(w, h)
	buf.Clear(base)

	y := 0
	x := 0
	x += buf.WriteString(x, y, "LOCUS TUI", accent)
	x += buf.WriteString(x, y, " | ", muted)
	if m.Connected {
		x += buf.WriteString(x, y, "CONNECTED", okSt)
	} else {
		x += buf.WriteString(x, y, "DISCONNECTED", errSt)
	}
	x += buf.WriteString(x, y, fmt.Sprintf(" | bot=%s | thread=%s | seq=%d | ", m.BotID, m.ThreadID, m.LastSeenSeq), dim)

	chatSt := dim
	apprSt := dim
	if m.ActiveTab == TabChat {
		chatSt = activeTabSt
	} else {
		apprSt = activeTabSt
	}
	x += buf.WriteString(x, y, "Chat & Activity", chatSt)
	x += buf.WriteString(x, y, " | ", muted)
	buf.WriteString(x, y, fmt.Sprintf("Approvals (%d)", len(m.Approvals)), apprSt)
	y++

	ruleW := min(max(w, 60), 120)
	if y < h {
		buf.WriteString(0, y, strings.Repeat("─", min(ruleW, w)), sepSt)
		y++
	}

	writeLine := func(text string, st gfx.Style) {
		if y >= h {
			return
		}
		buf.WriteString(0, y, text, st)
		y++
	}

	if m.ActiveTab == TabChat {
		writeLine("Messages:", accent)
		if len(m.Messages) == 0 {
			writeLine("  (no messages yet)", muted)
		} else {
			start := max(0, len(m.Messages)-10)
			for _, msg := range m.Messages[start:] {
				st := base
				if msg.Role == "assistant" {
					st = dim
				}
				writeLine(fmt.Sprintf("  [%s] %s", msg.Role, msg.Content), st)
			}
		}
		y++
		writeLine("Activity:", accent)
		if len(m.Activities) == 0 {
			writeLine("  (waiting for events)", muted)
		} else {
			start := max(0, len(m.Activities)-10)
			for _, act := range m.Activities[start:] {
				st := dim
				if strings.Contains(act, "[TAINTED]") {
					st = errSt
				}
				writeLine("  "+act, st)
			}
		}
		y++
		writeLine("> "+m.Input+"_", base)
		writeLine("[Enter: send | Tab: approvals | Ctrl+R: reconnect | Ctrl+C: quit]", muted)
	} else {
		writeLine("Pending Approvals:", accent)
		if len(m.Approvals) == 0 {
			writeLine("  (no pending approvals)", muted)
		} else {
			for i, ap := range m.Approvals {
				cursor := "  "
				rowSt := base
				if i == m.SelectedIdx {
					cursor = "> "
					rowSt = accent
				}
				taint := ""
				if ap.Tainted {
					taint = " [TAINTED]"
				}
				review := ""
				if ap.ReviewVerdict != nil {
					review = fmt.Sprintf(" verdict=%s", *ap.ReviewVerdict)
					if ap.ReviewNote != nil && *ap.ReviewNote != "" {
						review += fmt.Sprintf(" (%s)", *ap.ReviewNote)
					}
				}
				writeLine(fmt.Sprintf("%s%s tool=%s task=%s step=%d%s%s", cursor, ap.ID, ap.ToolName, ap.TaskID, ap.StepIndex, taint, review), rowSt)
				writeLine(fmt.Sprintf("     args: %s", ap.ArgsJSON), dim)
				if ap.DiffStat != "" {
					writeLine(fmt.Sprintf("     diff: %s", strings.ReplaceAll(ap.DiffStat, "\n", " | ")), dim)
				}
			}
		}
		y++
		writeLine("[j/k: select | a: allow_once | A: always_allow | x: reject | Tab: chat | r: reconnect | q: quit]", muted)
	}

	if m.LastError != "" && y < h {
		writeLine("ERR: "+m.LastError, errSt)
	}

	return pulse.View{
		Root:           buf,
		AltScreen:      true,
		BracketedPaste: true,
		CursorVisible:  false,
		Background:     th.Tokens.BgBase,
	}
}

// PlainView renders the current frame as plain text (useful for tests and diagnostics).
func (m Model) PlainView() string {
	ctx := pulse.FrameContext{
		Theme:  locusTheme(),
		Width:  max(m.width, 100),
		Height: max(m.height, 30),
	}
	v := m.View(ctx)
	if v.Root == nil {
		return ""
	}
	return v.Root.PlainText()
}

func Run(socketPath, threadID, botID string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	p := pulse.NewProgram(
		NewModel(socketPath, threadID, botID),
		pulse.WithTheme(locusTheme()),
		pulse.WithSyncOutput(true),
		pulse.WithTrueColor(true),
	)
	return p.Run(ctx)
}

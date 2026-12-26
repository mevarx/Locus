package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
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

type TickMsg time.Time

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

func (m Model) Init() tea.Cmd {
	return tea.Batch(m.ConnectCmd(), tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return TickMsg(t)
	})
}

func (m Model) ConnectCmd() tea.Cmd {
	sock := m.SocketPath
	lastSeq := m.LastSeenSeq
	threadID := m.ThreadID
	return func() tea.Msg {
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

func readNextEnvelopeCmd(c *ipc.Client) tea.Cmd {
	return func() tea.Msg {
		env, err := c.NextEnvelope()
		if err != nil {
			return DisconnectedMsg{Err: err}
		}
		return EnvelopeMsg{Env: env}
	}
}

func sendFrameCmd(c *ipc.Client, kind string, payload any) tea.Cmd {
	return func() tea.Msg {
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

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case TickMsg:
		if !m.Connected {
			return m, tea.Batch(m.ConnectCmd(), tickCmd())
		}
		return m, tickCmd()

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

	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			if m.client != nil {
				_ = m.client.Close()
			}
			return m, tea.Quit
		case tea.KeyCtrlR:
			return m, m.ConnectCmd()
		case tea.KeyTab:
			if m.ActiveTab == TabChat {
				m.ActiveTab = TabApprovals
			} else {
				m.ActiveTab = TabChat
			}
			return m, nil
		}

		if m.ActiveTab == TabApprovals {
			switch msg.String() {
			case "q":
				if m.client != nil {
					_ = m.client.Close()
				}
				return m, tea.Quit
			case "r":
				return m, m.ConnectCmd()
			case "j", "down":
				if m.SelectedIdx < len(m.Approvals)-1 {
					m.SelectedIdx++
				}
				return m, nil
			case "k", "up":
				if m.SelectedIdx > 0 {
					m.SelectedIdx--
				}
				return m, nil
			case "a":
				return m.decideSelected(store.DecisionAllowOnce)
			case "A":
				return m.decideSelected(store.DecisionAlwaysAllow)
			case "x":
				return m.decideSelected(store.DecisionReject)
			}
			return m, nil
		}

		// TabChat input handling.
		switch msg.Type {
		case tea.KeyEnter:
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
		case tea.KeyBackspace, tea.KeyDelete:
			if len(m.Input) > 0 {
				r := []rune(m.Input)
				m.Input = string(r[:len(r)-1])
			}
			return m, nil
		case tea.KeySpace:
			m.Input += " "
			return m, nil
		case tea.KeyRunes:
			m.Input += string(msg.Runes)
			return m, nil
		}
	}
	return m, nil
}

func (m Model) decideSelected(decision string) (tea.Model, tea.Cmd) {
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

func (m Model) View() string {
	statusBadge := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("10")).Render("CONNECTED")
	if !m.Connected {
		statusBadge = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("9")).Render("DISCONNECTED")
	}
	tabChat := "Chat & Activity"
	tabAppr := fmt.Sprintf("Approvals (%d)", len(m.Approvals))
	if m.ActiveTab == TabChat {
		tabChat = lipgloss.NewStyle().Bold(true).Underline(true).Render(tabChat)
	} else {
		tabAppr = lipgloss.NewStyle().Bold(true).Underline(true).Render(tabAppr)
	}

	var b strings.Builder
	header := fmt.Sprintf("LOCUS TUI | %s | bot=%s | thread=%s | seq=%d | %s | %s",
		statusBadge, m.BotID, m.ThreadID, m.LastSeenSeq, tabChat, tabAppr)
	b.WriteString(header + "\n")
	b.WriteString(strings.Repeat("-", min(max(m.width, 60), 120)) + "\n")

	if m.ActiveTab == TabChat {
		b.WriteString("Messages:\n")
		if len(m.Messages) == 0 {
			b.WriteString("  (no messages yet)\n")
		} else {
			start := max(0, len(m.Messages)-10)
			for _, msg := range m.Messages[start:] {
				b.WriteString(fmt.Sprintf("  [%s] %s\n", msg.Role, msg.Content))
			}
		}
		b.WriteString("\nActivity:\n")
		if len(m.Activities) == 0 {
			b.WriteString("  (waiting for events)\n")
		} else {
			start := max(0, len(m.Activities)-10)
			for _, act := range m.Activities[start:] {
				b.WriteString("  " + act + "\n")
			}
		}
		b.WriteString("\n> " + m.Input + "_\n")
		b.WriteString("[Enter: send | Tab: approvals | Ctrl+R: reconnect | Ctrl+C: quit]\n")
	} else {
		b.WriteString("Pending Approvals:\n")
		if len(m.Approvals) == 0 {
			b.WriteString("  (no pending approvals)\n")
		} else {
			for i, ap := range m.Approvals {
				cursor := "  "
				if i == m.SelectedIdx {
					cursor = "> "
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
				b.WriteString(fmt.Sprintf("%s%s tool=%s task=%s step=%d%s%s\n", cursor, ap.ID, ap.ToolName, ap.TaskID, ap.StepIndex, taint, review))
				b.WriteString(fmt.Sprintf("     args: %s\n", ap.ArgsJSON))
				if ap.DiffStat != "" {
					b.WriteString(fmt.Sprintf("     diff: %s\n", strings.ReplaceAll(ap.DiffStat, "\n", " | ")))
				}
			}
		}
		b.WriteString("\n[j/k: select | a: allow_once | A: always_allow | x: reject | Tab: chat | r: reconnect | q: quit]\n")
	}

	if m.LastError != "" {
		b.WriteString("ERR: " + m.LastError + "\n")
	}
	return b.String()
}

func Run(socketPath, threadID, botID string) error {
	p := tea.NewProgram(NewModel(socketPath, threadID, botID), tea.WithAltScreen())
	_, err := p.Run()
	return err
}

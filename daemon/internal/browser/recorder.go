package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/mevarx/locus/daemon/internal/store"
)

type RecordedStep struct {
	Op        string  `json:"op"` // open | interact | input | secret_placeholder
	URL       string  `json:"url,omitempty"`
	Action    string  `json:"action,omitempty"`
	ElementID string  `json:"element_id,omitempty"`
	Value     string  `json:"value,omitempty"`
	Type      string  `json:"type,omitempty"`
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
	DX        float64 `json:"dx,omitempty"`
	DY        float64 `json:"dy,omitempty"`
	Text      string  `json:"text,omitempty"`
	Label     string  `json:"label,omitempty"`
}

type ReplayResult struct {
	SkillID       string `json:"skill_id"`
	Name          string `json:"name"`
	StepsExecuted int    `json:"steps_executed"`
	FinalURL      string `json:"final_url"`
	FinalTitle    string `json:"final_title"`
	Untrusted     bool   `json:"untrusted"`
}

// Recorder captures browser actions into a reusable SKILL.md spec + steps_json.
// Raw secrets are never recorded (only `secret_placeholder` metadata).
type Recorder struct {
	mu        sync.Mutex
	recording bool
	skillName string
	steps     []RecordedStep
}

func NewRecorder() *Recorder {
	return &Recorder{}
}

func (r *Recorder) Start(skillName string) error {
	name := strings.TrimSpace(skillName)
	if name == "" {
		return errors.New("recorder: skill_name is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recording = true
	r.skillName = name
	r.steps = nil
	return nil
}

func (r *Recorder) RecordStep(step RecordedStep) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.recording {
		return
	}
	// Extra defense: never persist raw secret fields on placeholders.
	if step.Op == "secret_placeholder" {
		step.Value = ""
		step.Text = ""
	}
	r.steps = append(r.steps, step)
}

func (r *Recorder) StopAndSave(ctx context.Context, st *store.Store) (*store.Skill, error) {
	r.mu.Lock()
	if !r.recording {
		r.mu.Unlock()
		return nil, errors.New("recorder: no active recording")
	}
	name := r.skillName
	steps := append([]RecordedStep(nil), r.steps...)
	r.recording = false
	r.skillName = ""
	r.steps = nil
	r.mu.Unlock()

	stepsBytes, err := json.Marshal(steps)
	if err != nil {
		return nil, fmt.Errorf("marshal recorded steps: %w", err)
	}
	md := renderSkillMarkdown(name, steps)
	sk := &store.Skill{
		Name:         name,
		Source:       "recorded",
		StepsJSON:    string(stepsBytes),
		MarkdownSpec: md,
	}
	if st == nil {
		return sk, nil
	}
	return st.SaveSkill(ctx, sk)
}

func renderSkillMarkdown(name string, steps []RecordedStep) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: " + name + "\n")
	b.WriteString("source: recorded\n")
	b.WriteString("description: Recorded Locus browser workflow (" + name + ")\n")
	b.WriteString("---\n\n")
	b.WriteString("# " + name + "\n\n")
	b.WriteString("## Steps\n")
	for i, st := range steps {
		switch st.Op {
		case "open":
			b.WriteString(fmt.Sprintf("%d. Open `%s`\n", i+1, st.URL))
		case "interact":
			target := st.ElementID
			if target == "" {
				target = fmt.Sprintf("(%.2f, %.2f)", st.X, st.Y)
			}
			if st.Value != "" {
				b.WriteString(fmt.Sprintf("%d. %s `%s` with `%s`\n", i+1, st.Action, target, st.Value))
			} else {
				b.WriteString(fmt.Sprintf("%d. %s `%s`\n", i+1, st.Action, target))
			}
		case "input":
			b.WriteString(fmt.Sprintf("%d. Input `%s` (x=%.2f, y=%.2f, text=%q)\n", i+1, st.Type, st.X, st.Y, st.Text))
		case "secret_placeholder":
			b.WriteString(fmt.Sprintf("%d. Inject masked secret for `%s` (selector `%s`, value redacted)\n", i+1, st.Label, st.ElementID))
		default:
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, st.Op))
		}
	}
	return b.String()
}

// ReplaySkill loads a recorded skill from SQLite and executes its steps via Supervisor.
func (s *Supervisor) ReplaySkill(ctx context.Context, st *store.Store, skillIDOrName string) (ReplayResult, error) {
	if st == nil {
		return ReplayResult{}, errors.New("store is required for skill replay")
	}
	sk, err := st.GetSkill(ctx, skillIDOrName)
	if err != nil {
		return ReplayResult{}, err
	}
	var steps []RecordedStep
	if err := json.Unmarshal([]byte(sk.StepsJSON), &steps); err != nil {
		return ReplayResult{}, fmt.Errorf("parse skill steps_json: %w", err)
	}

	var lastResp WorkerResponse
	executed := 0
	for _, stp := range steps {
		switch stp.Op {
		case "open":
			resp, err := s.call(ctx, map[string]any{"op": "open", "url": stp.URL})
			if err != nil {
				return ReplayResult{}, fmt.Errorf("replay step %d (open): %w", executed+1, err)
			}
			lastResp = resp
			executed++
		case "interact":
			resp, err := s.call(ctx, map[string]any{
				"op":         "interact",
				"action":     stp.Action,
				"element_id": stp.ElementID,
				"value":      stp.Value,
				"x":          stp.X,
				"y":          stp.Y,
				"dx":         stp.DX,
				"dy":         stp.DY,
			})
			if err != nil {
				return ReplayResult{}, fmt.Errorf("replay step %d (interact): %w", executed+1, err)
			}
			lastResp = resp
			executed++
		case "input":
			resp, err := s.call(ctx, map[string]any{
				"op":   "input",
				"type": stp.Type,
				"x":    stp.X,
				"y":    stp.Y,
				"text": stp.Text,
				"dx":   stp.DX,
				"dy":   stp.DY,
			})
			if err != nil {
				return ReplayResult{}, fmt.Errorf("replay step %d (input): %w", executed+1, err)
			}
			lastResp = resp
			executed++
		case "secret_placeholder":
			// Secrets are never stored in skills; skip placeholder cleanly during replay.
			continue
		}
	}

	return ReplayResult{
		SkillID:       sk.ID,
		Name:          sk.Name,
		StepsExecuted: executed,
		FinalURL:      lastResp.URL,
		FinalTitle:    lastResp.Title,
		Untrusted:     true,
	}, nil
}

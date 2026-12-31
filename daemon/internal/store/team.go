package store

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed souls/*.md
var soulsFS embed.FS

func loadSoul(filename, fallback string) string {
	data, err := soulsFS.ReadFile("souls/" + filename)
	if err != nil {
		return fallback
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return fallback
	}
	return s
}

type teamBotSpec struct {
	ID           string
	Name         string
	SoulFile     string
	Fallback     string
	AllowedTools []string
}

var defaultTeamSpecs = []teamBotSpec{
	{
		ID:       "bot-ren",
		Name:     "Ren · Builder",
		SoulFile: "ren.md",
		Fallback: "You are Ren, Locus's pragmatic software engineer.",
		AllowedTools: []string{
			"sandbox.exec", "sandbox.exec_net", "workspace.read", "workspace.write",
			"git.clone", "git.push", "github.create_pr", "delegate.cli",
			"bot.handoff", "memory.get", "memory.set", "memory.delete",
		},
	},
	{
		ID:       "bot-vex",
		Name:     "Vex · Security & QA",
		SoulFile: "vex.md",
		Fallback: "You are Vex, Locus's skeptical security auditor and QA reviewer.",
		AllowedTools: []string{
			"workspace.read", "sandbox.exec", "browser.open", "desktop.screenshot",
			"bot.handoff", "memory.get", "memory.set",
		},
	},
	{
		ID:       "bot-mira",
		Name:     "Mira · Scout",
		SoulFile: "mira.md",
		Fallback: "You are Mira, Locus's research and synthesis scout.",
		AllowedTools: []string{
			"web.read", "browser.open", "browser.snapshot", "browser.interact", "browser.collect", "browser.handoff", "browser.replay_skill",
			"gmail.read", "workspace.read", "workspace.write",
			"tools.search", "mcp.*", "bot.handoff", "memory.get", "memory.set",
		},
	},
	{
		ID:       "bot-koda",
		Name:     "Koda · Ops & Infra",
		SoulFile: "koda.md",
		Fallback: "You are Koda, Locus's calm site reliability and homelab engineer.",
		AllowedTools: []string{
			"sandbox.exec", "sandbox.exec_net", "workspace.read", "workspace.write",
			"git.clone", "git.push", "desktop.*",
			"tools.search", "mcp.*", "bot.handoff", "memory.get", "memory.set",
		},
	},
	{
		ID:       "bot-nyx",
		Name:     "Nyx · Writer",
		SoulFile: "nyx.md",
		Fallback: "You are Nyx, Locus's crisp technical writer and comms editor.",
		AllowedTools: []string{
			"workspace.read", "workspace.write",
			"gmail.read", "gmail.send", "github.create_pr",
			"tools.search", "mcp.*", "bot.handoff", "memory.get", "memory.set",
		},
	},
}

// EnsureTeamBots idempotently seeds the optional specialist agent team alongside bot-default,
// loading each worker's embedded SOUL.md as its system prompt.
// Existing bots are never overwritten so user edits persist.
func (s *Store) EnsureTeamBots(ctx context.Context, workspaceRoot string) error {
	rules, _ := json.Marshal([]map[string]any{})
	for _, spec := range defaultTeamSpecs {
		_, err := s.GetBot(ctx, spec.ID)
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("check team bot %s: %w", spec.ID, err)
		}
		ws := filepath.Join(workspaceRoot, spec.ID)
		if err := os.MkdirAll(ws, 0o750); err != nil {
			return fmt.Errorf("create team bot workspace %s: %w", spec.ID, err)
		}
		allowed, _ := json.Marshal(spec.AllowedTools)
		if _, err := s.CreateBot(ctx, &Bot{
			ID:               spec.ID,
			Name:             spec.Name,
			SystemPrompt:     loadSoul(spec.SoulFile, spec.Fallback),
			Model:            "demo",
			AllowedToolsJSON: string(allowed),
			PolicyRulesJSON:  string(rules),
			WorkspacePath:    ws,
		}); err != nil {
			return fmt.Errorf("seed team bot %s: %w", spec.ID, err)
		}
	}
	return nil
}

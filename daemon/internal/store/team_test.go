package store

import (
	"context"
	"strings"
	"testing"
)

func TestEnsureTeamBotsIdempotent(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	wsRoot := t.TempDir()
	if _, err := st.EnsureDefaultBot(ctx, wsRoot); err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}
	if err := st.EnsureTeamBots(ctx, wsRoot); err != nil {
		t.Fatalf("EnsureTeamBots (1st): %v", err)
	}
	bots, err := st.ListBots(ctx)
	if err != nil {
		t.Fatalf("ListBots: %v", err)
	}
	wantCount := 1 + len(defaultTeamSpecs)
	if len(bots) != wantCount {
		t.Fatalf("expected %d bots (default + team), got %d", wantCount, len(bots))
	}
	for _, b := range bots {
		if !strings.Contains(b.SystemPrompt, "Delegation") && !strings.Contains(b.SystemPrompt, "bot.handoff") {
			t.Fatalf("bot %s missing SOUL.md delegation rules", b.ID)
		}
		if !strings.Contains(b.SystemPrompt, "## Definition of Done") {
			t.Fatalf("bot %s missing SOUL.md Definition of Done", b.ID)
		}
	}

	// Second call must be idempotent and leave count unchanged.
	if err := st.EnsureTeamBots(ctx, wsRoot); err != nil {
		t.Fatalf("EnsureTeamBots (2nd): %v", err)
	}
	bots2, err := st.ListBots(ctx)
	if err != nil {
		t.Fatalf("ListBots (2nd): %v", err)
	}
	if len(bots2) != wantCount {
		t.Fatalf("expected idempotent %d bots, got %d", wantCount, len(bots2))
	}
}

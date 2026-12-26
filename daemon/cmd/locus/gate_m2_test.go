package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/tools"
	"github.com/mevarx/locus/daemon/internal/vault"
)

func initM2BareRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bare := filepath.Join(dir, "origin.git")
	seed := filepath.Join(dir, "seed")
	if err := os.MkdirAll(seed, 0o750); err != nil {
		t.Fatal(err)
	}
	run := func(cwd string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Seed",
			"GIT_AUTHOR_EMAIL=seed@example.com",
			"GIT_COMMITTER_NAME=Seed",
			"GIT_COMMITTER_EMAIL=seed@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run(dir, "init", "--bare", "--initial-branch=main", bare)
	run(seed, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("locus m2 baseline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "README.md")
	run(seed, "commit", "-m", "baseline")
	run(seed, "remote", "add", "origin", bare)
	run(seed, "push", "-u", "origin", "main")
	return bare
}

func waitForStatusM2(t *testing.T, st *store.Store, taskID, want string) *store.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		tk, err := st.GetTask(context.Background(), taskID)
		if err == nil && tk.Status == want {
			return tk
		}
		time.Sleep(20 * time.Millisecond)
	}
	tk, _ := st.GetTask(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s status=%s (got %+v)", taskID, want, tk)
	return nil
}

func TestMilestone2Gate(t *testing.T) {
	const vaultCanary = "ghp_m2_gate_secret_token_98765"
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "locus.db")
	vaultPath := filepath.Join(tmp, "vault.enc")
	wsRoot := filepath.Join(tmp, "workspaces")

	bareRepo := initM2BareRepo(t)

	// 1. Encrypted vault stores github_token with zero plaintext on disk.
	vt, err := vault.Open(vaultPath, "")
	if err != nil {
		t.Fatalf("vault.Open: %v", err)
	}
	if err := vt.Set("github_token", vaultCanary); err != nil {
		t.Fatalf("vault.Set: %v", err)
	}
	rawVault, _ := os.ReadFile(vaultPath)
	if strings.Contains(string(rawVault), vaultCanary) {
		t.Fatalf("vault plaintext leak detected")
	}

	// 2. Mock GitHub REST API for PR creation.
	var prCalls atomic.Int32
	var gotPRAuth string
	var gotPRHead string
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prCalls.Add(1)
		gotPRAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotPRHead, _ = body["head"].(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number":   7,
			"html_url": "https://github.com/mevarx/Locus/pull/7",
			"state":    "open",
			"title":    body["title"],
		})
	}))
	defer ghServer.Close()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	bot, err := st.EnsureDefaultBot(ctx, wsRoot)
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}

	runner, probe := sandbox.NewRunner(ctx, nil)
	if !probe.BwrapAvailable {
		t.Fatalf("expected bwrap available for M2 gate, got %+v", probe)
	}

	reg := runtime.NewRegistry()
	runtime.RegisterBuiltinTools(reg, runner)
	tools.RegisterGitHubTools(reg, tools.GitHubConfig{
		APIBaseURL: ghServer.URL,
		TokenProvider: func(_ context.Context) (string, error) {
			return vt.Get("github_token")
		},
	})

	// Scripted workflow:
	// step 0: git.clone (ALLOW)
	// step 1: sandbox.exec in bwrap to branch agent/m2-fix, edit README.md, commit (ALLOW)
	// step 2: git.push to agent/m2-fix (ASK with Auto-Review verdict + git diff --stat)
	// step 3: github.create_pr from agent/m2-fix to main (ASK with Auto-Review verdict)
	// step 4: final summary
	llm := &runtime.ScriptedLLMClient{Fn: func(_ context.Context, req runtime.LLMRequest) (runtime.LLMResponse, error) {
		switch req.Task.StepCount {
		case 0:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "git.clone",
				Args: map[string]any{"repo_url": bareRepo, "dest": "repo"},
			}}, nil
		case 1:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "sandbox.exec",
				Args: map[string]any{
					"command": "cd /workspace/repo && git checkout -b agent/m2-fix && echo 'locus m2 edited' >> README.md && git config user.name Bot && git config user.email bot@example.com && git add README.md && git commit -m 'feat: m2 edit'",
				},
			}}, nil
		case 2:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "git.push",
				Args: map[string]any{"repo_dir": "repo", "branch": "agent/m2-fix", "base": "main"},
			}}, nil
		case 3:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "github.create_pr",
				Args: map[string]any{
					"owner":    "mevarx",
					"repo":     "Locus",
					"title":    "M2 automated change",
					"body":     "Edited README.md in bwrap sandbox",
					"head":     "agent/m2-fix",
					"base":     "main",
					"repo_dir": "repo",
				},
			}}, nil
		default:
			return runtime.LLMResponse{Text: "Pushed agent/m2-fix and opened PR #7 after approval."}, nil
		}
	}}

	eng := runtime.NewEngine(st, llm, reg, policy.DeterministicAutoReviewer{}, runtime.Config{Workers: 1})
	eng.SetDiffProvider(tools.GitDiffStat)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer eng.Stop()

	task, err := eng.SubmitChat(ctx, "m2-gate", bot.ID, "clone repo, edit README.md, push to agent/m2-fix, and open PR")
	if err != nil {
		t.Fatalf("SubmitChat: %v", err)
	}

	// Step 2 MUST pause with Auto-Review verdict + git diff --stat before pushing.
	waitForStatusM2(t, st, task.ID, store.TaskWaitingApproval)
	aps, err := st.ListPendingApprovals(ctx)
	if err != nil || len(aps) != 1 {
		t.Fatalf("expected 1 pending approval for git.push, got %+v err=%v", aps, err)
	}
	pushAppr := aps[0]
	if pushAppr.ToolName != "git.push" {
		t.Fatalf("expected git.push approval, got %s", pushAppr.ToolName)
	}
	if pushAppr.ReviewVerdict == nil || *pushAppr.ReviewVerdict != "WARN" {
		t.Fatalf("expected Auto-Review verdict WARN on git.push, got %v", pushAppr.ReviewVerdict)
	}
	if pushAppr.ReviewNote == nil || !strings.Contains(*pushAppr.ReviewNote, "README.md") {
		t.Fatalf("expected git diff --stat in ReviewNote, got %v", pushAppr.ReviewNote)
	}

	// Verify approval.request event carries diff_stat.
	evs, _ := st.ListEventsSince(ctx, 0, 100)
	foundDiffStat := false
	for _, ev := range evs {
		if ev.Kind == "approval.request" && strings.Contains(ev.PayloadJSON, "diff_stat") && strings.Contains(ev.PayloadJSON, "README.md") {
			foundDiffStat = true
			break
		}
	}
	if !foundDiffStat {
		t.Fatalf("expected approval.request event to include diff_stat for README.md")
	}

	// Confirm branch has NOT been pushed to bareRepo yet.
	checkRef := exec.Command("git", "--git-dir", bareRepo, "show-ref", "refs/heads/agent/m2-fix")
	if err := checkRef.Run(); err == nil {
		t.Fatalf("agent/m2-fix was pushed BEFORE human approval")
	}

	// Approve git.push.
	if _, err := eng.DecideApproval(ctx, pushAppr.ID, store.DecisionAllowOnce, ""); err != nil {
		t.Fatalf("approve git.push: %v", err)
	}

	// Step 3 MUST pause for github.create_pr.
	waitForStatusM2(t, st, task.ID, store.TaskWaitingApproval)
	// Confirm branch IS now pushed after approval.
	if out, err := exec.Command("git", "--git-dir", bareRepo, "show-ref", "refs/heads/agent/m2-fix").CombinedOutput(); err != nil {
		t.Fatalf("expected agent/m2-fix in bare repo after approval: %v (%s)", err, string(out))
	}
	if prCalls.Load() != 0 {
		t.Fatalf("PR API called BEFORE approval")
	}

	aps, _ = st.ListPendingApprovals(ctx)
	if len(aps) != 1 || aps[0].ToolName != "github.create_pr" {
		t.Fatalf("expected 1 pending approval for github.create_pr, got %+v", aps)
	}
	if aps[0].ReviewVerdict == nil || *aps[0].ReviewVerdict != "WARN" {
		t.Fatalf("expected Auto-Review verdict WARN on github.create_pr, got %v", aps[0].ReviewVerdict)
	}

	// Approve github.create_pr.
	if _, err := eng.DecideApproval(ctx, aps[0].ID, store.DecisionAllowOnce, ""); err != nil {
		t.Fatalf("approve github.create_pr: %v", err)
	}

	done := waitForStatusM2(t, st, task.ID, store.TaskCompleted)
	if done.StepCount != 5 {
		t.Fatalf("expected step_count=5, got %d", done.StepCount)
	}
	if prCalls.Load() != 1 || gotPRAuth != "Bearer "+vaultCanary || gotPRHead != "agent/m2-fix" {
		t.Fatalf("unexpected PR call state: calls=%d auth=%q head=%q", prCalls.Load(), gotPRAuth, gotPRHead)
	}

	// Verify ZERO vault token leakage across SQLite tables and workspace files.
	for _, q := range []string{
		`SELECT COUNT(*) FROM messages WHERE content LIKE ?`,
		`SELECT COUNT(*) FROM task_steps WHERE payload_json LIKE ?`,
		`SELECT COUNT(*) FROM events WHERE payload_json LIKE ?`,
		`SELECT COUNT(*) FROM approvals WHERE args_json LIKE ? OR IFNULL(review_note,'') LIKE ?`,
	} {
		var cnt int
		var err error
		if strings.Count(q, "?") == 2 {
			err = st.DB().QueryRowContext(ctx, q, "%"+vaultCanary+"%", "%"+vaultCanary+"%").Scan(&cnt)
		} else {
			err = st.DB().QueryRowContext(ctx, q, "%"+vaultCanary+"%").Scan(&cnt)
		}
		if err != nil {
			t.Fatalf("leak scan query failed: %v", err)
		}
		if cnt != 0 {
			t.Fatalf("SECRET_ISOLATION violated: vault canary found %d times in DB for %q", cnt, q)
		}
	}
	if err := filepath.WalkDir(wsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), vaultCanary) {
			t.Fatalf("SECRET_ISOLATION violated: vault canary leaked into workspace file %s", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk workspace: %v", err)
	}

	// Verify protected branch push is hard-blocked even under always_allow: *.
	if err := st.UpdateBotPolicyRules(ctx, bot.ID, `[{"tool":"*","action":"always_allow"}]`); err != nil {
		t.Fatal(err)
	}
	botReloaded, _ := st.GetBot(ctx, bot.ID)
	res := policy.Evaluate(policy.EvaluationInput{
		Task: &store.Task{StepCount: 0, MaxSteps: 10, CostUSD: 0, MaxCostUSD: 1},
		Bot:  botReloaded,
		Tool: policy.ToolMeta{Name: "git.push", SideEffect: true},
		Args: map[string]any{"branch": "main"},
	})
	if res.Decision != policy.DecisionBlock {
		t.Fatalf("expected hard-block on git.push to main, got %+v", res)
	}
}

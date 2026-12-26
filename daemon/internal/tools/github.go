package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

type TokenProvider func(ctx context.Context) (string, error)

type GitHubConfig struct {
	APIBaseURL    string
	HTTPClient    *http.Client
	TokenProvider TokenProvider
}

func (c *GitHubConfig) apiBase() string {
	base := strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/")
	if base == "" {
		return "https://api.github.com"
	}
	return base
}

func (c *GitHubConfig) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func RegisterGitHubTools(reg *runtime.Registry, cfg GitHubConfig) {
	reg.Register(&gitCloneTool{cfg: cfg})
	reg.Register(&gitPushTool{cfg: cfg})
	reg.Register(&githubCreatePRTool{cfg: cfg})
}

func resolveSafeRepoDir(workspacePath, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		rel = "."
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("absolute repo paths are not allowed; use a workspace-relative path")
	}
	absWS, err := filepath.Abs(workspacePath)
	if err != nil {
		return "", err
	}
	absTarget := filepath.Clean(filepath.Join(absWS, rel))
	if absTarget != absWS && !strings.HasPrefix(absTarget, absWS+string(filepath.Separator)) {
		return "", fmt.Errorf("repo path %q escapes workspace", rel)
	}
	return absTarget, nil
}

func isAllowedBranch(branch string) (string, error) {
	clean := strings.TrimSpace(branch)
	clean = strings.TrimPrefix(clean, "refs/heads/")
	if clean == "" {
		return "", errors.New("branch name is required")
	}
	lower := strings.ToLower(clean)
	if lower == "main" || lower == "master" {
		return "", fmt.Errorf("hard-block: push to protected branch %q is forbidden; use agent/*", clean)
	}
	if !strings.HasPrefix(clean, "agent/") {
		return "", fmt.Errorf("policy: git.push and PR head branches must use agent/* prefix (got %q)", clean)
	}
	return clean, nil
}

func runGit(ctx context.Context, dir, token string, remoteURL string, args ...string) (string, string, error) {
	fullArgs := []string{}
	if token != "" && strings.HasPrefix(strings.ToLower(remoteURL), "https://") {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		fullArgs = append(fullArgs, "-c", "http.extraHeader=Authorization: Basic "+basic)
	}
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(sandbox.SanitizedEnv(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	outStr := stdout.String()
	errStr := stderr.String()
	if token != "" {
		outStr = strings.ReplaceAll(outStr, token, "[REDACTED]")
		errStr = strings.ReplaceAll(errStr, token, "[REDACTED]")
	}
	if err != nil {
		msg := strings.TrimSpace(errStr)
		if msg == "" {
			msg = err.Error()
		}
		if token != "" {
			msg = strings.ReplaceAll(msg, token, "[REDACTED]")
		}
		return outStr, errStr, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return outStr, errStr, nil
}

// GitDiffStat computes a concise `git diff --stat` summary for Layer 2 Auto-Review and approval cards.
func GitDiffStat(ctx context.Context, bot *store.Bot, toolName string, args map[string]any) string {
	if bot == nil || (toolName != "git.push" && toolName != "github.create_pr") {
		return ""
	}
	repoRel, _ := args["repo_dir"].(string)
	if repoRel == "" {
		repoRel, _ = args["dest"].(string)
	}
	repoDir, err := resolveSafeRepoDir(bot.WorkspacePath, repoRel)
	if err != nil {
		return ""
	}

	diffCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// Try comparing against origin/<base> (or origin/main / origin/master), then HEAD~1, then working tree diff.
	candidates := [][]string{}
	if base, ok := args["base"].(string); ok && strings.TrimSpace(base) != "" {
		b := strings.TrimSpace(base)
		candidates = append(candidates,
			[]string{"diff", "--stat", "origin/" + b + "...HEAD"},
			[]string{"diff", "--stat", b + "...HEAD"},
		)
	}
	candidates = append(candidates,
		[]string{"diff", "--stat", "origin/main...HEAD"},
		[]string{"diff", "--stat", "origin/master...HEAD"},
		[]string{"diff", "--stat", "HEAD~1..HEAD"},
		[]string{"diff", "--stat"},
	)

	for _, cArgs := range candidates {
		out, _, err := runGit(diffCtx, repoDir, "", "", cArgs...)
		if err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out)
		}
	}
	return ""
}

// --- git.clone ---

type gitCloneTool struct {
	cfg GitHubConfig
}

func (t *gitCloneTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "git.clone",
		SideEffect:    false,
		DefaultAction: policy.DecisionAllow,
	}
}

func (t *gitCloneTool) Description() string {
	return "Clone a Git repository into the bot workspace (allowed automatically)."
}

func (t *gitCloneTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	repoURL, _ := args["repo_url"].(string)
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		return runtime.ToolOutput{}, errors.New("git.clone: missing required 'repo_url'")
	}
	if strings.HasPrefix(strings.ToLower(repoURL), "ext::") {
		return runtime.ToolOutput{}, errors.New("git.clone: ext:: transport is forbidden")
	}
	destRel, _ := args["dest"].(string)
	if strings.TrimSpace(destRel) == "" {
		destRel = "repo"
	}
	destDir, err := resolveSafeRepoDir(bot.WorkspacePath, destRel)
	if err != nil {
		return runtime.ToolOutput{}, err
	}

	var token string
	if t.cfg.TokenProvider != nil && strings.HasPrefix(strings.ToLower(repoURL), "https://") {
		token, _ = t.cfg.TokenProvider(ctx)
	}
	cloneCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	out, _, err := runGit(cloneCtx, bot.WorkspacePath, token, repoURL, "clone", repoURL, destDir)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	return runtime.ToolOutput{
		Data: map[string]any{
			"repo_dir": destRel,
			"repo_url": repoURL,
			"output":   strings.TrimSpace(out),
		},
	}, nil
}

// --- git.push ---

type gitPushTool struct {
	cfg GitHubConfig
}

func (t *gitPushTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "git.push",
		SideEffect:    true,
		DefaultAction: policy.DecisionAsk,
	}
}

func (t *gitPushTool) Description() string {
	return "Push an agent/* branch to a Git remote (requires approval; main/master hard-blocked)."
}

func (t *gitPushTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	branchRaw, _ := args["branch"].(string)
	branch, err := isAllowedBranch(branchRaw)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	remote, _ := args["remote"].(string)
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	repoRel, _ := args["repo_dir"].(string)
	repoDir, err := resolveSafeRepoDir(bot.WorkspacePath, repoRel)
	if err != nil {
		return runtime.ToolOutput{}, err
	}

	pushCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	remoteURL, _, _ := runGit(pushCtx, repoDir, "", "", "remote", "get-url", remote)
	remoteURL = strings.TrimSpace(remoteURL)

	var token string
	if t.cfg.TokenProvider != nil && strings.HasPrefix(strings.ToLower(remoteURL), "https://") {
		token, _ = t.cfg.TokenProvider(ctx)
	}

	diffStat := GitDiffStat(pushCtx, bot, "git.push", args)
	out, errOut, err := runGit(pushCtx, repoDir, token, remoteURL, "push", "-u", remote, branch)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	return runtime.ToolOutput{
		Data: map[string]any{
			"remote":    remote,
			"branch":    branch,
			"diff_stat": diffStat,
			"output":    strings.TrimSpace(out + "\n" + errOut),
		},
	}, nil
}

// --- github.create_pr ---

type githubCreatePRTool struct {
	cfg GitHubConfig
}

func (t *githubCreatePRTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "github.create_pr",
		SideEffect:    true,
		DefaultAction: policy.DecisionAsk,
	}
}

func (t *githubCreatePRTool) Description() string {
	return "Open a GitHub Pull Request from an agent/* branch (requires approval)."
}

func (t *githubCreatePRTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	owner, _ := args["owner"].(string)
	repo, _ := args["repo"].(string)
	title, _ := args["title"].(string)
	body, _ := args["body"].(string)
	headRaw, _ := args["head"].(string)
	base, _ := args["base"].(string)
	if strings.TrimSpace(owner) == "" || strings.TrimSpace(repo) == "" {
		return runtime.ToolOutput{}, errors.New("github.create_pr: missing required 'owner' or 'repo'")
	}
	if strings.TrimSpace(title) == "" {
		return runtime.ToolOutput{}, errors.New("github.create_pr: missing required 'title'")
	}
	head, err := isAllowedBranch(headRaw)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	if strings.TrimSpace(base) == "" {
		base = "main"
	}

	var token string
	if t.cfg.TokenProvider != nil {
		token, err = t.cfg.TokenProvider(ctx)
		if err != nil || strings.TrimSpace(token) == "" {
			return runtime.ToolOutput{}, errors.New("github.create_pr: github token not configured in vault or GITHUB_TOKEN")
		}
	} else {
		return runtime.ToolOutput{}, errors.New("github.create_pr: token provider not configured")
	}

	reqBody, _ := json.Marshal(map[string]any{
		"title": title,
		"body":  body,
		"head":  head,
		"base":  base,
	})
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", t.cfg.apiBase(), url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "locusd/v1")

	resp, err := t.cfg.httpClient().Do(req)
	if err != nil {
		return runtime.ToolOutput{}, fmt.Errorf("github.create_pr http: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	if resp.StatusCode >= 300 {
		msg := strings.ReplaceAll(strings.TrimSpace(string(respBytes)), token, "[REDACTED]")
		return runtime.ToolOutput{}, fmt.Errorf("github.create_pr failed (%d): %s", resp.StatusCode, msg)
	}

	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
		Title   string `json:"title"`
	}
	if err := json.Unmarshal(respBytes, &pr); err != nil {
		return runtime.ToolOutput{}, fmt.Errorf("decode github PR response: %w", err)
	}
	return runtime.ToolOutput{
		Data: map[string]any{
			"number":   pr.Number,
			"html_url": pr.HTMLURL,
			"state":    pr.State,
			"title":    pr.Title,
			"head":     head,
			"base":     base,
		},
	}, nil
}

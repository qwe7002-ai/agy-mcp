// agy-mcp exposes the Antigravity CLI (`agy.exe`) as an MCP server so other
// agents can delegate code review and general queries to it without dealing
// with agy's console-handle quirk themselves.
//
// agy.exe refuses to run from a process with redirected stdio. To satisfy that
// while still capturing the full response, every tool call:
//
//  1. Writes a one-shot PowerShell script that resizes the new console's screen
//     buffer to 500x32000, clears it, runs `agy.exe -p <prompt> ...`, then reads
//     the entire screen buffer back via $Host.UI.RawUI.GetBufferContents.
//  2. Writes a one-line VBScript launcher and runs it with wscript.exe, which
//     calls WScript.Shell.Run(<pwsh ... -File script>, 0, True). wscript owns no
//     console, so pwsh gets a fresh console (agy sees real, non-redirected
//     handles), window style 0 keeps that console hidden (no flashing window),
//     and True makes the call block until pwsh exits.
//  3. Reads the script's output file (which contains the rendered buffer text)
//     and returns it as MCP text content.
//
// This bypasses Start-Transcript entirely; the previous approach of capturing
// agy's output via PowerShell transcripts dropped large chunks of the response
// when agy emitted ANSI cursor-control sequences or many lines in quick
// succession. Reading the rendered screen buffer gets the final pixels-on-glass
// state — what a human watching the window would see.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	defaultAgyExe        = `C:\Users\qwe7002\AppData\Local\agy\bin\agy.exe`
	defaultPwsh          = `pwsh`
	defaultQueryTimeout   = "5m"
	defaultReviewTimeout  = "10m"
	defaultDocsTimeout    = "10m"
	defaultAnalyzeTimeout = "10m"
	// Cap on the inlined full diff. Beyond this we fall back to --stat plus a
	// note, so agy isn't handed a megabyte of diff and can read repo files for
	// current content instead.
	maxInlineDiffBytes = 50000
	// Cap on the commit list inlined into the prompt (a tag-less repo with
	// thousands of commits would otherwise dump megabytes).
	maxLogBytes = 20000
	// Hard ceiling on bytes captured from any single git command, so a
	// pathological diff/log can't stream the whole repo into memory.
	maxGitOutputBytes = 1 << 20

	hardKillBudget = 30 * time.Minute
	// Console buffer dimensions. Wide enough that agy's lines don't wrap
	// inside the buffer (so GetBufferContents returns one row per logical
	// line). Tall enough that even very long responses fit without
	// scrollback eviction.
	bufferCols = 500
	bufferRows = 32000
)

// cappedBuilder is an io.Writer that accumulates output up to a byte cap and
// discards the rest, recording whether truncation occurred. It bounds memory
// when a git command would otherwise stream megabytes into the process.
type cappedBuilder struct {
	b         strings.Builder
	cap       int
	truncated bool
}

func (w *cappedBuilder) Write(p []byte) (int, error) {
	if remaining := w.cap - w.b.Len(); remaining > 0 {
		if len(p) > remaining {
			w.b.Write(p[:remaining])
			w.truncated = true
		} else {
			w.b.Write(p)
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

type config struct {
	agyExe   string
	pwshPath string
	tmpDir   string
	logger   *log.Logger
}

func main() {
	cfg, closeLog := mustLoadConfig()
	defer closeLog()

	cfg.logger.Printf("agy-mcp starting (agy=%s pwsh=%s tmp=%s)",
		cfg.agyExe, cfg.pwshPath, cfg.tmpDir)

	// Best-effort reclaim of clone dirs leaked by a previous run (a tool call
	// cancelled while agy still held open handles — see runAgyWithArgs caveat).
	// Run in the background so startup isn't blocked, and only touch dirs older
	// than hardKillBudget so an in-flight clone from a concurrent instance is
	// left alone. Locked dirs (RemoveAll fails) are simply skipped.
	go cfg.sweepStaleClones()
	if _, err := os.Stat(cfg.agyExe); err != nil {
		cfg.logger.Printf("WARNING: agy.exe not found at %s: %v", cfg.agyExe, err)
	}
	if resolved, err := exec.LookPath(cfg.pwshPath); err != nil {
		cfg.logger.Printf("WARNING: pwsh not resolvable (%q): %v — calls may hang on a modal Windows error dialog",
			cfg.pwshPath, err)
	} else if resolved != cfg.pwshPath {
		cfg.logger.Printf("pwsh resolved to %s", resolved)
	}

	s := server.NewMCPServer(
		"agy-mcp",
		"0.2.0",
		server.WithToolCapabilities(true),
	)

	s.AddTool(mcp.NewTool("query",
		mcp.WithDescription(
			"Send a prompt to agy (Antigravity CLI) and return its reply. "+
				"Use for general questions where an independent LLM second opinion is valuable: "+
				"latest dependency versions, API behavior, library quirks, web search, "+
				"or anything Claude is uncertain about. "+
				"Include absolute file paths inside the prompt body when you want agy to "+
				"read source — it can read any filesystem path without an explicit allowlist."),
		mcp.WithString("prompt",
			mcp.Description("The full prompt to send to agy. Embed absolute paths to source files/dirs in this text when relevant."),
			mcp.Required(),
		),
		mcp.WithString("timeout",
			mcp.Description("agy --print-timeout value, e.g. '5m', '10m'. Defaults to 5m."),
			mcp.DefaultString(defaultQueryTimeout),
		),
	), cfg.handleQuery)

	s.AddTool(mcp.NewTool("code_review",
		mcp.WithDescription(
			"Have agy review a code change for bugs, race conditions, deadlocks, security issues, and edge cases. "+
				"Always pass the absolute paths of changed files/dirs so agy can read full context — "+
				"a diff alone leaves out surrounding definitions and produces false-positive 'undefined symbol' findings. "+
				"agy is instructed to be read-only (it will not edit or create files). "+
				"Returns agy's review text."),
		mcp.WithArray("paths",
			mcp.Description("Absolute paths of source files and/or directory roots that agy should read for context. Required."),
			mcp.Required(),
			mcp.WithStringItems(),
		),
		mcp.WithString("diff",
			mcp.Description("Optional. Either raw diff text, or an absolute path to a .diff file. If both diff and paths are provided, the diff focuses the review while paths give surrounding context."),
		),
		mcp.WithString("context",
			mcp.Description("Optional. One- or two-sentence summary of what changed and why — helps agy focus its review."),
		),
		mcp.WithString("concerns",
			mcp.Description("Optional. Specific concerns to look for (e.g. 'thread safety around the WriteFrame call', 'whether the new retry loop can spin forever')."),
		),
		mcp.WithString("timeout",
			mcp.Description("agy --print-timeout value, e.g. '10m', '15m'. Defaults to 10m for reviews."),
			mcp.DefaultString(defaultReviewTimeout),
		),
	), cfg.handleCodeReview)

	s.AddTool(mcp.NewTool("analyze_code",
		mcp.WithDescription(
			"Have agy read a project's source code and explain how it is implemented: overall architecture, "+
				"key modules and their responsibilities, important data structures/algorithms, control and data "+
				"flow, and notable patterns. Point it at EITHER a local project folder (`path`) OR a remote git "+
				"repository (`git_url`, shallow-cloned to a temp dir and deleted afterward) — provide exactly one. "+
				"Use `focus` to ask how a specific feature/mechanism is implemented. "+
				"agy runs read-only (it will not edit or create files). Returns agy's analysis text."),
		mcp.WithString("path",
			mcp.Description("Absolute path to a local project folder to analyze. Provide this OR git_url, not both."),
		),
		mcp.WithString("git_url",
			mcp.Description("Git repository URL to clone (shallow, --depth 1) and analyze. The clone is deleted after the call. Provide this OR path, not both."),
		),
		mcp.WithString("branch",
			mcp.Description("Optional. For git_url only: branch or tag to check out (passed to `git clone --branch`). Defaults to the repo's default branch."),
		),
		mcp.WithString("focus",
			mcp.Description("Optional. A specific implementation question or feature to focus on (e.g. 'how is the retry/backoff logic implemented', 'how does the auth middleware work'). When omitted, agy gives a full architecture overview."),
		),
		mcp.WithString("timeout",
			mcp.Description("agy --print-timeout value, e.g. '10m', '15m'. Defaults to 10m."),
			mcp.DefaultString(defaultAnalyzeTimeout),
		),
	), cfg.handleAnalyzeCode)

	s.AddTool(mcp.NewTool("update_docs",
		mcp.WithDescription(
			"Use agy to update project documentation in place based on the code changes since the last release. "+
				"agy reads the git history (last tag..HEAD by default) and the repo sources, then edits the listed "+
				"doc files: adding docs for new features/flags/APIs, updating changed behavior, and removing things "+
				"that were deleted. "+
				"Unlike query/code_review, this tool lets agy WRITE files — it runs with --dangerously-skip-permissions "+
				"and the repo (plus each doc's directory) added to its workspace, so agy edits the files directly. "+
				"Returns agy's summary of what it changed."),
		mcp.WithString("repo",
			mcp.Description("Absolute path to the git repository root. Required."),
			mcp.Required(),
		),
		mcp.WithArray("doc_paths",
			mcp.Description("Doc files agy should create or update. Absolute, or relative to repo (e.g. 'README.md', 'docs/CHANGELOG.md'). Required."),
			mcp.Required(),
			mcp.WithStringItems(),
		),
		mcp.WithString("since",
			mcp.Description("Optional git ref (tag/commit/branch) to treat as the last release. Defaults to the most recent tag via `git describe --tags --abbrev=0`; if the repo has no tags, the full history is summarized."),
		),
		mcp.WithString("instructions",
			mcp.Description("Optional guidance: which sections to focus on, style/format rules, target audience, etc."),
		),
		mcp.WithString("timeout",
			mcp.Description("agy --print-timeout value, e.g. '10m', '15m'. Defaults to 10m."),
			mcp.DefaultString(defaultDocsTimeout),
		),
	), cfg.handleUpdateDocs)

	if err := server.ServeStdio(s); err != nil {
		cfg.logger.Printf("ServeStdio exited: %v", err)
		fmt.Fprintf(os.Stderr, "agy-mcp: %v\n", err)
		closeLog()
		os.Exit(1)
	}
}

func mustLoadConfig() (*config, func()) {
	cfg := &config{
		agyExe:   envOr("AGY_MCP_AGY_EXE", defaultAgyExe),
		pwshPath: envOr("AGY_MCP_PWSH", defaultPwsh),
		tmpDir:   envOr("AGY_MCP_TMP", os.TempDir()),
	}

	if err := os.MkdirAll(cfg.tmpDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "agy-mcp: cannot create tmp dir %s: %v\n", cfg.tmpDir, err)
		os.Exit(1)
	}

	logDir := envOr("AGY_MCP_LOG_DIR", filepath.Join(`C:\Users\qwe7002\project\agy-mcp`, "logs"))
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "agy-mcp: cannot create log dir %s: %v\n", logDir, err)
		os.Exit(1)
	}
	logPath := filepath.Join(logDir, "agy-mcp-"+time.Now().Format("2006-01-02")+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agy-mcp: cannot open log file %s: %v\n", logPath, err)
		os.Exit(1)
	}
	cfg.logger = log.New(logFile, "", log.LstdFlags|log.Lmicroseconds)
	return cfg, func() { _ = logFile.Close() }
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func (c *config) handleQuery(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	prompt, ok := args["prompt"].(string)
	if !ok || strings.TrimSpace(prompt) == "" {
		return mcp.NewToolResultError("query: 'prompt' must be a non-empty string"), nil
	}
	timeout, err := requireStringArg(args, "timeout", defaultQueryTimeout)
	if err != nil {
		return mcp.NewToolResultError("query: " + err.Error()), nil
	}

	c.logger.Printf("query: timeout=%s prompt_len=%d", timeout, len(prompt))
	out, err := c.runAgy(ctx, prompt, timeout)
	if err != nil {
		c.logger.Printf("query error: %v", err)
		return mcp.NewToolResultError(err.Error()), nil
	}
	c.logger.Printf("query ok: response_len=%d", len(out))
	return mcp.NewToolResultText(out), nil
}

func (c *config) handleCodeReview(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	paths, err := stringSliceArg(args, "paths")
	if err != nil {
		return mcp.NewToolResultError("code_review: " + err.Error()), nil
	}
	if len(paths) == 0 {
		return mcp.NewToolResultError("code_review: 'paths' must contain at least one absolute path"), nil
	}
	for i, p := range paths {
		if !filepath.IsAbs(p) {
			return mcp.NewToolResultError(fmt.Sprintf(
				"code_review: paths[%d] %q must be absolute", i, p)), nil
		}
	}
	diff, err := requireStringArg(args, "diff", "")
	if err != nil {
		return mcp.NewToolResultError("code_review: " + err.Error()), nil
	}
	reviewContext, err := requireStringArg(args, "context", "")
	if err != nil {
		return mcp.NewToolResultError("code_review: " + err.Error()), nil
	}
	concerns, err := requireStringArg(args, "concerns", "")
	if err != nil {
		return mcp.NewToolResultError("code_review: " + err.Error()), nil
	}
	timeout, err := requireStringArg(args, "timeout", defaultReviewTimeout)
	if err != nil {
		return mcp.NewToolResultError("code_review: " + err.Error()), nil
	}

	prompt := buildReviewPrompt(paths, diff, reviewContext, concerns)
	c.logger.Printf("code_review: timeout=%s paths=%d diff_len=%d prompt_len=%d",
		timeout, len(paths), len(diff), len(prompt))

	out, err := c.runAgy(ctx, prompt, timeout)
	if err != nil {
		c.logger.Printf("code_review error: %v", err)
		return mcp.NewToolResultError(err.Error()), nil
	}
	c.logger.Printf("code_review ok: response_len=%d", len(out))
	return mcp.NewToolResultText(out), nil
}

func buildReviewPrompt(paths []string, diff, reviewContext, concerns string) string {
	var b strings.Builder
	b.WriteString("Please review the code change described below.\n\n")

	b.WriteString("Source files / directories to read for context (read these in full, not just the diff hunks):\n")
	for _, p := range paths {
		b.WriteString("- ")
		b.WriteString(p)
		b.WriteString("\n")
	}
	b.WriteString("\n")

	if strings.TrimSpace(diff) != "" {
		trimmed := strings.TrimSpace(diff)
		if looksLikeFilePath(trimmed) {
			b.WriteString("Diff file (read this for the exact hunks under review):\n")
			b.WriteString(trimmed)
			b.WriteString("\n\n")
		} else {
			// Pick a fence that's at least one backtick longer than the
			// longest run of backticks already inside the diff, so the diff
			// can't accidentally close its own fence.
			fence := strings.Repeat("`", longestBacktickRun(trimmed)+1)
			if len(fence) < 3 {
				fence = "```"
			}
			b.WriteString("Diff under review:\n")
			b.WriteString(fence)
			b.WriteString("diff\n")
			b.WriteString(trimmed)
			b.WriteString("\n")
			b.WriteString(fence)
			b.WriteString("\n\n")
		}
	}

	if strings.TrimSpace(reviewContext) != "" {
		b.WriteString("Context: ")
		b.WriteString(strings.TrimSpace(reviewContext))
		b.WriteString("\n\n")
	}

	if strings.TrimSpace(concerns) != "" {
		b.WriteString("Specific concerns to focus on: ")
		b.WriteString(strings.TrimSpace(concerns))
		b.WriteString("\n\n")
	} else {
		b.WriteString("Look for: bugs, logic errors, race conditions, deadlocks, " +
			"resource leaks, error-handling gaps, security issues, and edge cases. " +
			"Cross-check call sites in the listed paths so you don't flag symbols as " +
			"undefined when they exist outside the diff.\n\n")
	}

	b.WriteString("Output only your review as plain text. Do NOT edit, write, or create any file.\n")
	return b.String()
}

func (c *config) handleAnalyzeCode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()

	path, err := requireStringArg(args, "path", "")
	if err != nil {
		return mcp.NewToolResultError("analyze_code: " + err.Error()), nil
	}
	gitURL, err := requireStringArg(args, "git_url", "")
	if err != nil {
		return mcp.NewToolResultError("analyze_code: " + err.Error()), nil
	}
	path = strings.TrimSpace(path)
	gitURL = strings.TrimSpace(gitURL)

	switch {
	case path == "" && gitURL == "":
		return mcp.NewToolResultError("analyze_code: provide either 'path' (local folder) or 'git_url' (repo to clone)"), nil
	case path != "" && gitURL != "":
		return mcp.NewToolResultError("analyze_code: provide only one of 'path' or 'git_url', not both"), nil
	}

	branch, err := requireStringArg(args, "branch", "")
	if err != nil {
		return mcp.NewToolResultError("analyze_code: " + err.Error()), nil
	}
	focus, err := requireStringArg(args, "focus", "")
	if err != nil {
		return mcp.NewToolResultError("analyze_code: " + err.Error()), nil
	}
	timeout, err := requireStringArg(args, "timeout", defaultAnalyzeTimeout)
	if err != nil {
		return mcp.NewToolResultError("analyze_code: " + err.Error()), nil
	}

	// Resolve the root agy should read: either the validated local folder, or a
	// fresh shallow clone of git_url that we delete when the call returns.
	var root, sourceDesc string
	if gitURL != "" {
		if branch != "" && strings.TrimSpace(branch) != branch {
			return mcp.NewToolResultError("analyze_code: 'branch' must not contain leading/trailing whitespace"), nil
		}
		clonedDir, cleanup, cloneErr := c.cloneRepo(ctx, gitURL, branch)
		if cloneErr != nil {
			return mcp.NewToolResultError("analyze_code: " + cloneErr.Error()), nil
		}
		defer cleanup()
		root = clonedDir
		if branch != "" {
			sourceDesc = fmt.Sprintf("git repository %s (branch %s), cloned to %s", gitURL, branch, clonedDir)
		} else {
			sourceDesc = fmt.Sprintf("git repository %s, cloned to %s", gitURL, clonedDir)
		}
	} else {
		if !filepath.IsAbs(path) {
			return mcp.NewToolResultError(fmt.Sprintf("analyze_code: path %q must be absolute", path)), nil
		}
		info, statErr := os.Stat(path)
		if statErr != nil || !info.IsDir() {
			return mcp.NewToolResultError(fmt.Sprintf("analyze_code: path %q is not an existing directory", path)), nil
		}
		root = filepath.Clean(path)
		sourceDesc = "local project folder " + root
	}

	prompt := buildAnalyzePrompt(root, focus)

	// Grant read access to the project root explicitly. agy can already read any
	// path without an allowlist, but --add-dir makes the project the intended
	// workspace root for relative references in agy's output.
	extraArgs := []string{"--add-dir", root}

	c.logger.Printf("analyze_code: source=%q focus_len=%d timeout=%s prompt_len=%d",
		sourceDesc, len(focus), timeout, len(prompt))

	out, err := c.runAgyWithArgs(ctx, prompt, timeout, extraArgs)
	if err != nil {
		c.logger.Printf("analyze_code error: %v", err)
		return mcp.NewToolResultError(err.Error()), nil
	}
	c.logger.Printf("analyze_code ok: response_len=%d", len(out))
	return mcp.NewToolResultText(out), nil
}

// cloneRepo shallow-clones gitURL into a fresh temp directory under tmpDir and
// returns that directory plus a cleanup func that removes it. When branch is
// non-empty it is passed to `git clone --branch` (a branch or tag name). The
// clone is bounded by hardKillBudget via the context.
func (c *config) cloneRepo(ctx context.Context, gitURL, branch string) (dir string, cleanup func(), err error) {
	dir = filepath.Join(c.tmpDir, "agy-mcp-clone-"+uuid.NewString())
	if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
		return "", nil, fmt.Errorf("create clone dir: %w", mkErr)
	}
	cleanup = func() {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			c.logger.Printf("cleanup clone dir %s: %v", dir, rmErr)
		}
	}

	cloneCtx, cancel := context.WithTimeout(ctx, hardKillBudget)
	defer cancel()

	// "--" before the URL stops a hyphen-prefixed URL from being parsed as a flag.
	cloneArgs := []string{"clone", "--depth", "1"}
	if branch != "" {
		cloneArgs = append(cloneArgs, "--branch", branch)
	}
	cloneArgs = append(cloneArgs, "--", gitURL, dir)

	cmd := exec.CommandContext(cloneCtx, "git", cloneArgs...)
	errb := &cappedBuilder{cap: 8192}
	cmd.Stderr = errb
	cmd.Stdout = &cappedBuilder{cap: 8192}
	if runErr := cmd.Run(); runErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("git clone %s failed: %v: %s", gitURL, runErr, strings.TrimSpace(errb.b.String()))
	}
	return dir, cleanup, nil
}

// sweepStaleClones removes leftover analyze_code clone directories from prior
// runs. A clone whose modtime is within hardKillBudget might still be in use by
// a concurrent instance (or a just-cancelled call whose agy is still reading it),
// so it is left alone; older ones are reclaimed. Directories still locked by a
// running process fail RemoveAll on Windows and are skipped (logged at most).
func (c *config) sweepStaleClones() {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Printf("sweepStaleClones panic: %v", r)
		}
	}()
	// os.ReadDir + prefix match rather than filepath.Glob: a tmpDir containing
	// glob metacharacters (e.g. '[' in a username) would break a Glob pattern.
	entries, err := os.ReadDir(c.tmpDir)
	if err != nil {
		c.logger.Printf("sweepStaleClones read dir: %v", err)
		return
	}
	cutoff := time.Now().Add(-hardKillBudget)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "agy-mcp-clone-") {
			continue
		}
		m := filepath.Join(c.tmpDir, entry.Name())
		info, statErr := os.Stat(m)
		if statErr != nil || info.ModTime().After(cutoff) {
			continue
		}
		if rmErr := os.RemoveAll(m); rmErr != nil {
			c.logger.Printf("sweepStaleClones: could not remove %s (likely still in use): %v", m, rmErr)
		} else {
			c.logger.Printf("sweepStaleClones: reclaimed stale clone dir %s", m)
		}
	}
}

func buildAnalyzePrompt(root, focus string) string {
	var b strings.Builder
	b.WriteString("You are analyzing a codebase to explain how it is implemented.\n\n")
	b.WriteString("Project root (read the source files under this directory): " + root + "\n\n")

	if strings.TrimSpace(focus) != "" {
		b.WriteString("Focus of this analysis: " + strings.TrimSpace(focus) + "\n\n")
		b.WriteString("Task: Read the relevant source files under the project root and explain, in concrete detail, " +
			"how the above is implemented. Walk through the key files, functions/types, and the control and data " +
			"flow involved. Reference concrete file paths and symbol names so the explanation can be followed in " +
			"the source. Note any important data structures, algorithms, edge-case handling, or patterns/techniques " +
			"used. ")
	} else {
		b.WriteString("Task: Read the source files under the project root and explain how the project is implemented. " +
			"Cover: the overall architecture and how the pieces fit together; the main entry point(s); the key " +
			"modules/files and their responsibilities; important data structures and algorithms; the primary " +
			"control and data flow; and any notable patterns, libraries, or techniques used. Reference concrete " +
			"file paths and symbol names. ")
	}
	b.WriteString("Base your explanation only on what is actually in the source; do not invent behavior. " +
		"Output only your analysis as plain text. Do NOT edit, write, or create any file.\n")
	return b.String()
}

func (c *config) handleUpdateDocs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()

	repo, err := requireStringArg(args, "repo", "")
	if err != nil {
		return mcp.NewToolResultError("update_docs: " + err.Error()), nil
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return mcp.NewToolResultError("update_docs: 'repo' must be a non-empty absolute path"), nil
	}
	if !filepath.IsAbs(repo) {
		return mcp.NewToolResultError(fmt.Sprintf("update_docs: repo %q must be absolute", repo)), nil
	}
	if info, e := os.Stat(repo); e != nil || !info.IsDir() {
		return mcp.NewToolResultError(fmt.Sprintf("update_docs: repo %q is not an existing directory", repo)), nil
	}
	repo = filepath.Clean(repo)

	docPaths, err := stringSliceArg(args, "doc_paths")
	if err != nil {
		return mcp.NewToolResultError("update_docs: " + err.Error()), nil
	}
	if len(docPaths) == 0 {
		return mcp.NewToolResultError("update_docs: 'doc_paths' must contain at least one path"), nil
	}

	// Resolve each doc path against repo and require it to stay inside repo.
	// Because agy runs with --dangerously-skip-permissions, a path that escaped
	// the repo (e.g. "../secrets.md") would grant write access outside the
	// workspace. Keeping everything under repo means a single `--add-dir repo`
	// covers all docs, including ones in not-yet-existing subdirectories (we
	// create the parent dir so agy can write the file).
	resolvedDocs := make([]string, 0, len(docPaths))
	for _, p := range docPaths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(repo, p)
		}
		p = filepath.Clean(p)
		rel, e := filepath.Rel(repo, p)
		if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return mcp.NewToolResultError(fmt.Sprintf(
				"update_docs: doc path %q is outside repo %q", p, repo)), nil
		}
		if e := os.MkdirAll(filepath.Dir(p), 0o755); e != nil {
			return mcp.NewToolResultError(fmt.Sprintf(
				"update_docs: cannot create directory for %q: %v", p, e)), nil
		}
		resolvedDocs = append(resolvedDocs, p)
	}
	addDirs := []string{repo}

	since, err := requireStringArg(args, "since", "")
	if err != nil {
		return mcp.NewToolResultError("update_docs: " + err.Error()), nil
	}
	instructions, err := requireStringArg(args, "instructions", "")
	if err != nil {
		return mcp.NewToolResultError("update_docs: " + err.Error()), nil
	}
	timeout, err := requireStringArg(args, "timeout", defaultDocsTimeout)
	if err != nil {
		return mcp.NewToolResultError("update_docs: " + err.Error()), nil
	}

	resolved, gitSummary, err := c.gatherGitContext(ctx, repo, since)
	if err != nil {
		return mcp.NewToolResultError("update_docs: " + err.Error()), nil
	}

	prompt := buildDocsPrompt(repo, resolvedDocs, gitSummary, instructions)

	extraArgs := []string{"--dangerously-skip-permissions"}
	for _, d := range addDirs {
		extraArgs = append(extraArgs, "--add-dir", d)
	}

	c.logger.Printf("update_docs: repo=%s since=%q docs=%d timeout=%s prompt_len=%d",
		repo, resolved, len(resolvedDocs), timeout, len(prompt))

	out, err := c.runAgyWithArgs(ctx, prompt, timeout, extraArgs)
	if err != nil {
		c.logger.Printf("update_docs error: %v", err)
		return mcp.NewToolResultError(err.Error()), nil
	}
	c.logger.Printf("update_docs ok: response_len=%d", len(out))
	return mcp.NewToolResultText(out), nil
}

// gatherGitContext resolves the "last release" ref (the given since, or the most
// recent tag) and builds a human-readable summary of the commits and diff from
// that ref to HEAD. The returned resolved string is the ref actually used (empty
// when the repo has no tags and none was supplied).
func (c *config) gatherGitContext(ctx context.Context, repo, since string) (resolved, summary string, err error) {
	if _, e := c.runGit(ctx, repo, "rev-parse", "--is-inside-work-tree"); e != nil {
		return "", "", fmt.Errorf("%s is not a git repository: %w", repo, e)
	}

	resolved = strings.TrimSpace(since)
	if resolved == "" {
		if out, e := c.runGit(ctx, repo, "describe", "--tags", "--abbrev=0"); e == nil {
			resolved = strings.TrimSpace(out)
		}
	}

	var b strings.Builder
	logRange := "HEAD"
	if resolved != "" {
		// Verify the ref points at a real commit before we build ranges from it.
		// The leading "--" stops a hyphen-prefixed since value from being parsed
		// as a flag.
		if _, e := c.runGit(ctx, repo, "rev-parse", "--verify", "--quiet", "--", resolved+"^{commit}"); e != nil {
			return "", "", fmt.Errorf("since ref %q not found in repo", resolved)
		}
		fmt.Fprintf(&b, "Changes since last release %s (range %s..HEAD):\n\n", resolved, resolved)
		logRange = resolved + "..HEAD"
	} else {
		b.WriteString("No prior release tag found; summarizing the full commit history.\n\n")
	}

	// Trailing "--" disambiguates the revision range from pathspecs.
	if logOut, e := c.runGit(ctx, repo, "log", "--no-merges", "--date=short",
		"--pretty=format:- %h %ad %s", logRange, "--"); e == nil && strings.TrimSpace(logOut) != "" {
		logOut = strings.TrimRight(logOut, "\r\n")
		if len(logOut) > maxLogBytes {
			logOut = logOut[:maxLogBytes] + "\n… (commit list truncated)"
		}
		b.WriteString("Commits:\n")
		b.WriteString(logOut)
		b.WriteString("\n\n")
	} else {
		b.WriteString("Commits: (none in range)\n\n")
	}

	if resolved != "" {
		rng := resolved + "..HEAD"
		if stat, e := c.runGit(ctx, repo, "diff", "--stat", rng, "--"); e == nil && strings.TrimSpace(stat) != "" {
			b.WriteString("Changed files (diff --stat):\n")
			b.WriteString(strings.TrimRight(stat, "\r\n"))
			b.WriteString("\n\n")
		}
		if diff, e := c.runGit(ctx, repo, "diff", rng, "--"); e == nil {
			diff = strings.TrimRight(diff, "\r\n")
			switch {
			case len(diff) > maxInlineDiffBytes:
				fmt.Fprintf(&b, "Full diff omitted (%d bytes exceeds %d-byte cap); use the file list above and read the repo files for current content.\n\n",
					len(diff), maxInlineDiffBytes)
			case diff != "":
				fence := strings.Repeat("`", longestBacktickRun(diff)+1)
				if len(fence) < 3 {
					fence = "```"
				}
				b.WriteString("Full diff:\n")
				b.WriteString(fence + "diff\n")
				b.WriteString(diff)
				b.WriteString("\n" + fence + "\n\n")
			}
		}
	}

	return resolved, b.String(), nil
}

// runGit runs a git command rooted at repo (via `git -C repo ...`) and returns
// its stdout. Errors include git's stderr for diagnosis.
func (c *config) runGit(ctx context.Context, repo string, args ...string) (string, error) {
	full := append([]string{"-C", repo}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	out := &cappedBuilder{cap: maxGitOutputBytes}
	errb := &cappedBuilder{cap: 8192}
	cmd.Stdout = out
	cmd.Stderr = errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.b.String()))
	}
	return out.b.String(), nil
}

func buildDocsPrompt(repo string, docPaths []string, gitSummary, instructions string) string {
	var b strings.Builder
	b.WriteString("You are updating project documentation to reflect recent code changes.\n\n")
	b.WriteString("Repository root: " + repo + "\n\n")

	b.WriteString("Documentation file(s) to create or update (edit these in place):\n")
	for _, p := range docPaths {
		b.WriteString("- ")
		b.WriteString(p)
		b.WriteString("\n")
	}
	b.WriteString("\n")

	b.WriteString(gitSummary)

	if strings.TrimSpace(instructions) != "" {
		b.WriteString("Additional instructions: ")
		b.WriteString(strings.TrimSpace(instructions))
		b.WriteString("\n\n")
	}

	b.WriteString("Task: Read the listed documentation file(s) and the relevant repository sources, then " +
		"edit the documentation in place so it accurately reflects the changes above. Add documentation for " +
		"new features, flags, and APIs; update anything whose behavior changed; and remove descriptions of " +
		"things that were deleted. Preserve the existing document structure, tone, and formatting. Do not " +
		"invent features that are not supported by the commits or the sources. If a listed file does not exist " +
		"yet, create it. When done, print a short summary of which files you edited and what changed.\n")
	return b.String()
}

func longestBacktickRun(s string) int {
	max, cur := 0, 0
	for _, r := range s {
		if r == '`' {
			cur++
			if cur > max {
				max = cur
			}
		} else {
			cur = 0
		}
	}
	return max
}

func looksLikeFilePath(s string) bool {
	if strings.ContainsAny(s, "\r\n") || len(s) > 260 {
		return false
	}
	if !filepath.IsAbs(s) {
		return false
	}
	// Accept either a path-like extension OR a string that actually resolves
	// to an existing regular file. The Stat check is the more reliable signal;
	// the extension list is the cheap fast-path.
	lower := strings.ToLower(s)
	if strings.HasSuffix(lower, ".diff") ||
		strings.HasSuffix(lower, ".patch") ||
		strings.HasSuffix(lower, ".txt") {
		return true
	}
	if info, err := os.Stat(s); err == nil && info.Mode().IsRegular() {
		return true
	}
	return false
}

// requireStringArg returns the string at args[key]. If the argument is missing
// or null it returns fallback. If it is present but of the wrong type, it
// returns an error rather than silently falling back.
func requireStringArg(args map[string]any, key, fallback string) (string, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return fallback, nil
	}
	v, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", key)
	}
	if strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	return v, nil
}

func stringSliceArg(args map[string]any, key string) ([]string, error) {
	raw, present := args[key]
	if !present {
		return nil, fmt.Errorf("missing required argument %q", key)
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("argument %q must be an array of strings", key)
	}
	out := make([]string, 0, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("argument %q[%d] must be a string", key, i)
		}
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// runAgy runs agy read-only (no extra CLI args). See runAgyWithArgs.
func (c *config) runAgy(ctx context.Context, prompt, timeout string) (string, error) {
	return c.runAgyWithArgs(ctx, prompt, timeout, nil)
}

// runAgyWithArgs generates a one-shot PowerShell script, runs it inside a fresh
// console (so agy gets real console handles), and reads the screen-buffer text
// the script dumped to an output file. See package doc for why we do it this way
// instead of reading agy's stdout directly.
//
// extraArgs are appended verbatim to the agy command line (after `-p <prompt>
// --print-timeout <t>`); use them to grant write access via
// --dangerously-skip-permissions and --add-dir for tools that edit files.
func (c *config) runAgyWithArgs(ctx context.Context, prompt, timeout string, extraArgs []string) (string, error) {
	jobID := uuid.NewString()
	promptPath := filepath.Join(c.tmpDir, "agy-mcp-"+jobID+".prompt.txt")
	outPath := filepath.Join(c.tmpDir, "agy-mcp-"+jobID+".out.txt")
	scriptPath := filepath.Join(c.tmpDir, "agy-mcp-"+jobID+".ps1")
	vbsPath := filepath.Join(c.tmpDir, "agy-mcp-"+jobID+".vbs")

	if err := os.WriteFile(promptPath, []byte(prompt), 0o644); err != nil {
		return "", fmt.Errorf("write prompt file: %w", err)
	}
	defer func() {
		if err := os.Remove(promptPath); err != nil && !os.IsNotExist(err) {
			c.logger.Printf("cleanup prompt: %v", err)
		}
	}()
	defer func() {
		if err := os.Remove(outPath); err != nil && !os.IsNotExist(err) {
			c.logger.Printf("cleanup out: %v", err)
		}
	}()
	defer func() {
		if err := os.Remove(scriptPath); err != nil && !os.IsNotExist(err) {
			c.logger.Printf("cleanup script: %v", err)
		}
	}()
	defer func() {
		if err := os.Remove(vbsPath); err != nil && !os.IsNotExist(err) {
			c.logger.Printf("cleanup vbs: %v", err)
		}
	}()

	script := buildInnerScript(c.agyExe, promptPath, outPath, timeout, extraArgs)
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		return "", fmt.Errorf("write inner script: %w", err)
	}

	if err := os.WriteFile(vbsPath, []byte(buildVbsLauncher(c.pwshPath, scriptPath)), 0o644); err != nil {
		return "", fmt.Errorf("write vbs launcher: %w", err)
	}

	// Hard upper bound on the whole subprocess tree. agy's own --print-timeout
	// governs the request itself; this guards against a hung console window.
	//
	// CAVEAT: cancelling runCtx kills only the wscript.exe we launched here.
	// WScript.Shell.Run has already spun off a detached, hidden console hosting
	// pwsh + agy.exe — those survive until agy's own --print-timeout fires. The
	// hard kill recovers the MCP's slot; it does not promptly free the agy
	// worker.
	runCtx, cancel := context.WithTimeout(ctx, hardKillBudget)
	defer cancel()

	// We launch through a one-line VBScript (`WScript.Shell.Run cmd, 0, True`)
	// run by wscript.exe rather than `cmd /c start`. wscript is a GUI-subsystem
	// process with no console of its own, so the pwsh it spawns gets a brand-new
	// console — giving agy real, non-redirected console handles — and window
	// style 0 makes that console hidden, so no window flashes on screen. The
	// `True` argument makes Run wait for pwsh to exit, and Go waits on wscript's
	// process handle, so cmd.Run() still blocks until the whole job finishes.
	//
	// `//B` (batch mode) suppresses the modal "Windows Script Host" error dialog
	// that wscript would otherwise pop on a VBScript runtime error — without it a
	// failure would hang invisibly until hardKillBudget instead of returning.
	cmd := exec.CommandContext(runCtx, "wscript.exe", "//B", vbsPath)
	cmd.Dir = c.tmpDir

	stdout := &strings.Builder{}
	stderr := &strings.Builder{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	started := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(started)

	if ctxErr := runCtx.Err(); ctxErr != nil {
		return "", fmt.Errorf("agy invocation aborted (%v) after %s; the detached console may still be running",
			ctxErr, elapsed.Round(time.Millisecond))
	}

	data, readErr := os.ReadFile(outPath)
	if readErr == nil && len(data) > 0 {
		response := strings.TrimRight(string(data), " \r\n\t")
		if runErr != nil {
			c.logger.Printf("runAgy: pwsh exited %v but produced output (elapsed=%s)", runErr, elapsed)
		}
		return response, nil
	}

	diag := strings.TrimSpace(stdout.String())
	if e := strings.TrimSpace(stderr.String()); e != "" {
		if diag != "" {
			diag += "\n---stderr---\n" + e
		} else {
			diag = e
		}
	}
	if runErr != nil {
		return "", fmt.Errorf("agy console run failed after %s: %v; diag: %s",
			elapsed.Round(time.Millisecond), runErr, diag)
	}
	return "", fmt.Errorf("agy console run produced no output after %s; diag: %s",
		elapsed.Round(time.Millisecond), diag)
}

// buildInnerScript returns the PowerShell text to run inside the fresh console.
// It resizes the screen buffer to a wide+tall area, clears it, invokes agy,
// then dumps the rendered buffer text (rows 0..cursorY) to outPath as UTF-8.
//
// When reading cells back, trailing cells are skipped: a double-width (CJK)
// glyph occupies two console cells — a Leading and a Trailing cell — and both
// report the same .Character. Appending both would duplicate every wide
// character (e.g. each 漢字 appearing twice), so only non-Trailing cells are
// emitted.
//
// All literal paths are inlined via psSingleQuote to keep escaping consistent
// with how PowerShell parses single-quoted strings.
func buildInnerScript(agyExe, promptPath, outPath, timeout string, extraArgs []string) string {
	agyCmd := fmt.Sprintf(`& %s -p $promptText --print-timeout %s`,
		psSingleQuote(agyExe), psSingleQuote(timeout))
	for _, a := range extraArgs {
		agyCmd += " " + psSingleQuote(a)
	}
	return strings.Join([]string{
		`$ErrorActionPreference = 'Continue'`,
		`$rawUI = $Host.UI.RawUI`,
		`try {`,
		fmt.Sprintf(`    $newSize = New-Object Management.Automation.Host.Size %d, %d`, bufferCols, bufferRows),
		`    $rawUI.BufferSize = $newSize`,
		`} catch {}`,
		`Clear-Host`,
		``,
		fmt.Sprintf(`$promptText = [System.IO.File]::ReadAllText(%s, [System.Text.Encoding]::UTF8)`,
			psSingleQuote(promptPath)),
		``,
		agyCmd,
		``,
		`$endPos = $rawUI.CursorPosition`,
		`$width = $rawUI.BufferSize.Width`,
		`$rect = New-Object Management.Automation.Host.Rectangle 0, 0, ($width - 1), $endPos.Y`,
		`$cells = $rawUI.GetBufferContents($rect)`,
		``,
		`$sb = New-Object System.Text.StringBuilder`,
		`$rows = $cells.GetLength(0)`,
		`$cols = $cells.GetLength(1)`,
		`for ($y = 0; $y -lt $rows; $y++) {`,
		`    $line = New-Object System.Text.StringBuilder`,
		`    for ($x = 0; $x -lt $cols; $x++) {`,
		`        $cell = $cells[$y, $x]`,
		`        if ($cell.BufferCellType -eq [System.Management.Automation.Host.BufferCellType]::Trailing) { continue }`,
		`        [void]$line.Append($cell.Character)`,
		`    }`,
		`    [void]$sb.AppendLine($line.ToString().TrimEnd())`,
		`}`,
		`$text = $sb.ToString().TrimEnd()`,
		``,
		fmt.Sprintf(`[System.IO.File]::WriteAllText(%s, $text, [System.Text.UTF8Encoding]::new($false))`,
			psSingleQuote(outPath)),
		``,
	}, "\r\n")
}

// psSingleQuote escapes a string for inclusion inside a PowerShell
// single-quoted literal: 'foo'. The only character requiring escaping inside
// such a literal is the single quote itself, which is doubled (''').
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// buildVbsLauncher returns a one-line VBScript that launches pwsh hidden via
// WScript.Shell.Run(cmd, 0, True): window style 0 hides the new console, and
// True makes Run block until pwsh exits. Because wscript.exe owns no console,
// pwsh receives a fresh (hidden) console, so agy still sees real, non-redirected
// console handles.
//
// The pwsh command line is assembled with normal double quotes, then every
// double quote is doubled to escape it inside the VBScript string literal.
func buildVbsLauncher(pwsh, scriptPath string) string {
	winCmd := `"` + pwsh + `" -NoProfile -ExecutionPolicy Bypass -File "` + scriptPath + `"`
	literal := `"` + strings.ReplaceAll(winCmd, `"`, `""`) + `"`
	return strings.Join([]string{
		`Set sh = CreateObject("WScript.Shell")`,
		`sh.Run ` + literal + `, 0, True`,
		``,
	}, "\r\n")
}

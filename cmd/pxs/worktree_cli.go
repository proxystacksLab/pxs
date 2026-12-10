package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// prepareCLIWorktree creates or reuses an isolated git worktree under
// <repoRoot>/.pxs/worktrees/<slug> on branch pxs/<slug>.
func prepareCLIWorktree(baseWorkDir, requestedName string) (worktreePath string, branchName string, err error) {
	wtPath, branch, _, err := prepareCLIWorktreeStatus(baseWorkDir, requestedName)
	return wtPath, branch, err
}

func prepareCLIWorktreeStatus(baseWorkDir, requestedName string) (worktreePath string, branchName string, created bool, err error) {
	dir := strings.TrimSpace(baseWorkDir)
	if dir == "" {
		wd, gerr := os.Getwd()
		if gerr != nil {
			return "", "", false, fmt.Errorf("cannot determine current directory for worktree: %w", gerr)
		}
		dir = wd
	}

	ctx := context.Background()
	topOut, err := runWorktreeGit(ctx, "-C", dir, "rev-parse", "--show-toplevel")
	if err != nil {
		msg := strings.TrimSpace(topOut)
		if msg != "" {
			return "", "", false, fmt.Errorf("cannot prepare git worktree: %q is not inside a git repository (%s)", dir, msg)
		}
		return "", "", false, fmt.Errorf("cannot prepare git worktree: %q is not inside a git repository: %w", dir, err)
	}
	repoRoot := filepath.Clean(filepath.FromSlash(strings.TrimSpace(topOut)))
	if repoRoot == "" || repoRoot == "." {
		return "", "", false, fmt.Errorf("cannot prepare git worktree: empty repository root for %q", dir)
	}

	slug, err := sanitizeWorktreeSlug(requestedName)
	if err != nil {
		return "", "", false, err
	}

	worktreePath = filepath.Join(repoRoot, ".pxs", "worktrees", slug)
	branchName = "pxs/" + slug

	if _, statErr := os.Stat(filepath.Join(worktreePath, ".git")); statErr == nil {
		return worktreePath, branchName, false, nil
	}

	if mkErr := os.MkdirAll(filepath.Dir(worktreePath), 0o755); mkErr != nil {
		return "", "", false, fmt.Errorf("cannot create worktrees directory: %w", mkErr)
	}

	firstOut, firstErr := runWorktreeGit(ctx, "-C", repoRoot, "worktree", "add", "-b", branchName, worktreePath, "HEAD")
	if firstErr == nil {
		return worktreePath, branchName, true, nil
	}

	// Best-effort prune in case a stale worktree entry previously owned branchName.
	_, _ = runWorktreeGit(ctx, "-C", repoRoot, "worktree", "prune")

	secondOut, secondErr := runWorktreeGit(ctx, "-C", repoRoot, "worktree", "add", worktreePath, branchName)
	if secondErr == nil {
		return worktreePath, branchName, true, nil
	}

	detail := strings.TrimSpace(firstOut)
	if secondDetail := strings.TrimSpace(secondOut); secondDetail != "" && secondDetail != detail {
		if detail != "" {
			detail = detail + "; fallback: " + secondDetail
		} else {
			detail = secondDetail
		}
	}
	if detail != "" {
		return "", "", false, fmt.Errorf("git worktree add failed for %q (%s): %s", worktreePath, branchName, detail)
	}
	return "", "", false, fmt.Errorf("git worktree add failed for %q (%s): %w", worktreePath, branchName, firstErr)
}

func sanitizeWorktreeSlug(requestedName string) (string, error) {
	if strings.Contains(requestedName, "..") || strings.Contains(requestedName, "/") || strings.Contains(requestedName, `\`) {
		return "", fmt.Errorf("invalid worktree name %q: must not contain '..', '/', or '\\'", requestedName)
	}

	trimmed := strings.TrimSpace(requestedName)
	if trimmed == "" {
		var rnd [3]byte
		_, _ = rand.Read(rnd[:])
		return fmt.Sprintf("wt-%d-%s", time.Now().Unix(), hex.EncodeToString(rnd[:])), nil
	}
	if trimmed == "." {
		return "", fmt.Errorf("invalid worktree name %q", requestedName)
	}

	var b strings.Builder
	prevHyphen := false
	for _, r := range trimmed {
		switch {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if !prevHyphen && b.Len() > 0 {
				b.WriteByte('-')
				prevHyphen = true
			}
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.':
			b.WriteRune(r)
			prevHyphen = false
		case r == '-':
			b.WriteByte('-')
			prevHyphen = true
		default:
			return "", fmt.Errorf("invalid worktree name %q: unsupported character %q", requestedName, r)
		}
	}

	slug := strings.Trim(b.String(), "-")
	if slug == "" || slug == "." || strings.HasSuffix(slug, ".") || strings.HasSuffix(slug, ".lock") {
		return "", fmt.Errorf("invalid worktree name %q", requestedName)
	}
	return slug, nil
}

func runWorktreeGit(ctx context.Context, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

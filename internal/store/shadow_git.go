package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// ShadowGit maintains an isolated off-repo bare Git object store under ~/.pxs/snapshots/<hash>
// (inspired by OpenCode's Snapshot service) so every turn can capture, diff, and restore
// workspace files with zero pollution of the user's real .git index or commit log.
type ShadowGit struct {
	mu      sync.Mutex
	workDir string
	gitDir  string
	enabled bool
}

func NewShadowGit(dataDir, workDir string) *ShadowGit {
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return &ShadowGit{enabled: false}
	}
	if _, err := exec.LookPath("git"); err != nil {
		return &ShadowGit{enabled: false}
	}
	h := sha256.Sum256([]byte(absWork))
	gitDir := filepath.Join(dataDir, "snapshots", hex.EncodeToString(h[:8]))
	return &ShadowGit{
		workDir: absWork,
		gitDir:  gitDir,
		enabled: true,
	}
}

func (sg *ShadowGit) ensureInit(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(sg.gitDir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(sg.gitDir, 0o700); err != nil {
		return err
	}
	initArgs := append(shadowGitConfigArgs(), "--git-dir="+sg.gitDir, "init", "--quiet")
	cmd := exec.CommandContext(ctx, "git", initArgs...)
	cmd.Dir = sg.gitDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("shadow git init: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Capture records the current working tree as an immutable Git tree SHA.
// Safe to run concurrently in a background goroutine while the LLM HTTP request starts.
func (sg *ShadowGit) Capture(ctx context.Context) (string, error) {
	if sg == nil || !sg.enabled {
		return "", nil
	}
	sg.mu.Lock()
	defer sg.mu.Unlock()

	if err := sg.ensureInit(ctx); err != nil {
		return "", err
	}
	if _, err := sg.git(ctx, "add", "--all", "--ignore-errors", "."); err != nil {
		return "", err
	}
	out, err := sg.git(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// Diff returns a unified diff between two captured tree SHAs (or fromTree -> current working tree if toTree == "").
func (sg *ShadowGit) Diff(ctx context.Context, fromTree, toTree string) (string, error) {
	if sg == nil || !sg.enabled || fromTree == "" {
		return "", nil
	}
	if toTree == "" {
		var err error
		toTree, err = sg.Capture(ctx)
		if err != nil || toTree == "" {
			return "", err
		}
	}
	sg.mu.Lock()
	defer sg.mu.Unlock()
	return sg.git(ctx, "diff-tree", "-p", "--no-color", fromTree, toTree)
}

// Restore rolls the workspace files back to the exact state of treeHash,
// including removing newly created files that did not exist in treeHash.
func (sg *ShadowGit) Restore(ctx context.Context, treeHash string) error {
	if sg == nil || !sg.enabled || treeHash == "" {
		return fmt.Errorf("snapshot unavailable")
	}
	sg.mu.Lock()
	defer sg.mu.Unlock()

	if _, err := sg.git(ctx, "add", "--all", "--ignore-errors", "."); err == nil {
		if curTree, curErr := sg.git(ctx, "write-tree"); curErr == nil {
			curTree = strings.TrimSpace(curTree)
			if curTree != "" && curTree != treeHash {
				if addedOut, diffErr := sg.git(ctx, "diff-tree", "-r", "-z", "--name-only", "--diff-filter=A", treeHash, curTree); diffErr == nil {
					workPrefix := sg.workDir + string(filepath.Separator)
					for _, rel := range strings.Split(addedOut, "\x00") {
						if rel == "" {
							continue
						}
						abs := filepath.Clean(filepath.Join(sg.workDir, filepath.FromSlash(rel)))
						if !strings.HasPrefix(abs, workPrefix) {
							continue
						}
						if err := os.Remove(abs); err == nil {
							for dir := filepath.Dir(abs); len(dir) > len(sg.workDir) && strings.HasPrefix(dir, workPrefix); dir = filepath.Dir(dir) {
								if os.Remove(dir) != nil {
									break
								}
							}
						}
					}
				}
			}
		}
	}

	if _, err := sg.git(ctx, "read-tree", treeHash); err != nil {
		return err
	}
	_, err := sg.git(ctx, "checkout-index", "-a", "-f")
	return err
}

func shadowGitConfigArgs() []string {
	args := []string{
		"-c", "core.autocrlf=false",
		"-c", "core.eol=lf",
		"-c", "core.safecrlf=false",
	}
	if runtime.GOOS == "windows" {
		args = append(args, "-c", "core.filemode=false")
	}
	return args
}

func (sg *ShadowGit) git(ctx context.Context, args ...string) (string, error) {
	fullArgs := make([]string, 0, len(args)+10)
	fullArgs = append(fullArgs, shadowGitConfigArgs()...)
	fullArgs = append(fullArgs, "--git-dir="+sg.gitDir, "--work-tree="+sg.workDir)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = sg.workDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("shadow git %v: %w (%s)", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

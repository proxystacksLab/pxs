package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type acpClientFS struct {
	server          *Server
	sessionID       string
	readEnabled     bool
	writeEnabled    bool
	terminalEnabled bool
}

func (f *acpClientFS) ReadTextFile(ctx context.Context, path string) (string, error) {
	if !f.readEnabled {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	raw, err := f.server.callClient(ctx, "fs/read_text_file", map[string]any{
		"sessionId": f.sessionID,
		"path":      path,
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("invalid fs/read_text_file response: %w", err)
	}
	return resp.Content, nil
}

func (f *acpClientFS) WriteTextFile(ctx context.Context, path, content string) error {
	if !f.writeEnabled {
		return acpAtomicWrite(path, []byte(content))
	}
	_, err := f.server.callClient(ctx, "fs/write_text_file", map[string]any{
		"sessionId": f.sessionID,
		"path":      path,
		"content":   content,
	})
	return err
}

// acpClientFSWithoutTerminal deliberately narrows acpClientFS to filesystem
// operations. Because Go interface satisfaction is structural, wrapping the
// value is what prevents Bash from treating fs-only clients as terminal-capable.
type acpClientFSWithoutTerminal struct {
	delegate *acpClientFS
}

func (f *acpClientFSWithoutTerminal) ReadTextFile(ctx context.Context, path string) (string, error) {
	return f.delegate.ReadTextFile(ctx, path)
}

func (f *acpClientFSWithoutTerminal) WriteTextFile(ctx context.Context, path, content string) error {
	return f.delegate.WriteTextFile(ctx, path, content)
}

func acpAtomicWrite(absPath string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(absPath); err == nil {
		mode = info.Mode().Perm()
	}
	tmp := fmt.Sprintf("%s.pxs-acp-tmp.%d", absPath, os.Getpid())
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, absPath)
}

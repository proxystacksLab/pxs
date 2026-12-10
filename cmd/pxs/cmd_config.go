package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	configpkg "github.com/proxystacksLab/pxs/internal/config"
)

func runConfig(cfg *configpkg.Config, args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		printConfigUsage()
		if len(args) == 0 {
			return 1
		}
		return 0
	}

	action := strings.ToLower(strings.TrimSpace(args[0]))
	scope, positional, err := parseConfigScope(args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	path, perm, err := settingsPathForScope(cfg, scope)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}

	switch action {
	case "list":
		if len(positional) != 0 {
			fmt.Fprintln(os.Stderr, "Error: config list does not accept a key")
			return 1
		}
		doc, err := readSettingsDocument(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		flat := make(map[string]any)
		flattenSettings("", doc, flat)
		if len(flat) == 0 {
			fmt.Println("(no settings)")
			return 0
		}
		keys := make([]string, 0, len(flat))
		for key := range flat {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Printf("%s=%s\n", key, formatSettingsValue(flat[key]))
		}
		return 0

	case "get":
		if len(positional) != 1 {
			fmt.Fprintln(os.Stderr, "Error: usage: pxs config get <key> [--scope user|project]")
			return 1
		}
		if err := validateDottedSettingsKey(positional[0]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		doc, err := readSettingsDocument(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		value, ok := getDottedSettingsValue(doc, positional[0])
		if !ok {
			fmt.Fprintf(os.Stderr, "Error: setting %q not found in %s scope\n", positional[0], scope)
			return 1
		}
		fmt.Println(formatSettingsValue(value))
		return 0

	case "set":
		if len(positional) != 2 {
			fmt.Fprintln(os.Stderr, "Error: usage: pxs config set <key> <value> [--scope user|project]")
			return 1
		}
		if err := validateDottedSettingsKey(positional[0]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		doc, err := readSettingsDocument(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		setDottedSettingsValue(doc, positional[0], parseSettingsValue(positional[1]))
		if err := writeSettingsDocument(path, doc, perm); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing %s: %v\n", path, err)
			return 1
		}
		fmt.Printf("Set %s in %s settings\n", positional[0], scope)
		return 0

	case "unset":
		if len(positional) != 1 {
			fmt.Fprintln(os.Stderr, "Error: usage: pxs config unset <key> [--scope user|project]")
			return 1
		}
		if err := validateDottedSettingsKey(positional[0]); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		doc, err := readSettingsDocument(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		if !unsetDottedSettingsValue(doc, positional[0]) {
			fmt.Fprintf(os.Stderr, "Error: setting %q not found in %s scope\n", positional[0], scope)
			return 1
		}
		if err := writeSettingsDocument(path, doc, perm); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing %s: %v\n", path, err)
			return 1
		}
		fmt.Printf("Unset %s in %s settings\n", positional[0], scope)
		return 0
	}

	fmt.Fprintf(os.Stderr, "Error: unknown config action %q (available: list, get, set, unset)\n", action)
	return 1
}

func printConfigUsage() {
	fmt.Println(`Usage:
  pxs config list [--scope user|project]
  pxs config get <key> [--scope user|project]
  pxs config set <key> <value> [--scope user|project]
  pxs config unset <key> [--scope user|project]

Keys may be dotted, for example: model, outputStyle, permissions.defaultMode, env.FOO.
Values that are valid JSON are stored as JSON; other values are stored as strings.`)
}

func parseConfigScope(args []string) (scope string, positional []string, err error) {
	scope = "user"
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--scope":
			if i+1 >= len(args) {
				return "", nil, errors.New("--scope requires user or project")
			}
			scope = strings.ToLower(strings.TrimSpace(args[i+1]))
			i++
		case strings.HasPrefix(a, "--scope="):
			scope = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--scope=")))
		default:
			// Values may themselves start with a dash (for example negative JSON
			// numbers), so non-scope tokens are positional and arity validation in
			// the action handler rejects extras.
			positional = append(positional, a)
		}
	}
	if scope != "user" && scope != "project" {
		return "", nil, fmt.Errorf("unknown --scope %q (available: user, project)", scope)
	}
	return scope, positional, nil
}

func settingsPathForScope(cfg *configpkg.Config, scope string) (string, os.FileMode, error) {
	if scope == "user" {
		dataDir := ""
		if cfg != nil {
			dataDir = cfg.DataDir
		}
		if dataDir == "" {
			var err error
			dataDir, err = configpkg.HomeDataDir()
			if err != nil {
				return "", 0, err
			}
		}
		return filepath.Join(dataDir, "settings.json"), 0o600, nil
	}
	if cfg == nil || strings.TrimSpace(cfg.WorkDir) == "" {
		return "", 0, errors.New("project scope requires a working directory")
	}
	abs, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		abs = cfg.WorkDir
	}
	return filepath.Join(abs, configpkg.AppDirName, "settings.json"), 0o644, nil
}

func readSettingsDocument(path string) (map[string]any, error) {
	doc := make(map[string]any)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return doc, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("settings file %s contains multiple JSON values", path)
		}
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("settings file %s must contain a JSON object", path)
	}
	return obj, nil
}

func writeSettingsDocument(path string, doc map[string]any, perm os.FileMode) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pxs-settings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, perm)
	return renameReplacingTarget(tmpName, path)
}

func renameReplacingTarget(src, target string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(src, target)
	}
	if _, err := os.Stat(target); err != nil {
		return os.Rename(src, target)
	}
	backup := fmt.Sprintf("%s.pxs-backup.%d.%d", target, os.Getpid(), time.Now().UnixNano())
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	if err := os.Rename(src, target); err != nil {
		_ = os.Rename(backup, target)
		return err
	}
	_ = os.Remove(backup)
	return nil
}

func validateDottedSettingsKey(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("setting key cannot be empty")
	}
	for _, part := range strings.Split(key, ".") {
		if strings.TrimSpace(part) == "" {
			return fmt.Errorf("invalid dotted setting key %q", key)
		}
	}
	return nil
}

func parseSettingsValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var decoded any
		if err := dec.Decode(&decoded); err == nil {
			return decoded
		}
	}
	return raw
}

func getDottedSettingsValue(doc map[string]any, key string) (any, bool) {
	parts := strings.Split(key, ".")
	var cur any = doc
	for _, part := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func setDottedSettingsValue(doc map[string]any, key string, value any) {
	parts := strings.Split(key, ".")
	cur := doc
	for _, part := range parts[:len(parts)-1] {
		next, ok := cur[part].(map[string]any)
		if !ok {
			next = make(map[string]any)
			cur[part] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = value
}

func unsetDottedSettingsValue(doc map[string]any, key string) bool {
	parts := strings.Split(key, ".")
	var unset func(obj map[string]any, idx int) bool
	unset = func(obj map[string]any, idx int) bool {
		part := parts[idx]
		if idx == len(parts)-1 {
			if _, ok := obj[part]; !ok {
				return false
			}
			delete(obj, part)
			return true
		}
		next, ok := obj[part].(map[string]any)
		if !ok {
			return false
		}
		if !unset(next, idx+1) {
			return false
		}
		if len(next) == 0 {
			delete(obj, part)
		}
		return true
	}
	return unset(doc, 0)
}

func flattenSettings(prefix string, value any, out map[string]any) {
	obj, ok := value.(map[string]any)
	if !ok || len(obj) == 0 {
		if prefix != "" {
			out[prefix] = value
		}
		return
	}
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		childPrefix := key
		if prefix != "" {
			childPrefix = prefix + "." + key
		}
		flattenSettings(childPrefix, obj[key], out)
	}
}

func formatSettingsValue(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

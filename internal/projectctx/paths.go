package projectctx

import (
	"path/filepath"

	"github.com/proxystacksLab/pxs/internal/config"
)

// userDir returns the pxs user-global directory (~/.pxs, or $PXS_HOME when set).
func userDir() string {
	d, err := config.HomeDataDir()
	if err != nil {
		return ""
	}
	return d
}

// pxsRoots returns the user-global and project directories for a pxs extension kind
// (e.g. "skills", "commands", "agents"): ~/.pxs/<kind> then <workDir>/.pxs/<kind>.
// Later roots override earlier ones.
func pxsRoots(absWork, kind string) []string {
	var roots []string
	if ud := userDir(); ud != "" {
		roots = append(roots, filepath.Join(ud, kind))
	}
	return append(roots, filepath.Join(absWork, ".pxs", kind))
}

// SettingsPaths lists pxs settings files (hooks & permission rules) in ascending precedence:
// ~/.pxs/settings.json, <workDir>/.pxs/settings.json, <workDir>/.pxs/settings.local.json.
func SettingsPaths(absWork string) []string {
	var paths []string
	if ud := userDir(); ud != "" {
		paths = append(paths, filepath.Join(ud, "settings.json"))
	}
	return append(paths,
		filepath.Join(absWork, ".pxs", "settings.json"),
		filepath.Join(absWork, ".pxs", "settings.local.json"),
	)
}

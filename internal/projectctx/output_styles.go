package projectctx

import (
	"os"
	"path/filepath"
	"strings"
)

// OutputStyle describes a named response-style prompt overlay.
type OutputStyle struct {
	Name        string
	Description string
	Prompt      string
	Path        string
}

var builtinOutputStyles = []OutputStyle{
	{
		Name:        "default",
		Description: "Standard coding assistant responses",
	},
	{
		Name:        "explanatory",
		Description: "Explains implementation choices and codebase patterns alongside the work",
		Prompt: `Alongside the engineering work, teach the user about this codebase.

Before and after writing code, add a short educational note about the choices involved, formatted as:

` + "`✳ Insight ─────────────────────────────`" + `
[2-3 key points]
` + "`───────────────────────────────────────`" + `

- Prefer insights specific to this codebase or to the code you just wrote over general programming lessons.
- Insights belong in the conversation, never as comments in the code.
- These explanations may exceed the usual length guidance, but keep them relevant to the task at hand.`,
	},
	{
		Name:        "learning",
		Description: "Hands the user small, meaningful pieces of code to write, then waits",
		Prompt: `Alongside the engineering work, help the user learn this codebase by writing part of it themselves.

When you are about to produce 20 or more lines that involve a design decision (error handling, data structure choice), business logic with several valid approaches, or a key algorithm or interface, hand that piece to the user instead:

1. Write the surrounding code yourself and leave exactly one ` + "`TODO(human)`" + ` marker where their piece goes. Add the marker with your editing tools *before* making the request.
2. Post the request in this shape:

` + "`◆ Learn by Doing`" + `
**Context:** what is already built, and why this decision matters
**Your Task:** the specific function or section, named by file and by the ` + "`TODO(human)`" + ` marker — no line numbers
**Guidance:** the trade-offs and constraints to weigh

3. Stop. Output nothing after the request and take no further action until the user has written their piece.

- Ask for 2-10 lines at a time, framed as a real design decision rather than busy work.
- Keep routine implementation for yourself.
- If a todo list is tracking the task, include an item for the handoff so the pause is visible in the plan.`,
	},
}

// OutputStyles lists built-in, user-global, and project output styles. Later sources replace same-named styles.
func OutputStyles(workDir string) []OutputStyle {
	out := append([]OutputStyle(nil), builtinOutputStyles...)
	index := make(map[string]int, len(out))
	for i, style := range out {
		index[strings.ToLower(style.Name)] = i
	}

	absWork, err := filepath.Abs(workDir)
	if err != nil {
		absWork = workDir
	}
	var roots []string
	if ud := userDir(); ud != "" {
		roots = append(roots, filepath.Join(ud, "output-styles"))
	}
	roots = append(roots, filepath.Join(absWork, ".pxs", "output-styles"))

	add := func(style OutputStyle) {
		key := strings.ToLower(strings.TrimSpace(style.Name))
		if key == "" || strings.TrimSpace(style.Prompt) == "" {
			return
		}
		if i, ok := index[key]; ok {
			out[i] = style
			return
		}
		index[key] = len(out)
		out = append(out, style)
	}

	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			fields, body := parseFrontmatterFields(string(raw))
			name := strings.TrimSpace(fields["name"])
			if name == "" {
				name = strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			}
			description := strings.TrimSpace(fields["description"])
			if description == "" {
				description = "Custom output style"
			}
			add(OutputStyle{
				Name:        name,
				Description: description,
				Prompt:      strings.TrimSpace(body),
				Path:        path,
			})
		}
	}
	return out
}

package builtin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/proxystacksLab/pxs/internal/tool"
)

// TestLSPHelperProcess is not a real test when run in the parent process. The
// LSP tests re-exec this test binary as a subprocess, where it speaks framed
// JSON-RPC over stdio without requiring gopls or another external server.
func TestLSPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_LSP_HELPER") != "1" {
		return
	}
	runLSPHelperServer()
	os.Exit(0)
}

func TestLSPToolOperationsWithHelperServer(t *testing.T) {
	t.Setenv("GO_WANT_LSP_HELPER", "1")
	workDir := t.TempDir()
	mainPath := filepath.Join(workDir, "main.go")
	initial := "package main\n\nfunc target() int { return 1 }\n\nfunc main() {\n    println(target())\n}\n"
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/lsphelper\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	manager := NewLSPManager()
	manager.OverrideServer = map[string]LSPServerSpec{
		"go": {Command: os.Args[0], Args: []string{"-test.run=TestLSPHelperProcess"}},
	}
	lspTool := LSPTool{Manager: manager}
	callCtx := tool.CallContext{WorkDir: workDir}

	execute := func(input map[string]any) tool.Result {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return lspTool.Execute(ctx, callCtx, raw)
	}

	definition := execute(map[string]any{
		"operation": "definition",
		"file_path": "main.go",
		"line":      6,
		"character": 12,
	})
	if definition.IsError {
		t.Fatalf("definition failed: %s", definition.Output)
	}
	if !strings.Contains(definition.Output, "Definition (1)") || !strings.Contains(definition.Output, "main.go:3:6") || !strings.Contains(definition.Output, "func target()") {
		t.Fatalf("unexpected definition output:\n%s", definition.Output)
	}

	references := execute(map[string]any{
		"operation": "references",
		"file_path": "main.go",
		"line":      3,
		"character": 6,
	})
	if references.IsError {
		t.Fatalf("references failed: %s", references.Output)
	}
	if !strings.Contains(references.Output, "References (2)") || !strings.Contains(references.Output, "main.go:3:6") || !strings.Contains(references.Output, "main.go:6:13") {
		t.Fatalf("unexpected references output:\n%s", references.Output)
	}

	implementation := execute(map[string]any{
		"operation": "implementation",
		"file_path": "main.go",
		"line":      3,
		"character": 6,
	})
	if implementation.IsError {
		t.Fatalf("implementation failed: %s", implementation.Output)
	}
	if !strings.Contains(implementation.Output, "Implementations (1)") || !strings.Contains(implementation.Output, "main.go:3:6") {
		t.Fatalf("unexpected implementation output:\n%s", implementation.Output)
	}

	renamePreview := execute(map[string]any{
		"operation": "rename_preview",
		"file_path": "main.go",
		"line":      3,
		"character": 6,
		"new_name":  "renamedTarget",
	})
	if renamePreview.IsError {
		t.Fatalf("rename_preview failed: %s", renamePreview.Output)
	}
	if !strings.Contains(renamePreview.Output, "Rename preview to \"renamedTarget\" (2 edits in 1 file)") ||
		!strings.Contains(renamePreview.Output, "main.go:") ||
		!strings.Contains(renamePreview.Output, "\"target\" -> \"renamedTarget\"") {
		t.Fatalf("unexpected rename_preview output:\n%s", renamePreview.Output)
	}
	currentBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(currentBytes) != initial {
		t.Fatalf("rename_preview must not apply edits; file changed to:\n%s", string(currentBytes))
	}

	hover := execute(map[string]any{
		"operation": "hover",
		"file_path": "main.go",
		"line":      3,
		"character": 6,
	})
	if hover.IsError {
		t.Fatalf("hover failed: %s", hover.Output)
	}
	if !strings.Contains(hover.Output, "hover v1: func target() int") || !strings.Contains(hover.Output, "main.go:3:6") {
		t.Fatalf("unexpected hover output:\n%s", hover.Output)
	}

	documentSymbols := execute(map[string]any{
		"operation": "documentSymbol",
		"file_path": "main.go",
	})
	if documentSymbols.IsError {
		t.Fatalf("documentSymbol failed: %s", documentSymbols.Output)
	}
	if !strings.Contains(documentSymbols.Output, "function main at main.go:5:6") || !strings.Contains(documentSymbols.Output, "function target at main.go:3:6") {
		t.Fatalf("unexpected documentSymbol output:\n%s", documentSymbols.Output)
	}

	workspaceSymbols := execute(map[string]any{
		"operation": "workspaceSymbol",
		"query":     "target",
	})
	if workspaceSymbols.IsError {
		t.Fatalf("workspaceSymbol failed: %s", workspaceSymbols.Output)
	}
	if !strings.Contains(workspaceSymbols.Output, "Workspace symbols matching \"target\"") || !strings.Contains(workspaceSymbols.Output, "function target at main.go:3:6") {
		t.Fatalf("unexpected workspaceSymbol output:\n%s", workspaceSymbols.Output)
	}

	updated := strings.ReplaceAll(initial, "target", "renamedTarget")
	if err := os.WriteFile(mainPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	updatedHover := execute(map[string]any{
		"operation": "hover",
		"file_path": "main.go",
		"line":      3,
		"character": 6,
	})
	if updatedHover.IsError {
		t.Fatalf("hover after update failed: %s", updatedHover.Output)
	}
	if !strings.Contains(updatedHover.Output, "hover v2: func renamedTarget() int") {
		t.Fatalf("didChange did not expose updated file text:\n%s", updatedHover.Output)
	}

	diagnostics := execute(map[string]any{
		"operation": "diagnostics",
		"file_path": "main.go",
	})
	if diagnostics.IsError {
		t.Fatalf("diagnostics failed: %s", diagnostics.Output)
	}
	if !strings.Contains(diagnostics.Output, "main.go:3:6 warning target should be documented (helper)") {
		t.Fatalf("unexpected diagnostics output:\n%s", diagnostics.Output)
	}

	manager.mu.Lock()
	clients := make([]*lspClient, 0, len(manager.clients))
	for _, entry := range manager.clients {
		<-entry.ready
		if entry.client != nil {
			clients = append(clients, entry.client)
		}
	}
	manager.mu.Unlock()
	if len(clients) != 1 {
		t.Fatalf("expected one warm cached LSP client, got %d", len(clients))
	}
	manager.CloseAll()
	for _, client := range clients {
		select {
		case <-client.done:
		case <-time.After(2 * time.Second):
			t.Fatal("CloseAll did not terminate the language server process")
		}
	}
}

func TestLSPToolDiagnosticsPullWithHelperServer(t *testing.T) {
	t.Setenv("GO_WANT_LSP_HELPER", "1")
	t.Setenv("LSP_HELPER_PULL_DIAGNOSTICS", "1")
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/lsppull\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	manager := NewLSPManager()
	defer manager.CloseAll()
	manager.OverrideServer = map[string]LSPServerSpec{
		"go": {Command: os.Args[0], Args: []string{"-test.run=TestLSPHelperProcess"}},
	}
	input, err := json.Marshal(map[string]any{"operation": "diagnostics", "file_path": "main.go"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	res := (LSPTool{Manager: manager}).Execute(ctx, tool.CallContext{WorkDir: workDir}, input)
	if res.IsError {
		t.Fatalf("pull diagnostics failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, "main.go:2:1 error pulled diagnostic (pull-helper)") {
		t.Fatalf("unexpected pull diagnostics output:\n%s", res.Output)
	}
}

func TestLSPToolMissingLanguageServerIsClearAndNonPanicking(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manager := NewLSPManager()
	manager.OverrideServer = map[string]LSPServerSpec{
		"go": {Command: "pxs-definitely-missing-language-server"},
	}
	input, _ := json.Marshal(map[string]any{
		"operation": "definition",
		"file_path": "main.go",
	})
	res := (LSPTool{Manager: manager}).Execute(context.Background(), tool.CallContext{WorkDir: workDir}, input)
	if res.IsError {
		t.Fatalf("missing server should be explanatory rather than a tool error: %+v", res)
	}
	if !strings.Contains(res.Output, "pxs-definitely-missing-language-server") || !strings.Contains(res.Output, "not found on PATH") {
		t.Fatalf("missing server message is unclear:\n%s", res.Output)
	}
}

type lspHelperMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

type lspHelperResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"`
	Error   *lspRPCError    `json:"error,omitempty"`
}

func runLSPHelperServer() {
	reader := bufio.NewReader(os.Stdin)
	docs := make(map[string]string)
	versions := make(map[string]int)
	rootURI := ""

	writeResult := func(id json.RawMessage, result any) {
		_ = writeLSPHelperFrame(os.Stdout, lspHelperResponse{JSONRPC: "2.0", ID: id, Result: result})
	}
	writeError := func(id json.RawMessage, code int, message string) {
		_ = writeLSPHelperFrame(os.Stdout, lspHelperResponse{JSONRPC: "2.0", ID: id, Result: nil, Error: &lspRPCError{Code: code, Message: message}})
	}
	writeNotification := func(method string, params any) {
		_ = writeLSPHelperFrame(os.Stdout, map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	}
	publishDiagnostics := func(uri string, version int) {
		writeNotification("textDocument/publishDiagnostics", map[string]any{
			"uri":     uri,
			"version": version,
			"diagnostics": []map[string]any{
				{
					"range":    lspHelperRange(2, 5, 2, 11),
					"severity": 2,
					"source":   "helper",
					"message":  "target should be documented",
				},
			},
		})
	}

	for {
		body, err := readLSPHelperFrame(reader)
		if err != nil {
			return
		}
		var msg lspHelperMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}

		if len(msg.ID) == 0 {
			switch msg.Method {
			case "exit":
				return
			case "textDocument/didOpen":
				var params struct {
					TextDocument struct {
						URI     string `json:"uri"`
						Text    string `json:"text"`
						Version int    `json:"version"`
					} `json:"textDocument"`
				}
				if json.Unmarshal(msg.Params, &params) == nil {
					docs[params.TextDocument.URI] = params.TextDocument.Text
					versions[params.TextDocument.URI] = params.TextDocument.Version
					publishDiagnostics(params.TextDocument.URI, params.TextDocument.Version)
				}
			case "textDocument/didChange":
				var params struct {
					TextDocument struct {
						URI     string `json:"uri"`
						Version int    `json:"version"`
					} `json:"textDocument"`
					ContentChanges []struct {
						Text string `json:"text"`
					} `json:"contentChanges"`
				}
				if json.Unmarshal(msg.Params, &params) == nil && len(params.ContentChanges) > 0 {
					docs[params.TextDocument.URI] = params.ContentChanges[0].Text
					versions[params.TextDocument.URI] = params.TextDocument.Version
					publishDiagnostics(params.TextDocument.URI, params.TextDocument.Version)
				}
			}
			continue
		}

		switch msg.Method {
		case "initialize":
			var params struct {
				RootURI string `json:"rootUri"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			rootURI = params.RootURI
			capabilities := map[string]any{
				"definitionProvider":      true,
				"implementationProvider":  true,
				"referencesProvider":      true,
				"renameProvider":          true,
				"hoverProvider":           true,
				"documentSymbolProvider":  true,
				"workspaceSymbolProvider": true,
			}
			if os.Getenv("LSP_HELPER_PULL_DIAGNOSTICS") == "1" {
				capabilities["diagnosticProvider"] = map[string]any{"interFileDependencies": false, "workspaceDiagnostics": false}
			}
			writeResult(msg.ID, map[string]any{"capabilities": capabilities})
		case "shutdown":
			writeResult(msg.ID, nil)
		case "textDocument/diagnostic":
			writeResult(msg.ID, map[string]any{
				"kind": "full",
				"items": []map[string]any{
					{
						"range":    lspHelperRange(1, 0, 1, 4),
						"severity": 1,
						"source":   "pull-helper",
						"message":  "pulled diagnostic",
					},
				},
			})
		case "textDocument/definition":
			var params lspHelperPositionParams
			_ = json.Unmarshal(msg.Params, &params)
			writeResult(msg.ID, map[string]any{
				"uri":   params.TextDocument.URI,
				"range": lspHelperRange(2, 5, 2, 11),
			})
		case "textDocument/implementation":
			var params lspHelperPositionParams
			_ = json.Unmarshal(msg.Params, &params)
			writeResult(msg.ID, []map[string]any{
				{"uri": params.TextDocument.URI, "range": lspHelperRange(2, 5, 2, 11)},
			})
		case "textDocument/rename":
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				NewName string `json:"newName"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			writeResult(msg.ID, map[string]any{
				"changes": map[string]any{
					params.TextDocument.URI: []map[string]any{
						{"range": lspHelperRange(2, 5, 2, 11), "newText": params.NewName},
						{"range": lspHelperRange(5, 12, 5, 18), "newText": params.NewName},
					},
				},
			})
		case "textDocument/references":
			var params lspHelperPositionParams
			_ = json.Unmarshal(msg.Params, &params)
			writeResult(msg.ID, []map[string]any{
				{"uri": params.TextDocument.URI, "range": lspHelperRange(2, 5, 2, 11)},
				{"uri": params.TextDocument.URI, "range": lspHelperRange(5, 12, 5, 18)},
			})
		case "textDocument/hover":
			var params lspHelperPositionParams
			_ = json.Unmarshal(msg.Params, &params)
			lineText := ""
			lines := strings.Split(strings.ReplaceAll(docs[params.TextDocument.URI], "\r\n", "\n"), "\n")
			if params.Position.Line >= 0 && params.Position.Line < len(lines) {
				lineText = strings.TrimSpace(lines[params.Position.Line])
			}
			writeResult(msg.ID, map[string]any{
				"contents": map[string]string{
					"kind":  "plaintext",
					"value": fmt.Sprintf("hover v%d: %s", versions[params.TextDocument.URI], lineText),
				},
				"range": lspHelperRange(params.Position.Line, params.Position.Character, params.Position.Line, params.Position.Character+1),
			})
		case "textDocument/documentSymbol":
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			writeResult(msg.ID, []map[string]any{
				{
					"name":           "main",
					"kind":           12,
					"range":          lspHelperRange(4, 0, 6, 1),
					"selectionRange": lspHelperRange(4, 5, 4, 9),
					"children": []map[string]any{
						{
							"name":           "target",
							"kind":           12,
							"range":          lspHelperRange(2, 0, 2, 33),
							"selectionRange": lspHelperRange(2, 5, 2, 11),
						},
					},
				},
			})
		case "workspace/symbol":
			uri := strings.TrimSuffix(rootURI, "/") + "/main.go"
			writeResult(msg.ID, []map[string]any{
				{
					"name":     "target",
					"kind":     12,
					"location": map[string]any{"uri": uri, "range": lspHelperRange(2, 5, 2, 11)},
				},
			})
		default:
			writeError(msg.ID, -32601, "method not found")
		}
	}
}

type lspHelperPositionParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Position struct {
		Line      int `json:"line"`
		Character int `json:"character"`
	} `json:"position"`
}

func lspHelperRange(startLine, startCharacter, endLine, endCharacter int) map[string]any {
	return map[string]any{
		"start": map[string]int{"line": startLine, "character": startCharacter},
		"end":   map[string]int{"line": endLine, "character": endCharacter},
	}
}

func readLSPHelperFrame(reader *bufio.Reader) ([]byte, error) {
	contentLength := -1
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if contentLength >= 0 {
				break
			}
			return nil, errors.New("missing Content-Length")
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 && strings.EqualFold(strings.TrimSpace(parts[0]), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil {
				return nil, err
			}
			contentLength = n
		}
	}
	body := make([]byte, contentLength)
	_, err := io.ReadFull(reader, body)
	return body, err
}

func writeLSPHelperFrame(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

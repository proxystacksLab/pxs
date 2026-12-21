package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"
)

type indexedDoc struct {
	name string
	desc string
	tf   map[string]float64
}

// ExtraIndex implements a zero-dependency weighted TF-IDF + CJK bigram search index
// for deferred MCP/plugin tools so the static prompt prefix never bloats with unused schemas.
type ExtraIndex struct {
	mu   sync.RWMutex
	reg  *Registry
	docs []indexedDoc
	df   map[string]int
}

func NewExtraIndex(reg *Registry) *ExtraIndex {
	return &ExtraIndex{
		reg: reg,
		df:  make(map[string]int),
	}
}

func (idx *ExtraIndex) Add(t Tool) {
	if t == nil {
		return
	}
	idx.reg.RegisterExtra(t)

	nameToks := tokenizeSearch(t.Name())
	descToks := tokenizeSearch(t.Description())

	tf := make(map[string]float64)
	for _, tk := range nameToks {
		tf[tk] += 3.0 // Boost tool name matches 3x over body description
	}
	for _, tk := range descToks {
		tf[tk] += 1.0
	}

	idx.mu.Lock()
	idx.removeLocked(t.Name())
	for tk := range tf {
		idx.df[tk]++
	}
	idx.docs = append(idx.docs, indexedDoc{
		name: t.Name(),
		desc: t.Description(),
		tf:   tf,
	})
	idx.mu.Unlock()
}

func (idx *ExtraIndex) Replace(t Tool) {
	idx.Add(t)
}

func (idx *ExtraIndex) Remove(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	idx.mu.Lock()
	idx.removeLocked(name)
	idx.mu.Unlock()

	idx.reg.mu.Lock()
	delete(idx.reg.byName, name)
	delete(idx.reg.activeExtra, name)
	idx.reg.mu.Unlock()
}

func (idx *ExtraIndex) removeLocked(name string) {
	kept := idx.docs[:0]
	for _, d := range idx.docs {
		if d.name != name {
			kept = append(kept, d)
			continue
		}
		for tk := range d.tf {
			idx.df[tk]--
			if idx.df[tk] <= 0 {
				delete(idx.df, tk)
			}
		}
	}
	idx.docs = kept
}

func (idx *ExtraIndex) Count() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.docs)
}

func (idx *ExtraIndex) search(query string, topK int) []indexedDoc {
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	if len(idx.docs) == 0 {
		return nil
	}
	if topK <= 0 {
		topK = 5
	}

	qToks := tokenizeSearch(query)
	type scored struct {
		doc   indexedDoc
		score float64
	}
	var hits []scored
	nDocs := float64(len(idx.docs))

	for _, d := range idx.docs {
		var s float64
		for _, qt := range qToks {
			if freq, ok := d.tf[qt]; ok {
				idf := math.Log(1.0 + (nDocs+1.0)/(float64(idx.df[qt])+1.0))
				s += (1.0 + math.Log(freq)) * idf
			}
		}
		if strings.Contains(strings.ToLower(d.name), strings.ToLower(strings.TrimSpace(query))) {
			s += 5.0
		}
		if s > 0 {
			hits = append(hits, scored{doc: d, score: s})
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].doc.name < hits[j].doc.name
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}

	out := make([]indexedDoc, len(hits))
	for i, h := range hits {
		out[i] = h.doc
	}
	return out
}

// Search returns matching deferred tools without mutating Registry.activeExtra so
// upstream prompt-cache breakpoints over the tool list stay byte-identical.
func (idx *ExtraIndex) Search(query string, topK int) []Tool {
	docs := idx.search(query, topK)
	if len(docs) == 0 {
		return nil
	}
	out := make([]Tool, 0, len(docs))
	for _, d := range docs {
		if t, ok := idx.reg.LookupExtra(d.name); ok {
			out = append(out, t)
		}
	}
	return out
}

func (idx *ExtraIndex) SearchAndActivate(query string, topK int) []indexedDoc {
	out := idx.search(query, topK)
	for _, d := range out {
		idx.reg.ActivateExtra(d.name)
	}
	return out
}

// SearchExtraToolsTool exposes deferred tool discovery to the LLM when ExtraIndex is populated.
type SearchExtraToolsTool struct {
	Index *ExtraIndex
	// DeferActivation keeps Registry.activeExtra untouched so tool specs stay cache-stable
	// and matched tools are invoked through ExecuteExtraTool with their returned schemas.
	DeferActivation bool
}

func (t *SearchExtraToolsTool) Name() string { return "SearchExtraTools" }
func (t *SearchExtraToolsTool) Description() string {
	return "Search additional specialized/MCP tools by keyword query. Invoke matched deferred tools via ExecuteExtraTool."
}
func (t *SearchExtraToolsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Keywords describing the needed capability"}
		},
		"required": ["query"]
	}`)
}
func (t *SearchExtraToolsTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (t *SearchExtraToolsTool) IsMutating(json.RawMessage) bool        { return false }
func (t *SearchExtraToolsTool) Summarize(input json.RawMessage) string {
	var a struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(input, &a)
	return fmt.Sprintf("SearchExtraTools(%q)", a.Query)
}
func (t *SearchExtraToolsTool) PreviewDiff(CallContext, json.RawMessage) string { return "" }

func (t *SearchExtraToolsTool) Execute(_ context.Context, _ CallContext, input json.RawMessage) Result {
	var a struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.Query) == "" {
		return Result{Output: "query is required", IsError: true}
	}
	if t.Index == nil || t.Index.Count() == 0 {
		return Result{Output: "No extra deferred tools are registered in this session."}
	}
	if t.DeferActivation {
		matches := t.Index.Search(a.Query, 6)
		if len(matches) == 0 {
			return Result{Output: fmt.Sprintf("No matching extra tools found for %q.", a.Query)}
		}
		var sb strings.Builder
		sb.WriteString("Matched deferred tools (invoke via ExecuteExtraTool with tool_name and params):\n")
		for _, m := range matches {
			fmt.Fprintf(&sb, "- %s: %s\n", m.Name(), m.Description())
			if schema := strings.TrimSpace(string(m.InputSchema())); schema != "" {
				fmt.Fprintf(&sb, "  input_schema: %s\n", schema)
			}
		}
		return Result{Output: sb.String()}
	}
	matches := t.Index.SearchAndActivate(a.Query, 6)
	if len(matches) == 0 {
		return Result{Output: fmt.Sprintf("No matching extra tools found for %q.", a.Query)}
	}
	var sb strings.Builder
	sb.WriteString("Activated extra tools (now available for invocation on the next turn):\n")
	for _, m := range matches {
		fmt.Fprintf(&sb, "- %s: %s\n", m.name, m.desc)
	}
	return Result{Output: sb.String()}
}

// ExecuteExtraTool proxies calls to deferred/MCP tools discovered via SearchExtraTools
// so the active tool-spec list stays byte-stable across turns for prompt-cache hits.
type ExecuteExtraTool struct {
	Registry *Registry
}

type executeExtraArgs struct {
	ToolName string          `json:"tool_name"`
	Params   json.RawMessage `json:"params"`
}

func parseExecuteExtraArgs(input json.RawMessage) (name string, params json.RawMessage, err error) {
	var a executeExtraArgs
	if err := json.Unmarshal(input, &a); err != nil {
		return "", nil, err
	}
	name = strings.TrimSpace(a.ToolName)
	trimmed := strings.TrimSpace(string(a.Params))
	if trimmed == "" || trimmed == "null" {
		params = json.RawMessage(`{}`)
	} else {
		params = append(json.RawMessage(nil), a.Params...)
	}
	return name, params, nil
}

func (t *ExecuteExtraTool) Name() string { return "ExecuteExtraTool" }
func (t *ExecuteExtraTool) Description() string {
	return "Invoke a deferred or MCP tool returned by SearchExtraTools without changing the active tool list. Never wrap core tools in ExecuteExtraTool."
}
func (t *ExecuteExtraTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"tool_name": {"type": "string", "description": "Exact name of the deferred or MCP tool returned by SearchExtraTools"},
			"params": {"type": "object", "description": "JSON arguments matching the tool's input_schema"}
		},
		"required": ["tool_name"]
	}`)
}
func (t *ExecuteExtraTool) IsConcurrencySafe(input json.RawMessage) bool {
	name, params, err := parseExecuteExtraArgs(input)
	if err != nil || name == "" || t.Registry == nil {
		return false
	}
	target, ok := t.Registry.LookupExtra(name)
	if !ok {
		return false
	}
	return target.IsConcurrencySafe(params)
}
func (t *ExecuteExtraTool) IsMutating(input json.RawMessage) bool {
	name, params, err := parseExecuteExtraArgs(input)
	if err != nil || name == "" || t.Registry == nil {
		return true
	}
	target, ok := t.Registry.LookupExtra(name)
	if !ok {
		return true
	}
	return target.IsMutating(params)
}
func (t *ExecuteExtraTool) Summarize(input json.RawMessage) string {
	name, _, _ := parseExecuteExtraArgs(input)
	if name == "" {
		return "ExecuteExtraTool"
	}
	return fmt.Sprintf("ExecuteExtraTool(%s)", name)
}
func (t *ExecuteExtraTool) PreviewDiff(callCtx CallContext, input json.RawMessage) string {
	name, params, err := parseExecuteExtraArgs(input)
	if err != nil || name == "" || t.Registry == nil {
		return ""
	}
	target, ok := t.Registry.LookupExtra(name)
	if !ok {
		return ""
	}
	return target.PreviewDiff(callCtx, params)
}
func (t *ExecuteExtraTool) Execute(ctx context.Context, callCtx CallContext, input json.RawMessage) Result {
	name, params, err := parseExecuteExtraArgs(input)
	if err != nil || name == "" {
		return Result{Output: "Error: tool_name is required", IsError: true}
	}
	trimmed := strings.TrimSpace(string(params))
	if trimmed == "" || trimmed[0] != '{' || !json.Valid(params) {
		return Result{Output: "Error: params must be a JSON object", IsError: true}
	}
	if t.Registry == nil {
		return Result{Output: "Error: tool registry unavailable", IsError: true}
	}
	if t.Registry.IsCore(name) {
		return Result{Output: fmt.Sprintf("Error: %q is a core tool; call it directly instead of wrapping it in ExecuteExtraTool.", name), IsError: true}
	}
	target, ok := t.Registry.LookupExtra(name)
	if !ok {
		return Result{Output: fmt.Sprintf("Error: deferred tool %q not found; call SearchExtraTools first.", name), IsError: true}
	}
	return target.Execute(ctx, callCtx, params)
}

func tokenizeSearch(s string) []string {
	// Split camelCase before lowercasing
	var norm strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(runes[i-1]) {
			norm.WriteByte(' ')
		}
		norm.WriteRune(unicode.ToLower(r))
	}

	var tokens []string
	var asciiBuf strings.Builder
	var cjkRunes []rune

	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			tokens = append(tokens, asciiBuf.String())
			asciiBuf.Reset()
		}
	}
	flushCJK := func() {
		if len(cjkRunes) == 1 {
			tokens = append(tokens, string(cjkRunes[0]))
		} else if len(cjkRunes) >= 2 {
			for i := 0; i < len(cjkRunes); i++ {
				tokens = append(tokens, string(cjkRunes[i]))
				if i+1 < len(cjkRunes) {
					tokens = append(tokens, string(cjkRunes[i:i+2]))
				}
			}
		}
		cjkRunes = cjkRunes[:0]
	}

	for _, r := range norm.String() {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			flushCJK()
			asciiBuf.WriteRune(r)
		case unicode.Is(unicode.Han, r):
			flushASCII()
			cjkRunes = append(cjkRunes, r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return tokens
}

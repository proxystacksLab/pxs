package builtin

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/tool"
)

type ReadTool struct{}

func (ReadTool) Name() string { return "Read" }
func (ReadTool) Description() string {
	return "Read a file from the filesystem with 1-based line numbers. Always Read a file before modifying it with Edit."
}
func (ReadTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"file_path": {"type": "string", "description": "Path to the file to read (relative to workspace or absolute)"},
			"offset": {"type": "integer", "description": "1-based starting line number (optional)"},
			"limit": {"type": "integer", "description": "Maximum number of lines to read (default 2000)"}
		},
		"required": ["file_path"]
	}`)
}
func (ReadTool) IsConcurrencySafe(json.RawMessage) bool               { return true }
func (ReadTool) IsMutating(json.RawMessage) bool                      { return false }
func (ReadTool) PreviewDiff(tool.CallContext, json.RawMessage) string { return "" }

func (ReadTool) Summarize(input json.RawMessage) string {
	var a struct {
		FilePath string `json:"file_path"`
		Offset   int    `json:"offset"`
		Limit    int    `json:"limit"`
	}
	_ = json.Unmarshal(input, &a)
	if a.Offset > 0 {
		return fmt.Sprintf("Read(%s:%d)", a.FilePath, a.Offset)
	}
	return fmt.Sprintf("Read(%s)", a.FilePath)
}

func (ReadTool) Execute(ctx context.Context, callCtx tool.CallContext, input json.RawMessage) tool.Result {
	var a struct {
		FilePath string `json:"file_path"`
		Offset   int    `json:"offset"`
		Limit    int    `json:"limit"`
	}
	if err := json.Unmarshal(input, &a); err != nil || strings.TrimSpace(a.FilePath) == "" {
		return tool.Result{Output: "Error: file_path is required", IsError: true}
	}

	absPath := resolvePath(callCtx.WorkDir, a.FilePath)
	info, statErr := os.Stat(absPath)
	if statErr == nil && info.IsDir() {
		entries, derr := os.ReadDir(absPath)
		if derr != nil {
			return tool.Result{Output: fmt.Sprintf("Error listing directory %s: %v", a.FilePath, derr), IsError: true}
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Directory %s (%d entries):\n", a.FilePath, len(entries))
		for i, e := range entries {
			if i >= 200 {
				sb.WriteString("... (truncated)\n")
				break
			}
			suffix := ""
			if e.IsDir() {
				suffix = "/"
			}
			sb.WriteString("  " + e.Name() + suffix + "\n")
		}
		return tool.Result{Output: sb.String()}
	}

	useClientFS := callCtx.FS != nil
	var probe []byte
	if statErr == nil {
		if prefix, probeErr := readFilePrefix(absPath, 12); probeErr == nil {
			probe = prefix
			if _, isImage := detectImageType(absPath, probe); isImage {
				useClientFS = false
			}
			if isPDFFile(absPath, probe) {
				useClientFS = false
			}
		}
	}
	if statErr != nil && !useClientFS {
		return tool.Result{Output: fmt.Sprintf("Error reading %s: %v", a.FilePath, statErr), IsError: true}
	}

	var raw []byte
	var modTime time.Time
	if useClientFS {
		text, readErr := callCtx.FS.ReadTextFile(ctx, absPath)
		if readErr != nil {
			return tool.Result{Output: fmt.Sprintf("Error reading %s: %v", a.FilePath, readErr), IsError: true}
		}
		raw = []byte(text)
		modTime = time.Now()
		if len(raw) > 10*1024*1024 {
			return tool.Result{Output: fmt.Sprintf("Error: file %s is too large (%d bytes > 10MB)", a.FilePath, len(raw)), IsError: true}
		}
	} else {
		if len(probe) > 0 {
			if _, isImage := detectImageType(absPath, probe); isImage && info.Size() > 5*1024*1024 {
				return tool.Result{Output: fmt.Sprintf("Error: image %s is too large (%d bytes > 5MB)", a.FilePath, info.Size()), IsError: true}
			}
		}
		if info.Size() > 10*1024*1024 {
			return tool.Result{Output: fmt.Sprintf("Error: file %s is too large (%d bytes > 10MB)", a.FilePath, info.Size()), IsError: true}
		}

		var err error
		raw, err = os.ReadFile(absPath)
		if err != nil {
			return tool.Result{Output: fmt.Sprintf("Error reading %s: %v", a.FilePath, err), IsError: true}
		}
		modTime = info.ModTime()
	}

	if mediaType, ok := detectImageType(absPath, raw); ok {
		if len(raw) > 5*1024*1024 {
			return tool.Result{Output: fmt.Sprintf("Error: image %s is too large (%d bytes > 5MB)", a.FilePath, len(raw)), IsError: true}
		}
		callCtx.Tracker.RecordRead(absPath, modTime)
		b64 := base64.StdEncoding.EncodeToString(raw)
		return tool.Result{
			Output: fmt.Sprintf("File: %s (image %s, %d bytes)", a.FilePath, mediaType, len(raw)),
			Blocks: []ir.ContentBlock{ir.ImageBlock(mediaType, b64)},
		}
	}

	if isPDFFile(absPath, raw) {
		callCtx.Tracker.RecordRead(absPath, modTime)
		text, extractor, err := extractPDFText(ctx, absPath, raw)
		if err != nil {
			return tool.Result{Output: fmt.Sprintf("Error extracting PDF text from %s: %v", a.FilePath, err), IsError: true}
		}
		return paginatePDFText(a.FilePath, text, extractor, a.Offset, a.Limit)
	}

	sniffLen := len(raw)
	if sniffLen > 512 {
		sniffLen = 512
	}
	if bytes.IndexByte(raw[:sniffLen], 0) >= 0 {
		return tool.Result{Output: fmt.Sprintf("Binary file %s (%d bytes) skipped.", a.FilePath, len(raw))}
	}

	callCtx.Tracker.RecordRead(absPath, modTime)
	return renderTextFileResult(a.FilePath, raw, a.Offset, a.Limit)
}

func renderTextFileResult(filePath string, raw []byte, offset, limit int) tool.Result {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return tool.Result{Output: fmt.Sprintf("(File %s is empty)", filePath)}
	}

	start := offset
	if start < 1 {
		start = 1
	}
	if start > len(lines) {
		return tool.Result{Output: fmt.Sprintf("Offset %d exceeds file length (%d lines)", start, len(lines)), IsError: true}
	}
	if limit <= 0 {
		limit = 2000
	}
	end := start - 1 + limit
	if end > len(lines) {
		end = len(lines)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "File: %s (lines %d-%d of %d)\n", filePath, start, end, len(lines))
	for idx := start - 1; idx < end; idx++ {
		line := lines[idx]
		if len(line) > 2000 {
			line = line[:2000] + "... [line clipped]"
		}
		fmt.Fprintf(&sb, "%6d\t%s\n", idx+1, line)
	}
	if end < len(lines) {
		fmt.Fprintf(&sb, "\n... (%d more lines; pass offset=%d to read further)\n", len(lines)-end, end+1)
	}
	return tool.Result{Output: sb.String()}
}

func readFilePrefix(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:read], nil
}

func isImageExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func detectImageType(path string, raw []byte) (string, bool) {
	if len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png", true
	}
	if len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff {
		return "image/jpeg", true
	}
	if len(raw) >= 6 && (bytes.Equal(raw[:6], []byte("GIF87a")) || bytes.Equal(raw[:6], []byte("GIF89a"))) {
		return "image/gif", true
	}
	if len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	default:
		return "", false
	}
}

func isPDFFile(path string, raw []byte) bool {
	return strings.EqualFold(filepath.Ext(path), ".pdf") || bytes.HasPrefix(raw, []byte("%PDF-"))
}

func extractPDFText(ctx context.Context, absPath string, raw []byte) (string, string, error) {
	if bin, err := exec.LookPath("pdftotext"); err == nil {
		if text, err := runPDFToText(ctx, bin, absPath); err == nil && strings.TrimSpace(text) != "" {
			return text, "pdftotext", nil
		}
	}
	text, err := extractPDFTextPure(raw)
	return text, "pure Go parser", err
}

func runPDFToText(ctx context.Context, bin, absPath string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.Command(bin, "-layout", absPath, "-")
	configureProcGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	doneCh := make(chan error, 1)
	go func() { doneCh <- cmd.Wait() }()

	select {
	case err := <-doneCh:
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return "", errors.New(msg)
		}
		return stdout.String(), nil
	case <-runCtx.Done():
		killProcGroup(cmd)
		<-doneCh
		return "", runCtx.Err()
	}
}

func extractPDFTextPure(raw []byte) (string, error) {
	streams := scanPDFStreams(raw)
	if len(streams) == 0 {
		return "", errors.New("no PDF content streams found")
	}
	var out strings.Builder
	for _, stream := range streams {
		data, ok := decodePDFStream(stream)
		if !ok {
			continue
		}
		text := strings.TrimSpace(extractPDFTextOperators(data))
		if text == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n")
		}
		out.WriteString(text)
		out.WriteString("\n")
	}
	if strings.TrimSpace(out.String()) == "" {
		return "", nil
	}
	return out.String(), nil
}

func scanPDFStreams(raw []byte) [][]byte {
	var streams [][]byte
	pos := 0
	for pos < len(raw) {
		idx := bytes.Index(raw[pos:], []byte("stream"))
		if idx < 0 {
			break
		}
		idx += pos
		if idx >= 3 && bytes.Equal(raw[idx-3:idx], []byte("end")) {
			pos = idx + len("stream")
			continue
		}
		start := idx + len("stream")
		if start+1 < len(raw) && raw[start] == '\r' && raw[start+1] == '\n' {
			start += 2
		} else if start < len(raw) && (raw[start] == '\n' || raw[start] == '\r') {
			start++
		}
		endRel := bytes.Index(raw[start:], []byte("endstream"))
		if endRel < 0 {
			break
		}
		endstreamStart := start + endRel
		end := endstreamStart
		for end > start && (raw[end-1] == '\n' || raw[end-1] == '\r') {
			end--
		}
		if end > start {
			streams = append(streams, raw[start:end])
		}
		pos = endstreamStart + len("endstream")
	}
	return streams
}

func decodePDFStream(stream []byte) ([]byte, bool) {
	if zr, err := zlib.NewReader(bytes.NewReader(stream)); err == nil {
		if out, err := io.ReadAll(io.LimitReader(zr, 20*1024*1024)); err == nil {
			_ = zr.Close()
			return out, true
		}
		_ = zr.Close()
	}
	if fr := flate.NewReader(bytes.NewReader(stream)); fr != nil {
		if out, err := io.ReadAll(io.LimitReader(fr, 20*1024*1024)); err == nil && len(out) > 0 {
			_ = fr.Close()
			return out, true
		}
		_ = fr.Close()
	}
	return stream, true
}

type pdfToken struct {
	kind  byte
	value string
}

const (
	pdfTokenString = 's'
	pdfTokenOp     = 'o'
)

func extractPDFTextOperators(data []byte) string {
	tokens := lexPDFContent(data)
	inText := false
	var pending string
	hasPending := false
	var out pdfTextOutput

	for _, tok := range tokens {
		if tok.kind == pdfTokenOp && tok.value == "BT" {
			inText = true
			pending = ""
			hasPending = false
			continue
		}
		if !inText {
			continue
		}
		if tok.kind == pdfTokenString {
			pending = tok.value
			hasPending = true
			continue
		}
		if tok.kind != pdfTokenOp {
			continue
		}
		switch tok.value {
		case "ET":
			out.Newline()
			inText = false
			pending = ""
			hasPending = false
		case "Td", "TD", "T*":
			out.Newline()
		case "Tj", "TJ":
			if hasPending {
				out.Write(pending)
				pending = ""
				hasPending = false
			}
		case "'", "\"":
			out.Newline()
			if hasPending {
				out.Write(pending)
				pending = ""
				hasPending = false
			}
		}
	}
	return out.String()
}

type pdfTextOutput struct {
	sb          strings.Builder
	wrote       bool
	endsNewline bool
}

func (o *pdfTextOutput) Write(s string) {
	if s == "" {
		return
	}
	o.sb.WriteString(s)
	o.wrote = true
	o.endsNewline = strings.HasSuffix(s, "\n")
}

func (o *pdfTextOutput) Newline() {
	if o.wrote && !o.endsNewline {
		o.sb.WriteByte('\n')
		o.endsNewline = true
	}
}

func (o *pdfTextOutput) String() string { return o.sb.String() }

func lexPDFContent(data []byte) []pdfToken {
	var tokens []pdfToken
	for i := 0; i < len(data); {
		if isPDFWhitespace(data[i]) {
			i++
			continue
		}
		if data[i] == '%' {
			for i < len(data) && data[i] != '\n' && data[i] != '\r' {
				i++
			}
			continue
		}
		switch data[i] {
		case '(':
			text, next := parsePDFLiteralString(data, i)
			tokens = append(tokens, pdfToken{kind: pdfTokenString, value: text})
			i = next
		case '<':
			if i+1 < len(data) && data[i+1] == '<' {
				i += 2
				continue
			}
			text, next := parsePDFHexString(data, i)
			tokens = append(tokens, pdfToken{kind: pdfTokenString, value: text})
			i = next
		case '[':
			text, next := parsePDFArrayString(data, i)
			tokens = append(tokens, pdfToken{kind: pdfTokenString, value: text})
			i = next
		case '\'', '"':
			tokens = append(tokens, pdfToken{kind: pdfTokenOp, value: string(data[i])})
			i++
		default:
			if isPDFLetter(data[i]) {
				j := i
				for j < len(data) && isPDFLetter(data[j]) {
					j++
				}
				if j == i+1 && data[i] == 'T' && j < len(data) && data[j] == '*' {
					j++
				}
				tokens = append(tokens, pdfToken{kind: pdfTokenOp, value: string(data[i:j])})
				i = j
			} else {
				i++
			}
		}
	}
	return tokens
}

func parsePDFArrayString(data []byte, start int) (string, int) {
	var out strings.Builder
	for i := start + 1; i < len(data); {
		if isPDFWhitespace(data[i]) {
			i++
			continue
		}
		if data[i] == '%' {
			for i < len(data) && data[i] != '\n' && data[i] != '\r' {
				i++
			}
			continue
		}
		if data[i] == ']' {
			return out.String(), i + 1
		}
		switch data[i] {
		case '(':
			text, next := parsePDFLiteralString(data, i)
			out.WriteString(text)
			i = next
		case '<':
			if i+1 < len(data) && data[i+1] == '<' {
				i += 2
				continue
			}
			text, next := parsePDFHexString(data, i)
			out.WriteString(text)
			i = next
		default:
			i++
		}
	}
	return out.String(), len(data)
}

func parsePDFLiteralString(data []byte, start int) (string, int) {
	var raw strings.Builder
	depth := 1
	i := start + 1
	for i < len(data) && depth > 0 {
		c := data[i]
		switch c {
		case '\\':
			if i+1 >= len(data) {
				i = len(data)
				continue
			}
			n := data[i+1]
			switch n {
			case 'n':
				raw.WriteByte('\n')
				i += 2
			case 'r':
				raw.WriteByte('\r')
				i += 2
			case 't':
				raw.WriteByte('\t')
				i += 2
			case 'b':
				raw.WriteByte('\b')
				i += 2
			case 'f':
				raw.WriteByte('\f')
				i += 2
			case '(', ')', '\\':
				raw.WriteByte(n)
				i += 2
			case '\n':
				i += 2
			case '\r':
				i += 2
				if i < len(data) && data[i] == '\n' {
					i++
				}
			default:
				if n >= '0' && n <= '7' {
					val := 0
					count := 0
					for i+1+count < len(data) && count < 3 {
						d := data[i+1+count]
						if d < '0' || d > '7' {
							break
						}
						val = val*8 + int(d-'0')
						count++
					}
					raw.WriteByte(byte(val))
					i += 1 + count
				} else {
					raw.WriteByte(n)
					i += 2
				}
			}
		case '(':
			depth++
			raw.WriteByte(c)
			i++
		case ')':
			depth--
			if depth > 0 {
				raw.WriteByte(c)
			}
			i++
		default:
			raw.WriteByte(c)
			i++
		}
	}
	return decodePDFStringBytes([]byte(raw.String())), i
}

func parsePDFHexString(data []byte, start int) (string, int) {
	var digits strings.Builder
	i := start + 1
	for i < len(data) && data[i] != '>' {
		if !isPDFWhitespace(data[i]) {
			digits.WriteByte(data[i])
		}
		i++
	}
	if i < len(data) && data[i] == '>' {
		i++
	}
	s := digits.String()
	if len(s)%2 == 1 {
		s += "0"
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return "", i
	}
	return decodePDFStringBytes(raw), i
}

func decodePDFStringBytes(raw []byte) string {
	if len(raw) >= 2 && raw[0] == 0xfe && raw[1] == 0xff {
		end := len(raw)
		if (end-2)%2 == 1 {
			end--
		}
		u16 := make([]uint16, 0, (end-2)/2)
		for i := 2; i+1 < end; i += 2 {
			u16 = append(u16, uint16(raw[i])<<8|uint16(raw[i+1]))
		}
		return string(utf16.Decode(u16))
	}
	if len(raw) >= 2 && raw[0] == 0xff && raw[1] == 0xfe {
		end := len(raw)
		if (end-2)%2 == 1 {
			end--
		}
		u16 := make([]uint16, 0, (end-2)/2)
		for i := 2; i+1 < end; i += 2 {
			u16 = append(u16, uint16(raw[i+1])<<8|uint16(raw[i]))
		}
		return string(utf16.Decode(u16))
	}
	runes := make([]rune, len(raw))
	for i, b := range raw {
		runes[i] = rune(b)
	}
	return string(runes)
}

func isPDFWhitespace(c byte) bool {
	switch c {
	case 0, '\t', '\n', '\f', '\r', ' ':
		return true
	default:
		return false
	}
}

func isPDFLetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func paginatePDFText(filePath, text, extractor string, offset, limit int) tool.Result {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\f", "\n")
	lines := strings.Split(strings.Trim(text, "\n"), "\n")
	if len(lines) == 1 && strings.TrimSpace(lines[0]) == "" {
		return tool.Result{Output: fmt.Sprintf("(File %s contains no extractable PDF text)", filePath)}
	}

	start := offset
	if start < 1 {
		start = 1
	}
	if start > len(lines) {
		return tool.Result{Output: fmt.Sprintf("Offset %d exceeds PDF text length (%d lines)", start, len(lines)), IsError: true}
	}
	if limit <= 0 {
		limit = 2000
	}
	end := start - 1 + limit
	if end > len(lines) {
		end = len(lines)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "File: %s (PDF text lines %d-%d of %d, %s)\n", filePath, start, end, len(lines), extractor)
	for idx := start - 1; idx < end; idx++ {
		line := lines[idx]
		if len(line) > 2000 {
			line = line[:2000] + "... [line clipped]"
		}
		fmt.Fprintf(&sb, "%6d\t%s\n", idx+1, line)
	}
	if end < len(lines) {
		fmt.Fprintf(&sb, "\n... (%d more lines; pass offset=%d to read further)\n", len(lines)-end, end+1)
	}
	return tool.Result{Output: sb.String()}
}

func resolvePath(workDir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(workDir, p))
}

func atomicWrite(absPath string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(absPath); err == nil {
		mode = info.Mode().Perm()
	}
	tmp := fmt.Sprintf("%s.pxs-tmp.%d", absPath, os.Getpid())
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, absPath)
}

package permission

import (
	"errors"
	"strings"
)

// ParsedCommand represents a single simple command inside a shell pipeline or list.
type ParsedCommand struct {
	RawArgv       []string
	EffectiveArgv []string
	HasSudo       bool
}

// ShellInspection summarizes security-relevant properties extracted from a shell command string.
type ShellInspection struct {
	Commands             []ParsedCommand
	Redirects            []string
	HasSubshellExpansion bool
	ParseError           error
}

type tokKind uint8

const (
	tokWord     tokKind = iota
	tokOp               // |, ||, &&, ;, &, \n
	tokRedirOut         // >, >>, 2>, &>, >|
)

type shToken struct {
	kind tokKind
	val  string
}

// InspectShell lexes and parses a POSIX/Bash command line using zero external dependencies,
// recursively inspecting $(...) and `...` command substitutions and output redirections.
func InspectShell(src string) ShellInspection {
	var out ShellInspection
	src = strings.TrimSpace(src)
	if src == "" {
		return out
	}

	tokens, subs, hasSubExp, err := lexShell(src)
	out.HasSubshellExpansion = hasSubExp
	if err != nil {
		out.ParseError = err
		return out
	}

	// Parse command segments separated by tokOp
	var curWords []string
	flushCmd := func() {
		if len(curWords) == 0 {
			return
		}
		eff, sudo := stripWrappers(curWords)
		cpRaw := append([]string(nil), curWords...)
		out.Commands = append(out.Commands, ParsedCommand{
			RawArgv:       cpRaw,
			EffectiveArgv: eff,
			HasSudo:       sudo,
		})
		curWords = curWords[:0]
	}

	for i := 0; i < len(tokens); i++ {
		tk := tokens[i]
		switch tk.kind {
		case tokOp:
			flushCmd()
		case tokRedirOut:
			if i+1 < len(tokens) && tokens[i+1].kind == tokWord {
				out.Redirects = append(out.Redirects, tokens[i+1].val)
				i++
			}
		case tokWord:
			curWords = append(curWords, tk.val)
		}
	}
	flushCmd()

	// Recursively inspect nested $(...) and `...` command substitutions!
	for _, sub := range subs {
		nested := InspectShell(sub)
		if nested.ParseError != nil && out.ParseError == nil {
			out.ParseError = nested.ParseError
		}
		out.Commands = append(out.Commands, nested.Commands...)
		out.Redirects = append(out.Redirects, nested.Redirects...)
	}

	return out
}

func lexShell(s string) (tokens []shToken, substitutions []string, hasSubExp bool, err error) {
	var word strings.Builder
	inWord := false

	flushWord := func() {
		if inWord {
			tokens = append(tokens, shToken{kind: tokWord, val: word.String()})
			word.Reset()
			inWord = false
		}
	}

	n := len(s)
	for i := 0; i < n; i++ {
		ch := s[i]

		switch ch {
		case ' ', '\t', '\r':
			flushWord()

		case '\n', ';':
			flushWord()
			tokens = append(tokens, shToken{kind: tokOp, val: string(ch)})

		case '#':
			if !inWord {
				for i < n && s[i] != '\n' {
					i++
				}
				tokens = append(tokens, shToken{kind: tokOp, val: "\n"})
			} else {
				word.WriteByte(ch)
			}

		case '|':
			flushWord()
			if i+1 < n && s[i+1] == '|' {
				tokens = append(tokens, shToken{kind: tokOp, val: "||"})
				i++
			} else {
				tokens = append(tokens, shToken{kind: tokOp, val: "|"})
			}

		case '&':
			if i+1 < n && s[i+1] == '>' {
				flushWord()
				i++
				if i+1 < n && s[i+1] == '>' {
					tokens = append(tokens, shToken{kind: tokRedirOut, val: "&>>"})
					i++
				} else {
					tokens = append(tokens, shToken{kind: tokRedirOut, val: "&>"})
				}
				continue
			}
			flushWord()
			if i+1 < n && s[i+1] == '&' {
				tokens = append(tokens, shToken{kind: tokOp, val: "&&"})
				i++
			} else {
				tokens = append(tokens, shToken{kind: tokOp, val: "&"})
			}

		case '(', ')':
			flushWord()
			tokens = append(tokens, shToken{kind: tokOp, val: string(ch)})

		case '>':
			// Check fd prefix like 1> or 2>
			if inWord && (word.String() == "1" || word.String() == "2") {
				word.Reset()
				inWord = false
			} else {
				flushWord()
			}
			if i+1 < n && (s[i+1] == '>' || s[i+1] == '|') {
				if i+1 < n && s[i+1] == '&' {
					// e.g. 2>&1 fd duplication, not file creation
				}
				tokens = append(tokens, shToken{kind: tokRedirOut, val: s[i : i+2]})
				i++
			} else if i+1 < n && s[i+1] == '&' {
				// fd duplication >&2: skip redir file capture
				i++
			} else {
				tokens = append(tokens, shToken{kind: tokRedirOut, val: ">"})
			}

		case '<':
			if i+1 < n && s[i+1] == '(' {
				hasSubExp = true
			}
			flushWord()

		case '\\':
			inWord = true
			if i+1 >= n {
				return nil, nil, hasSubExp, errors.New("trailing backslash escape")
			}
			i++
			word.WriteByte(s[i])

		case '\'':
			inWord = true
			i++
			start := i
			for i < n && s[i] != '\'' {
				i++
			}
			if i >= n {
				return nil, nil, hasSubExp, errors.New("unclosed single quote")
			}
			word.WriteString(s[start:i])

		case '"':
			inWord = true
			i++
			for i < n && s[i] != '"' {
				if s[i] == '\\' {
					if i+1 >= n {
						return nil, nil, hasSubExp, errors.New("unclosed escape in double quote")
					}
					i++
					word.WriteByte(s[i])
					i++
					continue
				}
				if s[i] == '$' && i+1 < n && s[i+1] == '(' {
					hasSubExp = true
					sub, endIdx, subErr := extractDollarParen(s, i+2)
					if subErr != nil {
						return nil, nil, true, subErr
					}
					substitutions = append(substitutions, sub)
					word.WriteString("$(" + sub + ")")
					i = endIdx + 1
					continue
				}
				if s[i] == '`' {
					hasSubExp = true
					sub, endIdx, subErr := extractBacktick(s, i+1)
					if subErr != nil {
						return nil, nil, true, subErr
					}
					substitutions = append(substitutions, sub)
					word.WriteString("`" + sub + "`")
					i = endIdx + 1
					continue
				}
				word.WriteByte(s[i])
				i++
			}
			if i >= n {
				return nil, nil, hasSubExp, errors.New("unclosed double quote")
			}

		case '$':
			inWord = true
			if i+1 < n && s[i+1] == '(' {
				hasSubExp = true
				sub, endIdx, subErr := extractDollarParen(s, i+2)
				if subErr != nil {
					return nil, nil, true, subErr
				}
				substitutions = append(substitutions, sub)
				word.WriteString("$(" + sub + ")")
				i = endIdx
			} else {
				word.WriteByte('$')
			}

		case '`':
			inWord = true
			hasSubExp = true
			sub, endIdx, subErr := extractBacktick(s, i+1)
			if subErr != nil {
				return nil, nil, true, subErr
			}
			substitutions = append(substitutions, sub)
			word.WriteString("`" + sub + "`")
			i = endIdx

		default:
			inWord = true
			word.WriteByte(ch)
		}
	}
	flushWord()
	return tokens, substitutions, hasSubExp, nil
}

func extractDollarParen(s string, start int) (string, int, error) {
	depth := 1
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\'':
			i++
			for i < len(s) && s[i] != '\'' {
				i++
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start:i], i, nil
			}
		}
	}
	return "", len(s), errors.New("unclosed $(...) command substitution")
}

func extractBacktick(s string, start int) (string, int, error) {
	for i := start; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '`' {
			return s[start:i], i, nil
		}
	}
	return "", len(s), errors.New("unclosed backtick command substitution")
}

func stripWrappers(words []string) (effective []string, hasSudo bool) {
	i := 0
	for i < len(words) {
		w := words[i]
		// Strip leading KEY=VALUE env assignments
		if eq := strings.IndexByte(w, '='); eq > 0 && isValidEnvKey(w[:eq]) {
			i++
			continue
		}
		switch w {
		case "sudo":
			hasSudo = true
			i++
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				if words[i] == "-u" || words[i] == "-g" {
					i += 2
				} else {
					i++
				}
			}
		case "env", "command", "nohup", "time":
			i++
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				i++
			}
		case "nice":
			i++
			if i < len(words) && strings.HasPrefix(words[i], "-n") {
				if words[i] == "-n" {
					i += 2
				} else {
					i++
				}
			}
		case "timeout":
			i += 2 // skip timeout + duration
		default:
			return words[i:], hasSudo
		}
	}
	return nil, hasSudo
}

func isValidEnvKey(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

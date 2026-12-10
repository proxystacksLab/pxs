package glob

import (
	"bufio"
	"bytes"
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
)

var defaultSkippedDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	".next":        true,
	"__pycache__":  true,
	".venv":        true,
	"target":       true,
	".pxs":         true,
}

// Match evaluates a slash-normalized glob pattern supporting `*`, `?`, `[abc]`,
// `{a,b}` brace alternation, and `**` multi-directory wildcards.
func Match(pattern, target string) bool {
	pattern = filepath.ToSlash(strings.TrimPrefix(pattern, "./"))
	target = filepath.ToSlash(strings.TrimPrefix(target, "./"))

	for _, expanded := range expandBraces(pattern) {
		pSegs := strings.Split(expanded, "/")
		tSegs := strings.Split(target, "/")
		if matchSegments(pSegs, tSegs) {
			return true
		}
	}
	return false
}

func expandBraces(p string) []string {
	open := strings.IndexByte(p, '{')
	if open < 0 {
		return []string{p}
	}
	closeIdx := strings.IndexByte(p[open:], '}')
	if closeIdx < 0 {
		return []string{p}
	}
	closeIdx += open
	prefix := p[:open]
	suffix := p[closeIdx+1:]
	parts := strings.Split(p[open+1:closeIdx], ",")
	var out []string
	for _, part := range parts {
		out = append(out, expandBraces(prefix+part+suffix)...)
	}
	return out
}

func matchSegments(pSegs, tSegs []string) bool {
	for len(pSegs) > 0 {
		if pSegs[0] == "**" {
			for len(pSegs) > 1 && pSegs[1] == "**" {
				pSegs = pSegs[1:]
			}
			if len(pSegs) == 1 {
				return true
			}
			for i := 0; i <= len(tSegs); i++ {
				if matchSegments(pSegs[1:], tSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(tSegs) == 0 {
			return false
		}
		ok, err := path.Match(pSegs[0], tSegs[0])
		if err != nil || !ok {
			return false
		}
		pSegs = pSegs[1:]
		tSegs = tSegs[1:]
	}
	return len(tSegs) == 0
}

type FileEntry struct {
	RelPath string
	AbsPath string
	ModTime int64
}

// FindFiles walks root respecting basic ignore rules and returns matching files sorted newest-first.
func FindFiles(ctx context.Context, root, pattern string, limit int) ([]FileEntry, error) {
	if limit <= 0 {
		limit = 500
	}
	ignores := loadSimpleGitignore(root)
	var matches []FileEntry

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		name := d.Name()

		if d.IsDir() {
			if defaultSkippedDirs[name] || isIgnored(relSlash, name, true, ignores) {
				return filepath.SkipDir
			}
			return nil
		}
		if isIgnored(relSlash, name, false, ignores) {
			return nil
		}
		if pattern == "" || Match(pattern, relSlash) || (!strings.Contains(pattern, "/") && Match(pattern, name)) {
			var mtime int64
			if info, err := d.Info(); err == nil {
				mtime = info.ModTime().UnixNano()
			}
			matches = append(matches, FileEntry{RelPath: relSlash, AbsPath: p, ModTime: mtime})
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].ModTime != matches[j].ModTime {
			return matches[i].ModTime > matches[j].ModTime
		}
		return matches[i].RelPath < matches[j].RelPath
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

type GrepMatch struct {
	RelPath string
	LineNum int
	Line    string
}

// Grep runs a multi-goroutine worker pool regex search across text files under root.
func Grep(ctx context.Context, root string, re *regexp.Regexp, fileGlob string, maxMatches int) ([]GrepMatch, error) {
	if maxMatches <= 0 {
		maxMatches = 200
	}
	files, err := FindFiles(ctx, root, fileGlob, 10_000)
	if err != nil {
		return nil, err
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 2 {
		workers = 2
	}
	if workers > 16 {
		workers = 16
	}

	jobs := make(chan FileEntry, workers*2)
	var (
		mu      sync.Mutex
		results []GrepMatch
		wg      sync.WaitGroup
	)

	searchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fe := range jobs {
				if searchCtx.Err() != nil {
					return
				}
				fileHits := grepSingleFile(fe, re, 50)
				if len(fileHits) == 0 {
					continue
				}
				mu.Lock()
				remaining := maxMatches - len(results)
				if remaining > 0 {
					if len(fileHits) > remaining {
						fileHits = fileHits[:remaining]
					}
					results = append(results, fileHits...)
				}
				if len(results) >= maxMatches {
					cancel()
				}
				mu.Unlock()
			}
		}()
	}

	for _, fe := range files {
		if searchCtx.Err() != nil {
			break
		}
		jobs <- fe
	}
	close(jobs)
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		if results[i].RelPath != results[j].RelPath {
			return results[i].RelPath < results[j].RelPath
		}
		return results[i].LineNum < results[j].LineNum
	})
	return results, nil
}

func grepSingleFile(fe FileEntry, re *regexp.Regexp, perFileCap int) []GrepMatch {
	f, err := os.Open(fe.AbsPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	// Check first 512 bytes for NUL byte to skip binary files fast
	var sniff [512]byte
	n, _ := f.Read(sniff[:])
	if bytes.IndexByte(sniff[:n], 0) >= 0 {
		return nil
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil
	}

	var hits []GrepMatch
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if re.MatchString(line) {
			if len(line) > 400 {
				line = line[:400] + "... [clipped]"
			}
			hits = append(hits, GrepMatch{
				RelPath: fe.RelPath,
				LineNum: lineNo,
				Line:    line,
			})
			if len(hits) >= perFileCap {
				break
			}
		}
	}
	return hits
}

type ignoreRule struct {
	pattern string
	dirOnly bool
}

func loadSimpleGitignore(root string) []ignoreRule {
	raw, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		return nil
	}
	var rules []ignoreRule
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		dirOnly := strings.HasSuffix(line, "/")
		line = strings.Trim(line, "/")
		if line != "" {
			rules = append(rules, ignoreRule{pattern: line, dirOnly: dirOnly})
		}
	}
	return rules
}

func isIgnored(relSlash, baseName string, isDir bool, rules []ignoreRule) bool {
	for _, r := range rules {
		if r.dirOnly && !isDir {
			continue
		}
		if Match(r.pattern, relSlash) || (!strings.Contains(r.pattern, "/") && Match(r.pattern, baseName)) {
			return true
		}
	}
	return false
}

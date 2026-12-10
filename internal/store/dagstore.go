package store

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/pkg/uuidv7"
)

// SessionMeta stores top-level session metadata persisted in sessions/index.json.
type SessionMeta struct {
	ID           string    `json:"id"`
	ParentID     string    `json:"parent_id,omitempty"`
	CWD          string    `json:"cwd"`
	Title        string    `json:"title"`
	PresetMode   string    `json:"preset_mode"`
	HeadEntryID  string    `json:"head_entry_id,omitempty"`
	TotalCostUSD float64   `json:"total_cost_usd"`
	SavedCostUSD float64   `json:"saved_cost_usd"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Entry is an immutable node in the session DAG persisted in <session_id>.ndjson.
type Entry struct {
	ID          string       `json:"id"`
	SessionID   string       `json:"session_id"`
	ParentID    string       `json:"parent_id,omitempty"`
	Kind        ir.EntryKind `json:"kind"`
	Message     *ir.Message  `json:"message,omitempty"`
	Summary     string       `json:"summary,omitempty"`
	GitTreeHash string       `json:"git_tree_hash,omitempty"`
	CostUSD     float64      `json:"cost_usd,omitempty"`
	SavedUSD    float64      `json:"saved_usd,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	CRC32       uint32       `json:"crc32"`
}

func (e *Entry) computeCRC() uint32 {
	cp := *e
	cp.CRC32 = 0
	raw, _ := json.Marshal(cp)
	return crc32.ChecksumIEEE(raw)
}

// DAGStore implements a zero-dependency, crash-safe, CRC32-verified append-only
// DAG session store + content-addressed SHA-256 blob store.
type DAGStore struct {
	mu       sync.RWMutex
	baseDir  string
	sessDir  string
	blobDir  string
	sessions map[string]*SessionMeta
}

func Open(dataDir string) (*DAGStore, error) {
	sessDir := filepath.Join(dataDir, "sessions")
	blobDir := filepath.Join(dataDir, "blobs")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		return nil, err
	}

	s := &DAGStore{
		baseDir:  dataDir,
		sessDir:  sessDir,
		blobDir:  blobDir,
		sessions: make(map[string]*SessionMeta),
	}
	if err := s.loadIndex(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *DAGStore) CreateSession(cwd, title, preset, parentID string) (*SessionMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if title == "" {
		title = "Untitled Session"
	}
	meta := &SessionMeta{
		ID:         uuidv7.New(),
		ParentID:   parentID,
		CWD:        cwd,
		Title:      title,
		PresetMode: preset,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	s.sessions[meta.ID] = meta
	if err := s.saveIndexLocked(); err != nil {
		return nil, err
	}
	return cloneMeta(meta), nil
}

func (s *DAGStore) GetSession(id string) (*SessionMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.sessions[id]
	if !ok {
		return nil, false
	}
	return cloneMeta(m), true
}

func (s *DAGStore) ListSessions() []*SessionMeta {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SessionMeta, 0, len(s.sessions))
	for _, m := range s.sessions {
		out = append(out, cloneMeta(m))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// LatestSessionForCWD returns the most recently updated session started in cwd (for `pxs --continue`).
func (s *DAGStore) LatestSessionForCWD(cwd string) (*SessionMeta, bool) {
	target := canonicalDir(cwd)
	for _, m := range s.ListSessions() {
		if canonicalDir(m.CWD) == target {
			return m, true
		}
	}
	return nil, false
}

func canonicalDir(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return filepath.Clean(p)
}

func (s *DAGStore) UpdateTitle(sessionID, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.sessions[sessionID]
	if !ok {
		return errors.New("session not found")
	}
	m.Title = title
	m.UpdatedAt = time.Now().UTC()
	return s.saveIndexLocked()
}

// ForkSession duplicates the active branch of sourceID into a brand-new session ID
// (recording ParentID = sourceID) so the caller can continue diverging without mutating sourceID.
func (s *DAGStore) ForkSession(sourceID, title string) (*SessionMeta, error) {
	entries, err := s.LoadBranch(sourceID, "")
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	srcMeta, ok := s.sessions[sourceID]
	if !ok {
		return nil, fmt.Errorf("unknown session %s", sourceID)
	}
	forkTitle := strings.TrimSpace(title)
	if forkTitle == "" {
		base := strings.TrimSpace(srcMeta.Title)
		if base == "" {
			base = "Untitled Session"
		}
		forkTitle = base + " (fork)"
	}

	newID := uuidv7.New()
	now := time.Now().UTC()
	var buf []byte
	headID := ""
	for _, e := range entries {
		cp := e
		cp.SessionID = newID
		cp.CRC32 = cp.computeCRC()
		line, merr := json.Marshal(cp)
		if merr != nil {
			return nil, merr
		}
		buf = append(buf, line...)
		buf = append(buf, '\n')
		headID = cp.ID
	}
	if len(buf) > 0 {
		logPath := filepath.Join(s.sessDir, newID+".ndjson")
		if err := atomicWriteFile(logPath, buf, 0o600); err != nil {
			return nil, err
		}
	}

	meta := &SessionMeta{
		ID:          newID,
		ParentID:    sourceID,
		CWD:         srcMeta.CWD,
		Title:       forkTitle,
		PresetMode:  srcMeta.PresetMode,
		HeadEntryID: headID,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	s.sessions[newID] = meta
	if err := s.saveIndexLocked(); err != nil {
		return nil, err
	}
	return cloneMeta(meta), nil
}

// AddCost records incremental spend and savings on a session (e.g. from subagent calls).
func (s *DAGStore) AddCost(sessionID string, costUSD, savedUSD float64) error {
	if costUSD == 0 && savedUSD == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.sessions[sessionID]
	if !ok {
		return errors.New("session not found")
	}
	m.TotalCostUSD += costUSD
	m.SavedCostUSD += savedUSD
	m.UpdatedAt = time.Now().UTC()
	return s.saveIndexLocked()
}

// Append appends a new immutable Entry onto the session's active head (or explicit parentID),
// fsyncs the NDJSON log, and atomically advances HeadEntryID.
func (s *DAGStore) Append(sessionID string, e Entry) (Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	meta, ok := s.sessions[sessionID]
	if !ok {
		return Entry{}, fmt.Errorf("unknown session %s", sessionID)
	}
	if e.ID == "" {
		e.ID = uuidv7.New()
	}
	e.SessionID = sessionID
	if e.ParentID == "" {
		e.ParentID = meta.HeadEntryID
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	e.CRC32 = e.computeCRC()

	line, err := json.Marshal(e)
	if err != nil {
		return Entry{}, err
	}
	line = append(line, '\n')

	logPath := filepath.Join(s.sessDir, sessionID+".ndjson")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Entry{}, err
	}
	if info, stErr := f.Stat(); stErr == nil && info.Size() > 0 {
		var tail [1]byte
		if _, rErr := f.ReadAt(tail[:], info.Size()-1); rErr == nil && tail[0] != '\n' {
			// Isolate any unterminated crash fragment onto its own line before appending
			line = append([]byte{'\n'}, line...)
		}
	}
	_, _ = f.Seek(0, 2)
	_, werr := f.Write(line)
	serr := f.Sync()
	cerr := f.Close()
	if werr != nil {
		return Entry{}, werr
	}
	if serr != nil {
		return Entry{}, serr
	}
	if cerr != nil {
		return Entry{}, cerr
	}

	meta.HeadEntryID = e.ID
	meta.TotalCostUSD += e.CostUSD
	meta.SavedCostUSD += e.SavedUSD
	meta.UpdatedAt = e.CreatedAt
	if err := s.saveIndexLocked(); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// RewindHead moves a session's active pointer back to an earlier entry ID without
// deleting any historical entries (preserving full DAG history for replay/branching).
func (s *DAGStore) RewindHead(sessionID, targetEntryID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, ok := s.sessions[sessionID]
	if !ok {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	meta.HeadEntryID = targetEntryID
	meta.UpdatedAt = time.Now().UTC()
	return s.saveIndexLocked()
}

// LoadBranch reconstructs the chronological linear path from root -> HeadEntryID
// (or explicit leafID), ignoring corrupted trailing records from hard power loss.
func (s *DAGStore) LoadBranch(sessionID, leafID string) ([]Entry, error) {
	s.mu.RLock()
	meta, ok := s.sessions[sessionID]
	if !ok {
		s.mu.RUnlock()
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	if leafID == "" {
		leafID = meta.HeadEntryID
	}
	logPath := filepath.Join(s.sessDir, sessionID+".ndjson")
	s.mu.RUnlock()

	if leafID == "" {
		return nil, nil
	}

	f, err := os.Open(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	byID := make(map[string]Entry)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 128*1024), 32*1024*1024)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			continue // skip partial trailing crash line
		}
		if e.CRC32 != 0 && e.CRC32 != e.computeCRC() {
			continue // skip corrupted record
		}
		byID[e.ID] = e
	}

	var chain []Entry
	seen := make(map[string]bool)
	cur := leafID
	for cur != "" && !seen[cur] {
		seen[cur] = true
		e, exists := byID[cur]
		if !exists {
			break
		}
		chain = append(chain, e)
		cur = e.ParentID
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// WriteBlob stores oversized tool output in ~/.pxs/blobs/<sha256>.txt and returns its file path.
func (s *DAGStore) WriteBlob(content string) (string, error) {
	sum := sha256.Sum256([]byte(content))
	name := hex.EncodeToString(sum[:16]) + ".txt"
	p := filepath.Join(s.blobDir, name)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	if err := atomicWriteFile(p, []byte(content), 0o600); err != nil {
		return "", err
	}
	return p, nil
}

func (s *DAGStore) loadIndex() error {
	p := filepath.Join(s.sessDir, "index.json")
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*SessionMeta
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	for _, m := range list {
		s.sessions[m.ID] = m
	}
	return nil
}

func (s *DAGStore) saveIndexLocked() error {
	indexPath := filepath.Join(s.sessDir, "index.json")
	merged := make(map[string]*SessionMeta, len(s.sessions))
	if rawDisk, err := os.ReadFile(indexPath); err == nil {
		var diskList []*SessionMeta
		if json.Unmarshal(rawDisk, &diskList) == nil {
			for _, m := range diskList {
				if m != nil && m.ID != "" {
					merged[m.ID] = m
				}
			}
		}
	}
	for id, m := range s.sessions {
		merged[id] = m
	}

	list := make([]*SessionMeta, 0, len(merged))
	for _, m := range merged {
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].UpdatedAt.After(list[j].UpdatedAt)
	})
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(indexPath, raw, 0o600)
}

func atomicWriteFile(target string, data []byte, perm os.FileMode) error {
	tmp := fmt.Sprintf("%s.tmp.%d.%d", target, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, target)
}

func cloneMeta(m *SessionMeta) *SessionMeta {
	cp := *m
	return &cp
}

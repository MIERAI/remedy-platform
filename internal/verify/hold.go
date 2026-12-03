package verify

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// HoldState remembers since when an incident's verify condition has held continuously. It must survive
// restarts when verification runs as a CronJob (`remedy once`), hence FileHold.
//
// (A field on port.Incident would be the natural home; see the runtime workstream's report.)
type HoldState interface {
	Get(incident string) (time.Time, bool)
	Set(incident string, since time.Time) error
	Clear(incident string) error
}

// MemHold: in-process only (tests, `remedy serve` without a state file).
type MemHold struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func NewMemHold() *MemHold { return &MemHold{m: map[string]time.Time{}} }

func (h *MemHold) Get(id string) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.m[id]
	return t, ok
}

func (h *MemHold) Set(id string, t time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.m[id] = t
	return nil
}

func (h *MemHold) Clear(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.m, id)
	return nil
}

// FileHold: a small JSON file (incident id → RFC 3339 time), rewritten atomically on every change.
type FileHold struct {
	path string
	mem  *MemHold
}

// OpenFileHold reads path (missing = empty).
func OpenFileHold(path string) (*FileHold, error) {
	h := &FileHold{path: path, mem: NewMemHold()}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &h.mem.m); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func (h *FileHold) Get(id string) (time.Time, bool) { return h.mem.Get(id) }

func (h *FileHold) Set(id string, t time.Time) error {
	_ = h.mem.Set(id, t)
	return h.save()
}

func (h *FileHold) Clear(id string) error {
	if _, ok := h.mem.Get(id); !ok {
		return nil
	}
	_ = h.mem.Clear(id)
	return h.save()
}

func (h *FileHold) save() error {
	h.mem.mu.Lock()
	b, err := json.MarshalIndent(h.mem.m, "", "  ")
	h.mem.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(h.path), 0o755); err != nil {
		return err
	}
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, h.path)
}

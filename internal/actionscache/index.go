package actionscache

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Students-of-Local/tentmaker/internal/config"
)

const indexName = "index.json"

var (
	fileRe   = regexp.MustCompile(`^e-[0-9a-f]{32}$`)
	uploadRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// entry is one committed cache entry. Its data is the file File in the
// repo's actions folder, written once and never changed.
type entry struct {
	ID      int64     `json:"id"`
	Scope   string    `json:"scope"`
	Key     string    `json:"key"`
	Version string    `json:"version"`
	File    string    `json:"file"`
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256"`
	Created time.Time `json:"created"`
	// Used is when a restore last matched the entry; zero means never.
	Used time.Time `json:"used,omitzero"`
}

// index is index.json in a repo's actions folder.
type index struct {
	Next    int64   `json:"next"`
	Entries []entry `json:"entries"`
}

// loadIndex reads a repo's index. A missing one is empty; one that can't be
// parsed is empty too (its files are then unreachable and leave with the
// repo when it is evicted).
func loadIndex(root *os.Root) (*index, error) {
	data, err := root.ReadFile(indexName)
	if errors.Is(err, fs.ErrNotExist) {
		return &index{Next: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	idx := &index{}
	if json.Unmarshal(data, idx) != nil {
		return &index{Next: 1}, nil
	}
	keep := idx.Entries[:0]
	for _, e := range idx.Entries {
		if fileRe.MatchString(e.File) && e.Size >= 0 {
			keep = append(keep, e)
		}
	}
	idx.Entries = keep
	if idx.Next < 1 {
		idx.Next = 1
	}
	return idx, nil
}

func (idx *index) save(root *os.Root) error {
	data, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return config.WriteAtomicIn(root, indexName, append(data, '\n'), 0o600)
}

func (idx *index) find(scope, key, version string) *entry {
	for i := range idx.Entries {
		e := &idx.Entries[i]
		if e.Scope == scope && e.Key == key && e.Version == version {
			return e
		}
	}
	return nil
}

func (idx *index) byFile(name string) *entry {
	for i := range idx.Entries {
		if idx.Entries[i].File == name {
			return &idx.Entries[i]
		}
	}
	return nil
}

// match finds what a restore gets, the way GitHub searches: in each scope
// in turn, the exact key, then each restore key as a prefix, newest first.
// The version (paths and compression) must always match.
func (idx *index) match(scopes []string, key string, restore []string, version string) *entry {
	for _, sc := range scopes {
		if e := idx.find(sc, key, version); e != nil {
			return e
		}
		// Search the first three choices separately. A late match for one
		// should cost the same regardless of the number of fallback keys.
		for _, prefix := range restore[:min(3, len(restore))] {
			var best *entry
			for i := range idx.Entries {
				e := &idx.Entries[i]
				if e.Scope == sc && e.Version == version && strings.HasPrefix(e.Key, prefix) && (best == nil || newer(e, best)) {
					best = e
				}
			}
			if best != nil {
				return best
			}
		}
		if len(restore) > 3 {
			if best := idx.fallback(sc, version, restore[3:]); best != nil {
				return best
			}
		}
	}
	return nil
}

func newer(e, best *entry) bool {
	order := e.Created.Compare(best.Created)
	return order > 0 || (order == 0 && e.ID > best.ID)
}

// Work in bounded batches. Keep only entries from this scope and version.
// Later batches can still improve the prefix priority or the timestamp.
func (idx *index) fallback(scope, version string, prefixes []string) *entry {
	var best *entry
	var eligible [256]*entry
	for start := 0; start < len(idx.Entries); start += len(eligible) {
		n := 0
		for i := start; i < min(start+len(eligible), len(idx.Entries)); i++ {
			e := &idx.Entries[i]
			if e.Scope == scope && e.Version == version {
				eligible[n] = e
				n++
			}
		}
		for j, prefix := range prefixes {
			var hit *entry
			for _, e := range eligible[:n] {
				// Restore keys often share a long platform or toolchain prefix.
				// Reject a different ending before comparing the full key.
				size := len(prefix)
				if len(e.Key) < size || (size >= 8 && e.Key[size-4:size] != prefix[size-4:]) {
					continue
				}
				if strings.HasPrefix(e.Key, prefix) && (hit == nil || newer(e, hit)) {
					hit = e
				}
			}
			if hit != nil {
				if best == nil || j+1 < len(prefixes) || newer(hit, best) {
					best = hit
				}
				prefixes = prefixes[:j+1]
				break
			}
		}
	}
	return best
}

package actionscache

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// Frozen prefix-by-prefix matcher from 782e49c, for equivalence and timing.
func (idx *index) matchPrior(scopes []string, key string, restore []string, version string) *entry {
	for _, sc := range scopes {
		if e := idx.find(sc, key, version); e != nil {
			return e
		}
		for _, rk := range restore {
			var best *entry
			for i := range idx.Entries {
				e := &idx.Entries[i]
				if e.Scope != sc || e.Version != version || !strings.HasPrefix(e.Key, rk) {
					continue
				}
				if best == nil || e.Created.After(best.Created) || (e.Created.Equal(best.Created) && e.ID > best.ID) {
					best = e
				}
			}
			if best != nil {
				return best
			}
		}
	}
	return nil
}

func TestMatchPriorities(t *testing.T) {
	idx := index{Entries: []entry{
		{Scope: "dev", Version: "v", Key: "go-arm-1", Created: time.Unix(1, 0), ID: 1},
		{Scope: "dev", Version: "v", Key: "go-arm-2", Created: time.Unix(1, 0), ID: 3},
		{Scope: "dev", Version: "v", Key: "go-x64", Created: time.Unix(2, 0), ID: 2},
		{Scope: "dev", Version: "other", Key: "go-arm-3", Created: time.Unix(3, 0), ID: 4},
		{Scope: "main", Version: "v", Key: "go-arm-4", Created: time.Unix(4, 0), ID: 5},
		{Scope: "private", Version: "v", Key: "go-arm-5", Created: time.Unix(5, 0), ID: 6},
	}}
	for _, tc := range []struct {
		prefix []string
		want   int64
	}{
		{[]string{"miss", "go-arm", "go"}, 3},
		{[]string{"miss", "go", "go-arm"}, 2},
		{[]string{"go-arm-1", "go"}, 1},
		{nil, 5},
	} {
		for range 2 {
			got := idx.match([]string{"dev", "main"}, "go-arm-4", tc.prefix, "v")
			if got == nil || got.ID != tc.want {
				t.Fatalf("%q: got %+v, want ID %d", tc.prefix, got, tc.want)
			}
			slices.Reverse(idx.Entries)
		}
	}
}

func TestLastEntrySecondPrefix(t *testing.T) {
	var idx index
	for i := range 2048 {
		idx.Entries = append(idx.Entries, entry{ID: int64(i), Scope: "main", Version: "v", Key: fmt.Sprintf("go-%04d", i)})
	}
	prefixes := []string{"miss", "go-2047", "x", "y", "z", "a", "b", "c", "d", "e"}
	if got := idx.match([]string{"main"}, "new", prefixes, "v"); got != &idx.Entries[2047] {
		t.Fatalf("missed final entry, got %+v", got)
	}
}

func TestMatchEquivalent(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	scopes := []string{"main", "dev", "other"}
	keys := []string{"go", "go-linux", "go-linux-arm", "go-linux-x86", "go-mac", "js"}
	prefixes := append(keys, "missing", "go-")
	pick := func(ss []string) string { return ss[r.IntN(len(ss))] }
	for n := range 5000 {
		var idx index
		for range r.IntN(48) {
			idx.Entries = append(idx.Entries, entry{
				Scope: pick(scopes), Key: pick(keys), Version: pick([]string{"a", "b"}),
				ID: r.Int64N(8), Created: time.Unix(r.Int64N(3), 0),
			})
		}
		order := []string{pick(scopes), pick(scopes)}
		restore := make([]string, r.IntN(maxRestore+1))
		for i := range restore {
			restore[i] = pick(prefixes)
		}
		key := pick([]string{"missing", "go", "x"})
		got, want := idx.match(order, key, restore, "a"), idx.matchPrior(order, key, restore, "a")
		if got != want {
			t.Fatalf("case %d scopes %q key %q prefixes %q: got %+v want %+v", n, order, key, restore, got, want)
		}
	}
}

func BenchmarkIndexMatch(b *testing.B) {
	const version = "paths-zstd-v1"
	for _, mode := range []string{"mixed", "dense"} {
		idx := index{Entries: make([]entry, 2048)}
		for i := range idx.Entries {
			e := &idx.Entries[i]
			e.ID = int64(i)
			e.Scope = "refs/heads/main"
			e.Version = version
			if mode == "mixed" {
				if i%8 != 0 {
					e.Scope = fmt.Sprintf("refs/heads/topic-%d", i%8)
				}
				if i%7 == 0 {
					e.Version = "paths-zstd-v2"
				}
			}
			e.Key = fmt.Sprintf("linux-amd64-go-1.25-%016x", i)
			e.Created = time.Unix(int64(i), 0)
		}
		scopes := []string{"refs/heads/main"}
		misses := make([]string, maxRestore)
		for i := range misses {
			misses[i] = fmt.Sprintf("linux-amd64-go-1.%d-", 26+i)
		}
		hit := "linux-amd64-go-1.25-"
		second := slices.Clone(misses)
		last := len(idx.Entries) - 1
		for idx.Entries[last].Scope != scopes[0] || idx.Entries[last].Version != version {
			last--
		}
		second[1] = idx.Entries[last].Key
		for _, tc := range []struct {
			name, key string
			restore   []string
		}{
			{"exact", idx.Entries[2000].Key, misses},
			{"one", "new", []string{hit}},
			{"three", "new", []string{misses[0], misses[1], hit}},
			{"first", "new", append([]string{hit}, misses[1:]...)},
			{"second", "new", second},
			{"last", "new", append(misses[:9:9], hit)},
			{"miss", "new", misses},
		} {
			for _, impl := range []struct {
				name  string
				match func([]string, string, []string, string) *entry
			}{
				{"prior", idx.matchPrior}, {"current", idx.match},
			} {
				b.Run(mode+"/"+tc.name+"/"+impl.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						impl.match(scopes, tc.key, tc.restore, version)
					}
				})
			}
		}
	}
}

func TestFallbackBatchPrecedence(t *testing.T) {
	idx := index{Entries: make([]entry, 600)}
	for i := range idx.Entries {
		idx.Entries[i] = entry{ID: int64(i), Key: "toolchain-2027-stable", Scope: "dev", Version: "v"}
	}
	idx.Entries[1].Key = "toolchain-2026-release"
	idx.Entries[513].Key = "toolchain-2026-debug"
	idx.Entries[590].Scope = "other"
	idx.Entries[590].Key = "toolchain-2026-foreign"
	for _, suffix := range []string{"toolchain-2026", "2026", "toolchain-2026-d", "x", ""} {
		restore := []string{"a", "b", "c", suffix, "toolchain-2027"}
		scopes := []string{"dev"}
		if got, want := idx.match(scopes, "missing", restore, "v"), idx.matchPrior(scopes, "missing", restore, "v"); got != want {
			t.Fatalf("prefix %s: got %v want %v", suffix, got, want)
		}
	}
}

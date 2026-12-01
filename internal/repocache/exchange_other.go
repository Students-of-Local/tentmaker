//go:build !linux

package repocache

// exchange swaps cp in for shared with two renames under the store's lock.
func exchange(shared, cp string) (string, error) { return swapByRename(shared, cp) }

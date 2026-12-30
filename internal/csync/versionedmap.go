package csync

import (
	"iter"
	"sync/atomic"
)

// NewVersionedMap creates a new versioned, thread-safe map.
func NewVersionedMap[K comparable, V any]() *VersionedMap[K, V] {
	return &VersionedMap[K, V]{
		m: NewMap[K, V](),
	}
}

// VersionedMap is a thread-safe map that keeps track of its version.
type VersionedMap[K comparable, V any] struct {
	m *Map[K, V]
	v atomic.Uint64

	// afterWrite is a test seam run after a write, before it is published.
	afterWrite func()
}

func (m *VersionedMap[K, V]) wrote() {
	if m.afterWrite != nil {
		m.afterWrite()
	}
}

// Get gets the value for the specified key from the map.
func (m *VersionedMap[K, V]) Get(key K) (V, bool) {
	return m.m.Get(key)
}

// Set sets the value for the specified key in the map and increments the version.
// The version is bumped under the map lock so a reader that sees the new
// content also sees the new version.
func (m *VersionedMap[K, V]) Set(key K, value V) {
	m.m.mu.Lock()
	defer m.m.mu.Unlock()
	m.m.inner[key] = value
	m.v.Add(1)
	m.wrote()
}

// Del deletes the specified key from the map and increments the version.
func (m *VersionedMap[K, V]) Del(key K) {
	m.m.mu.Lock()
	defer m.m.mu.Unlock()
	delete(m.m.inner, key)
	m.v.Add(1)
	m.wrote()
}

// Seq2 returns an iter.Seq2 that yields key-value pairs from the map.
func (m *VersionedMap[K, V]) Seq2() iter.Seq2[K, V] {
	return m.m.Seq2()
}

// Copy returns a copy of the inner map.
func (m *VersionedMap[K, V]) Copy() map[K]V {
	return m.m.Copy()
}

// Len returns the number of items in the map.
func (m *VersionedMap[K, V]) Len() int {
	return m.m.Len()
}

// Version returns the current version of the map.
func (m *VersionedMap[K, V]) Version() uint64 {
	return m.v.Load()
}

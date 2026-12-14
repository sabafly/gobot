/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package bbs

import "sync"

type keyedMutexEntry struct {
	mu   sync.Mutex
	refs int
}

// KeyedMutex provides reference-counted per-key mutual exclusion.
// The zero value is ready to use and must not be copied after first use.
type KeyedMutex[K comparable] struct {
	mu      sync.Mutex
	entries map[K]*keyedMutexEntry
}

// Lock acquires the mutex associated with key.
func (m *KeyedMutex[K]) Lock(key K) {
	m.mu.Lock()
	if m.entries == nil {
		m.entries = make(map[K]*keyedMutexEntry)
	}
	e, ok := m.entries[key]
	if !ok {
		e = &keyedMutexEntry{}
		m.entries[key] = e
	}
	e.refs++
	m.mu.Unlock()

	e.mu.Lock()
}

// Unlock releases the mutex associated with key and deletes the map entry
// once no goroutines hold or wait on key.
func (m *KeyedMutex[K]) Unlock(key K) {
	m.mu.Lock()
	e, ok := m.entries[key]
	if !ok {
		m.mu.Unlock()
		panic("bbs: unlock of unlocked KeyedMutex")
	}
	e.refs--
	if e.refs == 0 {
		delete(m.entries, key)
	}
	m.mu.Unlock()

	e.mu.Unlock()
}

// Len returns the number of currently active (held or waited-on) keys.
func (m *KeyedMutex[K]) Len() int {
	m.mu.Lock()
	n := len(m.entries)
	m.mu.Unlock()
	return n
}

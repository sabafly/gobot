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

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeyedMutex_ZeroValueAndCleanup(t *testing.T) {
	var km KeyedMutex[string]
	if got := km.Len(); got != 0 {
		t.Fatalf("expected zero-value Len() == 0, got %d", got)
	}

	km.Lock("alpha")
	if got := km.Len(); got != 1 {
		t.Fatalf("expected Len() == 1 while held, got %d", got)
	}
	km.Unlock("alpha")

	if got := km.Len(); got != 0 {
		t.Fatalf("expected Len() == 0 after unlock, got %d", got)
	}
	if len(km.entries) != 0 {
		t.Fatalf("expected len(entries) == 0 after unlock, got %d", len(km.entries))
	}
}

func TestKeyedMutex_MutualExclusionPerKey(t *testing.T) {
	var km KeyedMutex[int]
	const (
		numKeys    = 4
		goroutines = 16
		iters      = 50
	)

	var inCritical [numKeys]atomic.Int32
	var counters [numKeys]int
	var wg sync.WaitGroup

	for k := range numKeys {
		for range goroutines {
			wg.Add(1)
			go func(key int) {
				defer wg.Done()
				for range iters {
					km.Lock(key)
					if cur := inCritical[key].Add(1); cur != 1 {
						t.Errorf("key %d entered concurrently: inCritical=%d", key, cur)
					}
					counters[key]++
					inCritical[key].Add(-1)
					km.Unlock(key)
				}
			}(k)
		}
	}
	wg.Wait()

	for k := range numKeys {
		want := goroutines * iters
		if counters[k] != want {
			t.Fatalf("key %d counter = %d, want %d", k, counters[k], want)
		}
	}
	if got := km.Len(); got != 0 {
		t.Fatalf("expected Len() == 0 after all unlocks, got %d", got)
	}
	if len(km.entries) != 0 {
		t.Fatalf("expected len(entries) == 0 after all unlocks, got %d", len(km.entries))
	}
}

func TestKeyedMutex_ParallelDistinctKeys(t *testing.T) {
	var km KeyedMutex[int]

	key1Entered := make(chan struct{})
	key2Entered := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		km.Lock(1)
		defer km.Unlock(1)
		close(key1Entered)
		<-release
	}()
	go func() {
		defer wg.Done()
		<-key1Entered
		km.Lock(2)
		defer km.Unlock(2)
		close(key2Entered)
		<-release
	}()

	select {
	case <-key2Entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("distinct key 2 blocked while key 1 was held")
	}
	close(release)
	wg.Wait()

	if len(km.entries) != 0 {
		t.Fatalf("expected len(entries) == 0 after all unlocks, got %d", len(km.entries))
	}
}

func TestKeyedMutex_UnlockUnlockedPanics(t *testing.T) {
	var km KeyedMutex[string]
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic when unlocking unlocked key")
		}
	}()
	km.Unlock("missing")
}

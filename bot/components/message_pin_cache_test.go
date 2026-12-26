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
 *
 */

package components

import (
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

func TestMessagePinCache_BoundedEvictionAndTTL(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mc messagePinCache
	mc.maxEntries = 2
	mc.ttl = time.Minute
	mc.now = func() time.Time { return now }

	k1 := messagePinCacheKey{guildID: 1, channelID: 101}
	k2 := messagePinCacheKey{guildID: 1, channelID: 102}
	k3 := messagePinCacheKey{guildID: 2, channelID: 201}

	mc.set(k1, true, true, 0)
	mc.set(k2, false, true, 0)

	if hasPin, ok, _ := mc.get(k1); !ok || !hasPin {
		t.Fatalf("expected k1 hit=true, got ok=%v hasPin=%v", ok, hasPin)
	}
	if hasPin, ok, _ := mc.get(k2); !ok || hasPin {
		t.Fatalf("expected k2 negative hit=false, got ok=%v hasPin=%v", ok, hasPin)
	}

	// Inserting k3 beyond maxEntries=2 must evict oldest entry (k1).
	mc.set(k3, true, true, 0)
	if _, ok, _ := mc.get(k1); ok {
		t.Fatalf("expected k1 to be evicted when capacity exceeded")
	}
	if hasPin, ok, _ := mc.get(k2); !ok || hasPin {
		t.Fatalf("expected k2 to remain cached, got ok=%v hasPin=%v", ok, hasPin)
	}
	if hasPin, ok, _ := mc.get(k3); !ok || !hasPin {
		t.Fatalf("expected k3 to be cached, got ok=%v hasPin=%v", ok, hasPin)
	}

	// Advance clock past TTL: all entries must expire.
	now = now.Add(time.Minute)
	if _, ok, _ := mc.get(k2); ok {
		t.Fatalf("expected k2 to be expired after TTL")
	}
	if _, ok, _ := mc.get(k3); ok {
		t.Fatalf("expected k3 to be expired after TTL")
	}
}

func TestMessagePinCache_EvictByGuildAndStaleGenGuard(t *testing.T) {
	var mc messagePinCache
	mc.initLocked()

	g1c1 := messagePinCacheKey{guildID: 10, channelID: 1001}
	g1c2 := messagePinCacheKey{guildID: 10, channelID: 1002}
	g2c1 := messagePinCacheKey{guildID: 20, channelID: 2001}

	mc.set(g1c1, true, true, 0)
	mc.set(g1c2, false, true, 0)
	mc.set(g2c1, true, true, 0)

	// Simulate a cache miss read capturing generation before a concurrent mutation.
	_, _, staleGen := mc.get(messagePinCacheKey{guildID: 30, channelID: 3001})

	// Explicit mutation bumps generation.
	mc.evictByGuild(10)

	if _, ok, _ := mc.get(g1c1); ok {
		t.Fatalf("expected g1c1 evicted")
	}
	if _, ok, _ := mc.get(g1c2); ok {
		t.Fatalf("expected g1c2 evicted")
	}
	if hasPin, ok, _ := mc.get(g2c1); !ok || !hasPin {
		t.Fatalf("expected g2c1 preserved, got ok=%v hasPin=%v", ok, hasPin)
	}

	// Non-mutation cache-aside write with stale generation must be ignored.
	mc.set(g1c1, true, false, staleGen)
	if _, ok, _ := mc.get(g1c1); ok {
		t.Fatalf("expected stale cache-aside write to be rejected")
	}
}

func TestMessagePinCache_ConcurrentAccess(t *testing.T) {
	var mc messagePinCache
	mc.maxEntries = 64
	mc.ttl = time.Minute

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			gid := snowflake.ID(worker + 1)
			for i := range 200 {
				cid := snowflake.ID(worker*1000 + i)
				key := messagePinCacheKey{guildID: gid, channelID: cid}
				mc.set(key, i%2 == 0, true, 0)
				_, _, _ = mc.get(key)
				if i%10 == 0 {
					mc.invalidate(key)
				}
				if i%50 == 0 {
					mc.evictByGuild(gid)
				}
			}
		}(g)
	}
	wg.Wait()
}

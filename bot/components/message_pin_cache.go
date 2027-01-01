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
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
)

const (
	defaultMessagePinCacheMaxEntries = 4096
	defaultMessagePinCacheTTL        = 2 * time.Minute
)

type messagePinCacheKey struct {
	guildID   snowflake.ID
	channelID snowflake.ID
}

type messagePinCacheEntry struct {
	key       messagePinCacheKey
	hasPin    bool
	expiresAt time.Time
}

// messagePinCache is a bounded, concurrency-safe TTL cache with negative entries
// for message_pins presence keyed by (guild_id, channel_id).
type messagePinCache struct {
	mu         sync.RWMutex
	entries    map[messagePinCacheKey]*list.Element
	order      list.List // front = oldest / earliest-expiring, back = newest
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	gen        uint64
}

func (mc *messagePinCache) initLocked() {
	if mc.entries == nil {
		mc.entries = make(map[messagePinCacheKey]*list.Element)
	}
	if mc.maxEntries <= 0 {
		mc.maxEntries = defaultMessagePinCacheMaxEntries
	}
	if mc.ttl <= 0 {
		mc.ttl = defaultMessagePinCacheTTL
	}
	if mc.now == nil {
		mc.now = time.Now
	}
}

func (mc *messagePinCache) nowTime() time.Time {
	if mc.now != nil {
		return mc.now()
	}
	return time.Now()
}

// get returns the cached presence, whether it was a valid hit, and the current
// mutation generation so a caller that misses can avoid overwriting newer mutations.
func (mc *messagePinCache) get(key messagePinCacheKey) (hasPin bool, ok bool, gen uint64) {
	mc.mu.RLock()
	gen = mc.gen
	elem, exists := mc.entries[key]
	if !exists {
		mc.mu.RUnlock()
		return false, false, gen
	}
	entry := elem.Value.(*messagePinCacheEntry)
	if !mc.nowTime().Before(entry.expiresAt) {
		mc.mu.RUnlock()
		return false, false, gen
	}
	hasPin = entry.hasPin
	mc.mu.RUnlock()
	return hasPin, true, gen
}

func (mc *messagePinCache) set(key messagePinCacheKey, hasPin bool, explicitMutation bool, expectedGen uint64) {
	mc.mu.Lock()
	defer mc.mu.Unlock()

	mc.initLocked()
	if explicitMutation {
		mc.gen++
	} else if mc.gen != expectedGen {
		return
	}

	now := mc.now()
	expiresAt := now.Add(mc.ttl)

	if elem, exists := mc.entries[key]; exists {
		entry := elem.Value.(*messagePinCacheEntry)
		entry.hasPin = hasPin
		entry.expiresAt = expiresAt
		mc.order.MoveToBack(elem)
		return
	}

	// Evict expired entries from the front first.
	for front := mc.order.Front(); front != nil; {
		next := front.Next()
		entry := front.Value.(*messagePinCacheEntry)
		if now.Before(entry.expiresAt) {
			break
		}
		mc.order.Remove(front)
		delete(mc.entries, entry.key)
		front = next
	}

	// Enforce bounded capacity by evicting the oldest entry if still full.
	for len(mc.entries) >= mc.maxEntries {
		front := mc.order.Front()
		if front == nil {
			break
		}
		entry := front.Value.(*messagePinCacheEntry)
		mc.order.Remove(front)
		delete(mc.entries, entry.key)
	}

	entry := &messagePinCacheEntry{
		key:       key,
		hasPin:    hasPin,
		expiresAt: expiresAt,
	}
	elem := mc.order.PushBack(entry)
	mc.entries[key] = elem
}

func (mc *messagePinCache) invalidate(key messagePinCacheKey) {
	mc.mu.Lock()
	mc.gen++
	if elem, exists := mc.entries[key]; exists {
		mc.order.Remove(elem)
		delete(mc.entries, key)
	}
	mc.mu.Unlock()
}

func (mc *messagePinCache) evictByGuild(guildIDs ...snowflake.ID) {
	if len(guildIDs) == 0 {
		return
	}
	mc.mu.Lock()
	mc.gen++
	if len(mc.entries) > 0 {
		if len(guildIDs) == 1 {
			target := guildIDs[0]
			for key, elem := range mc.entries {
				if key.guildID == target {
					mc.order.Remove(elem)
					delete(mc.entries, key)
				}
			}
		} else {
			targets := make(map[snowflake.ID]struct{}, len(guildIDs))
			for _, id := range guildIDs {
				targets[id] = struct{}{}
			}
			for key, elem := range mc.entries {
				if _, ok := targets[key.guildID]; ok {
					mc.order.Remove(elem)
					delete(mc.entries, key)
				}
			}
		}
	}
	mc.mu.Unlock()
}

// HasMessagePin reports whether a message pin exists for (guildID, channelID),
// using a bounded TTL cache with negative entries to avoid DB queries on hot paths.
func (c *Components) HasMessagePin(ctx context.Context, guildID, channelID snowflake.ID) (bool, error) {
	if c == nil || c.gormDb == nil || c.gormDb.DB == nil || guildID == 0 || channelID == 0 {
		return false, nil
	}
	key := messagePinCacheKey{guildID: guildID, channelID: channelID}
	if hasPin, ok, gen := c.pinCache.get(key); ok {
		return hasPin, nil
	} else {
		if ctx == nil {
			ctx = context.Background()
		}
		var row struct {
			ID uuid.UUID
		}
		err := c.gormDb.DB.WithContext(ctx).
			Model(&models.MessagePin{}).
			Select("id").
			Where("guild_id = ? AND channel_id = ?", guildID, channelID).
			Take(&row).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				c.pinCache.set(key, false, false, gen)
				return false, nil
			}
			return false, err
		}
		c.pinCache.set(key, true, false, gen)
		return true, nil
	}
}

// SetMessagePinPresence updates the cached pin presence state for (guildID, channelID).
func (c *Components) SetMessagePinPresence(guildID, channelID snowflake.ID, hasPin bool) {
	if c == nil || guildID == 0 || channelID == 0 {
		return
	}
	c.pinCache.set(messagePinCacheKey{guildID: guildID, channelID: channelID}, hasPin, true, 0)
}

// InvalidateMessagePinPresence removes the cached pin presence entry for (guildID, channelID).
func (c *Components) InvalidateMessagePinPresence(guildID, channelID snowflake.ID) {
	if c == nil || guildID == 0 || channelID == 0 {
		return
	}
	c.pinCache.invalidate(messagePinCacheKey{guildID: guildID, channelID: channelID})
}

// EvictMessagePinPresenceByGuild removes all cached pin presence entries for the given guild IDs.
func (c *Components) EvictMessagePinPresenceByGuild(guildIDs ...snowflake.ID) {
	if c == nil || len(guildIDs) == 0 {
		return
	}
	c.pinCache.evictByGuild(guildIDs...)
}

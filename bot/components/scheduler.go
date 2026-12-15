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
	"context"
	"log/slog"
	"time"

	"github.com/disgoorg/disgo/bot"
)

type SchedulerFunc func(c *Components, client *bot.Client) error

type Scheduler struct {
	Duration time.Duration
	Worker   SchedulerFunc
}

func recoverSchedule() {
	if v := recover(); v != nil {
		slog.Error("recovered from panic", slog.Any("value", v))
	}
}

func nextMinuteDelay(now time.Time) time.Duration {
	next := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute()+1, 0, 0, now.Location())
	return next.Sub(now)
}

func execSchedule(c *Components, client *bot.Client, s Scheduler) {
	execScheduleWithDelay(c, client, s, nextMinuteDelay(time.Now()))
}

func execScheduleWithDelay(c *Components, client *bot.Client, s Scheduler, initialDelay time.Duration) {
	ctx := context.Background()
	if c != nil && c.Ctx() != nil {
		ctx = c.Ctx()
	}
	if s.Duration <= 0 || ctx.Err() != nil {
		return
	}

	if initialDelay > 0 {
		timer := time.NewTimer(initialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	t := time.NewTicker(s.Duration)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		doSchedule(c, client, s)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func doSchedule(c *Components, client *bot.Client, s Scheduler) {
	defer recoverSchedule()
	// slog.Debug("Executing scheduled task", "duration", s.Duration)
	if err := s.Worker(c, client); err != nil {
		slog.Error("コンポーネント処理中にエラーが発生しました", "err", err)
		return
	}
	// slog.Debug("Scheduled task completed", "duration", s.Duration)
}

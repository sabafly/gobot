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
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
)

func TestExecSchedule_CancelDuringInitialWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := New(ctx, Config{}, nil)

	var runs atomic.Int32
	s := Scheduler{
		Duration: time.Hour,
		Worker: func(_ *Components, _ *bot.Client) error {
			runs.Add(1)
			return nil
		},
	}

	c.schedulerWG.Go(func() {
		execScheduleWithDelay(c, nil, s, time.Minute)
	})

	cancel()

	done := make(chan struct{})
	go func() {
		c.WaitSchedulers()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for scheduler to exit during initial wait")
	}

	if got := runs.Load(); got != 0 {
		t.Fatalf("expected worker not to run when canceled during initial wait, got %d runs", got)
	}
}

func TestExecSchedule_CancelDuringTickerLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := New(ctx, Config{}, nil)

	ran := make(chan struct{}, 1)
	var runs atomic.Int32
	s := Scheduler{
		Duration: time.Hour,
		Worker: func(_ *Components, _ *bot.Client) error {
			runs.Add(1)
			select {
			case ran <- struct{}{}:
			default:
			}
			return nil
		},
	}

	c.schedulerWG.Go(func() {
		execScheduleWithDelay(c, nil, s, 0)
	})

	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first scheduled execution")
	}

	cancel()

	done := make(chan struct{})
	go func() {
		c.WaitSchedulers()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for scheduler to exit during ticker loop")
	}

	if got := runs.Load(); got != 1 {
		t.Fatalf("expected worker to run once before cancellation, got %d runs", got)
	}
}

func TestComponents_StartSchedulerTracksWaitGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := New(ctx, Config{}, nil)

	s := Scheduler{
		Duration: time.Hour,
		Worker: func(_ *Components, _ *bot.Client) error {
			return nil
		},
	}

	c.startScheduler(nil, s)
	cancel()

	done := make(chan struct{})
	go func() {
		c.WaitSchedulers()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for startScheduler goroutine to exit")
	}
}

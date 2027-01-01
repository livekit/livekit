// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

func TestRoomNameLocksOtherNamesDoNotWait(t *testing.T) {
	locks := newRoomNameLocks(10)
	unlockA, err := locks.lock(context.Background(), "a", true)
	require.NoError(t, err)
	defer unlockA()

	got := make(chan error, 1)
	go func() {
		unlockB, err := locks.lock(context.Background(), "b", true)
		if err == nil {
			unlockB()
		}
		got <- err
	}()
	select {
	case err := <-got:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a lock of another name waited for a held lock")
	}
}

func TestRoomNameLocksSameNameWaits(t *testing.T) {
	locks := newRoomNameLocks(10)
	unlock, err := locks.lock(context.Background(), "a", true)
	require.NoError(t, err)

	// while the lock is held, another caller does not get it
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = locks.lock(ctx, "a", true)
	require.ErrorIs(t, err, context.Canceled)

	unlock()
	unlock() // releasing twice is harmless

	unlock, err = locks.lock(context.Background(), "a", true)
	require.NoError(t, err)
	unlock()
}

func TestRoomNameLocksAreDroppedWhenUnused(t *testing.T) {
	locks := newRoomNameLocks(10)
	require.Zero(t, locks.size())

	unlock, err := locks.lock(context.Background(), "a", true)
	require.NoError(t, err)
	require.Equal(t, 1, locks.size())

	// a caller that gives up while it waits does not leave a lock behind, and does not drop the one
	// that is held
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = locks.lock(ctx, "a", true)
	require.Error(t, err)
	require.Equal(t, 1, locks.size())

	unlock()
	require.Zero(t, locks.size())
}

func TestRoomNameLocksLimit(t *testing.T) {
	locks := newRoomNameLocks(2)
	unlockA, err := locks.lock(context.Background(), "a", true)
	require.NoError(t, err)
	unlockB, err := locks.lock(context.Background(), "b", true)
	require.NoError(t, err)

	_, err = locks.lock(context.Background(), "c", true)
	require.ErrorIs(t, err, ErrTooManyRoomLocks)
	require.Equal(t, 2, locks.size(), "a refused lock must not be counted")

	// a name that has a lock is not refused: it waits like any other caller
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = locks.lock(ctx, "a", true)
	require.ErrorIs(t, err, context.Canceled)

	// a teardown is never refused
	unlockC, err := locks.lock(context.Background(), "c", false)
	require.NoError(t, err)
	require.Equal(t, 3, locks.size())
	unlockC()

	// a lock can be created again once another is dropped
	unlockA()
	unlockC, err = locks.lock(context.Background(), "c", true)
	require.NoError(t, err)
	unlockC()
	unlockB()
	require.Zero(t, locks.size())
}

func TestRoomNameLocksExcludeSameName(t *testing.T) {
	locks := newRoomNameLocks(10)
	names := []livekit.RoomName{"a", "b", "c"}
	// one counter per name, made up front: the map is only read while the goroutines run
	counters := map[livekit.RoomName]*int{}
	for _, name := range names {
		counters[name] = new(int)
	}

	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		name := names[i%len(names)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				unlock, err := locks.lock(context.Background(), name, true)
				require.NoError(t, err)
				// not synchronized by anything but the lock; -race reports a failure of it
				*counters[name]++
				unlock()
			}
		}()
	}
	wg.Wait()

	for _, name := range names {
		require.Equal(t, 20*50, *counters[name])
	}
	require.Zero(t, locks.size())
}

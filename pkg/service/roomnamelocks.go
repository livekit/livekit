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

	"github.com/livekit/protocol/livekit"
)

// maxRoomNameLocks is how many room names can have a lock at the same time. A name has a lock only
// while a create, repair or teardown of that room holds or waits for it.
var maxRoomNameLocks = 10_000

// roomNameLocks serialize, per room name, registering a room with tearing down a closed one. Every
// name has a lock of its own, so work on one room never waits for another room. A lock is reference
// counted: it is created by the first caller that asks for the name, shared by the callers that ask
// while it exists, and dropped when the last of them is done.
type roomNameLocks struct {
	mu    sync.Mutex
	locks map[livekit.RoomName]*roomNameLock
	max   int
}

type roomNameLock struct {
	held chan struct{} // holds one token while the lock is taken
	refs int           // callers that hold the lock or wait for it
}

func newRoomNameLocks(max int) *roomNameLocks {
	return &roomNameLocks{
		locks: make(map[livekit.RoomName]*roomNameLock),
		max:   max,
	}
}

// lock takes the lock of roomName, and returns the func that releases it. Callers queue for the lock
// in the order they asked for it, and give up when ctx is done. When limited is set and a lock would
// have to be created while max locks exist, it fails with ErrTooManyRoomLocks. A teardown is not
// limited: it is of a room that exists, and it must not be refused.
func (l *roomNameLocks) lock(ctx context.Context, roomName livekit.RoomName, limited bool) (unlock func(), err error) {
	l.mu.Lock()
	rl := l.locks[roomName]
	if rl == nil {
		if limited && len(l.locks) >= l.max {
			l.mu.Unlock()
			return nil, ErrTooManyRoomLocks
		}
		rl = &roomNameLock{held: make(chan struct{}, 1)}
		l.locks[roomName] = rl
	}
	rl.refs++
	l.mu.Unlock()

	select {
	case rl.held <- struct{}{}:
		return l.unlocker(roomName, rl), nil
	case <-ctx.Done():
		l.release(roomName, rl)
		return nil, ctx.Err()
	}
}

// tryLock lets a repair skip busy names without joining the queue.
func (l *roomNameLocks) tryLock(name livekit.RoomName) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks[name] != nil || len(l.locks) >= l.max {
		return nil, false
	}
	rl := &roomNameLock{held: make(chan struct{}, 1), refs: 1}
	rl.held <- struct{}{}
	l.locks[name] = rl
	return l.unlocker(name, rl), true
}

func (l *roomNameLocks) unlocker(name livekit.RoomName, rl *roomNameLock) func() {
	return sync.OnceFunc(func() {
		<-rl.held
		l.release(name, rl)
	})
}

func (l *roomNameLocks) release(roomName livekit.RoomName, rl *roomNameLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rl.refs--
	if rl.refs == 0 {
		delete(l.locks, roomName)
	}
}

// size is how many room names have a lock now.
func (l *roomNameLocks) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.locks)
}

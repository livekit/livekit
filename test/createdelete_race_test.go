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

package test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/routing"
)

func TestSingleNodeCreateRacesDelete(t *testing.T) {
	if testing.Short() {
		t.SkipNow()
		return
	}

	_, finish := setupSingleNodeTest("CreateRacesDelete")
	defer finish()

	createRacesDelete(t, nil)
}

func TestMultiNodeCreateRacesDelete(t *testing.T) {
	if testing.Short() {
		t.SkipNow()
		return
	}

	_, _, finish := setupMultiNodeTest("CreateRacesDelete")
	defer finish()

	rc := redisClient()
	defer rc.Close()
	createRacesDelete(t, func(name string) bool {
		return rc.HExists(context.Background(), routing.NodeRoomKey, name).Val()
	})
}

// createRacesDelete issues CreateRoom and DeleteRoom for the same room at nearly the same time.
// Either order is acceptable: the room is gone, or it exists. What is not acceptable is a
// half-deleted room: CreateRoom answers OK but the room is never listed, and keeps answering OK
// without ever being listed, because the teardown of the deleted room wiped the store entry of the
// room that replaced it.
//
// hasNodeEntry, when set, tells whether the room has an entry that names the node that hosts it. On
// several nodes, a room that exists must have one, or a join picks a node afresh and can pick another
// one than the node that hosts the room.
func createRacesDelete(t *testing.T, hasNodeEntry func(name string) bool) {
	ctx := contextWithToken(createRoomToken())
	listCtx := contextWithToken(listRoomToken())

	listed := func(name string) bool {
		res, err := roomClient.ListRooms(listCtx, &livekit.ListRoomsRequest{Names: []string{name}})
		if err != nil {
			t.Errorf("room %q: ListRooms failed: %v", name, err)
			return true // already reported
		}
		return len(res.Rooms) > 0
	}

	// the delay of the create relative to the delete, in microseconds; negative delays the delete
	delays := []int{-2000, -1000, 0, 500, 1000, 2000, 3000, 4000}
	const rounds = 40

	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range rounds * len(delays) {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			name := fmt.Sprintf("race-%d-%d", time.Now().UnixNano(), i)
			delay := time.Duration(delays[i%len(delays)]) * time.Microsecond

			_, err := roomClient.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
			if !assertNoError(t, err) {
				return
			}

			var createErr error
			var race sync.WaitGroup
			race.Add(2)
			start := make(chan struct{})
			go func() {
				defer race.Done()
				<-start
				if delay < 0 {
					time.Sleep(-delay)
				}
				// the delete may lose to the create and find nothing to delete
				_, _ = roomClient.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: name})
			}()
			go func() {
				defer race.Done()
				<-start
				if delay > 0 {
					time.Sleep(delay)
				}
				_, createErr = roomClient.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
			}()
			close(start)
			race.Wait()

			// the racing create answered OK: if the room exists now, it must be routed to its node
			if createErr == nil && hasNodeEntry != nil && listed(name) && !hasNodeEntry(name) {
				t.Errorf("room %q: the room exists after a racing create, but no node is recorded for it", name)
			}

			// a create after both calls have returned must leave a listed room, whatever the race did
			_, err = roomClient.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
			if !assertNoError(t, err) {
				return
			}
			if !listed(name) {
				t.Errorf("room %q: CreateRoom answered OK after a racing delete, but the room is not listed", name)
			}
			_, _ = roomClient.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: name})
		}()
	}
	wg.Wait()
}

func assertNoError(t *testing.T, err error) bool {
	t.Helper()
	if err != nil {
		t.Errorf("unexpected error: %v", err)
		return false
	}
	return true
}

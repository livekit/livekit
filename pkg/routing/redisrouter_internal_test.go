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

package routing

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

func TestRedisRouterClaimNodeForRoom(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = rc.Close() })
	if err := rc.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis is not available: %v", err)
	}

	router := NewRedisRouter(&LocalRouter{}, rc, nil)
	ctx := context.Background()
	room := livekit.RoomName(fmt.Sprintf("claim-%s", t.Name()))
	t.Cleanup(func() { rc.HDel(context.Background(), NodeRoomKey, string(room)) })
	rc.HDel(ctx, NodeRoomKey, string(room))

	// many nodes claim the same room at once: exactly one wins, and every caller learns who
	const nodes = 16
	holders := make([]livekit.NodeID, nodes)
	var wg sync.WaitGroup
	for i := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			holder, err := router.ClaimNodeForRoom(ctx, room, livekit.NodeID(fmt.Sprintf("node-%d", i)))
			assert.NoError(t, err)
			holders[i] = holder
		}()
	}
	wg.Wait()

	winner, err := rc.HGet(ctx, NodeRoomKey, string(room)).Result()
	require.NoError(t, err)
	won := 0
	for i, holder := range holders {
		require.Equal(t, livekit.NodeID(winner), holder)
		if holder == livekit.NodeID(fmt.Sprintf("node-%d", i)) {
			won++
		}
	}
	require.Equal(t, 1, won)

	// a later claim leaves the entry alone
	holder, err := router.ClaimNodeForRoom(ctx, room, "late-node")
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID(winner), holder)

	// once the entry is gone, the next claim wins
	require.NoError(t, router.ClearRoomState(ctx, room))
	holder, err = router.ClaimNodeForRoom(ctx, room, "late-node")
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("late-node"), holder)
}

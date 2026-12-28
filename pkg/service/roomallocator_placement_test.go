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

package service_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/service"
)

// slowNode is one node's router: it lists only itself, so its allocator places rooms on it, and
// it answers a room lookup after a delay, as a slow Redis round trip would. When pause is set, a
// lookup that found no record waits for it to be closed before answering.
type slowNode struct {
	routing.Router
	self            *livekit.Node
	node            *routing.LocalNodeImpl
	delay           time.Duration
	pause, lookedUp chan struct{}
}

func (n *slowNode) ListNodes() ([]*livekit.Node, error) {
	return []*livekit.Node{n.node.Clone()}, nil
}

func (n *slowNode) GetNodeForRoom(ctx context.Context, roomName livekit.RoomName) (*livekit.Node, error) {
	node, err := n.Router.GetNodeForRoom(ctx, roomName)
	time.Sleep(n.delay)
	if n.pause != nil && err != nil {
		n.lookedUp <- struct{}{}
		select {
		case <-n.pause:
		case <-time.After(10 * time.Second):
		}
	}
	return node, err
}

func slowNodeOn(t *testing.T, rc redis.UniversalClient, delay time.Duration) *slowNode {
	t.Helper()
	node, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	r := routing.NewRedisRouter(routing.NewLocalRouter(node, nil, nil, config.NodeStatsConfig{}), rc, nil)
	require.NoError(t, r.RegisterNode())
	// the node stays available, as its stats updates would keep it
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				node.SetStats(&livekit.NodeStats{UpdatedAt: time.Now().Unix()})
				_ = r.RegisterNode()
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		_ = r.UnregisterNode()
	})
	return &slowNode{Router: r, self: node.Clone(), node: node, delay: delay}
}

func allocatorOn(t *testing.T, n routing.Router, rc redis.UniversalClient) service.RoomAllocator {
	t.Helper()
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	allocator, err := service.NewRoomAllocator(conf, n, service.NewRedisStore(rc))
	require.NoError(t, err)
	return allocator
}

// Two joins for an unplaced room, through two nodes at once, must end with both joins seeing
// the same node for the room, and that node one of the two.
func TestConcurrentPlacementsAgreeOnTheRoomsNode(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)

	nodes := []*slowNode{slowNodeOn(t, rc, 50*time.Millisecond), slowNodeOn(t, rc, 150*time.Millisecond)}
	allocators := []service.RoomAllocator{allocatorOn(t, nodes[0], rc), allocatorOn(t, nodes[1], rc)}
	for round := 0; round < 5; round++ {
		room := livekit.RoomName(guid.New("RM_"))

		errs := make([]error, len(nodes))
		seen := make([]string, len(nodes))
		var wg sync.WaitGroup
		for i := range nodes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if errs[i] = allocators[i].SelectRoomNode(ctx, room, ""); errs[i] != nil {
					return
				}
				// the node this join's signal goes to (RTCService.startConnection)
				seen[i], errs[i] = rc.HGet(ctx, routing.NodeRoomKey, string(room)).Result()
			}()
		}
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "round %d: join %d", round, i)
		}
		require.Contains(t, []string{nodes[0].self.Id, nodes[1].self.Id}, seen[0], "round %d: the room is on no node", round)
		require.Equal(t, seen[0], seen[1], "round %d: the joins went to different nodes", round)
	}
}

// A join that looked the room up before another placed it must not overwrite that placement,
// however long it was held up.
func TestPlacementKeepsAPlacementMadeSinceItsLookup(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	room := livekit.RoomName(guid.New("RM_"))

	a, b := slowNodeOn(t, rc, 0), slowNodeOn(t, rc, 0)
	a.pause = make(chan struct{})
	a.lookedUp = make(chan struct{}, 1)
	resume := sync.OnceFunc(func() { close(a.pause) })
	defer resume()
	aDone := make(chan error, 1)
	allocator := allocatorOn(t, a, rc)
	go func() { aDone <- allocator.SelectRoomNode(ctx, room, "") }()

	// a has looked the room up and found no record; b places the room meanwhile
	select {
	case <-a.lookedUp:
	case <-time.After(5 * time.Second):
		t.Fatal("held-up join did not look up the room")
	}
	require.NoError(t, allocatorOn(t, b, rc).SelectRoomNode(ctx, room, ""))
	placed, err := rc.HGet(ctx, routing.NodeRoomKey, string(room)).Result()
	require.NoError(t, err)
	require.Equal(t, b.self.Id, placed)

	resume()
	require.NoError(t, <-aDone)
	recorded, err := rc.HGet(ctx, routing.NodeRoomKey, string(room)).Result()
	require.NoError(t, err)
	require.Equal(t, b.self.Id, recorded, "the held-up join overwrote the room's placement")
}

// Joins for a room already on an available node all go through at once, however slow the
// lookup is.
func TestJoinBurstForAPlacedRoomSucceeds(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	room := livekit.RoomName(guid.New("RM_"))

	n := slowNodeOn(t, rc, 50*time.Millisecond)
	allocator := allocatorOn(t, n, rc)
	require.NoError(t, allocator.SelectRoomNode(ctx, room, ""))

	const joins = 128
	errs := make([]error, joins)
	var wg sync.WaitGroup
	for i := range joins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = allocator.SelectRoomNode(ctx, room, "")
		}()
	}
	wg.Wait()
	var failed []error
	for _, err := range errs {
		if err != nil {
			failed = append(failed, err)
		}
	}
	require.Empty(t, failed, "%d of %d joins failed", len(failed), joins)
}

// A route can outlive its node entry. Replacing it still requires the
// exact node that the allocator observed.
func TestPlacementReplacesOnlyTheMissingNode(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	n := slowNodeOn(t, rc, 0)
	room := livekit.RoomName(guid.New("RM_"))
	require.NoError(t, n.SetNodeForRoom(ctx, room, "gone"))
	require.NoError(t, allocatorOn(t, n, rc).SelectRoomNode(ctx, room, ""))
	require.Equal(t, n.self.Id, rc.HGet(ctx, routing.NodeRoomKey, string(room)).Val())
	holder, err := n.CompareAndSetNodeForRoom(ctx, room, "gone", "late")
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID(n.self.Id), holder)
	require.Equal(t, n.self.Id, rc.HGet(ctx, routing.NodeRoomKey, string(room)).Val())
}

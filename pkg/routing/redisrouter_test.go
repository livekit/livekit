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

package routing_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
)

func TestRedisRouterGetOrClaimNodeForRoom(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = rc.Close() })
	if err := rc.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis is not available: %v", err)
	}

	node, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	router := routing.NewRedisRouter(routing.NewLocalRouter(node, nil, nil, config.NodeStatsConfig{}), rc, nil)
	ctx := context.Background()
	room := livekit.RoomName(fmt.Sprintf("claim-%s", t.Name()))
	t.Cleanup(func() { rc.HDel(context.Background(), routing.NodeRoomKey, string(room)) })
	rc.HDel(ctx, routing.NodeRoomKey, string(room))

	// many nodes claim the same room at once: exactly one wins, and every caller learns who
	const nodes = 16
	holders := make([]livekit.NodeID, nodes)
	var wg sync.WaitGroup
	for i := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			holder, err := router.GetOrClaimNodeForRoom(ctx, room, livekit.NodeID(fmt.Sprintf("node-%d", i)))
			assert.NoError(t, err)
			holders[i] = holder
		}()
	}
	wg.Wait()

	winner, err := rc.HGet(ctx, routing.NodeRoomKey, string(room)).Result()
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
	holder, err := router.GetOrClaimNodeForRoom(ctx, room, "late-node")
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID(winner), holder)

	// once the entry is gone, the next claim wins
	require.ErrorIs(t, router.ClearRoomState(ctx, room, ""), routing.ErrRoomNotOnThisNode)
	node.SetNodeID(livekit.NodeID(winner))
	require.NoError(t, router.ClearRoomState(ctx, room, ""))
	holder, err = router.GetOrClaimNodeForRoom(ctx, room, "late-node")
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("late-node"), holder)
}

// TestRedisRouterCreateRoomFollowsTheRoomToAnotherNode checks that when the node a create was sent
// to says that another node holds the room, CreateRoom looks the node up again and sends the create
// there, instead of asking the first node again.
func TestRedisRouterCreateRoomFollowsTheRoomToAnotherNode(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	t.Cleanup(func() { _ = rc.Close() })
	ctx := context.Background()
	if err := rc.Ping(ctx).Err(); err != nil {
		t.Skipf("redis is not available: %v", err)
	}

	room := livekit.RoomName(fmt.Sprintf("follow-%s", t.Name()))
	t.Cleanup(func() {
		rc.HDel(context.Background(), routing.NodeRoomKey, string(room))
		rc.HDel(context.Background(), routing.NodesKey, "node-a", "node-b")
	})
	for _, id := range []string{"node-a", "node-b"} {
		data, err := proto.Marshal(&livekit.Node{Id: id})
		require.NoError(t, err)
		require.NoError(t, rc.HSet(ctx, routing.NodesKey, id, data).Err())
	}
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, string(room), "node-a").Err())

	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)

	var asked []livekit.NodeID
	client := &routingfakes.FakeRoomManagerClient{}
	client.CreateRoomStub = func(_ context.Context, nodeID livekit.NodeID, req *livekit.CreateRoomRequest, _ ...psrpc.RequestOption) (*livekit.Room, error) {
		asked = append(asked, nodeID)
		if nodeID == "node-a" {
			// another node took the room while node-a waited for the teardown
			require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, string(room), "node-b").Err())
			return nil, routing.ErrRoomOnOtherNode
		}
		return &livekit.Room{Name: req.Name, Sid: "RM_new"}, nil
	}
	router := routing.NewRedisRouter(routing.NewLocalRouter(node, nil, client, config.NodeStatsConfig{}), rc, nil)

	res, err := router.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(room)})
	require.NoError(t, err)
	require.Equal(t, "RM_new", res.Sid)
	require.Equal(t, []livekit.NodeID{"node-a", "node-b"}, asked)

	// When every node it asks refuses, it gives up after CreateRoomNodeAttempts asks. The room's entry
	// names node-b, and a refusal here does not change it, so each ask goes to node-b.
	asked = nil
	client.CreateRoomStub = func(_ context.Context, nodeID livekit.NodeID, _ *livekit.CreateRoomRequest, _ ...psrpc.RequestOption) (*livekit.Room, error) {
		asked = append(asked, nodeID)
		return nil, routing.ErrRoomOnOtherNode
	}
	_, err = router.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(room)})
	require.ErrorIs(t, err, routing.ErrRoomClaimed)
	require.Equal(t, []livekit.NodeID{"node-b", "node-b", "node-b"}, asked)
}

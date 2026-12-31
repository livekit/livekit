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
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
)

func redisRouterOn(t *testing.T, rc redis.UniversalClient, nodeID livekit.NodeID) routing.Router {
	t.Helper()
	node, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	node.SetNodeID(nodeID)
	return routing.NewRedisRouter(routing.NewLocalRouter(node, nil, nil, config.NodeStatsConfig{}), rc, nil)
}

func TestReassertRoomNodeKeepsAnotherNodesRecord(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	room := livekit.RoomName(guid.New("RM_"))
	t.Cleanup(func() { rc.HDel(context.Background(), routing.NodeRoomKey, string(room)) })
	a := redisRouterOn(t, rc, "ND_a")
	b := redisRouterOn(t, rc, "ND_b")

	owner, recorded, err := a.ReassertRoomNode(ctx, room)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_a"), owner, "an absent record is recorded")
	require.True(t, recorded)

	owner, recorded, err = a.ReassertRoomNode(ctx, room)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_a"), owner)
	require.False(t, recorded, "an existing record of this node's is recorded again")

	owner, recorded, err = b.ReassertRoomNode(ctx, room)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_a"), owner, "another node's record is kept")
	require.False(t, recorded)
	require.Equal(t, "ND_a", rc.HGet(ctx, routing.NodeRoomKey, string(room)).Val())
}

func TestTakeOverRoomNodeReplacesOnlyTheNamedNode(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	room := livekit.RoomName(guid.New("RM_"))
	t.Cleanup(func() { rc.HDel(context.Background(), routing.NodeRoomKey, string(room)) })
	b := redisRouterOn(t, rc, "ND_b")

	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, string(room), "ND_c").Err())
	owner, err := b.TakeOverRoomNode(ctx, room, "ND_a", true)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_c"), owner, "a record naming a third node is kept")

	owner, err = b.TakeOverRoomNode(ctx, room, "ND_c", true)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_b"), owner)
	require.Equal(t, "ND_b", rc.HGet(ctx, routing.NodeRoomKey, string(room)).Val())
}

func TestClearRoomStateClearsOnlyThisNodesRecord(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	room := livekit.RoomName(guid.New("RM_"))
	t.Cleanup(func() { rc.HDel(context.Background(), routing.NodeRoomKey, string(room)) })
	a := redisRouterOn(t, rc, "ND_a")
	b := redisRouterOn(t, rc, "ND_b")

	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, string(room), "ND_b").Err())
	require.ErrorIs(t, a.ClearRoomState(ctx, room, ""), routing.ErrRoomNotOnThisNode)
	recorded, err := rc.HGet(ctx, routing.NodeRoomKey, string(room)).Result()
	require.NoError(t, err)
	require.Equal(t, "ND_b", recorded, "another node's record was changed")

	require.NoError(t, b.ClearRoomState(ctx, room, ""))
	require.Equal(t, redis.Nil, rc.HGet(ctx, routing.NodeRoomKey, string(room)).Err(), "this node's record was kept")

	require.NoError(t, a.ClearRoomState(ctx, room, ""), "clearing an absent record")
}

func TestTakeoverAndConfirmationAreOrdered(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	room := livekit.RoomName(guid.New("RM_"))
	a := redisRouterOn(t, rc, "ND_a")
	b := redisRouterOn(t, rc, "ND_b")
	require.NoError(t, a.SetNodeForRoom(ctx, room, "ND_a"))

	// The grace period elapsed, but A confirmed after B's last observation.
	confirmed, err := b.IsRoomNodeConfirmed(ctx, room, "ND_a")
	require.NoError(t, err)
	require.False(t, confirmed)
	require.NoError(t, a.ConfirmRoomNode(ctx, room, time.Minute))
	owner, err := b.TakeOverRoomNode(ctx, room, "ND_a", true)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_a"), owner)
	require.ErrorIs(t, b.ConfirmRoomNode(ctx, room, time.Minute), routing.ErrRoomNotOnThisNode)

	// Unavailable owners can be replaced even while their confirmation lives.
	owner, err = b.TakeOverRoomNode(ctx, room, "ND_a", false)
	require.NoError(t, err)
	require.Equal(t, livekit.NodeID("ND_b"), owner)
	require.ErrorIs(t, a.ConfirmRoomNode(ctx, room, time.Minute), routing.ErrRoomNotOnThisNode)
	confirmed, err = b.IsRoomNodeConfirmed(ctx, room, "ND_a")
	require.NoError(t, err)
	require.False(t, confirmed)

	// Neither takeover path may recreate a record cleared during cleanup.
	require.NoError(t, b.ClearRoomState(ctx, room, ""))
	for _, grace := range []bool{true, false} {
		owner, err = a.TakeOverRoomNode(ctx, room, "ND_b", grace)
		require.NoError(t, err)
		require.Empty(t, owner)
	}
	require.ErrorIs(t, rc.HGet(ctx, routing.NodeRoomKey, string(room)).Err(), redis.Nil)
}

func TestConfirmationRequiresCurrentRoute(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	name := livekit.RoomName(guid.New("RM_"))
	a := redisRouterOn(t, rc, "ND_a")
	require.NoError(t, a.SetNodeForRoom(ctx, name, "ND_a"))
	require.NoError(t, a.ConfirmRoomNode(ctx, name, time.Minute))
	require.NoError(t, a.SetNodeForRoom(ctx, name, "ND_b"))
	confirmed, err := a.IsRoomNodeConfirmed(ctx, name, "ND_a")
	require.NoError(t, err)
	require.False(t, confirmed)
}

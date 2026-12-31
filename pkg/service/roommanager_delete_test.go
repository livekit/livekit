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

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

// afterClearRouter runs afterClear once the room's record is cleared, before ClearRoomState
// returns.
type afterClearRouter struct {
	routing.Router
	afterClear func()
}

func (r *afterClearRouter) ClearRoomState(ctx context.Context, roomName livekit.RoomName, token string) error {
	err := r.Router.ClearRoomState(ctx, roomName, token)
	if r.afterClear != nil {
		r.afterClear()
	}
	return err
}

func redisRouterFor(t *testing.T, rc redis.UniversalClient) (routing.Router, livekit.NodeID) {
	t.Helper()
	node, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	r := routing.NewRedisRouter(routing.NewLocalRouter(node, nil, nil, config.NodeStatsConfig{}), rc, nil)
	require.NoError(t, r.RegisterNode())
	t.Cleanup(func() { _ = r.UnregisterNode() })
	return r, node.NodeID()
}

// A node closing its room must not delete the state of a node the room was placed on after the
// closing node cleared its record.
func TestClosingRoomKeepsTheStateOfTheNextNode(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	store := service.NewRedisStore(rc)
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}
	roomName := livekit.RoomName(guid.New("RM_"))

	// node B: a join places the room on it, creates it there and stores its participant
	routerB, nodeB := redisRouterFor(t, rc)
	allocatorB, err := service.NewRoomAllocator(conf, routerB, store)
	require.NoError(t, err)
	joinB := make(chan error, 1)
	joinThroughB := func() {
		if err := allocatorB.SelectRoomNode(ctx, roomName, nodeB); err != nil {
			joinB <- err
			return
		}
		if _, _, _, _, err := allocatorB.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)}, true); err != nil {
			joinB <- err
			return
		}
		joinB <- store.StoreParticipant(ctx, roomName, &livekit.ParticipantInfo{Sid: "PA_b", Identity: "b"})
	}

	// B joins immediately after A clears the route, while A still holds
	// the allocation lock. A must already have deleted the store entries.
	redisA, nodeA := redisRouterFor(t, rc)
	routerA := &afterClearRouter{Router: redisA}
	nodeAInfo, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	nodeAInfo.SetNodeID(nodeA)
	allocatorA, err := service.NewRoomAllocator(conf, routerA, store)
	require.NoError(t, err)
	rm, err := service.NewLocalRoomManager(conf, store, nodeAInfo, routerA, allocatorA, &telemetryfakes.FakeTelemetryService{},
		nil, store, nil, utils.NewDefaultTimedVersionGenerator(), nil, psrpc.NewLocalMessageBus(), nil)
	require.NoError(t, err)
	t.Cleanup(rm.Stop)
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
	require.NoError(t, err)
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, string(roomName), string(nodeA)).Err())

	var stillStored bool
	routerA.afterClear = func() {
		stillStored = rc.HExists(ctx, service.RoomsKey, string(roomName)).Val()
		go joinThroughB()
		// give B's join the time to finish, unless it waits for A
		select {
		case err := <-joinB:
			joinB <- err
		case <-time.After(500 * time.Millisecond):
		}
	}
	rm.GetRoom(ctx, roomName).Close(types.RoomCloseReasonIdleTimeout)
	require.NoError(t, <-joinB)
	require.False(t, stillStored)

	recorded, err := rc.HGet(ctx, routing.NodeRoomKey, string(roomName)).Result()
	require.NoError(t, err)
	require.Equal(t, string(nodeB), recorded)
	exists, err := store.RoomExists(ctx, roomName)
	require.NoError(t, err)
	require.True(t, exists, "A deleted the room B stored")
	has, err := store.HasParticipant(ctx, roomName, "b")
	require.NoError(t, err)
	require.True(t, has, "A deleted the participant B stored")
}

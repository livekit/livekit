// Copyright 2023 LiveKit, Inc.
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

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/service/servicefakes"
)

func TestCreateRoom(t *testing.T) {
	t.Run("ensure default room settings are applied", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)

		ra, conf := newTestRoomAllocator(t, conf, node.Clone())

		room, _, _, _, err := ra.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "myroom"}, true)
		require.NoError(t, err)
		require.Equal(t, conf.Room.EmptyTimeout, room.EmptyTimeout)
		require.Equal(t, conf.Room.DepartureTimeout, room.DepartureTimeout)
		require.NotEmpty(t, room.EnabledCodecs)
	})

	t.Run("return the request with the room preset applied", func(t *testing.T) {
		conf, err := config.NewConfig(`
room:
  room_configurations:
    record:
      egress:
        room:
          layout: grid
`, true, nil, nil)
		require.NoError(t, err)

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)

		ra, conf := newTestRoomAllocator(t, conf, node.Clone())

		// without a preset, the request itself is returned
		req := &livekit.CreateRoomRequest{Name: "myroom"}
		_, _, applied, _, err := ra.CreateRoom(context.Background(), req, true)
		require.NoError(t, err)
		require.Same(t, req, applied)

		// with a preset, a copy with the preset applied is returned,
		// leaving both the request and the preset unchanged
		req = &livekit.CreateRoomRequest{Name: "myroom", RoomPreset: "record"}
		_, _, applied, _, err = ra.CreateRoom(context.Background(), req, true)
		require.NoError(t, err)
		require.Nil(t, req.Egress)
		require.Equal(t, "grid", applied.GetEgress().GetRoom().GetLayout())
		require.NotSame(t, conf.Room.RoomConfigurations["record"].Egress.Room, applied.Egress.Room)
	})

	t.Run("update a stored room without an internal record", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.Room.PlayoutDelay = config.PlayoutDelayConfig{Enabled: true, Min: 100, Max: 200}

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)

		store := &servicefakes.FakeObjectStore{}
		store.LoadRoomReturns(&livekit.Room{Sid: "RM_existing", Name: "myroom", EmptyTimeout: 77}, nil, nil)
		router := &routingfakes.FakeRouter{}
		router.GetNodeForRoomReturns(node.Clone(), nil)
		ra, err := service.NewRoomAllocator(conf, router, store)
		require.NoError(t, err)

		room, internal, _, created, err := ra.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "myroom", SyncStreams: true}, true)
		require.NoError(t, err)
		require.False(t, created)
		require.True(t, internal.GetSyncStreams())
		// the internal defaults are restored, the stored room keeps its own settings
		require.Equal(t, uint32(100), internal.GetPlayoutDelay().GetMin())
		require.Equal(t, uint32(77), room.EmptyTimeout)
	})

	t.Run("a create that is not explicit only loads a stored room when auto create is off", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.Room.AutoCreate = false

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)
		router := &routingfakes.FakeRouter{}
		router.GetNodeForRoomReturns(node.Clone(), nil)

		missing := &servicefakes.FakeObjectStore{}
		var lockedDuringLoad bool
		missing.LoadRoomCalls(func(context.Context, livekit.RoomName, bool) (*livekit.Room, *livekit.RoomInternal, error) {
			lockedDuringLoad = missing.LockRoomCallCount() == 1 && missing.UnlockRoomCallCount() == 0
			return nil, nil, service.ErrRoomNotFound
		})
		ra, err := service.NewRoomAllocator(conf, router, missing)
		require.NoError(t, err)
		_, _, _, _, err = ra.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "myroom"}, false)
		require.ErrorIs(t, err, service.ErrRoomNotFound)
		require.True(t, lockedDuringLoad, "room looked up without the room lock")
		require.Zero(t, missing.StoreRoomCallCount())
		require.Equal(t, 1, missing.UnlockRoomCallCount())

		_, _, _, created, err := ra.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "myroom"}, true)
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, 1, missing.StoreRoomCallCount())

		stored := &servicefakes.FakeObjectStore{}
		stored.LoadRoomReturns(&livekit.Room{Sid: "RM_existing", Name: "myroom"}, &livekit.RoomInternal{}, nil)
		ra, err = service.NewRoomAllocator(conf, router, stored)
		require.NoError(t, err)
		room, _, _, created, err := ra.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "myroom"}, false)
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, "RM_existing", room.Sid)
	})

	t.Run("a create that is not explicit creates when auto create is on", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		require.True(t, conf.Room.AutoCreate)

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)

		ra, _ := newTestRoomAllocator(t, conf, node.Clone())
		_, _, _, created, err := ra.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "myroom"}, false)
		require.NoError(t, err)
		require.True(t, created)
	})
}

func SelectRoomNode(t *testing.T) {
	t.Run("reject new participants when track limit has been reached", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.Limit.NumTracks = 10

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)
		node.SetStats(&livekit.NodeStats{
			NumTracksIn:  100,
			NumTracksOut: 100,
		})

		ra, _ := newTestRoomAllocator(t, conf, node.Clone())

		err = ra.SelectRoomNode(context.Background(), "low-limit-room", "")
		require.ErrorIs(t, err, routing.ErrNodeLimitReached)
	})

	t.Run("reject new participants when bandwidth limit has been reached", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.Limit.BytesPerSec = 100

		node, err := routing.NewLocalNode(conf)
		require.NoError(t, err)
		node.SetStats(&livekit.NodeStats{
			BytesInPerSec:  1000,
			BytesOutPerSec: 1000,
		})

		ra, _ := newTestRoomAllocator(t, conf, node.Clone())

		err = ra.SelectRoomNode(context.Background(), "low-limit-room", "")
		require.ErrorIs(t, err, routing.ErrNodeLimitReached)
	})
}

func newTestRoomAllocator(t *testing.T, conf *config.Config, node *livekit.Node) (service.RoomAllocator, *config.Config) {
	store := &servicefakes.FakeObjectStore{}
	store.LoadRoomReturns(nil, nil, service.ErrRoomNotFound)
	router := &routingfakes.FakeRouter{}

	router.GetNodeForRoomReturns(node, nil)

	ra, err := service.NewRoomAllocator(conf, router, store)
	require.NoError(t, err)
	return ra, conf
}

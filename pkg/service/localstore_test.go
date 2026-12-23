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

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/service"
)

func TestLocalRoomLoadSnapshots(t *testing.T) {
	ctx := context.Background()
	store := service.NewLocalStore()
	room := &livekit.Room{
		Name:          "room",
		Metadata:      "before",
		EnabledCodecs: []*livekit.Codec{{Mime: "audio/opus"}},
	}
	internal := &livekit.RoomInternal{
		TrackEgress: &livekit.AutoTrackEgress{Filepath: "egress"},
	}
	require.NoError(t, store.StoreRoom(ctx, room, internal))

	exists, err := store.RoomExists(ctx, "room")
	require.NoError(t, err)
	require.True(t, exists)
	exists, err = store.RoomExists(ctx, "missing")
	require.NoError(t, err)
	require.False(t, exists)

	rooms, err := store.ListRooms(ctx, nil)
	require.NoError(t, err)
	require.Len(t, rooms, 1)

	loaded, settings, err := store.LoadRoom(ctx, "room", true)
	require.NoError(t, err)
	loaded.Metadata = "updated"
	loaded.EnabledCodecs[0].Mime = "video/vp8"
	settings.TrackEgress.Filepath = "updated"

	// Mutating a loaded copy leaves the stored snapshot and earlier ListRooms results intact.
	require.Equal(t, "before", rooms[0].Metadata)
	require.Equal(t, "audio/opus", rooms[0].EnabledCodecs[0].Mime)
	stored, storedInternal, err := store.LoadRoom(ctx, "room", true)
	require.NoError(t, err)
	require.Equal(t, "before", stored.Metadata)
	require.Equal(t, "audio/opus", stored.EnabledCodecs[0].Mime)
	require.Equal(t, "egress", storedInternal.TrackEgress.Filepath)

	require.NoError(t, store.StoreRoom(ctx, loaded, settings))
	require.Equal(t, "before", rooms[0].Metadata)
	stored, storedInternal, err = store.LoadRoom(ctx, "room", true)
	require.NoError(t, err)
	require.Equal(t, "updated", stored.Metadata)
	require.Equal(t, "video/vp8", stored.EnabledCodecs[0].Mime)
	require.Equal(t, "updated", storedInternal.TrackEgress.Filepath)

	// Concurrent allocator update and serialization of an earlier ListRooms snapshot must not race.
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	allocator, err := service.NewRoomAllocator(conf, nil, store)
	require.NoError(t, err)
	listed, err := store.ListRooms(ctx, nil)
	require.NoError(t, err)
	require.Len(t, listed, 1)

	start := make(chan struct{})
	var updateErr, marshalErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, _, _, _, updateErr = allocator.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room", Metadata: "after"}, true)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, marshalErr = proto.Marshal(listed[0])
	}()
	close(start)
	wg.Wait()
	require.NoError(t, updateErr)
	require.NoError(t, marshalErr)
	require.Equal(t, "updated", listed[0].Metadata)

	require.NoError(t, store.DeleteRoom(ctx, "missing"))
	require.NoError(t, store.DeleteRoom(ctx, "room"))
	exists, err = store.RoomExists(ctx, "room")
	require.NoError(t, err)
	require.False(t, exists)
}

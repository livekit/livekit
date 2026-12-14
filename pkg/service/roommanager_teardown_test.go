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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

// teardownStore wraps the local store to slow down or fail the delete of a room, and to count
// writes of a room that happen while a delete is in flight.
type teardownStore struct {
	*service.LocalStore

	deleteDelay time.Duration
	deleteErr   error
	// deleteBlock, if set, holds every DeleteRoom until it is closed
	deleteBlock chan struct{}

	deleting           atomic.Int32
	storedDuringDelete atomic.Int32
}

func (s *teardownStore) DeleteRoom(ctx context.Context, roomName livekit.RoomName) error {
	s.deleting.Add(1)
	defer s.deleting.Add(-1)

	if s.deleteBlock != nil {
		<-s.deleteBlock
	}
	time.Sleep(s.deleteDelay)
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.LocalStore.DeleteRoom(ctx, roomName)
}

func (s *teardownStore) StoreRoom(ctx context.Context, room *livekit.Room, internal *livekit.RoomInternal) error {
	if s.deleting.Load() > 0 {
		s.storedDuringDelete.Add(1)
	}
	return s.LocalStore.StoreRoom(ctx, room, internal)
}

func newTeardownRoomManager(t *testing.T, store *teardownStore) *service.RoomManager {
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	// no fixed RTC ports, so that the test does not bind the defaults
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}

	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	router := &routingfakes.FakeRouter{}
	router.GetNodeForRoomReturns(node.Clone(), nil)

	ra, err := service.NewRoomAllocator(conf, router, store)
	require.NoError(t, err)

	rm, err := service.NewLocalRoomManager(
		conf,
		store,
		node,
		router,
		ra,
		&telemetryfakes.FakeTelemetryService{},
		nil,
		store,
		nil,
		utils.NewDefaultTimedVersionGenerator(),
		nil,
		psrpc.NewLocalMessageBus(),
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(rm.Stop)
	return rm
}

// TestDeleteRoomReportsFailedTeardown checks that DeleteRoom does not answer OK while the room's
// state is still in the store.
func TestDeleteRoomReportsFailedTeardown(t *testing.T) {
	store := &teardownStore{LocalStore: service.NewLocalStore(), deleteErr: errors.New("store unavailable")}
	rm := newTeardownRoomManager(t, store)
	ctx := context.Background()

	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-a"})
	require.NoError(t, err)

	_, err = rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: "room-a"})
	require.ErrorContains(t, err, "store unavailable")
}

// TestCreateRoomRacesDeleteRoom checks that a CreateRoom that overlaps a DeleteRoom of the same room
// never writes the room while the delete of the earlier room is still removing it, and that a
// CreateRoom after both have returned leaves the room in the store.
func TestCreateRoomRacesDeleteRoom(t *testing.T) {
	store := &teardownStore{LocalStore: service.NewLocalStore(), deleteDelay: 2 * time.Millisecond}
	rm := newTeardownRoomManager(t, store)
	ctx := context.Background()

	// the delay of the create relative to the delete; a negative delay delays the delete
	delays := []time.Duration{-1500 * time.Microsecond, 0, 500 * time.Microsecond, 1500 * time.Microsecond, 3 * time.Millisecond}

	for i := range 150 {
		name := livekit.RoomName(fmt.Sprintf("room-%d", i))
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
		require.NoError(t, err)

		delay := delays[i%len(delays)]
		var wg sync.WaitGroup
		wg.Add(3)
		start := make(chan struct{})
		sleepFor := func(d time.Duration) {
			if d > 0 {
				time.Sleep(d)
			}
		}
		go func() {
			defer wg.Done()
			<-start
			sleepFor(-delay)
			_, _ = rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
		}()
		// two creates, so that one can find the room closing while the other allocates
		for range 2 {
			go func() {
				defer wg.Done()
				<-start
				sleepFor(delay)
				_, _ = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
			}()
		}
		close(start)
		wg.Wait()

		_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
		require.NoError(t, err)
		exists, err := store.RoomExists(ctx, name)
		require.NoError(t, err)
		require.True(t, exists, "room %s: CreateRoom answered OK, but the room is not in the store", name)
	}
	require.Zero(t, store.storedDuringDelete.Load(), "a room was written while the delete of its predecessor was in flight")
}

// TestCreateRoomFailsWhileTeardownIsStuck checks that a create does not replace a closed room whose
// teardown has not finished, and works once it has.
func TestCreateRoomFailsWhileTeardownIsStuck(t *testing.T) {
	defer service.SetClosingRoomWait(20 * time.Millisecond)()

	store := &teardownStore{LocalStore: service.NewLocalStore(), deleteBlock: make(chan struct{})}
	rm := newTeardownRoomManager(t, store)
	ctx := context.Background()

	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-a"})
	require.NoError(t, err)

	deleted := make(chan error, 1)
	go func() {
		_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: "room-a"})
		deleted <- err
	}()
	require.Eventually(t, func() bool { return store.deleting.Load() > 0 }, 5*time.Second, time.Millisecond)

	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-a"})
	require.ErrorIs(t, err, service.ErrRoomClosing)

	close(store.deleteBlock)
	require.NoError(t, <-deleted)

	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-a"})
	require.NoError(t, err)
	exists, err := store.RoomExists(ctx, "room-a")
	require.NoError(t, err)
	require.True(t, exists)
}

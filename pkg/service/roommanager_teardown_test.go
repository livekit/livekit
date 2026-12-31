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

func (s *teardownStore) DeleteRoomIfOwner(ctx context.Context, name livekit.RoomName, _ livekit.NodeID, clear func(string) error) error {
	// Keep the delay and in-flight counter scoped to the store delete.
	if err := s.DeleteRoom(ctx, name); err != nil {
		return err
	}
	return clear("")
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

func newTeardownRoomManager(t *testing.T, store *teardownStore, routerOpts ...func(*routingfakes.FakeRouter, routing.LocalNode)) *service.RoomManager {
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	// no fixed RTC ports, so that the test does not bind the defaults
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}

	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	router := &routingfakes.FakeRouter{}
	router.GetNodeForRoomReturns(node.Clone(), nil)
	for _, opt := range routerOpts {
		opt(router, node)
	}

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

// TestCreateRoomDoesNotWaitForAnotherRoomsTeardown checks that a create of one room is not held up by
// the teardown of another room that is stuck.
func TestCreateRoomDoesNotWaitForAnotherRoomsTeardown(t *testing.T) {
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

	created := make(chan error, 1)
	go func() {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-b"})
		created <- err
	}()
	select {
	case err := <-created:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a create waited for the teardown of another room")
	}

	close(store.deleteBlock)
	require.NoError(t, <-deleted)
}

// TestCreateRoomFailsWhenTooManyRoomLocks checks that a create is refused, not queued, when the
// locks of too many room names are in use, and that the teardown that holds one is not affected.
func TestCreateRoomFailsWhenTooManyRoomLocks(t *testing.T) {
	defer service.SetMaxRoomNameLocks(1)()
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

	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-b"})
	require.ErrorIs(t, err, service.ErrTooManyRoomLocks)
	stored, err := store.RoomExists(ctx, "room-b")
	require.NoError(t, err)
	require.False(t, stored, "a refused create stored the room")

	close(store.deleteBlock)
	require.NoError(t, <-deleted)

	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-b"})
	require.NoError(t, err)
}

// nodeEntries stands in for the room-to-node entries that the Redis router keeps, one per room.
type nodeEntries struct {
	mu      sync.Mutex
	entries map[livekit.RoomName]livekit.NodeID
}

func newNodeEntries() *nodeEntries {
	return &nodeEntries{entries: map[livekit.RoomName]livekit.NodeID{}}
}

func (n *nodeEntries) get(name livekit.RoomName) (livekit.NodeID, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	id, ok := n.entries[name]
	return id, ok
}

func (n *nodeEntries) set(name livekit.RoomName, id livekit.NodeID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.entries[name] = id
}

// backRouter makes the fake router keep its room-to-node entries in entries. onClear runs when the
// router is asked to clear a room's entry, before it does.
func (n *nodeEntries) backRouter(onClear func(livekit.RoomName)) func(*routingfakes.FakeRouter, routing.LocalNode) {
	return func(router *routingfakes.FakeRouter, _ routing.LocalNode) {
		router.GetNodeForRoomStub = func(_ context.Context, name livekit.RoomName) (*livekit.Node, error) {
			id, ok := n.get(name)
			if !ok {
				return nil, routing.ErrNotFound
			}
			return &livekit.Node{Id: string(id)}, nil
		}
		router.SetNodeForRoomStub = func(_ context.Context, name livekit.RoomName, id livekit.NodeID) error {
			n.set(name, id)
			return nil
		}
		router.GetOrClaimNodeForRoomStub = func(_ context.Context, name livekit.RoomName, id livekit.NodeID) (livekit.NodeID, error) {
			n.mu.Lock()
			defer n.mu.Unlock()
			if held, ok := n.entries[name]; ok {
				return held, nil
			}
			n.entries[name] = id
			return id, nil
		}
		router.ClearRoomStateStub = func(_ context.Context, name livekit.RoomName, _ string) error {
			if onClear != nil {
				onClear(name)
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			delete(n.entries, name)
			return nil
		}
	}
}

// TestCreateRoomRestoresNodeEntryClearedByTeardown checks the multi-node case. A create is routed to
// the node that hosts the room before that node's teardown clears the room's node entry, then waits
// for the teardown. The room it creates must have its node entry again: without one, the next join
// picks a node afresh, and can pick another node than the one that hosts the room.
func TestCreateRoomRestoresNodeEntryClearedByTeardown(t *testing.T) {
	store := &teardownStore{LocalStore: service.NewLocalStore(), deleteDelay: 300 * time.Millisecond}
	entries := newNodeEntries()
	rm := newTeardownRoomManager(t, store, entries.backRouter(nil))
	ctx := context.Background()
	const name = livekit.RoomName("room-a")

	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.NoError(t, err)
	// RoomService records the node before it routes a create to it
	hostID := livekit.NodeID("this-node")
	entries.set(name, hostID)

	deleted := make(chan error, 1)
	go func() {
		_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
		deleted <- err
	}()
	require.Eventually(t, func() bool { return store.deleting.Load() > 0 }, 5*time.Second, time.Millisecond)

	// the teardown is under way: this create waits for it
	created, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.NoError(t, err)
	require.NoError(t, <-deleted)

	id, ok := entries.get(name)
	require.True(t, ok, "the node entry of the new room is missing")
	require.NotEmpty(t, id)

	stored, _, err := store.LoadRoom(ctx, name, false)
	require.NoError(t, err)
	require.Equal(t, created.Sid, stored.Sid)
}

// TestCreateRoomFailsWhenAnotherNodeHoldsTheRoom checks that a node does not host a room that
// another node holds, and that it leaves nothing behind: a retry that finds a stored room would take
// it for an existing one and skip what a new room starts.
func TestCreateRoomFailsWhenAnotherNodeHoldsTheRoom(t *testing.T) {
	store := &teardownStore{LocalStore: service.NewLocalStore()}
	entries := newNodeEntries()
	rm := newTeardownRoomManager(t, store, entries.backRouter(nil))
	ctx := context.Background()
	const name = livekit.RoomName("room-a")

	entries.set(name, "other-node")
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.ErrorIs(t, err, routing.ErrRoomOnOtherNode)

	id, ok := entries.get(name)
	require.True(t, ok)
	require.Equal(t, livekit.NodeID("other-node"), id, "the entry of the other node was overwritten")
	_, _, err = store.LoadRoom(ctx, name, false)
	require.ErrorIs(t, err, service.ErrRoomNotFound, "a failed create stored the room")

	// once the other node no longer holds the room, a retry creates it
	entries.mu.Lock()
	delete(entries.entries, name)
	entries.mu.Unlock()
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.NoError(t, err)
	_, ok = entries.get(name)
	require.True(t, ok)
}

// TestTeardownClearsNodeEntryAfterStoreDelete checks that a teardown removes the room from the store
// before it clears the room's node entry. While the node entry is there, a create is routed to the
// node that is tearing the room down and waits for it. Without it, a create can be routed to another
// node and reuse the stored room that the teardown is about to delete.
func TestTeardownClearsNodeEntryAfterStoreDelete(t *testing.T) {
	store := &teardownStore{LocalStore: service.NewLocalStore(), deleteDelay: 100 * time.Millisecond}
	entries := newNodeEntries()
	var clearedWhileStored atomic.Bool
	rm := newTeardownRoomManager(t, store, entries.backRouter(func(name livekit.RoomName) {
		if store.deleting.Load() > 0 {
			clearedWhileStored.Store(true)
		}
		if exists, _ := store.RoomExists(context.Background(), name); exists {
			clearedWhileStored.Store(true)
		}
	}))
	ctx := context.Background()
	const name = livekit.RoomName("room-a")

	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.NoError(t, err)
	_, err = rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
	require.NoError(t, err)

	require.False(t, clearedWhileStored.Load(), "the node entry was cleared while the room was still in the store")
	_, ok := entries.get(name)
	require.False(t, ok, "a deleted room keeps its node entry")
}

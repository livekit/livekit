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

package service

import (
	"context"
	"sync"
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
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

// hookedStore runs beforeRepairRoom, when set, before the room manager repairs a room, fails
// ListParticipants with the error listParticipants returns, when set, and runs loadRoom, when
// set, before LoadRoom.
type hookedStore struct {
	*LocalStore
	beforeRepairRoom func()
	listParticipants func(livekit.RoomName) error
	// loadRoom, when set, runs before LoadRoom, ignoring its context as RedisStore does
	loadRoom func(livekit.RoomName)
}

func (s *hookedStore) LoadRoom(ctx context.Context, roomName livekit.RoomName, includeInternal bool) (*livekit.Room, *livekit.RoomInternal, error) {
	if s.loadRoom != nil {
		s.loadRoom(roomName)
	}
	return s.LocalStore.LoadRoom(ctx, roomName, includeInternal)
}

func (s *hookedStore) ListParticipants(ctx context.Context, roomName livekit.RoomName) ([]*livekit.ParticipantInfo, error) {
	if s.listParticipants != nil {
		if err := s.listParticipants(roomName); err != nil {
			return nil, err
		}
	}
	return s.LocalStore.ListParticipants(ctx, roomName)
}

func (s *hookedStore) RepairRoom(ctx context.Context, name livekit.RoomName, snapshot RoomSnapshot) error {
	return s.LocalStore.RepairRoom(ctx, name, func() (*livekit.Room, *livekit.RoomInternal, error) {
		room, internal, err := snapshot()
		if s.beforeRepairRoom != nil {
			s.beforeRepairRoom()
		}
		return room, internal, err
	})
}

// reassertTestRoomManager is a room manager on a local store with a fake router.
func reassertTestRoomManager(t *testing.T, conf *config.Config) (*RoomManager, *routingfakes.FakeRouter, *LocalStore) {
	rm, router, store := hookedTestRoomManager(t, conf)
	return rm, router, store.LocalStore
}

func hookedTestRoomManager(t *testing.T, conf *config.Config) (*RoomManager, *routingfakes.FakeRouter, *hookedStore) {
	t.Helper()
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}
	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	router := &routingfakes.FakeRouter{}
	router.GetNodeForRoomReturns(node.Clone(), nil)
	router.ReassertRoomNodeReturns(node.NodeID(), false, nil)
	store := &hookedStore{LocalStore: NewLocalStore()}
	ra, err := NewRoomAllocator(conf, router, store.LocalStore)
	require.NoError(t, err)
	rm, err := NewLocalRoomManager(conf, store, node, router, ra, &telemetryfakes.FakeTelemetryService{}, nil, store.LocalStore, nil,
		utils.NewDefaultTimedVersionGenerator(), nil, psrpc.NewLocalMessageBus(), nil)
	require.NoError(t, err)
	t.Cleanup(rm.Stop)
	return rm, router, store
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	return conf
}

func TestRoomLocksWhileCallOutlivesWorker(t *testing.T) {
	locks := newRoomNameLocks(10)
	finish, ok := locks.tryLock("slow")
	require.True(t, ok)

	// The worker moves on while the outstanding call still owns the first room.
	unlock, ok := locks.tryLock("next")
	require.True(t, ok)
	unlock()

	// A later scan skips the busy room without keeping a reference to it.
	acquired := make(chan bool, 1)
	go func() {
		_, ok := locks.tryLock("slow")
		acquired <- ok
	}()
	select {
	case ok := <-acquired:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("scan waited for the outstanding call")
	}
	finish()
	require.Empty(t, locks.locks)
}

// A room deleted while its reassertion is in flight stays deleted: the reassertion's writes
// don't bring back its record or store entry.
func TestReassertionDoesNotBringBackADeletedRoom(t *testing.T) {
	ctx := context.Background()
	rm, router, store := reassertTestRoomManager(t, testConfig(t))
	const roomName = "deleted"
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: roomName})
	require.NoError(t, err)

	deleted := make(chan struct{})
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		go func() {
			defer close(deleted)
			_, _ = rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: roomName})
		}()
		// give the delete the time to finish, unless it waits for this reassertion
		select {
		case <-deleted:
		case <-time.After(300 * time.Millisecond):
		}
		// as HSETNX answers once the delete has cleared the record
		return rm.currentNode.NodeID(), true, nil
	})
	rm.ReassertRooms(ctx, time.Second)
	select {
	case <-deleted:
	case <-time.After(5 * time.Second):
		t.Fatal("the delete didn't finish")
	}

	require.Nil(t, rm.GetRoom(ctx, roomName))
	exists, err := store.RoomExists(ctx, roomName)
	require.NoError(t, err)
	require.False(t, exists, "the reassertion stored the deleted room again")
}

// A room deleted while its reassertion writes stays deleted: the delete's cleanup runs after the
// writes, and deletes what they wrote.
func TestReassertionWritesDoNotOutliveARoomDeletedMeanwhile(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	const roomName = "deleted"
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: roomName})
	require.NoError(t, err)
	router.ReassertRoomNodeReturns(rm.currentNode.NodeID(), true, nil)

	deleted := make(chan struct{})
	var once sync.Once
	store.beforeRepairRoom = func() {
		once.Do(func() {
			go func() {
				defer close(deleted)
				_, _ = rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: roomName})
			}()
			// give the delete the time to finish, unless it waits for this reassertion
			select {
			case <-deleted:
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
	rm.ReassertRooms(ctx, time.Second)
	select {
	case <-deleted:
	case <-time.After(5 * time.Second):
		t.Fatal("the delete didn't finish")
	}

	require.Nil(t, rm.GetRoom(ctx, roomName))
	exists, err := store.RoomExists(ctx, roomName)
	require.NoError(t, err)
	require.False(t, exists, "the reassertion stored the deleted room again")
}

// Reassertion blocked on Redis neither holds up idle rooms closing nor the server stopping.
func TestIdleRoomsCloseWhileReassertionIsBlocked(t *testing.T) {
	ctx := context.Background()
	conf := testConfig(t)
	conf.Redis.Address = "unused" // enable the worker with the fake router and store
	conf.NodeStats.StatsUpdateInterval = 100 * time.Millisecond
	rm, router, _ := reassertTestRoomManager(t, conf)
	// every reassertion call hangs until its context ends
	router.ReassertRoomNodeCalls(func(ctx context.Context, _ livekit.RoomName) (livekit.NodeID, bool, error) {
		<-ctx.Done()
		return "", false, ctx.Err()
	})
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "busy"})
	require.NoError(t, err)
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "idle", EmptyTimeout: 1})
	require.NoError(t, err)

	s := &LivekitServer{config: conf, roomManager: rm, doneChan: make(chan struct{})}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.backgroundWorker()
	}()

	require.Eventually(t, func() bool { return rm.GetRoom(ctx, "idle") == nil }, 5*time.Second, 50*time.Millisecond,
		"the idle room didn't close")
	require.Positive(t, router.ReassertRoomNodeCallCount())
	require.NotNil(t, rm.GetRoom(ctx, "busy"))

	close(s.doneChan)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the background worker didn't stop")
	}
}

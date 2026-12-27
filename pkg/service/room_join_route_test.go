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
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

type pausedRoomDeletionStore struct {
	ObjectStore
	deleting    chan struct{}
	release     chan struct{}
	lockAttempt chan struct{}
	pauseOnce   sync.Once
}

func (s *pausedRoomDeletionStore) DeleteRoom(ctx context.Context, name livekit.RoomName) error {
	s.pauseOnce.Do(func() {
		close(s.deleting)
		<-s.release
	})
	return s.ObjectStore.DeleteRoom(ctx, name)
}

func (s *pausedRoomDeletionStore) LockRoom(ctx context.Context, name livekit.RoomName, d time.Duration) (string, error) {
	select {
	case <-s.deleting:
		select {
		case s.lockAttempt <- struct{}{}:
		default:
		}
	default:
	}
	return s.ObjectStore.LockRoom(ctx, name, d)
}

func TestJoinRoutePublicationWaitsForStoreTeardown(t *testing.T) {
	conf, err := config.NewConfig("rtc:\n  node_ip: 127.0.0.1\n  use_external_ip: false\n", true, nil, nil)
	require.NoError(t, err)
	conf.Room.AutoCreate = false
	localStore := NewLocalStore()
	store := &pausedRoomDeletionStore{
		ObjectStore: localStore,
		deleting:    make(chan struct{}),
		release:     make(chan struct{}),
		lockAttempt: make(chan struct{}, 1),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(store.release) }) }
	defer release()
	router := &routingfakes.FakeRouter{}
	router.GetNodeForRoomReturns(nil, routing.ErrNotFound)
	router.ListNodesReturns([]*livekit.Node{
		{Id: "node-a", State: livekit.NodeState_SERVING, Stats: &livekit.NodeStats{UpdatedAt: time.Now().Unix()}},
	}, nil)
	ra, err := NewRoomAllocator(conf, router, store)
	require.NoError(t, err)
	// Construct the manager with an in-memory RTC configuration and no
	// networking: room creation and deletion do not need a media transport.
	node, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	rm := &RoomManager{
		config: conf, roomStore: store, router: router, currentNode: node, roomAllocator: ra,
		rtcConfig: &rtc.WebRTCConfig{}, serverInfo: &livekit.ServerInfo{},
		rooms: map[livekit.RoomName]*rtc.Room{}, nameLocks: newRoomNameLocks(maxRoomNameLocks),
		telemetry: &telemetryfakes.FakeTelemetryService{}, agentStore: localStore, bus: psrpc.NewLocalMessageBus(),
	}
	ctx := context.Background()
	const name = livekit.RoomName("room-a")
	defer func() {
		release()
		if room := rm.GetRoom(ctx, name); room != nil {
			room.Close(types.RoomCloseReasonUnknown)
		}
	}()
	grants := &auth.ClaimGrants{Identity: "viewer", Video: &auth.VideoGrant{RoomJoin: true, Room: string(name)}}
	joinCtx := WithGrants(ctx, grants, "")
	initial, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.NoError(t, err)
	require.NoError(t, ra.ValidateCreateRoom(joinCtx, name))
	join := func() error {
		return rm.StartSession(ctx, routing.ParticipantInit{
			Identity: "viewer", Grants: grants, Client: &livekit.ClientInfo{},
			CreateRoom: &livekit.CreateRoomRequest{Name: string(name)},
		}, &routingfakes.FakeMessageSource{}, &routingfakes.FakeMessageSink{}, false)
	}

	deleted := make(chan error, 1)
	go func() {
		_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
		deleted <- err
	}()
	select {
	case <-store.deleting:
	case <-time.After(5 * time.Second):
		t.Fatal("room deletion never started")
	}
	require.ErrorIs(t, join(), ErrRoomNotFound)

	if localStore.globalLock.TryLock() {
		localStore.globalLock.Unlock()
		t.Fatal("the room-store lock was not held during teardown")
	}
	selected := make(chan error, 1)
	go func() { selected <- ra.SelectRoomNode(joinCtx, name, "") }()
	select {
	case <-store.lockAttempt:
	case err := <-selected:
		t.Fatalf("join skipped the shared room-store lock: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("node selection never started")
	}
	// The router is not consulted while the store is deleting that room.
	require.Zero(t, router.GetNodeForRoomCallCount())
	release()
	require.NoError(t, <-deleted)
	require.ErrorIs(t, <-selected, ErrRoomNotFound)
	require.Zero(t, router.SetNodeForRoomCallCount())
	require.Equal(t, 1, router.ClearRoomStateCallCount())
	require.ErrorIs(t, join(), ErrRoomNotFound)
	require.Nil(t, rm.GetRoom(ctx, name))
	require.Equal(t, 1, router.GetOrClaimNodeForRoomCallCount(), "rejected joins did not claim a node")

	// Explicit create-only sessions may recreate the name with a new SID.
	require.NoError(t, rm.StartSession(ctx, routing.ParticipantInit{
		CreateRoom: &livekit.CreateRoomRequest{Name: string(name)},
	}, nil, nil, false))
	recreated := rm.GetRoom(ctx, name)
	require.NotNil(t, recreated)
	require.NotEqual(t, initial.Sid, recreated.ToProto().Sid)
}

func TestRejectedJoinCannotClaimMissingRoom(t *testing.T) {
	conf, err := config.NewConfig("rtc:\n  node_ip: 127.0.0.1\n  use_external_ip: false\n", true, nil, nil)
	require.NoError(t, err)
	conf.Room.AutoCreate = false
	store := NewLocalStore()
	router := &routingfakes.FakeRouter{}
	node, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	ra, err := NewRoomAllocator(conf, router, store)
	require.NoError(t, err)
	rm := &RoomManager{
		config: conf, roomStore: store, router: router, currentNode: node, roomAllocator: ra,
		nameLocks: newRoomNameLocks(maxRoomNameLocks),
	}
	_, err = rm.getOrCreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "absent"}, false)
	require.ErrorIs(t, err, ErrRoomNotFound)
	require.Zero(t, router.GetOrClaimNodeForRoomCallCount(), "rejected RTC join published a route")
}

// Two independent Redis clients exercise the real shared-store lease and
// room-to-node map without requiring media transports.
func TestRedisJoinRoutePublicationWaitsForStoreTeardown(t *testing.T) {
	addr := os.Getenv("LIVEKIT_TEST_REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	ctx := context.Background()
	client1 := redis.NewClient(&redis.Options{Addr: addr, DialTimeout: time.Second, MaxRetries: -1})
	defer client1.Close()
	if err := client1.Ping(ctx).Err(); err != nil {
		t.Skipf("redis is not available: %v", err)
	}
	client2 := redis.NewClient(&redis.Options{Addr: addr, DialTimeout: time.Second, MaxRetries: -1})
	defer client2.Close()
	require.NoError(t, client2.Ping(ctx).Err())
	conf, err := config.NewConfig("rtc:\n  node_ip: 127.0.0.1\n  use_external_ip: false\n", true, nil, nil)
	require.NoError(t, err)
	conf.Room.AutoCreate = false
	store := &pausedRoomDeletionStore{
		ObjectStore: NewRedisStore(client1),
		deleting:    make(chan struct{}), release: make(chan struct{}),
		lockAttempt: make(chan struct{}, 1),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(store.release) }) }
	defer release()
	gatewayStore := &pausedRoomDeletionStore{ObjectStore: NewRedisStore(client2),
		deleting: store.deleting, lockAttempt: make(chan struct{}, 1)}
	rtcRouter := routing.NewRedisRouter(&routing.LocalRouter{}, client1, nil)
	gatewayRouter := routing.NewRedisRouter(&routing.LocalRouter{}, client2, nil)
	ra, err := NewRoomAllocator(conf, gatewayRouter, gatewayStore)
	require.NoError(t, err)
	rm := &RoomManager{config: conf, roomStore: store, router: rtcRouter}
	name := livekit.RoomName(fmt.Sprintf("join-route-%d", time.Now().UnixNano()))
	defer func() {
		_ = store.ObjectStore.DeleteRoom(ctx, name)
		_ = rtcRouter.ClearRoomState(ctx, name)
	}()
	require.NoError(t, store.StoreRoom(ctx, &livekit.Room{Name: string(name), Sid: "RM_old"}, &livekit.RoomInternal{}))
	require.NoError(t, rtcRouter.SetNodeForRoom(ctx, name, "node-a"))
	joinCtx := WithGrants(ctx, &auth.ClaimGrants{Identity: "viewer", Video: &auth.VideoGrant{RoomJoin: true, Room: string(name)}}, "")
	require.NoError(t, ra.ValidateCreateRoom(joinCtx, name))

	deleted := make(chan error, 1)
	go func() { deleted <- rm.deleteRoomState(ctx, name) }()
	select {
	case <-store.deleting:
	case <-time.After(5 * time.Second):
		t.Fatal("room deletion never started")
	}
	locked, err := client2.Exists(ctx, RoomLockPrefix+string(name)).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, locked)
	selected := make(chan error, 1)
	go func() { selected <- ra.SelectRoomNode(joinCtx, name, "") }()
	select {
	case <-gatewayStore.lockAttempt:
	case err := <-selected:
		t.Fatalf("join skipped the shared room-store lock: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("node selection never started")
	}
	release()
	require.NoError(t, <-deleted)
	require.ErrorIs(t, <-selected, ErrRoomNotFound)
	require.ErrorIs(t, client1.HGet(ctx, routing.NodeRoomKey, string(name)).Err(), redis.Nil)
}

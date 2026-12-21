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
	"sync/atomic"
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

func runningRoom(t *testing.T, rc redis.UniversalClient, router routing.Router, id livekit.NodeID, name livekit.RoomName) *service.RoomManager {
	t.Helper()
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}
	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	node.SetNodeID(id)
	store := service.NewRedisStore(rc)
	allocator, err := service.NewRoomAllocator(conf, router, store)
	require.NoError(t, err)
	rm, err := service.NewLocalRoomManager(conf, store, node, router, allocator, &telemetryfakes.FakeTelemetryService{},
		nil, store, nil, utils.NewDefaultTimedVersionGenerator(), nil, psrpc.NewLocalMessageBus(), nil)
	require.NoError(t, err)
	t.Cleanup(rm.Stop)
	_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: string(name), Metadata: "old", MaxParticipants: 7})
	require.NoError(t, err)
	return rm
}

// Delay the actual commit after both snapshots have been serialized. Even if
// the scan stops waiting, let Redis execute the commands and check the result.
type delayedRoomWrite struct {
	armed           atomic.Bool
	entered, resume chan struct{}
}

func (g *delayedRoomWrite) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (g *delayedRoomWrite) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (g *delayedRoomWrite) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) == 2 && cmds[0].Name() == "eval" && cmds[0].Args()[3] == service.RoomsKey && g.armed.CompareAndSwap(true, false) {
			close(g.entered)
			<-g.resume
			ctx = context.WithoutCancel(ctx)
		}
		return next(ctx, cmds)
	}
}

func waitForRoomOperation(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for room operation")
	}
}

func TestDelayedRoomRepair(t *testing.T) {
	for _, scenario := range []string{"metadata", "replace", "shutdown", "shutdown-replace"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			rc := redisClientDocker(t)
			gate := &delayedRoomWrite{entered: make(chan struct{}), resume: make(chan struct{})}
			rc.AddHook(gate)
			router, id := redisRouterFor(t, rc)
			name := livekit.RoomName(guid.New("RM_"))
			rm := runningRoom(t, rc, router, id, name)
			original := rm
			old := rm.GetRoom(ctx, name)
			store := service.NewRedisStore(rc)
			shutdown := scenario == "shutdown" || scenario == "shutdown-replace"
			if scenario == "shutdown" {
				// Exercise a repair of absent fields too. A compare with the
				// original value alone would allow the late write after Stop.
				require.NoError(t, store.DeleteRoom(ctx, name))
			}
			unblock := sync.OnceFunc(func() { close(gate.resume) })
			defer unblock()
			gate.armed.Store(true)
			scan, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				original.ReassertRooms(scan, time.Minute)
			}()
			waitForRoomOperation(t, gate.entered)

			if shutdown {
				cancel()
				waitForRoomOperation(t, done)
				old.Close(types.RoomCloseReasonIdleTimeout)
				rm.Stop()
				require.Nil(t, rm.GetRoom(ctx, name))
				require.ErrorIs(t, rc.HGet(ctx, routing.NodeRoomKey, string(name)).Err(), redis.Nil)
				_, _, err := store.LoadRoom(ctx, name, true)
				require.ErrorIs(t, err, service.ErrRoomNotFound)
			}
			switch scenario {
			case "metadata":
				_, err := rm.UpdateRoomMetadata(ctx, &livekit.UpdateRoomMetadataRequest{Room: string(name), Metadata: "new"})
				require.NoError(t, err)
			case "replace", "shutdown-replace":
				if shutdown {
					next, nextID := redisRouterFor(t, rc)
					rm = runningRoom(t, rc, next, nextID, name)
					rm.ReassertRooms(ctx, time.Minute)
					_, err := rm.UpdateRoomMetadata(ctx, &livekit.UpdateRoomMetadataRequest{Room: string(name), Metadata: "new"})
					require.NoError(t, err)
				} else {
					old.Close(types.RoomCloseReasonIdleTimeout)
					replacement, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name), Metadata: "new", MaxParticipants: 23, SyncStreams: true})
					require.NoError(t, err)
					require.Equal(t, string(old.ID()), replacement.Sid)
					require.NotSame(t, old, rm.GetRoom(ctx, name))
				}
			}

			if scenario != "shutdown" {
				require.Eventually(t, func() bool {
					room, _, err := store.LoadRoom(ctx, name, false)
					return err == nil && room.Metadata == "new"
				}, 3*time.Second, time.Millisecond)
			}
			check := func() {
				t.Helper()
				room, internal, err := store.LoadRoom(ctx, name, true)
				if scenario == "shutdown" {
					require.ErrorIs(t, err, service.ErrRoomNotFound)
					require.ErrorIs(t, rc.HGet(ctx, service.RoomInternalKey, string(name)).Err(), redis.Nil)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, internal)
				require.Equal(t, "new", room.Metadata)
				require.Equal(t, string(rm.GetRoom(ctx, name).ID()), room.Sid)
				if scenario == "replace" {
					require.EqualValues(t, 23, room.MaxParticipants)
					require.True(t, internal.SyncStreams)
				}
			}
			check()
			unblock()
			waitForRoomOperation(t, done)
			require.Eventually(t, original.RoomWorkDrained, 3*time.Second, time.Millisecond)
			check()
			if scenario != "shutdown" {
				rm.ReassertRooms(ctx, time.Minute)
				check()
			}
		})
	}
}

func TestRoomRepairYieldsToWritesAndDeletes(t *testing.T) {
	test := func(t *testing.T, store service.ObjectStore) {
		ctx := context.Background()
		name := livekit.RoomName(guid.New("RM_"))
		old := &livekit.Room{Name: string(name), Sid: "same", Metadata: "old"}
		settings := &livekit.RoomInternal{SyncStreams: true}
		snapshot := func() (*livekit.Room, *livekit.RoomInternal, error) { return old, settings, nil }
		require.NoError(t, store.RepairRoom(ctx, name, snapshot))
		room, internal, err := store.LoadRoom(ctx, name, true)
		require.NoError(t, err)
		require.Equal(t, "old", room.Metadata)
		require.True(t, internal.GetSyncStreams())

		require.NoError(t, store.RepairRoom(ctx, name, func() (*livekit.Room, *livekit.RoomInternal, error) {
			require.NoError(t, store.StoreRoom(ctx, &livekit.Room{Name: string(name), Sid: "same", Metadata: "new"}, nil))
			return snapshot()
		}))
		room, internal, err = store.LoadRoom(ctx, name, true)
		require.NoError(t, err)
		require.Equal(t, "new", room.Metadata)
		require.Nil(t, internal)

		require.NoError(t, store.RepairRoom(ctx, name, func() (*livekit.Room, *livekit.RoomInternal, error) {
			require.NoError(t, store.DeleteRoom(ctx, name))
			return snapshot()
		}))
		_, _, err = store.LoadRoom(ctx, name, true)
		require.ErrorIs(t, err, service.ErrRoomNotFound)
	}
	t.Run("local", func(t *testing.T) { test(t, service.NewLocalStore()) })
	t.Run("redis", func(t *testing.T) { test(t, service.NewRedisStore(redisClientDocker(t))) })
}

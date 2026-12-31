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
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc"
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
			// Upstream claims the route on create. Lose it to force repair.
			require.NoError(t, rc.HDel(ctx, routing.NodeRoomKey, string(name)).Err())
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
					defer service.SetClosingRoomWait(50 * time.Millisecond)()
					_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
					require.ErrorIs(t, err, service.ErrRoomClosing)
					require.Same(t, old, rm.GetRoom(ctx, name))
					unblock()
					replacement, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name), Metadata: "new", MaxParticipants: 23, SyncStreams: true})
					require.NoError(t, err)
					require.NotEqual(t, string(old.ID()), replacement.Sid)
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

// Pause or fail the delete pipeline after cleanup has reserved all slots.
// The route must remain visible until those deletes finish.
type beforeRoomDelete struct {
	once  atomic.Bool
	pause func()
	fail  error
}

func (g *beforeRoomDelete) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (g *beforeRoomDelete) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (g *beforeRoomDelete) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) == 5 && cmds[0].Name() == "eval" && cmds[0].Args()[3] == service.RoomsKey && g.once.CompareAndSwap(false, true) {
			if g.fail != nil {
				return g.fail
			}
			g.pause()
		}
		return next(ctx, cmds)
	}
}

// A scan must defer while the previous owner clears its route and store.
// If cleanup outlives its lease, its delayed deletes must all be harmless.
func TestRoomReclaimDuringCleanup(t *testing.T) {
	for _, scenario := range []string{"during-lock", "expired-lock"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			rc := redisClientDocker(t)
			name := livekit.RoomName(guid.New("RM_"))
			if scenario == "expired-lock" {
				name += "{tag}"
			}
			router, id := redisRouterFor(t, rc)
			first := runningRoom(t, rc, router, id, name)
			b, nextID := redisRouterFor(t, rc)
			require.NoError(t, b.SetNodeForRoom(ctx, name, nextID))
			next := runningRoom(t, rc, b, nextID, name)
			require.NoError(t, router.SetNodeForRoom(ctx, name, id))
			room := next.GetRoom(ctx, name)
			room.OnParticipantChanged(func(types.Participant) {})
			p := rtc.NewMockParticipant("b", types.CurrentProtocol, false, false, room.LocalParticipantListener())
			require.NoError(t, room.Join(p, nil, &rtc.ParticipantOptions{}, nil))
			require.NoError(t, rc.HDel(ctx, service.RoomParticipantsPrefix+string(name), "b").Err())

			cleared, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			rc.AddHook(&beforeRoomDelete{pause: func() { close(cleared); <-resume }})
			go func() {
				defer close(done)
				first.GetRoom(ctx, name).Close(types.RoomCloseReasonAPIDelete)
			}()
			waitForRoomOperation(t, cleared)
			lock := service.RoomLockPrefix + string(name)
			token, err := rc.Get(ctx, lock).Result()
			require.NoError(t, err)
			next.ReassertRooms(ctx, time.Minute)
			require.Equal(t, string(id), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
			require.True(t, rc.HExists(ctx, service.RoomsKey, string(name)).Val())
			_, err = b.CompareAndSetNodeForRoom(ctx, name, id, nextID)
			require.ErrorIs(t, err, routing.ErrRoomCleanupInProgress)
			require.Equal(t, string(id), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
			require.Equal(t, token, rc.Get(ctx, lock).Val())

			if scenario == "during-lock" {
				unblock()
				waitForRoomOperation(t, done)
				require.ErrorIs(t, rc.HGet(ctx, service.RoomsKey, string(name)).Err(), redis.Nil)
			} else {
				require.Eventually(t, func() bool { return rc.Get(ctx, lock).Err() == redis.Nil }, 8*time.Second, 10*time.Millisecond)
				// The old route remains until the new node takes it over.
				owner, err := b.TakeOverRoomNode(ctx, name, id, false)
				require.NoError(t, err)
				require.Equal(t, nextID, owner)
			}
			next.ReassertRooms(ctx, time.Minute)
			store := service.NewRedisStore(rc)
			require.NoError(t, store.StoreAgentDispatch(ctx, &livekit.AgentDispatch{Room: string(name), Id: "D"}))
			require.NoError(t, store.StoreAgentJob(ctx, &livekit.Job{Room: &livekit.Room{Name: string(name)}, DispatchId: "D", Id: "J"}))
			check := func() {
				t.Helper()
				require.Equal(t, string(nextID), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
				ok, err := b.IsRoomNodeConfirmed(ctx, name, nextID)
				require.NoError(t, err)
				require.True(t, ok)
				stored, internal, err := store.LoadRoom(ctx, name, true)
				require.NoError(t, err)
				require.Equal(t, string(room.ID()), stored.Sid)
				require.NotNil(t, internal)
				participant, err := store.LoadParticipant(ctx, name, p.Identity())
				require.NoError(t, err)
				require.Equal(t, string(p.ID()), participant.Sid)
				require.True(t, rc.HExists(ctx, service.AgentDispatchPrefix+string(name), "D").Val())
				require.True(t, rc.HExists(ctx, service.AgentJobPrefix+string(name), "J").Val())
			}
			check()
			unblock()
			waitForRoomOperation(t, done)
			check()
			next.ReassertRooms(ctx, time.Minute)
			check()
		})
	}
}

// Closing the last instance must finish even if Redis took longer than
// the lease to execute the store deletes.
func TestIdleRoomCleanupAfterExpiry(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	router, id := redisRouterFor(t, rc)
	name := livekit.RoomName(guid.New("RM_"))
	rm := runningRoom(t, rc, router, id, name)
	store := service.NewRedisStore(rc)
	require.NoError(t, router.SetNodeForRoom(ctx, name, id))
	require.NoError(t, store.StoreParticipant(ctx, name, &livekit.ParticipantInfo{Identity: "alice", Sid: "PA_a"}))
	require.NoError(t, store.StoreAgentDispatch(ctx, &livekit.AgentDispatch{Room: string(name), Id: "D"}))
	require.NoError(t, store.StoreAgentJob(ctx, &livekit.Job{Room: &livekit.Room{Name: string(name)}, DispatchId: "D", Id: "J"}))

	cleared, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	rc.AddHook(&beforeRoomDelete{pause: func() { close(cleared); <-resume }})
	rm.GetRoom(ctx, name).Close(types.RoomCloseReasonIdleTimeout)
	waitForRoomOperation(t, cleared)
	lock := service.RoomLockPrefix + string(name)
	require.Eventually(t, func() bool { return rc.Get(ctx, lock).Err() == redis.Nil }, 8*time.Second, 10*time.Millisecond)
	unblock()
	require.Eventually(t, rm.RoomWorkDrained, 3*time.Second, time.Millisecond)
	require.Nil(t, rm.GetRoom(ctx, name))
	for _, hash := range []string{routing.NodeRoomKey, service.RoomsKey, service.RoomInternalKey} {
		require.ErrorIs(t, rc.HGet(ctx, hash, string(name)).Err(), redis.Nil, hash)
	}
	for _, prefix := range []string{service.RoomParticipantsPrefix, service.AgentDispatchPrefix, service.AgentJobPrefix} {
		count, err := rc.Exists(ctx, prefix+string(name)).Result()
		require.NoError(t, err)
		require.Zero(t, count, prefix)
	}
}

func TestRoomCleanupRetry(t *testing.T) {
	rc := redisClientDocker(t)
	for _, scenario := range []string{"one slot expired", "same SID", "new placement"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			name := livekit.RoomName(guid.New("RM_") + "{tag}")
			router, id := redisRouterFor(t, rc)
			rm := runningRoom(t, rc, router, id, name)
			store := service.NewRedisStore(rc)
			require.NoError(t, router.SetNodeForRoom(ctx, name, id))
			sid := string(rm.GetRoom(ctx, name).ID())
			rc.AddHook(&beforeRoomDelete{pause: func() {
				// Expire one slot independently of the others.
				key := "{" + service.RoomInternalKey + "}:delete:" + string(name)
				require.True(t, rc.PExpire(ctx, key, 0).Val())
				switch scenario {
				case "same SID":
					require.NoError(t, store.StoreRoom(ctx, &livekit.Room{Name: string(name), Sid: sid, Metadata: "replacement"}, &livekit.RoomInternal{SyncStreams: true}))
					require.NoError(t, store.StoreParticipant(ctx, name, &livekit.ParticipantInfo{Identity: "alice", Sid: "PA_new"}))
					require.NoError(t, store.StoreAgentDispatch(ctx, &livekit.AgentDispatch{Room: string(name), Id: "D"}))
					require.NoError(t, store.StoreAgentJob(ctx, &livekit.Job{Room: &livekit.Room{Name: string(name)}, DispatchId: "D", Id: "J"}))
				case "new placement":
					// Expire the gate too, then place on the very same node.
					require.ErrorIs(t, router.SetNodeForRoom(ctx, name, id), routing.ErrRoomCleanupInProgress)
					require.True(t, rc.PExpire(ctx, routing.RoomCleanupKey(name), 0).Val())
					require.NoError(t, router.SetNodeForRoom(ctx, name, id))
				}
			}})
			_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
			require.NoError(t, err)
			switch scenario {
			case "one slot expired":
				require.ErrorIs(t, rc.HGet(ctx, service.RoomInternalKey, string(name)).Err(), redis.Nil)
				require.ErrorIs(t, rc.HGet(ctx, service.RoomsKey, string(name)).Err(), redis.Nil)
			case "same SID":
				room, internal, err := store.LoadRoom(ctx, name, true)
				require.NoError(t, err)
				require.Equal(t, sid, room.Sid)
				require.Equal(t, "replacement", room.Metadata)
				require.True(t, internal.GetSyncStreams())
				p, err := store.LoadParticipant(ctx, name, "alice")
				require.NoError(t, err)
				require.Equal(t, "PA_new", p.Sid)
				require.True(t, rc.HExists(ctx, service.AgentDispatchPrefix+string(name), "D").Val())
				require.True(t, rc.HExists(ctx, service.AgentJobPrefix+string(name), "J").Val())
			case "new placement":
				require.Equal(t, string(id), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
				require.True(t, rc.HExists(ctx, service.RoomInternalKey, string(name)).Val())
			}
		})
	}
}

func TestRoomCleanupRetryStopsAtShutdown(t *testing.T) {
	rc := redisClientDocker(t)
	for _, shutdown := range []bool{false, true} {
		name := livekit.RoomName(guid.New("RM_"))
		router := &routingfakes.FakeRouter{}
		router.ClearRoomStateReturnsOnCall(0, routing.ErrRoomCleanupExpired)
		rm := runningRoom(t, rc, router, "ND_test", name)
		if shutdown {
			rm.Stop()
			require.Equal(t, 1, router.ClearRoomStateCallCount())
		} else {
			_, err := rm.DeleteRoom(t.Context(), &livekit.DeleteRoomRequest{Room: string(name)})
			require.NoError(t, err)
			require.Equal(t, 2, router.ClearRoomStateCallCount())
			require.ErrorIs(t, rc.HGet(t.Context(), service.RoomsKey, string(name)).Err(), redis.Nil)
		}
	}
}

func TestRepairRestoresEitherRoomHash(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	router, id := redisRouterFor(t, rc)
	name := livekit.RoomName(guid.New("RM_"))
	rm := runningRoom(t, rc, router, id, name)
	store := service.NewRedisStore(rc)
	for _, hash := range []string{service.RoomInternalKey, service.RoomsKey} {
		require.EqualValues(t, 1, rc.HDel(ctx, hash, string(name)).Val())
		rm.ReassertRooms(ctx, time.Minute)
		room, internal, err := store.LoadRoom(ctx, name, true)
		require.NoError(t, err)
		require.NotNil(t, internal)
		require.Equal(t, string(rm.GetRoom(ctx, name).ID()), room.Sid)
		require.Equal(t, "old", room.Metadata)
	}
}

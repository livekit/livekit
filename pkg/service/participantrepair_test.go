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

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
)

func TestParticipantRepairOnLocalStore(t *testing.T) {
	testParticipantRepair(t, service.NewLocalStore())
}

func TestParticipantRepairOnRedisStore(t *testing.T) {
	testParticipantRepair(t, redisStoreDocker(t))
}

func testParticipantRepair(t *testing.T, store service.ObjectStore) {
	ctx := context.Background()
	name := livekit.RoomName(guid.New("RM_"))
	old := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_old", Metadata: "old"}
	current := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_1", Metadata: "repaired"}
	newer := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_2", Metadata: "newer"}
	check := func(want *livekit.ParticipantInfo) {
		t.Helper()
		got, err := store.LoadParticipant(ctx, name, "p")
		require.NoError(t, err)
		require.True(t, proto.Equal(want, got), "got %v, want %v", got, want)
	}
	repair := func(observed, candidate *livekit.ParticipantInfo, want bool) {
		t.Helper()
		stored, err := store.RepairParticipant(ctx, name, observed, candidate)
		require.NoError(t, err)
		require.Equal(t, want, stored)
	}
	// Fill a missing field and replace a genuinely stale session.
	repair(nil, old, true)
	check(old)
	repair(old, current, true)
	check(current)
	// A missing-at-scan observation loses to an already populated field.
	repair(nil, old, false)
	check(current)
	// Compare the whole observation, even when just the metadata changed.
	changed := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_1", Metadata: "updated"}
	require.NoError(t, store.StoreParticipant(ctx, name, changed))
	repair(current, old, false)
	check(changed)
	require.NoError(t, store.DeleteParticipant(ctx, name, "p", "PA_1"))
	repair(changed, old, false)
	_, err := store.LoadParticipant(ctx, name, "p")
	require.ErrorIs(t, err, service.ErrParticipantNotFound)
	// The new session must win whether it stores before, after or during
	// the repair. Its own metadata must survive a cleanup by the old one.
	for i := range 40 {
		var observed *livekit.ParticipantInfo
		if i%2 != 0 {
			require.NoError(t, store.StoreParticipant(ctx, name, old))
			observed = old
		}
		start := make(chan struct{})
		var a, b error
		var wg sync.WaitGroup
		wg.Go(func() { <-start; _, a = store.RepairParticipant(ctx, name, observed, current) })
		wg.Go(func() { <-start; b = store.StoreParticipant(ctx, name, newer) })
		close(start)
		wg.Wait()
		require.NoError(t, a)
		require.NoError(t, b)
		require.NoError(t, store.DeleteParticipant(ctx, name, "p", "PA_1"))
		check(newer)
		require.NoError(t, store.DeleteParticipant(ctx, name, "p", "PA_2"))
	}
}

// Change the same field after the repair's read and before the Redis script.
type updateDuringRepair struct {
	redis.UniversalClient
	afterRead func()
}

func (c updateDuringRepair) HGet(ctx context.Context, key, field string) *redis.StringCmd {
	cmd := c.UniversalClient.HGet(ctx, key, field)
	c.afterRead()
	return cmd
}

func TestParticipantRepairComparesTheValueAtWriteTime(t *testing.T) {
	ctx := context.Background()
	rc := redisClientDocker(t)
	store := service.NewRedisStore(rc)
	name := livekit.RoomName(guid.New("RM_"))
	observed := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_0", Metadata: "initial"}
	candidate := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_1", Metadata: "repair"}
	updated := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_0", Metadata: "changed meanwhile"}
	require.NoError(t, store.StoreParticipant(ctx, name, observed))
	interleaved := service.NewRedisStore(updateDuringRepair{rc, sync.OnceFunc(func() {
		require.NoError(t, store.StoreParticipant(ctx, name, updated))
	})})
	stored, err := interleaved.RepairParticipant(ctx, name, observed, candidate)
	require.NoError(t, err)
	require.False(t, stored)
	got, err := store.LoadParticipant(ctx, name, "p")
	require.NoError(t, err)
	require.True(t, proto.Equal(updated, got), "a repair overwrote a change made after its read")
}

// Pause the next participant script after RedisStore has read the old entry.
// The replacement must also win if only the script's reply is delayed.
type delayedParticipantScript struct {
	redis.UniversalClient
	key             string
	armed           atomic.Bool
	holdAfter       bool
	entered, resume chan struct{}
}

func (c *delayedParticipantScript) EvalSha(ctx context.Context, sha string, keys []string, args ...any) *redis.Cmd {
	if len(keys) == 0 || keys[0] != c.key || !c.armed.Swap(false) {
		return c.UniversalClient.EvalSha(ctx, sha, keys, args...)
	}
	pause := func() {
		close(c.entered)
		<-c.resume
	}
	if c.holdAfter {
		defer pause()
	} else {
		pause()
	}
	return c.UniversalClient.EvalSha(ctx, sha, keys, args...)
}

func TestParticipantUpdateDuringRejoinOnRedisStore(t *testing.T) {
	for _, scenario := range []string{"before write", "before reply"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			rc := redisClientDocker(t)
			name := livekit.RoomName(guid.New("RM_"))
			gate := &delayedParticipantScript{
				UniversalClient: rc, key: service.RoomParticipantsPrefix + string(name),
				holdAfter: scenario == "before reply", entered: make(chan struct{}), resume: make(chan struct{}),
			}
			resume := sync.OnceFunc(func() { close(gate.resume) })
			defer resume()
			router, id := redisRouterFor(t, rc)
			room := runningRoom(t, gate, router, id, name).GetRoom(ctx, name)
			store := service.NewRedisStore(rc)
			p := rtc.NewMockParticipant("alice", types.CurrentProtocol, false, false, room.LocalParticipantListener())
			require.NoError(t, room.Join(p, nil, &rtc.ParticipantOptions{}, nil))
			// Load the update script so EVALSHA executes it even in a fresh store.
			p.SetMetadata("")
			p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: string(p.ID()), Metadata: "old"})
			gate.armed.Store(true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.SetMetadata("old")
			}()
			waitForRoomOperation(t, gate.entered)
			got, err := store.LoadParticipant(ctx, name, p.Identity())
			require.NoError(t, err)
			require.Equal(t, gate.holdAfter, got.Metadata == "old")

			p.IsDisconnectedReturns(true)
			room.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonDuplicateIdentity)
			// Publish over the old entry before the old session's delete.
			next := rtc.NewMockParticipant(p.Identity(), types.CurrentProtocol, false, false, room.LocalParticipantListener())
			require.NoError(t, room.Join(next, nil, &rtc.ParticipantOptions{}, nil))
			check := func() {
				t.Helper()
				got, err := store.LoadParticipant(ctx, name, next.Identity())
				require.NoError(t, err)
				require.True(t, proto.Equal(next.ToProto(), got), "unexpected participant %v", got)
			}
			check()
			resume()
			waitForRoomOperation(t, done)
			check()
		})
	}
}

func TestConcurrentParticipantUpdatesOnRedisStore(t *testing.T) {
	for _, scenario := range []string{"existing", "missing", "newer first"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			rc := redisClientDocker(t)
			name := livekit.RoomName(guid.New("RM_"))
			gate := func(client redis.UniversalClient) *delayedParticipantScript {
				return &delayedParticipantScript{
					UniversalClient: client, key: service.RoomParticipantsPrefix + string(name),
					entered: make(chan struct{}), resume: make(chan struct{}),
				}
			}
			second := gate(rc)
			first := gate(second)
			router, id := redisRouterFor(t, rc)
			room := runningRoom(t, first, router, id, name).GetRoom(ctx, name)
			store := service.NewRedisStore(rc)
			p := rtc.NewMockParticipant("alice", types.CurrentProtocol, false, false, room.LocalParticipantListener())
			require.NoError(t, room.Join(p, nil, &rtc.ParticipantOptions{}, nil))
			if scenario == "missing" {
				require.NoError(t, store.DeleteParticipant(ctx, name, p.Identity(), p.ID()))
			}

			// Pause both scripts after they have observed the same field.
			update := func(g *delayedParticipantScript, metadata string) func() {
				p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: string(p.ID()), Metadata: metadata})
				g.armed.Store(true)
				done := make(chan struct{})
				go func() {
					defer close(done)
					p.SetMetadata(metadata)
				}()
				resume := sync.OnceFunc(func() { close(g.resume) })
				t.Cleanup(resume)
				waitForRoomOperation(t, g.entered)
				return func() { resume(); waitForRoomOperation(t, done) }
			}
			older := update(first, "older")
			newer := update(second, "newer")
			if scenario == "newer first" {
				newer()
				older()
			} else {
				older()
				newer()
			}
			got, err := store.LoadParticipant(ctx, name, p.Identity())
			require.NoError(t, err)
			require.True(t, proto.Equal(p.ToProto(), got), "unexpected participant %v", got)
		})
	}
}

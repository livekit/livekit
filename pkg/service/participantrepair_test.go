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

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/guid"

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
	// Fill a missing field and replace a genuinely stale session.
	require.NoError(t, store.RepairParticipant(ctx, name, nil, old))
	check(old)
	require.NoError(t, store.RepairParticipant(ctx, name, old, current))
	check(current)
	// A missing-at-scan observation loses to an already populated field.
	require.NoError(t, store.RepairParticipant(ctx, name, nil, old))
	check(current)
	// Compare the whole observation, even when just the metadata changed.
	changed := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_1", Metadata: "updated"}
	require.NoError(t, store.StoreParticipant(ctx, name, changed))
	require.NoError(t, store.RepairParticipant(ctx, name, current, old))
	check(changed)
	require.NoError(t, store.DeleteParticipant(ctx, name, "p", "PA_1"))
	require.NoError(t, store.RepairParticipant(ctx, name, changed, old))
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
		wg.Go(func() { <-start; a = store.RepairParticipant(ctx, name, observed, current) })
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
	require.NoError(t, interleaved.RepairParticipant(ctx, name, observed, candidate))
	got, err := store.LoadParticipant(ctx, name, "p")
	require.NoError(t, err)
	require.True(t, proto.Equal(updated, got), "a repair overwrote a change made after its read")
}

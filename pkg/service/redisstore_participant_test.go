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
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/guid"
)

// Participants leaving a room at once, as when a large meeting ends, each delete their own entry,
// and none of the deletes fails or leaves its entry behind.
func TestConcurrentParticipantDeletesLeaveNoEntries(t *testing.T) {
	ctx := context.Background()
	rs := redisStoreDocker(t)
	roomName := livekit.RoomName(guid.New("RM_"))

	for _, n := range []int{4, 8, 16, 32, 64} {
		for round := range 5 {
			for i := range n {
				require.NoError(t, rs.StoreParticipant(ctx, roomName, &livekit.ParticipantInfo{
					Identity: fmt.Sprintf("p%d", i), Sid: fmt.Sprintf("PA_%d", i),
				}))
			}
			start := make(chan struct{})
			var failed atomic.Int32
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					<-start
					if err := rs.DeleteParticipant(ctx, roomName, livekit.ParticipantIdentity(fmt.Sprintf("p%d", i)), livekit.ParticipantID(fmt.Sprintf("PA_%d", i))); err != nil {
						failed.Add(1)
					}
				})
			}
			close(start)
			wg.Wait()
			left, err := rs.ListParticipants(ctx, roomName)
			require.NoError(t, err)
			require.Zero(t, failed.Load(), "%d of %d concurrent deletes failed (round %d)", failed.Load(), n, round)
			require.Empty(t, left, "%d of %d concurrent leavers' entries were left (round %d)", len(left), n, round)
		}
	}
}

// Leaves, rejoins of the same identities as new sessions, and updates of participants who stay run
// against each other at random. Every delete succeeds; a session that left has no entry, unless
// its identity rejoined, when the newer session's entry is kept; and every participant who stayed
// keeps its entry.
func TestRandomizedLeavesRejoinsAndUpdatesKeepTheRightEntries(t *testing.T) {
	ctx := context.Background()
	rs := redisStoreDocker(t)
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))

	const identities = 48
	for round := range 20 {
		roomName := livekit.RoomName(guid.New("RM_"))
		type plan struct {
			leaves, rejoins bool
			delay           time.Duration
		}
		plans := make([]plan, identities)
		for i := range plans {
			leaves := rng.IntN(4) != 0
			plans[i] = plan{leaves: leaves, rejoins: leaves && rng.IntN(3) == 0, delay: time.Duration(rng.Int64N(int64(2 * time.Millisecond)))}
			require.NoError(t, rs.StoreParticipant(ctx, roomName, &livekit.ParticipantInfo{
				Identity: fmt.Sprintf("p%d", i), Sid: fmt.Sprintf("PA_%d_1", i),
			}))
		}

		start := make(chan struct{})
		var failed atomic.Int32
		var wg sync.WaitGroup
		for i, p := range plans {
			identity := livekit.ParticipantIdentity(fmt.Sprintf("p%d", i))
			switch {
			case p.leaves:
				wg.Go(func() {
					<-start
					time.Sleep(p.delay)
					if err := rs.DeleteParticipant(ctx, roomName, identity, livekit.ParticipantID(fmt.Sprintf("PA_%d_1", i))); err != nil {
						failed.Add(1)
					}
				})
				if p.rejoins {
					wg.Go(func() {
						<-start
						time.Sleep(2*time.Millisecond - p.delay)
						if err := rs.StoreParticipant(ctx, roomName, &livekit.ParticipantInfo{
							Identity: string(identity), Sid: fmt.Sprintf("PA_%d_2", i),
						}); err != nil {
							failed.Add(1)
						}
					})
				}
			default:
				wg.Go(func() {
					<-start
					for v := range 5 {
						time.Sleep(p.delay / 5)
						if err := rs.StoreParticipant(ctx, roomName, &livekit.ParticipantInfo{
							Identity: string(identity), Sid: fmt.Sprintf("PA_%d_1", i), Metadata: fmt.Sprintf("v%d", v),
						}); err != nil {
							failed.Add(1)
						}
					}
				})
			}
		}
		close(start)
		wg.Wait()
		require.Zero(t, failed.Load(), "round %d: calls failed", round)

		stored, err := rs.ListParticipants(ctx, roomName)
		require.NoError(t, err)
		sids := map[string]string{}
		for _, p := range stored {
			sids[p.Identity] = p.Sid
		}
		for i, p := range plans {
			identity := fmt.Sprintf("p%d", i)
			switch {
			case p.rejoins:
				require.Equal(t, fmt.Sprintf("PA_%d_2", i), sids[identity], "round %d: the rejoined session of %s lost its entry", round, identity)
			case p.leaves:
				require.NotContains(t, sids, identity, "round %d: %s left but its entry was kept", round, identity)
			default:
				require.Equal(t, fmt.Sprintf("PA_%d_1", i), sids[identity], "round %d: %s stayed but lost its entry", round, identity)
			}
		}
	}
}

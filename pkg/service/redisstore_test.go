// Copyright 2023 LiveKit, Inc.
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
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/ingress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/service"
)

func redisStoreDocker(t testing.TB) *service.RedisStore {
	return service.NewRedisStore(redisClientDocker(t))
}

func redisStore(t testing.TB) *service.RedisStore {
	return service.NewRedisStore(redisClient(t))
}

func TestRoomInternal(t *testing.T) {
	ctx := context.Background()
	rs := redisStore(t)

	room := &livekit.Room{
		Sid:  "123",
		Name: "test_room",
	}
	internal := &livekit.RoomInternal{
		TrackEgress: &livekit.AutoTrackEgress{Filepath: "egress"},
	}

	require.NoError(t, rs.StoreRoom(ctx, room, internal))
	actualRoom, actualInternal, err := rs.LoadRoom(ctx, livekit.RoomName(room.Name), true)
	require.NoError(t, err)
	require.Equal(t, room.Sid, actualRoom.Sid)
	require.Equal(t, internal.TrackEgress.Filepath, actualInternal.TrackEgress.Filepath)

	// remove internal
	require.NoError(t, rs.StoreRoom(ctx, room, nil))
	_, actualInternal, err = rs.LoadRoom(ctx, livekit.RoomName(room.Name), true)
	require.NoError(t, err)
	require.Nil(t, actualInternal)

	// clean up
	require.NoError(t, rs.DeleteRoom(ctx, "test_room"))
}

func TestParticipantPersistence(t *testing.T) {
	ctx := context.Background()
	rs := redisStore(t)

	roomName := livekit.RoomName("room1")
	_ = rs.DeleteRoom(ctx, roomName)

	p := &livekit.ParticipantInfo{
		Sid:      "PA_test",
		Identity: "test",
		State:    livekit.ParticipantInfo_ACTIVE,
		Tracks: []*livekit.TrackInfo{
			{
				Sid:  "track1",
				Type: livekit.TrackType_AUDIO,
				Name: "audio",
			},
		},
	}

	// create the participant
	require.NoError(t, rs.StoreParticipant(ctx, roomName, p))

	// result should match
	pGet, err := rs.LoadParticipant(ctx, roomName, livekit.ParticipantIdentity(p.Identity))
	require.NoError(t, err)
	require.Equal(t, p.Identity, pGet.Identity)
	require.Equal(t, len(p.Tracks), len(pGet.Tracks))
	require.Equal(t, p.Tracks[0].Sid, pGet.Tracks[0].Sid)

	// list should return one participant
	participants, err := rs.ListParticipants(ctx, roomName)
	require.NoError(t, err)
	require.Len(t, participants, 1)

	// deleting participant should return to normal
	require.NoError(t, rs.DeleteParticipant(ctx, roomName, livekit.ParticipantIdentity(p.Identity)))

	participants, err = rs.ListParticipants(ctx, roomName)
	require.NoError(t, err)
	require.Len(t, participants, 0)

	// shouldn't be able to get it
	_, err = rs.LoadParticipant(ctx, roomName, livekit.ParticipantIdentity(p.Identity))
	require.Equal(t, err, service.ErrParticipantNotFound)
}

func TestRoomLock(t *testing.T) {
	ctx := context.Background()
	rs := redisStore(t)
	lockInterval := 5 * time.Millisecond
	roomName := livekit.RoomName("myroom")

	t.Run("normal locking", func(t *testing.T) {
		token, err := rs.LockRoom(ctx, roomName, lockInterval)
		require.NoError(t, err)
		require.NotEmpty(t, token)
		require.NoError(t, rs.UnlockRoom(ctx, roomName, token))
	})

	t.Run("waits before acquiring lock", func(t *testing.T) {
		token, err := rs.LockRoom(ctx, roomName, lockInterval)
		require.NoError(t, err)
		require.NotEmpty(t, token)
		unlocked := atomic.NewUint32(0)
		wg := sync.WaitGroup{}

		wg.Add(1)
		go func() {
			// attempt to lock again
			defer wg.Done()
			token2, err := rs.LockRoom(ctx, roomName, lockInterval)
			require.NoError(t, err)
			defer rs.UnlockRoom(ctx, roomName, token2)
			require.Equal(t, uint32(1), unlocked.Load())
		}()

		// release after 2 ms
		time.Sleep(2 * time.Millisecond)
		unlocked.Store(1)
		_ = rs.UnlockRoom(ctx, roomName, token)

		wg.Wait()
	})

	t.Run("lock expires", func(t *testing.T) {
		token, err := rs.LockRoom(ctx, roomName, lockInterval)
		require.NoError(t, err)
		defer rs.UnlockRoom(ctx, roomName, token)

		time.Sleep(lockInterval + time.Millisecond)
		token2, err := rs.LockRoom(ctx, roomName, lockInterval)
		require.NoError(t, err)
		_ = rs.UnlockRoom(ctx, roomName, token2)
	})
}

func TestEgressStore(t *testing.T) {
	ctx := context.Background()
	rs := redisStore(t)

	roomName := "egress-test"

	// store egress info
	info := &livekit.EgressInfo{
		EgressId: guid.New(utils.EgressPrefix),
		RoomId:   guid.New(utils.RoomPrefix),
		RoomName: roomName,
		Status:   livekit.EgressStatus_EGRESS_STARTING,
		Request: &livekit.EgressInfo_RoomComposite{
			RoomComposite: &livekit.RoomCompositeEgressRequest{
				RoomName: roomName,
				Layout:   "speaker-dark",
			},
		},
	}
	require.NoError(t, rs.StoreEgress(ctx, info))
	t.Cleanup(func() { cleanEgress(ctx, rs, info) })

	// load
	res, err := rs.LoadEgress(ctx, info.EgressId)
	require.NoError(t, err)
	require.Equal(t, res.EgressId, info.EgressId)

	// store another
	info2 := &livekit.EgressInfo{
		EgressId: guid.New(utils.EgressPrefix),
		RoomId:   guid.New(utils.RoomPrefix),
		RoomName: "another-egress-test",
		Status:   livekit.EgressStatus_EGRESS_STARTING,
		Request: &livekit.EgressInfo_RoomComposite{
			RoomComposite: &livekit.RoomCompositeEgressRequest{
				RoomName: "another-egress-test",
				Layout:   "speaker-dark",
			},
		},
	}
	require.NoError(t, rs.StoreEgress(ctx, info2))
	t.Cleanup(func() { cleanEgress(ctx, rs, info2) })

	// update
	info2.Status = livekit.EgressStatus_EGRESS_COMPLETE
	info2.EndedAt = time.Now().Add(-24 * time.Hour).UnixNano()
	require.NoError(t, rs.UpdateEgress(ctx, info2))

	// list
	list, err := rs.ListEgress(ctx, "", false)
	require.NoError(t, err)
	require.Subset(t, egressIDs(list), []string{info.EgressId, info2.EgressId})

	// list by room
	list, err = rs.ListEgress(ctx, livekit.RoomName(roomName), false)
	require.NoError(t, err)
	require.Equal(t, []string{info.EgressId}, egressIDs(list))

	// update
	info.Status = livekit.EgressStatus_EGRESS_COMPLETE
	info.EndedAt = time.Now().Add(-24 * time.Hour).UnixNano()
	require.NoError(t, rs.UpdateEgress(ctx, info))

	// clean
	require.NoError(t, rs.CleanEndedEgress())

	// gone -- both of them, since the one in the other room is swept by the
	// same call and would otherwise be left behind
	for _, id := range []string{info.EgressId, info2.EgressId} {
		_, err = rs.LoadEgress(ctx, id)
		require.ErrorIs(t, err, service.ErrEgressNotFound)
	}
}

// egressIDs is what a listing can be asserted on: the store is a redis the
// whole run shares, and on a development machine one that outlives the run, so
// anything else on it is in the listing too.
func egressIDs(list []*livekit.EgressInfo) []string {
	ids := make([]string, 0, len(list))
	for _, info := range list {
		ids = append(ids, info.EgressId)
	}
	return ids
}

// cleanEgress ends an egress and sweeps it, so that a test which failed before
// it got that far does not leave a record behind for the next run to trip over.
func cleanEgress(ctx context.Context, rs *service.RedisStore, info *livekit.EgressInfo) {
	if _, err := rs.LoadEgress(ctx, info.EgressId); err != nil {
		// already swept, and UpdateEgress would write it back
		return
	}

	info.Status = livekit.EgressStatus_EGRESS_COMPLETE
	info.EndedAt = time.Now().Add(-24 * time.Hour).UnixNano()
	if err := rs.UpdateEgress(ctx, info); err != nil {
		return
	}
	_ = rs.CleanEndedEgress()
}

func TestCleanEndedEgressRoomNameWithSeparator(t *testing.T) {
	ctx := context.Background()
	rc := redisClient(t)
	rs := service.NewRedisStore(rc)

	endEgress := func(roomName string, endedAt time.Time) *livekit.EgressInfo {
		info := &livekit.EgressInfo{
			EgressId: guid.New(utils.EgressPrefix),
			RoomId:   guid.New(utils.RoomPrefix),
			RoomName: roomName,
			Status:   livekit.EgressStatus_EGRESS_STARTING,
		}
		require.NoError(t, rs.StoreEgress(ctx, info))

		info.Status = livekit.EgressStatus_EGRESS_COMPLETE
		info.EndedAt = endedAt.UnixNano()
		require.NoError(t, rs.UpdateEgress(ctx, info))

		// tests share the Redis, and other tests list every egress
		t.Cleanup(func() {
			rc.HDel(context.Background(), service.EgressKey, info.EgressId)
			rc.HDel(context.Background(), service.EndedEgressKey, info.EgressId)
			rc.Del(context.Background(), service.RoomEgressPrefix+info.RoomName)
		})
		return info
	}
	requireCleaned := func(info *livekit.EgressInfo, cleaned bool) {
		_, err := rs.LoadEgress(ctx, info.EgressId)
		ended, herr := rc.HExists(ctx, service.EndedEgressKey, info.EgressId).Result()
		require.NoError(t, herr)
		inRoom, serr := rc.SIsMember(ctx, service.RoomEgressPrefix+info.RoomName, info.EgressId).Result()
		require.NoError(t, serr)
		if cleaned {
			require.ErrorIs(t, err, service.ErrEgressNotFound, info.RoomName)
		} else {
			require.NoError(t, err, info.RoomName)
		}
		require.Equal(t, !cleaned, ended, info.RoomName)
		require.Equal(t, !cleaned, inRoom, info.RoomName)
	}

	// the ended egress index stores "<room>|<endedAt>"
	suffix := guid.New("")
	old := time.Now().Add(-25 * time.Hour)
	recent := time.Now().Add(-time.Hour)
	oldSeparator := endEgress("egress|test|"+suffix, old)
	oldPlain := endEgress("egress-test-"+suffix, old)
	recentSeparator := endEgress("egress|recent|"+suffix, recent)
	recentPlain := endEgress("egress-recent-"+suffix, recent)

	require.NoError(t, rs.CleanEndedEgress())

	requireCleaned(oldSeparator, true)
	requireCleaned(oldPlain, true)
	requireCleaned(recentSeparator, false)
	requireCleaned(recentPlain, false)
}

func TestIngressStore(t *testing.T) {
	ctx := context.Background()
	rs := redisStore(t)

	info := &livekit.IngressInfo{
		IngressId: "ingressId",
		StreamKey: "streamKey",
		State: &livekit.IngressState{
			StartedAt: 2,
		},
	}

	err := rs.StoreIngress(ctx, info)
	require.NoError(t, err)

	err = rs.UpdateIngressState(ctx, info.IngressId, info.State)
	require.NoError(t, err)

	t.Cleanup(func() {
		rs.DeleteIngress(ctx, info)
	})

	pulledInfo, err := rs.LoadIngress(ctx, "ingressId")
	require.NoError(t, err)
	compareIngressInfo(t, pulledInfo, info)

	infos, err := rs.ListIngress(ctx, "room")
	require.NoError(t, err)
	require.Equal(t, 0, len(infos))

	info.RoomName = "room"
	err = rs.UpdateIngress(ctx, info)
	require.NoError(t, err)

	infos, err = rs.ListIngress(ctx, "room")
	require.NoError(t, err)

	require.NoError(t, err)
	require.Equal(t, 1, len(infos))
	compareIngressInfo(t, infos[0], info)

	info.RoomName = ""
	err = rs.UpdateIngress(ctx, info)
	require.NoError(t, err)

	infos, err = rs.ListIngress(ctx, "room")
	require.NoError(t, err)
	require.Equal(t, 0, len(infos))

	info.State.StartedAt = 1
	err = rs.UpdateIngressState(ctx, info.IngressId, info.State)
	require.Equal(t, ingress.ErrIngressOutOfDate, err)

	info.State.StartedAt = 3
	err = rs.UpdateIngressState(ctx, info.IngressId, info.State)
	require.NoError(t, err)

	infos, err = rs.ListIngress(ctx, "")
	require.NoError(t, err)
	require.Equal(t, 1, len(infos))
	require.Equal(t, "", infos[0].RoomName)
}

func TestAgentStore(t *testing.T) {
	ctx := context.Background()
	rs := redisStore(t)

	ad := &livekit.AgentDispatch{
		Id:        "dispatch_id",
		AgentName: "agent_name",
		Metadata:  "metadata",
		Room:      "room_name",
		State: &livekit.AgentDispatchState{
			CreatedAt: 1,
			DeletedAt: 2,
			Jobs: []*livekit.Job{
				&livekit.Job{
					Id:         "job_id",
					DispatchId: "dispatch_id",
					Type:       livekit.JobType_JT_PUBLISHER,
					Room: &livekit.Room{
						Name: "room_name",
					},
					Participant: &livekit.ParticipantInfo{
						Identity: "identity",
						Name:     "name",
					},
					Namespace: "ns",
					Metadata:  "metadata",
					AgentName: "agent_name",
					State: &livekit.JobState{
						Status:    livekit.JobStatus_JS_RUNNING,
						StartedAt: 3,
						EndedAt:   4,
						Error:     "error",
					},
				},
			},
		},
	}

	err := rs.StoreAgentDispatch(ctx, ad)
	require.NoError(t, err)

	rd, err := rs.ListAgentDispatches(ctx, "not_a_room")
	require.NoError(t, err)
	require.Equal(t, 0, len(rd))

	rd, err = rs.ListAgentDispatches(ctx, "room_name")
	require.NoError(t, err)
	require.Equal(t, 1, len(rd))

	expected := proto.CloneOf(ad)
	expected.State.Jobs = nil
	require.True(t, proto.Equal(expected, rd[0]))

	err = rs.StoreAgentJob(ctx, ad.State.Jobs[0])
	require.NoError(t, err)

	rd, err = rs.ListAgentDispatches(ctx, "room_name")
	require.NoError(t, err)
	require.Equal(t, 1, len(rd))

	expected = proto.CloneOf(ad)
	expected.State.Jobs[0].Room = nil
	expected.State.Jobs[0].Participant = &livekit.ParticipantInfo{
		Identity: "identity",
	}
	require.True(t, proto.Equal(expected, rd[0]))

	err = rs.DeleteAgentJob(ctx, ad.State.Jobs[0])
	require.NoError(t, err)

	rd, err = rs.ListAgentDispatches(ctx, "room_name")
	require.NoError(t, err)
	require.Equal(t, 1, len(rd))

	expected = proto.CloneOf(ad)
	expected.State.Jobs = nil
	require.True(t, proto.Equal(expected, rd[0]))

	err = rs.DeleteAgentDispatch(ctx, ad)
	require.NoError(t, err)

	rd, err = rs.ListAgentDispatches(ctx, "room_name")
	require.NoError(t, err)
	require.Equal(t, 0, len(rd))
}

func compareIngressInfo(t *testing.T, expected, v *livekit.IngressInfo) {
	require.Equal(t, expected.IngressId, v.IngressId)
	require.Equal(t, expected.StreamKey, v.StreamKey)
	require.Equal(t, expected.RoomName, v.RoomName)
}

func TestRedisListRoomsRequestedNamesAreUnique(t *testing.T) {
	ctx := context.Background()
	store := service.NewRedisStore(redisClient(t))
	for _, name := range []string{"alpha", "beta"} {
		require.NoError(t, store.StoreRoom(ctx, &livekit.Room{Name: name, Sid: "RM_" + name}, nil))
	}
	cases := []struct {
		name      string
		requested []livekit.RoomName
		expected  []string
	}{
		{"duplicate names", []livekit.RoomName{"alpha", "beta", "alpha", "missing", "beta"}, []string{"alpha", "beta"}},
		{"explicit empty selection", []livekit.RoomName{}, nil},
		{"unknown rooms", []livekit.RoomName{"missing", "missing"}, nil},
		{"nil selects every room", nil, []string{"alpha", "beta"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rooms, err := store.ListRooms(ctx, tc.requested)
			require.NoError(t, err)
			names := make([]string, 0, len(rooms))
			for _, room := range rooms {
				if tc.requested == nil && room.Name != "alpha" && room.Name != "beta" {
					// other test packages store rooms in the same Redis
					continue
				}
				names = append(names, room.Name)
				require.Equal(t, "RM_"+room.Name, room.Sid)
			}
			require.ElementsMatch(t, tc.expected, names)
		})
	}
}

func TestLocalListRoomsSelectionSemantics(t *testing.T) {
	ctx := context.Background()
	store := service.NewLocalStore()
	for _, name := range []string{"alpha", "beta"} {
		internal := &livekit.RoomInternal{}
		require.NoError(t, store.StoreRoom(ctx, &livekit.Room{Name: name, Sid: "RM_" + name}, internal))

		// Editing a loaded room must not change the published messages.
		room, settings, err := store.LoadRoom(ctx, livekit.RoomName(name), true)
		require.NoError(t, err)
		room.Metadata = "updated"
		settings.SyncStreams = true
		require.False(t, internal.SyncStreams)
	}
	cases := []struct {
		name      string
		requested []livekit.RoomName
		expected  []string
	}{
		{"nil selects every room", nil, []string{"alpha", "beta"}},
		{"explicit empty selection", []livekit.RoomName{}, nil},
		{"duplicate names", []livekit.RoomName{"alpha", "alpha"}, []string{"alpha"}},
		{"unknown rooms", []livekit.RoomName{"missing", "missing"}, nil},
		{"mixed selection", []livekit.RoomName{"beta", "missing", "alpha", "beta"}, []string{"alpha", "beta"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rooms, err := store.ListRooms(ctx, tc.requested)
			require.NoError(t, err)
			names := make([]string, 0, len(rooms))
			for _, room := range rooms {
				names = append(names, room.Name)
				require.Equal(t, "RM_"+room.Name, room.Sid)
				require.Empty(t, room.Metadata)
			}
			require.ElementsMatch(t, tc.expected, names)
		})
	}
}

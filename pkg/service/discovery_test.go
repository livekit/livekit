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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/telemetry"
)

func updateResponse(participants ...*livekit.ParticipantInfo) *livekit.SignalResponse {
	return &livekit.SignalResponse{
		Message: &livekit.SignalResponse_Update{Update: &livekit.ParticipantUpdate{Participants: participants}},
	}
}

func TestDiscoveryTracker(t *testing.T) {
	participant := func(id, identity string, trackIDs ...string) *livekit.ParticipantInfo {
		pi := &livekit.ParticipantInfo{Sid: id, Identity: identity}
		for _, trackID := range trackIDs {
			pi.Tracks = append(pi.Tracks, &livekit.TrackInfo{Sid: trackID})
		}
		return pi
	}
	left := func(id, identity string) *livekit.ParticipantInfo {
		return &livekit.ParticipantInfo{Sid: id, Identity: identity, State: livekit.ParticipantInfo_DISCONNECTED}
	}

	var got []telemetry.DiscoveryReport
	number := 0
	d := newDiscoveryTracker(func(report telemetry.DiscoveryReport) {
		number++
		require.Equal(t, number, report.Number)
		got = append(got, report)
	}, nil, telemetry.DiscoveryReport{ParticipantID: "PA_me"}, "me")

	// sends the update, and checks what was reported for it
	expect := func(participants []livekit.ParticipantID, tracks []livekit.TrackID, res *livekit.SignalResponse) {
		t.Helper()
		got = nil
		d.ResponseSent(res)
		require.Empty(t, got)
		d.Report()
		if participants == nil && tracks == nil {
			require.Empty(t, got)
			return
		}
		require.Len(t, got, 1)
		require.False(t, got[0].Final)
		require.Equal(t, livekit.ParticipantID("PA_me"), got[0].ParticipantID)
		require.Len(t, got[0].Discoveries, 1)
		require.False(t, got[0].Discoveries[0].At.IsZero())
		require.Equal(t, participants, got[0].Discoveries[0].Participants)
		require.Equal(t, tracks, got[0].Discoveries[0].Tracks)
	}

	expect([]livekit.ParticipantID{"PA_a"}, []livekit.TrackID{"TR_1"}, updateResponse(participant("PA_me", "me", "TR_me"), participant("PA_a", "a", "TR_1")))
	// nothing new
	expect(nil, nil, updateResponse(participant("PA_a", "a", "TR_1")))
	// a new track, and one that was unpublished and is published again
	expect(nil, []livekit.TrackID{"TR_2"}, updateResponse(participant("PA_a", "a", "TR_2")))
	expect(nil, []livekit.TrackID{"TR_1"}, updateResponse(participant("PA_a", "a", "TR_1", "TR_2")))
	// a new session of the same identity, the end of the old one is seen later
	expect([]livekit.ParticipantID{"PA_a2"}, nil, updateResponse(participant("PA_a2", "a")))
	expect(nil, nil, updateResponse(left("PA_a", "a")))
	expect(nil, nil, updateResponse(participant("PA_a2", "a")))
	// never announced
	expect(nil, nil, updateResponse(left("PA_b", "b")))

	// updates are grouped, a reconnected client learns the room after them
	got = nil
	d.ResponseSent(updateResponse(participant("PA_c", "c")))
	d.ResponseSent(updateResponse(participant("PA_c", "c", "TR_3")))
	d.ResponseSent(&livekit.SignalResponse{
		Message: &livekit.SignalResponse_RoomUpdate{RoomUpdate: &livekit.RoomUpdate{Room: &livekit.Room{Sid: "RM_1"}}},
	})
	d.Report()
	require.Len(t, got, 1)
	require.Equal(t, livekit.RoomID("RM_1"), got[0].RoomID)
	require.Len(t, got[0].Discoveries, 2)
	require.Equal(t, []livekit.ParticipantID{"PA_c"}, got[0].Discoveries[0].Participants)
	require.Equal(t, []livekit.TrackID{"TR_3"}, got[0].Discoveries[1].Tracks)

	// a room move starts over
	expect([]livekit.ParticipantID{"PA_a2"}, nil, &livekit.SignalResponse{
		Message: &livekit.SignalResponse_RoomMoved{RoomMoved: &livekit.RoomMovedResponse{
			Room:              &livekit.Room{Sid: "RM_2"},
			Participant:       participant("PA_me", "me"),
			OtherParticipants: []*livekit.ParticipantInfo{participant("PA_a2", "a")},
		}},
	})
	require.Equal(t, livekit.RoomID("RM_2"), got[0].RoomID)
	require.False(t, got[0].Truncated)

	// above the limit
	var many []*livekit.ParticipantInfo
	for i := range maxKnownParticipants {
		many = append(many, participant(fmt.Sprintf("PA_%d", i), fmt.Sprintf("p%d", i)))
	}
	got = nil
	d.ResponseSent(updateResponse(many...))
	d.Report()
	require.Len(t, got, 1)
	require.Len(t, got[0].Discoveries[0].Participants, maxKnownParticipants-1)
	require.True(t, got[0].Truncated)
	// one that was left out is not reported late when there is space again
	expect(nil, nil, updateResponse(left("PA_0", "p0")))
	expect(nil, nil, updateResponse(many[maxKnownParticipants-1]))

	// the final report is sent once, even with nothing new
	got = nil
	d.Stop()
	d.Report()
	require.Len(t, got, 1)
	require.True(t, got[0].Final)
	require.Empty(t, got[0].Discoveries)
}

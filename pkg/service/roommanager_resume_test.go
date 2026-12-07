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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc/types"
)

func TestStartSessionResumeChecksParticipantSID(t *testing.T) {
	const roomName = "resume-room"
	const identity = "alice"

	for _, tc := range []struct {
		name string
		// the SID the resume carries, from the live participant's SID
		sid        func(live livekit.ParticipantID) livekit.ParticipantID
		wantResume bool
	}{
		{name: "same SID resumes", sid: func(live livekit.ParticipantID) livekit.ParticipantID { return live }, wantResume: true},
		{name: "no SID resumes", sid: func(livekit.ParticipantID) livekit.ParticipantID { return "" }, wantResume: true},
		{name: "SID of a replaced participant is refused", sid: func(livekit.ParticipantID) livekit.ParticipantID { return "PA_replaced" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf, err := config.NewConfig("", true, nil, nil)
			require.NoError(t, err)
			rm := newTestRoomManager(t, conf, nil)

			join := func(reconnect bool, sid livekit.ParticipantID, sink *routingfakes.FakeMessageSink) error {
				return rm.StartSession(context.Background(), routing.ParticipantInit{
					Identity:   identity,
					ID:         sid,
					Reconnect:  reconnect,
					Grants:     &auth.ClaimGrants{Identity: identity, Video: &auth.VideoGrant{RoomJoin: true, Room: roomName}},
					Client:     &livekit.ClientInfo{Protocol: int32(types.CurrentProtocol)},
					CreateRoom: &livekit.CreateRoomRequest{Name: roomName},
				}, &routingfakes.FakeMessageSource{}, sink, false)
			}

			liveSink := &routingfakes.FakeMessageSink{}
			require.NoError(t, join(false, "", liveSink))
			room := rm.GetRoom(context.Background(), roomName)
			require.NotNil(t, room)
			live := room.GetParticipant(identity)
			require.NotNil(t, live)

			resumeSink := &routingfakes.FakeMessageSink{}
			err = join(true, tc.sid(live.ID()), resumeSink)
			// the participant is never replaced by a resume
			require.Same(t, live, room.GetParticipant(identity))

			if tc.wantResume {
				require.NoError(t, err)
				require.Equal(t, 1, liveSink.CloseCallCount(), "the resumed session moves to the new signal connection")
				return
			}

			require.Error(t, err)
			require.Zero(t, liveSink.CloseCallCount(), "the live session keeps its signal connection")
			require.Equal(t, 1, resumeSink.WriteMessageCallCount())
			leave := resumeSink.WriteMessageArgsForCall(0).(*livekit.SignalResponse).GetLeave()
			require.NotNil(t, leave, "the client is told to reconnect")
			require.Equal(t, livekit.DisconnectReason_STATE_MISMATCH, leave.Reason)
			require.Equal(t, livekit.LeaveRequest_RECONNECT, leave.Action)
		})
	}
}

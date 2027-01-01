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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability/roomobs"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

func TestRTCValidateDoesNotParseMultipartBodies(t *testing.T) {
	body := &unreadBody{}
	req := httptest.NewRequest(http.MethodGet, "/rtc/v1/validate", nil)
	req.Body = body
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	req = req.WithContext(WithGrants(req.Context(), &auth.ClaimGrants{Video: &auth.VideoGrant{RoomJoin: true}}, "key"))
	_, _, code, err := (&RTCService{}).validateInternal(logger.GetLogger(), req, true, true)
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, code)
	require.Zero(t, body.reads)
}

func TestRTCConnectParamsComeFromURL(t *testing.T) {
	form := "--x\r\nContent-Disposition: form-data; name=\"sdk\"\r\n\r\nandroid\r\n--x--\r\n"
	req := httptest.NewRequest(http.MethodGet, "/rtc?sdk=js&version=2.1.0", strings.NewReader(form))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	ci := ParseClientInfo(req)
	require.Equal(t, livekit.ClientInfo_JS, ci.Sdk)
	require.Equal(t, "2.1.0", ci.Version)
}

func leaveResponse(action livekit.LeaveRequest_Action) *livekit.SignalResponse {
	return &livekit.SignalResponse{
		Message: &livekit.SignalResponse_Leave{
			Leave: &livekit.LeaveRequest{
				Action: action,
				Reason: livekit.DisconnectReason_MIGRATION,
			},
		},
	}
}

func TestDrainMessageSource(t *testing.T) {
	collect := func(msgs *[]proto.Message) func(proto.Message) bool {
		return func(msg proto.Message) bool {
			*msgs = append(*msgs, msg)
			return true
		}
	}

	t.Run("drains queued messages of a closed source", func(t *testing.T) {
		source := routing.NewDefaultMessageChannel("CO_test")
		require.NoError(t, source.WriteMessage(leaveResponse(livekit.LeaveRequest_RESUME)))
		require.NoError(t, source.WriteMessage(leaveResponse(livekit.LeaveRequest_RECONNECT)))
		source.Close()

		var got []proto.Message
		require.True(t, drainMessageSource(source, time.Second, collect(&got)))
		require.Len(t, got, 2)
		require.Equal(
			t,
			livekit.LeaveRequest_RESUME,
			got[0].(*livekit.SignalResponse).GetLeave().GetAction(),
		)
		require.Equal(
			t,
			livekit.LeaveRequest_RECONNECT,
			got[1].(*livekit.SignalResponse).GetLeave().GetAction(),
		)
	})

	t.Run("drains messages written while draining", func(t *testing.T) {
		source := routing.NewDefaultMessageChannel("CO_test")
		// mimics the relay pushing a message that was still in flight when the
		// request direction went away, and closing the source right after
		go func() {
			time.Sleep(20 * time.Millisecond)
			_ = source.WriteMessage(leaveResponse(livekit.LeaveRequest_RESUME))
			source.Close()
		}()

		var got []proto.Message
		require.True(t, drainMessageSource(source, time.Second, collect(&got)))
		require.Len(t, got, 1)
	})

	t.Run("gives up on the deadline when the source stays open", func(t *testing.T) {
		source := routing.NewDefaultMessageChannel("CO_test")
		require.NoError(t, source.WriteMessage(leaveResponse(livekit.LeaveRequest_RESUME)))

		var got []proto.Message
		start := time.Now()
		require.False(t, drainMessageSource(source, 50*time.Millisecond, collect(&got)))
		require.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
		// what was queued is still flushed
		require.Len(t, got, 1)
	})

	t.Run("stops when the write fails", func(t *testing.T) {
		source := routing.NewDefaultMessageChannel("CO_test")
		require.NoError(t, source.WriteMessage(leaveResponse(livekit.LeaveRequest_RESUME)))
		require.NoError(t, source.WriteMessage(leaveResponse(livekit.LeaveRequest_RECONNECT)))
		source.Close()

		var got []proto.Message
		require.False(t, drainMessageSource(source, time.Second, func(msg proto.Message) bool {
			got = append(got, msg)
			return false
		}))
		require.Len(t, got, 1)
	})
}

func TestStampJoinRequestTime(t *testing.T) {
	at := time.UnixMilli(1_700_000_000_123)
	stamped := func(pi routing.ParticipantInit) map[string]string {
		stampJoinRequestTime(&pi, at)
		return pi.Grants.Attributes
	}

	t.Run("new user", func(t *testing.T) {
		attrs := stamped(routing.ParticipantInit{Grants: &auth.ClaimGrants{Attributes: map[string]string{"a": "b"}}})
		require.Equal(t, map[string]string{"a": "b", livekit.AttrRTCJoinRequestTime: "1700000000123"}, attrs)
	})

	t.Run("reconnect", func(t *testing.T) {
		require.Empty(t, stamped(routing.ParticipantInit{Reconnect: true, Grants: &auth.ClaimGrants{}}))
	})

	t.Run("every participant kind", func(t *testing.T) {
		for _, kind := range []livekit.ParticipantInfo_Kind{
			livekit.ParticipantInfo_SIP,
			livekit.ParticipantInfo_AGENT,
			livekit.ParticipantInfo_EGRESS,
		} {
			grants := &auth.ClaimGrants{}
			grants.SetParticipantKind(kind)
			require.Equal(t, map[string]string{livekit.AttrRTCJoinRequestTime: "1700000000123"}, stamped(routing.ParticipantInit{Grants: grants}), kind.String())
		}
	})
}

type testJoinRoomAllocator struct {
	RoomAllocator
}

func (testJoinRoomAllocator) ValidateCreateRoom(context.Context, livekit.RoomName) error {
	return nil
}

func (testJoinRoomAllocator) SelectRoomNode(context.Context, livekit.RoomName, livekit.NodeID) error {
	return nil
}

func TestReportJoinAttempt(t *testing.T) {
	joinResponse := &livekit.SignalResponse{
		Message: &livekit.SignalResponse_Join{
			Join: &livekit.JoinResponse{
				Room:        &livekit.Room{Sid: "RM_1"},
				Participant: &livekit.ParticipantInfo{Sid: "PA_1", Identity: "alice"},
				OtherParticipants: []*livekit.ParticipantInfo{
					{Sid: "PA_2", Identity: "bob", Tracks: []*livekit.TrackInfo{{Sid: "TR_1"}}},
				},
			},
		},
	}
	var discoveryReports []telemetry.DiscoveryReport

	// the ID passed on each try to start the session
	var startedConnIDs []livekit.ConnectionID

	// connects to a server that answers with the given response or error, and returns the reported attempts
	connect := func(t *testing.T, query, room string, response *livekit.SignalResponse, startErr error) []telemetry.JoinAttempt {
		startedConnIDs = nil
		router := &routingfakes.FakeRouter{}
		router.StartParticipantSignalStub = func(_ context.Context, _ livekit.RoomName, pi routing.ParticipantInit) (routing.StartParticipantSignalResults, error) {
			startedConnIDs = append(startedConnIDs, pi.ConnectionID)
			if startErr != nil {
				return routing.StartParticipantSignalResults{}, startErr
			}
			source := routing.NewDefaultMessageChannel("CO_test")
			require.NoError(t, source.WriteMessage(response))
			require.NoError(t, source.WriteMessage(updateResponse(&livekit.ParticipantInfo{Sid: "PA_3", Identity: "carol"})))
			source.Close()
			return routing.StartParticipantSignalResults{ConnectionID: "CO_test", RequestSink: &routingfakes.FakeMessageSink{}, ResponseSource: source}, nil
		}
		router.GetNodeForRoomReturns(nil, ErrRoomNotFound)

		conf := &config.Config{}
		conf.SignalRelay.ConnectAttempts = 2
		tel := &telemetryfakes.FakeTelemetryService{}
		tel.RoomProjectReporterReturns(roomobs.NewNoopProjectReporter())
		discoveryReports = nil
		tel.DiscoveryListenerReturns(func(report telemetry.DiscoveryReport) { discoveryReports = append(discoveryReports, report) })
		svc := NewRTCService(conf, testJoinRoomAllocator{}, router, tel)

		grants := &auth.ClaimGrants{Identity: "alice", Video: &auth.VideoGrant{RoomJoin: true, Room: room}}
		grants.SetParticipantKind(livekit.ParticipantInfo_SIP)
		served := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(served)
			svc.v0(w, r.WithContext(WithGrants(r.Context(), grants, "key")))
		}))
		defer server.Close()

		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/rtc?sdk=js&version=2.1.0"+query, nil)
		if response != nil {
			require.NoError(t, err)
			defer conn.Close()
		}
		select {
		case <-served:
		case <-time.After(5 * time.Second):
			t.Fatal("request did not finish")
		}

		attempts := make([]telemetry.JoinAttempt, 0, tel.ParticipantJoinAttemptedCallCount())
		for i := range tel.ParticipantJoinAttemptedCallCount() {
			_, attempt := tel.ParticipantJoinAttemptedArgsForCall(i)
			attempts = append(attempts, attempt)
		}
		return attempts
	}

	reconnectResponse := &livekit.SignalResponse{Message: &livekit.SignalResponse_Reconnect{Reconnect: &livekit.ReconnectResponse{}}}
	updateResponse := &livekit.SignalResponse{Message: &livekit.SignalResponse_Update{Update: &livekit.ParticipantUpdate{}}}

	for _, tc := range []struct {
		name      string
		reconnect bool
		room      string
		response  *livekit.SignalResponse
		startErr  error

		reconnectReason livekit.ReconnectReason
		result          telemetry.JoinResult
		statusCode      int
		connectAttempts int
		roomID          livekit.RoomID
		participantID   livekit.ParticipantID
	}{
		{name: "ok", room: "room", response: joinResponse, result: telemetry.JoinResultOK, connectAttempts: 1, roomID: "RM_1", participantID: "PA_1"},
		{name: "rejected", room: "room", response: leaveResponse(livekit.LeaveRequest_DISCONNECT), result: telemetry.JoinResultRejected, connectAttempts: 1},
		{name: "validation failed", result: telemetry.JoinResultValidationFailed, statusCode: http.StatusBadRequest},
		{name: "start failed", room: "room", startErr: psrpc.NewErrorf(psrpc.Unavailable, "no node"), result: telemetry.JoinResultStartFailed, statusCode: http.StatusServiceUnavailable, connectAttempts: 2},
		{name: "reconnect ok", reconnect: true, room: "room", response: reconnectResponse, reconnectReason: livekit.ReconnectReason_RR_SIGNAL_DISCONNECTED, result: telemetry.JoinResultOK, connectAttempts: 1, participantID: "PA_1"},
		{name: "reconnect ok without reconnect response", reconnect: true, room: "room", response: updateResponse, reconnectReason: livekit.ReconnectReason_RR_SIGNAL_DISCONNECTED, result: telemetry.JoinResultOK, connectAttempts: 1, participantID: "PA_1"},
		{name: "reconnect rejected", reconnect: true, room: "room", response: leaveResponse(livekit.LeaveRequest_RECONNECT), reconnectReason: livekit.ReconnectReason_RR_SIGNAL_DISCONNECTED, result: telemetry.JoinResultRejected, connectAttempts: 1, participantID: "PA_1"},
		{name: "reconnect validation failed", reconnect: true, result: telemetry.JoinResultValidationFailed, statusCode: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := ""
			if tc.reconnect {
				query = "&reconnect=1&sid=PA_1&reconnect_reason=1"
			}
			attempts := connect(t, query, tc.room, tc.response, tc.startErr)
			require.Len(t, attempts, 1)
			attempt := attempts[0]
			require.Equal(t, tc.reconnect, attempt.Reconnect)
			require.Equal(t, tc.reconnectReason, attempt.ReconnectReason)
			require.Equal(t, tc.result, attempt.Result)
			require.Equal(t, tc.statusCode, attempt.StatusCode)
			require.Equal(t, tc.connectAttempts, attempt.ConnectAttempts)
			require.NotEmpty(t, attempt.ConnectionID)
			require.Len(t, startedConnIDs, tc.connectAttempts)
			for _, connID := range startedConnIDs {
				require.Equal(t, attempt.ConnectionID, connID)
			}
			require.Equal(t, livekit.RoomName(tc.room), attempt.RoomName)
			require.Equal(t, tc.roomID, attempt.RoomID)
			require.Equal(t, tc.participantID, attempt.ParticipantID)
			require.Equal(t, livekit.ParticipantIdentity("alice"), attempt.Identity)
			require.Equal(t, livekit.ParticipantInfo_SIP, attempt.Kind)
			require.Equal(t, livekit.ClientInfo_JS, attempt.ClientInfo.GetSdk())
			require.Equal(t, "2.1.0", attempt.ClientInfo.GetVersion())
			require.False(t, attempt.EndedAt.Before(attempt.StartedAt))
		})
	}

	t.Run("room name from the token when validation fails early", func(t *testing.T) {
		attempts := connect(t, "&join_request=!", "room", nil, nil)
		require.Len(t, attempts, 1)
		require.Equal(t, telemetry.JoinResultValidationFailed, attempts[0].Result)
		require.Equal(t, livekit.RoomName("room"), attempts[0].RoomName)
	})

	t.Run("discoveries are reported", func(t *testing.T) {
		connect(t, "", "room", joinResponse, nil)
		require.Len(t, discoveryReports, 1)
		report := discoveryReports[0]
		require.Equal(t, livekit.RoomID("RM_1"), report.RoomID)
		require.Equal(t, livekit.ParticipantID("PA_1"), report.ParticipantID)
		require.Equal(t, startedConnIDs[0], report.ConnectionID)
		require.False(t, report.Reconnect)
		require.True(t, report.LastPongAt.IsZero())
		require.Len(t, report.Discoveries, 2)
		require.Equal(t, []livekit.ParticipantID{"PA_2"}, report.Discoveries[0].Participants)
		require.Equal(t, []livekit.TrackID{"TR_1"}, report.Discoveries[0].Tracks)
		require.Equal(t, []livekit.ParticipantID{"PA_3"}, report.Discoveries[1].Participants)

		reconnectResponse := &livekit.SignalResponse{Message: &livekit.SignalResponse_Reconnect{Reconnect: &livekit.ReconnectResponse{}}}
		connect(t, "&reconnect=1&sid=PA_1&last_pong_timestamp=1700000000123", "room", reconnectResponse, nil)
		require.Len(t, discoveryReports, 1)
		require.True(t, discoveryReports[0].Reconnect)
		require.Equal(t, int64(1700000000123), discoveryReports[0].LastPongAt.UnixMilli())

		// not sent by the client
		connect(t, "&reconnect=1&sid=PA_1", "room", reconnectResponse, nil)
		require.Len(t, discoveryReports, 1)
		require.True(t, discoveryReports[0].LastPongAt.IsZero())
	})

	t.Run("canceled by the client", func(t *testing.T) {
		tel := &telemetryfakes.FakeTelemetryService{}
		router := &routingfakes.FakeRouter{}
		ctx, cancel := context.WithCancel(context.Background())
		router.StartParticipantSignalStub = func(context.Context, livekit.RoomName, routing.ParticipantInit) (routing.StartParticipantSignalResults, error) {
			cancel()
			return routing.StartParticipantSignalResults{}, context.Canceled
		}
		router.GetNodeForRoomReturns(nil, ErrRoomNotFound)
		conf := &config.Config{}
		conf.SignalRelay.ConnectAttempts = 1

		req := httptest.NewRequest(http.MethodGet, "/rtc", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		grants := &auth.ClaimGrants{Identity: "alice", Video: &auth.VideoGrant{RoomJoin: true, Room: "room"}}
		NewRTCService(conf, testJoinRoomAllocator{}, router, tel).v0(httptest.NewRecorder(), req.WithContext(WithGrants(ctx, grants, "key")))

		require.Equal(t, 1, tel.ParticipantJoinAttemptedCallCount())
		_, attempt := tel.ParticipantJoinAttemptedArgsForCall(0)
		require.Equal(t, telemetry.JoinResultCanceled, attempt.Result)
		require.Zero(t, attempt.StatusCode)
	})
}

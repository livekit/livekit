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

package test

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	testclient "github.com/livekit/livekit-server/test/client"
)

// resumeURL builds the URL a client resumes with, carrying sid, on one of the RTC service paths.
func resumeURL(t *testing.T, port int, path testRTCServicePath, sid livekit.ParticipantID) string {
	base := fmt.Sprintf("ws://localhost:%d", port)
	if path == testRTCServicePathv0 {
		q := url.Values{}
		q.Set("protocol", fmt.Sprint(types.CurrentProtocol))
		q.Set("reconnect", "1")
		q.Set("sid", string(sid))
		q.Set("sdk", "go")
		return base + "/rtc?" + q.Encode()
	}

	joinRequest, err := proto.Marshal(&livekit.JoinRequest{
		ClientInfo:     &livekit.ClientInfo{Sdk: livekit.ClientInfo_GO, Protocol: int32(types.CurrentProtocol)},
		Reconnect:      true,
		ParticipantSid: string(sid),
	})
	require.NoError(t, err)
	wrapped, err := proto.Marshal(&livekit.WrappedJoinRequest{JoinRequest: joinRequest})
	require.NoError(t, err)
	servicePath := "/rtc"
	if path == testRTCServicePathv1 {
		servicePath = "/rtc/v1"
	}
	return base + servicePath + "?join_request=" + base64.URLEncoding.EncodeToString(wrapped)
}

// resume opens a signal connection that resumes with sid and returns the first response.
func resume(t *testing.T, port int, path testRTCServicePath, token string, sid livekit.ParticipantID) *livekit.SignalResponse {
	header := make(map[string][]string)
	testclient.SetAuthorizationToken(header, token)
	conn, _, err := websocket.DefaultDialer.Dial(resumeURL(t, port, path, sid), header)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for {
		messageType, payload, err := conn.ReadMessage()
		require.NoError(t, err)
		if messageType != websocket.BinaryMessage {
			continue
		}
		res := &livekit.SignalResponse{}
		require.NoError(t, proto.Unmarshal(payload, res))
		return res
	}
}

// testResumeWithStaleSID joins a live client on livePort, then resumes its identity on
// resumePort, first with the SID of a replaced participant, then with the live SID.
func testResumeWithStaleSID(t *testing.T, livePort, resumePort int) {
	for _, path := range testRTCServicePaths {
		t.Run(path.String(), func(t *testing.T) {
			identity := "alice-" + path.String()
			token := joinToken(testRoom, identity, nil)
			live := createRTCClientWithToken(token, livePort, path, nil)
			defer live.Stop()
			waitUntilConnected(t, live)

			listSIDs := func() []string {
				res, err := roomClient.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
				require.NoError(t, err)
				var sids []string
				for _, p := range res.Participants {
					if p.Identity == identity {
						sids = append(sids, p.Sid)
					}
				}
				return sids
			}
			require.Equal(t, []string{string(live.ID())}, listSIDs())

			// stale SID: told to reconnect, the live session is left alone
			res := resume(t, resumePort, path, token, "PA_replaced")
			leave := res.GetLeave()
			require.NotNil(t, leave, "expected a leave, got %v", res)
			require.Equal(t, livekit.DisconnectReason_STATE_MISMATCH, leave.Reason)
			require.Equal(t, livekit.LeaveRequest_RECONNECT, leave.Action)
			require.Equal(t, []string{string(live.ID())}, listSIDs())

			// the live SID still resumes, so the participant was not touched
			res = resume(t, resumePort, path, token, live.ID())
			require.NotNil(t, res.GetReconnect(), "expected a reconnect response, got %v", res)
		})
	}
}

// A client whose participant was replaced by another session of its identity must not
// take that session over by resuming with its old SID.
func TestResumeWithStaleSIDLeavesLiveSessionAlone(t *testing.T) {
	if testing.Short() {
		t.SkipNow()
		return
	}

	_, finish := setupSingleNodeTest("TestResumeWithStaleSIDLeavesLiveSessionAlone")
	defer finish()

	testResumeWithStaleSID(t, defaultServerPort, defaultServerPort)
}

// The same, with the resume arriving on another node than the one hosting the room, so the
// SID crosses the signal relay.
func TestMultiNodeResumeWithStaleSIDLeavesLiveSessionAlone(t *testing.T) {
	if testing.Short() {
		t.SkipNow()
		return
	}

	_, _, finish := setupMultiNodeTest("TestMultiNodeResumeWithStaleSIDLeavesLiveSessionAlone")
	defer finish()

	testResumeWithStaleSID(t, defaultServerPort, secondServerPort)
}

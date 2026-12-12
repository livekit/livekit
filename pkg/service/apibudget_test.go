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
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/protojson"
)

const testAPIBodyLimit = 10 << 20

// serveGuarded runs the decode guard and reports the body that reached the
// next handler, or nil when the guard rejected the request.
func serveGuarded(t *testing.T, path, contentType string, body io.Reader) (*httptest.ResponseRecorder, []byte) {
	req := httptest.NewRequest(http.MethodPost, path, body)
	req.Header.Set("Content-Type", contentType)
	var forwarded []byte
	next := func(_ http.ResponseWriter, r *http.Request) {
		var err error
		forwarded, err = io.ReadAll(r.Body)
		require.NoError(t, err)
	}
	res := httptest.NewRecorder()
	newAPIDecodeGuard(testAPIBodyLimit)(res, req, next)
	return res, forwarded
}

func TestAPIDecodeGuardRejectsAmplifyingBodies(t *testing.T) {
	js := []byte(`{"agents":[` + strings.Repeat(`{},`, 2000000) + `{}]}`)
	res, forwarded := serveGuarded(t, "/twirp/livekit.RoomService/CreateRoom", "application/json", bytes.NewReader(js))
	require.Nil(t, forwarded)
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.Contains(t, res.Body.String(), `"code":"malformed"`)

	// more empty messages than the field budget of the API body limit
	agents := make([]*livekit.RoomAgentDispatch, 1500000)
	for i := range agents {
		agents[i] = &livekit.RoomAgentDispatch{}
	}
	bin, err := proto.Marshal(&livekit.CreateRoomRequest{Agents: agents})
	require.NoError(t, err)
	res, forwarded = serveGuarded(t, "/twirp/livekit.RoomService/CreateRoom", "application/protobuf", bytes.NewReader(bin))
	require.Nil(t, forwarded)
	require.Equal(t, http.StatusBadRequest, res.Code)
}

func TestAPIDecodeGuardForwardsLargeRealisticBodies(t *testing.T) {
	sids := make([]string, 100000)
	for i := range sids {
		sids[i] = fmt.Sprintf("TR_%012d", i)
	}
	msg := &livekit.UpdateSubscriptionsRequest{Room: "room", Identity: "user", TrackSids: sids, Subscribe: true}
	js, err := protojson.Marshal(msg)
	require.NoError(t, err)
	_, forwarded := serveGuarded(t, "/twirp/livekit.RoomService/UpdateSubscriptions", "application/json; charset=utf-8", bytes.NewReader(js))
	require.Equal(t, js, forwarded)

	data := &livekit.SendDataRequest{Room: "room", Data: make([]byte, testAPIBodyLimit-4096), Kind: livekit.DataPacket_RELIABLE}
	bin, err := proto.Marshal(data)
	require.NoError(t, err)
	_, forwarded = serveGuarded(t, "/twirp/livekit.RoomService/SendData", "application/protobuf", bytes.NewReader(bin))
	require.Equal(t, bin, forwarded)
}

// Requests the guard does not check reach Twirp as they were sent, so that
// Twirp answers them as before.
func TestAPIDecodeGuardForwardsUncheckedRequests(t *testing.T) {
	body := `{"agents":[` + strings.Repeat(`{},`, 2000000) + `{}]}`
	for name, c := range map[string]struct{ path, contentType string }{
		"unknown method":       {"/twirp/livekit.RoomService/NoSuchMethod", "application/json"},
		"unknown service":      {"/twirp/livekit.NoSuchService/CreateRoom", "application/json"},
		"not twirp":            {"/rtc/validate", "application/json"},
		"unknown content type": {"/twirp/livekit.RoomService/CreateRoom", "text/plain"},
	} {
		t.Run(name, func(t *testing.T) {
			_, forwarded := serveGuarded(t, c.path, c.contentType, strings.NewReader(body))
			require.Equal(t, body, string(forwarded))
		})
	}

	readErr := errors.New("read failed")
	req := httptest.NewRequest(http.MethodPost, "/twirp/livekit.RoomService/CreateRoom", io.MultiReader(strings.NewReader(`{"name":`), &errorReader{err: readErr}))
	req.Header.Set("Content-Type", "application/json")
	var nextErr error
	newAPIDecodeGuard(testAPIBodyLimit)(httptest.NewRecorder(), req, func(_ http.ResponseWriter, r *http.Request) {
		_, nextErr = io.ReadAll(r.Body)
	})
	require.ErrorIs(t, nextErr, readErr, "Twirp sees the read error, as before")
}

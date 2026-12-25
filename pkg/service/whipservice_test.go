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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/rpc/rpcfakes"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/service/servicefakes"
)

func TestWHIPCreateWithAutoCreateDisabled(t *testing.T) {
	post := func(t *testing.T, grant *auth.VideoGrant) (int, *routingfakes.FakeRouter) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.Room.AutoCreate = false

		store := &servicefakes.FakeObjectStore{}
		store.LoadRoomReturns(nil, nil, service.ErrRoomNotFound)
		router := &routingfakes.FakeRouter{}
		router.GetNodeForRoomReturns(nil, errors.New("no node"))
		ra, err := service.NewRoomAllocator(conf, router, store)
		require.NoError(t, err)

		s, err := service.NewWHIPService(conf, router, ra, rpc.ClientParams{Bus: psrpc.NewLocalMessageBus()}, nil, nil)
		require.NoError(t, err)
		mux := http.NewServeMux()
		s.SetupRoutes(mux)

		r := httptest.NewRequest(http.MethodPost, "/whip/v1", strings.NewReader("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"))
		r.Header.Set("Content-type", "application/sdp")
		r = r.WithContext(service.WithGrants(context.Background(), &auth.ClaimGrants{Identity: "publisher", Video: grant}, ""))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, router
	}

	t.Run("refuses a room that does not exist", func(t *testing.T) {
		code, router := post(t, &auth.VideoGrant{RoomJoin: true, Room: "deleted-room"})
		require.Equal(t, http.StatusNotFound, code)
		require.Zero(t, router.GetNodeForRoomCallCount())
	})

	t.Run("creates the room with a roomCreate grant", func(t *testing.T) {
		_, router := post(t, &auth.VideoGrant{RoomJoin: true, RoomCreate: true, Room: "new-room"})
		require.NotZero(t, router.GetNodeForRoomCallCount())
	})
}

type failingWHIPCreate struct {
	err error
}

func (s failingWHIPCreate) Create(context.Context, *rpc.WHIPCreateRequest) (*rpc.WHIPCreateResponse, error) {
	return nil, s.err
}

func TestWHIPCreateRPCStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"room no longer exists", service.ErrRoomNotFound, http.StatusNotFound},
		{"node unavailable", psrpc.NewErrorf(psrpc.Unavailable, "node unavailable"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := config.DefaultConfig
			conf.Room.AutoCreate = false
			node := &livekit.Node{
				Id: "ND_test", State: livekit.NodeState_SERVING,
				Stats: &livekit.NodeStats{UpdatedAt: time.Now().Unix()},
			}
			router := &routingfakes.FakeRouter{}
			router.GetNodeForRoomReturns(node, nil)
			store := &servicefakes.FakeObjectStore{}
			store.LoadRoomReturns(&livekit.Room{Name: "room-a"}, &livekit.RoomInternal{}, nil)
			ra, err := service.NewRoomAllocator(&conf, router, store)
			require.NoError(t, err)

			bus := psrpc.NewLocalMessageBus()
			server, err := rpc.NewWHIPServer[livekit.NodeID](failingWHIPCreate{err: tc.err}, bus)
			require.NoError(t, err)
			t.Cleanup(server.Kill)
			require.NoError(t, server.RegisterCreateTopic(livekit.NodeID(node.Id)))

			s, err := service.NewWHIPService(&conf, router, ra, rpc.ClientParams{Bus: bus}, nil, nil)
			require.NoError(t, err)
			mux := http.NewServeMux()
			s.SetupRoutes(mux)

			r := httptest.NewRequest(http.MethodPost, "/whip/v1", strings.NewReader("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"))
			r.Header.Set("Content-type", "application/sdp")
			r = r.WithContext(service.WithGrants(r.Context(), &auth.ClaimGrants{
				Identity: "publisher", Video: &auth.VideoGrant{RoomJoin: true, Room: "room-a"},
			}, ""))
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code)
		})
	}
}

func TestWHIPPatchStatus(t *testing.T) {
	patch := func(t *testing.T, ifMatch string, trickleErr error) int {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)

		participantClient := &rpcfakes.FakeTypedWHIPParticipantClient{}
		participantClient.ICETrickleReturns(nil, trickleErr)
		participantClient.ICERestartReturns(nil, trickleErr)

		s, err := service.NewWHIPService(conf, &routingfakes.FakeRouter{}, nil, rpc.ClientParams{Bus: psrpc.NewLocalMessageBus()}, rpc.NewTopicFormatter(), participantClient)
		require.NoError(t, err)
		mux := http.NewServeMux()
		s.SetupRoutes(mux)

		r := httptest.NewRequest(http.MethodPatch, "/whip/v1/PA_publisher", strings.NewReader("a=ice-ufrag:abcd\r\na=ice-pwd:efgh\r\n"))
		r.Header.Set("Content-type", "application/trickle-ice-sdpfrag")
		r.Header.Set("If-Match", ifMatch)
		r = r.WithContext(service.WithGrants(context.Background(), &auth.ClaimGrants{Identity: "publisher", Video: &auth.VideoGrant{RoomJoin: true, Room: "room"}}, ""))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}

	t.Run("matching entity-tag", func(t *testing.T) {
		require.Equal(t, http.StatusNoContent, patch(t, "abcd", nil))
	})

	t.Run("missing entity-tag", func(t *testing.T) {
		require.Equal(t, http.StatusPreconditionRequired, patch(t, "", nil))
	})

	t.Run("outdated entity-tag", func(t *testing.T) {
		// RFC 9725 section 4.3.1: a non-matching entity-tag is answered with 412
		code := patch(t, "stale", psrpc.NewErrorf(psrpc.FailedPrecondition, "ice session mismatch, expected: abcd, got: stale"))
		require.Equal(t, http.StatusPreconditionFailed, code)
	})

	t.Run("session not found", func(t *testing.T) {
		require.Equal(t, http.StatusNotFound, patch(t, "abcd", service.ErrParticipantNotFound))
	})

	t.Run("error without a code", func(t *testing.T) {
		require.Equal(t, http.StatusInternalServerError, patch(t, "abcd", errors.New("bus closed")))
	})

	t.Run("ice restart error without a code", func(t *testing.T) {
		require.Equal(t, http.StatusInternalServerError, patch(t, "*", errors.New("bus closed")))
	})
}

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

package test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/protocol/utils/protojson"
	"github.com/livekit/protocol/webhook"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/testutils"
)

func TestWebhooks(t *testing.T) {
	server, ts, finish, err := setupServerWithWebhook()
	require.NoError(t, err)
	defer finish()

	for _, testRTCServicePath := range testRTCServicePaths {
		t.Run(fmt.Sprintf("testRTCServicePath=%s", testRTCServicePath.String()), func(t *testing.T) {
			c1 := createRTCClient("c1", defaultServerPort, testRTCServicePath, nil)
			waitUntilConnected(t, c1)
			testutils.WithTimeout(t, func() string {
				if ts.GetEvent(webhook.EventRoomStarted) == nil {
					return "did not receive RoomStarted"
				}
				if ts.GetEvent(webhook.EventParticipantJoined) == nil {
					return "did not receive ParticipantJoined"
				}
				return ""
			})

			// first participant join should have started the room
			started := ts.GetEvent(webhook.EventRoomStarted)
			require.Equal(t, testRoom, started.Room.Name)
			require.NotEmpty(t, started.Id)
			require.Greater(t, started.CreatedAt, time.Now().Unix()-100)
			require.GreaterOrEqual(t, time.Now().Unix(), started.CreatedAt)
			joined := ts.GetEvent(webhook.EventParticipantJoined)
			require.Equal(t, "c1", joined.Participant.Identity)
			ts.ClearEvents()

			// another participant joins
			c2 := createRTCClient("c2", defaultServerPort, testRTCServicePath, nil)
			waitUntilConnected(t, c2)
			defer c2.Stop()
			testutils.WithTimeout(t, func() string {
				if ts.GetEvent(webhook.EventParticipantJoined) == nil {
					return "did not receive ParticipantJoined"
				}
				return ""
			})
			joined = ts.GetEvent(webhook.EventParticipantJoined)
			require.Equal(t, "c2", joined.Participant.Identity)
			ts.ClearEvents()

			// track published
			writers := publishTracksForClients(t, c1)
			defer stopWriters(writers...)
			testutils.WithTimeout(t, func() string {
				ev := ts.GetEvent(webhook.EventTrackPublished)
				if ev == nil {
					return "did not receive TrackPublished"
				}
				require.NotNil(t, ev.Track, "TrackPublished did not include trackInfo")
				require.Equal(t, string(c1.ID()), ev.Participant.Sid)
				return ""
			})
			ts.ClearEvents()

			// first participant leaves
			c1.Stop()
			testutils.WithTimeout(t, func() string {
				if ts.GetEvent(webhook.EventParticipantLeft) == nil {
					return "did not receive ParticipantLeft"
				}
				return ""
			})
			left := ts.GetEvent(webhook.EventParticipantLeft)
			require.Equal(t, "c1", left.Participant.Identity)
			ts.ClearEvents()

			// room closed
			rm := server.RoomManager().GetRoom(context.Background(), testRoom)
			rm.Close(types.RoomCloseReasonAPIDelete)
			testutils.WithTimeout(t, func() string {
				if ts.GetEvent(webhook.EventRoomFinished) == nil {
					return "did not receive RoomFinished"
				}
				return ""
			})
			require.Equal(t, testRoom, ts.GetEvent(webhook.EventRoomFinished).Room.Name)
			require.Equal(t, livekit.RoomEndReason_ROOM_END_API_DELETE, ts.GetEvent(webhook.EventRoomFinished).RoomEndReason)
		})
	}
}

// a graceful shutdown sends the room_finished webhooks of the rooms it closes before
// Start returns, after which the process exits
func TestWebhookRoomFinishedOnShutdown(t *testing.T) {
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	conf.WebHook.URLs = []string{"http://localhost:7890"}
	conf.WebHook.APIKey = testApiKey
	conf.Keys = map[string]string{testApiKey: testApiSecret}

	ts := newTestServer(":7890")
	ts.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// answer after some latency, like a remote endpoint
		time.Sleep(100 * time.Millisecond)
		ts.ServeHTTP(w, r)
	})
	require.NoError(t, ts.Start())
	defer ts.Stop()

	currentNode, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	currentNode.SetNodeID(livekit.NodeID(guid.New(nodeID1)))

	server, err := service.InitializeServer(conf, currentNode)
	require.NoError(t, err)
	go func() {
		if err := server.Start(); err != nil {
			logger.Errorw("server returned error", err)
		}
	}()
	waitForServerToStart(server)

	// open with no participants, like a room created ahead of time or one whose
	// last participant has just left
	_, err = server.RoomManager().CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: testRoom})
	require.NoError(t, err)
	testutils.WithTimeout(t, func() string {
		if ts.GetEvent(webhook.EventRoomStarted) == nil {
			return "did not receive RoomStarted"
		}
		return ""
	})

	// returns once Start has finished shutting down
	server.Stop(false)

	finished := ts.GetEvent(webhook.EventRoomFinished)
	require.NotNil(t, finished, "room_finished was not sent before shutdown completed")
	require.Equal(t, testRoom, finished.Room.Name)
	require.Equal(t, livekit.RoomEndReason_ROOM_END_SERVER_SHUTDOWN, finished.RoomEndReason)
}

// TestRoomWebhooks verifies that webhooks configured on a single room receive that
// room's events in addition to the globally configured webhook URLs.
func TestRoomWebhooks(t *testing.T) {
	server, globalTS, finish, err := setupServerWithWebhook()
	require.NoError(t, err)
	defer finish()

	// the room's own webhook endpoint, separate from the global one
	roomTS := newTestServer(":7891")
	require.NoError(t, roomTS.Start())
	defer roomTS.Stop()

	// setupServerWithWebhook does not populate the shared roomClient
	rc := livekit.NewRoomServiceJSONClient(fmt.Sprintf("http://localhost:%d", defaultServerPort), &http.Client{})

	// signing_key left empty: signed with the key from the global webhook config
	_, err = rc.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{
		Name:     testRoom,
		Webhooks: []*livekit.WebhookConfig{{Url: "http://localhost:7891"}},
	})
	require.NoError(t, err)

	c1 := createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)

	testutils.WithTimeout(t, func() string {
		if roomTS.GetEvent(webhook.EventRoomStarted) == nil {
			return "room webhook did not receive RoomStarted"
		}
		if roomTS.GetEvent(webhook.EventParticipantJoined) == nil {
			return "room webhook did not receive ParticipantJoined"
		}
		return ""
	})
	require.Equal(t, testRoom, roomTS.GetEvent(webhook.EventRoomStarted).Room.Name)
	require.Equal(t, "c1", roomTS.GetEvent(webhook.EventParticipantJoined).Participant.Identity)

	// the global webhook still receives everything
	require.NotNil(t, globalTS.GetEvent(webhook.EventRoomStarted))
	require.NotNil(t, globalTS.GetEvent(webhook.EventParticipantJoined))
	roomTS.ClearEvents()
	globalTS.ClearEvents()

	writers := publishTracksForClients(t, c1)
	defer stopWriters(writers...)
	testutils.WithTimeout(t, func() string {
		ev := roomTS.GetEvent(webhook.EventTrackPublished)
		if ev == nil {
			return "room webhook did not receive TrackPublished"
		}
		require.Equal(t, string(c1.ID()), ev.Participant.Sid)
		return ""
	})
	roomTS.ClearEvents()

	c1.Stop()
	testutils.WithTimeout(t, func() string {
		if roomTS.GetEvent(webhook.EventParticipantLeft) == nil {
			return "room webhook did not receive ParticipantLeft"
		}
		return ""
	})
	require.Equal(t, "c1", roomTS.GetEvent(webhook.EventParticipantLeft).Participant.Identity)
	roomTS.ClearEvents()

	rm := server.RoomManager().GetRoom(context.Background(), testRoom)
	rm.Close(types.RoomCloseReasonAPIDelete)
	testutils.WithTimeout(t, func() string {
		if roomTS.GetEvent(webhook.EventRoomFinished) == nil {
			return "room webhook did not receive RoomFinished"
		}
		return ""
	})
	require.Equal(t, testRoom, roomTS.GetEvent(webhook.EventRoomFinished).Room.Name)
}

func setupServerWithWebhook() (server *service.LivekitServer, testServer *webhookTestServer, finishFunc func(), err error) {
	conf, err := config.NewConfig("", true, nil, nil)
	if err != nil {
		panic(fmt.Sprintf("could not create config: %v", err))
	}
	conf.WebHook.URLs = []string{"http://localhost:7890"}
	conf.WebHook.APIKey = testApiKey
	conf.Keys = map[string]string{testApiKey: testApiSecret}

	testServer = newTestServer(":7890")
	if err = testServer.Start(); err != nil {
		return
	}

	currentNode, err := routing.NewLocalNode(conf)
	if err != nil {
		return
	}
	currentNode.SetNodeID(livekit.NodeID(guid.New(nodeID1)))

	server, err = service.InitializeServer(conf, currentNode)
	if err != nil {
		return
	}

	go func() {
		if err := server.Start(); err != nil {
			logger.Errorw("server returned error", err)
		}
	}()

	waitForServerToStart(server)

	finishFunc = func() {
		server.Stop(true)
		testServer.Stop()
	}
	return
}

type webhookTestServer struct {
	server   *http.Server
	events   map[string]*livekit.WebhookEvent
	lock     sync.Mutex
	provider auth.KeyProvider
}

func newTestServer(addr string) *webhookTestServer {
	s := &webhookTestServer{
		events:   make(map[string]*livekit.WebhookEvent),
		provider: auth.NewFileBasedKeyProviderFromMap(map[string]string{testApiKey: testApiSecret}),
	}
	s.server = &http.Server{
		Addr:    addr,
		Handler: s,
	}
	return s
}

func (s *webhookTestServer) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	data, err := webhook.Receive(r, s.provider)
	if err != nil {
		logger.Errorw("could not receive webhook", err)
		return
	}

	event := livekit.WebhookEvent{}
	if err = protojson.Unmarshal(data, &event); err != nil {
		logger.Errorw("could not unmarshal event", err)
		return
	}

	s.lock.Lock()
	s.events[event.Event] = &event
	s.lock.Unlock()
}

func (s *webhookTestServer) GetEvent(name string) *livekit.WebhookEvent {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.events[name]
}

func (s *webhookTestServer) ClearEvents() {
	s.lock.Lock()
	s.events = make(map[string]*livekit.WebhookEvent)
	s.lock.Unlock()
}

func (s *webhookTestServer) Start() error {
	l, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return err
	}
	go s.server.Serve(l)

	// wait for webhook server to start
	ctx, cancel := context.WithTimeout(context.Background(), testutils.ConnectTimeout)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return errors.New("could not start webhook server after timeout")
		case <-time.After(10 * time.Millisecond):
			// ensure we can connect to it
			res, err := http.Get(fmt.Sprintf("http://localhost%s", s.server.Addr))
			if err == nil && res.StatusCode == http.StatusOK {
				return nil
			}
		}
	}
}

func (s *webhookTestServer) Stop() {
	_ = s.server.Shutdown(context.Background())
}

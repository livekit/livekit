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
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

// fakeEgressLauncher records the egress start requests it receives.
type fakeEgressLauncher struct {
	mu      sync.Mutex
	started []*rpc.StartEgressRequest
}

func (f *fakeEgressLauncher) StartEgress(_ context.Context, req *rpc.StartEgressRequest) (*livekit.EgressInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, req)
	return &livekit.EgressInfo{}, nil
}

func (f *fakeEgressLauncher) StopEgress(context.Context, *livekit.StopEgressRequest) (*livekit.EgressInfo, error) {
	return &livekit.EgressInfo{}, nil
}

func (f *fakeEgressLauncher) roomCompositeRoomNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var names []string
	for _, req := range f.started {
		if rc := req.GetRoomComposite(); rc != nil {
			names = append(names, rc.RoomName)
		}
	}
	return names
}

func newTestRoomManager(t *testing.T, conf *config.Config, egressLauncher rtc.EgressLauncher) *service.RoomManager {
	// no fixed RTC ports, so that the test does not bind the defaults
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}

	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	router := &routingfakes.FakeRouter{}
	router.GetNodeForRoomReturns(node.Clone(), nil)

	store := service.NewLocalStore()
	ra, err := service.NewRoomAllocator(conf, router, store)
	require.NoError(t, err)

	rm, err := service.NewLocalRoomManager(
		conf,
		store,
		node,
		router,
		ra,
		&telemetryfakes.FakeTelemetryService{},
		nil,
		store,
		egressLauncher,
		utils.NewDefaultTimedVersionGenerator(),
		nil,
		psrpc.NewLocalMessageBus(),
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(rm.Stop)
	return rm
}

func TestRoomCompositeEgressOnCreateRoom(t *testing.T) {
	t.Run("from request", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		launcher := &fakeEgressLauncher{}
		rm := newTestRoomManager(t, conf, launcher)

		_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{
			Name: "room-a",
			Egress: &livekit.RoomEgress{
				Room: &livekit.RoomCompositeEgressRequest{
					Layout:      "grid",
					FileOutputs: []*livekit.EncodedFileOutput{{Filepath: "recordings/{room_name}.mp4"}},
				},
			},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"room-a"}, launcher.roomCompositeRoomNames())
	})

	t.Run("from room preset", func(t *testing.T) {
		conf, err := config.NewConfig(roomPresetConfig, true, nil, nil)
		require.NoError(t, err)
		launcher := &fakeEgressLauncher{}
		rm := newTestRoomManager(t, conf, launcher)

		for _, name := range []string{"room-a", "room-b"} {
			_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{
				Name:       name,
				RoomPreset: "record",
			})
			require.NoError(t, err)
		}

		// each room records itself, and the preset is left as configured
		require.Equal(t, []string{"room-a", "room-b"}, launcher.roomCompositeRoomNames())
		require.Empty(t, conf.Room.RoomConfigurations["record"].GetEgress().GetRoom().GetRoomName())
	})

	t.Run("from room preset when a session starts", func(t *testing.T) {
		conf, err := config.NewConfig(roomPresetConfig, true, nil, nil)
		require.NoError(t, err)
		launcher := &fakeEgressLauncher{}
		rm := newTestRoomManager(t, conf, launcher)

		// the join and WHIP paths create the room through StartSession, with the
		// token's room preset; without an identity only the room is created
		err = rm.StartSession(context.Background(), routing.ParticipantInit{
			CreateRoom: &livekit.CreateRoomRequest{
				Name:       "room-a",
				RoomPreset: "record",
			},
		}, nil, nil, false)
		require.NoError(t, err)
		require.Equal(t, []string{"room-a"}, launcher.roomCompositeRoomNames())
	})

	t.Run("from room preset without an egress launcher", func(t *testing.T) {
		conf, err := config.NewConfig(roomPresetConfig, true, nil, nil)
		require.NoError(t, err)
		rm := newTestRoomManager(t, conf, nil)

		_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{
			Name:       "room-a",
			RoomPreset: "record",
		})
		require.ErrorIs(t, err, service.ErrEgressNotConnected)
	})
}

// TestStartSessionConnectLimits checks that StartSession on the RTC node rejects the same
// over-limit joins as the HTTP join paths, without relying on the caller's validation.
func TestStartSessionConnectLimits(t *testing.T) {
	for _, tc := range service.ConnectLimitCases() {
		t.Run(tc.Name, func(t *testing.T) {
			conf, err := config.NewConfig("", true, nil, nil)
			require.NoError(t, err)
			conf.Limit = tc.Limit
			rm := newTestRoomManager(t, conf, nil)

			g := tc.Grant()
			err = rm.StartSession(context.Background(), routing.ParticipantInit{
				Identity:   livekit.ParticipantIdentity(g.Identity),
				Grants:     g,
				Client:     &livekit.ClientInfo{},
				CreateRoom: &livekit.CreateRoomRequest{Name: g.Video.Room},
			}, &routingfakes.FakeMessageSource{}, &routingfakes.FakeMessageSink{}, false)
			require.ErrorIs(t, err, tc.Err)
		})
	}
}

// TestStartSessionJoinRacingRoomClose covers #4972: with room.auto_create
// disabled, a join landing while DeleteRoom is still tearing the room down
// must be refused like a join to a room that was never created, instead of
// resurrecting the dying room from its not-yet-cleared store record.
func TestStartSessionJoinRacingRoomClose(t *testing.T) {
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	conf.Room.AutoCreate = false
	rm := newTestRoomManager(t, conf, nil)

	ctx := context.Background()
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-a"})
	require.NoError(t, err)

	room := rm.GetRoom(ctx, "room-a")
	require.NotNil(t, room)

	// park the teardown: the participant's Close blocks, so the room stays
	// closed-but-registered and its store record is not cleared yet
	participant := rtc.NewMockParticipant("p1", types.CurrentProtocol, false, true, room.LocalParticipantListener())
	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	var closeOnce sync.Once
	participant.CloseCalls(func(bool, types.ParticipantCloseReason, bool) error {
		closeOnce.Do(func() { close(closeStarted) })
		<-releaseClose
		return nil
	})
	require.NoError(t, room.Join(participant, nil, &rtc.ParticipantOptions{AutoSubscribe: true}, nil))

	deleteDone := make(chan error, 1)
	go func() {
		_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: "room-a"})
		deleteDone <- err
	}()

	select {
	case <-closeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteRoom never started closing participants")
	}

	// the racing join must not resurrect the closing room
	err = rm.StartSession(ctx, routing.ParticipantInit{
		Identity:   "p2",
		Grants:     &auth.ClaimGrants{Identity: "p2", Video: &auth.VideoGrant{Room: "room-a"}},
		Client:     &livekit.ClientInfo{},
		CreateRoom: &livekit.CreateRoomRequest{Name: "room-a"},
	}, &routingfakes.FakeMessageSource{}, &routingfakes.FakeMessageSink{}, false)
	require.ErrorIs(t, err, service.ErrRoomNotFound)

	// the refused join left the closing room registered and untouched
	require.Same(t, room, rm.GetRoom(ctx, "room-a"))

	close(releaseClose)
	require.NoError(t, <-deleteDone)
	require.Nil(t, rm.GetRoom(ctx, "room-a"))

	// A subsequent join still cannot create a room without a creation grant.
	err = rm.StartSession(ctx, routing.ParticipantInit{
		Identity:   "p2",
		Grants:     &auth.ClaimGrants{Identity: "p2", Video: &auth.VideoGrant{Room: "room-a"}},
		Client:     &livekit.ClientInfo{},
		CreateRoom: &livekit.CreateRoomRequest{Name: "room-a"},
	}, &routingfakes.FakeMessageSource{}, &routingfakes.FakeMessageSink{}, false)
	require.ErrorIs(t, err, service.ErrRoomNotFound)
	require.Nil(t, rm.GetRoom(ctx, "room-a"))
}

// The create-only session start (no participant identity) is how an explicit
// CreateRoom materializes the room on the RTC node; it must not be subject to
// the join gate.
func TestStartSessionCreateOnlyDuringRoomClose(t *testing.T) {
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	conf.Room.AutoCreate = false
	rm := newTestRoomManager(t, conf, nil)

	ctx := context.Background()
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "room-a"})
	require.NoError(t, err)

	room := rm.GetRoom(ctx, "room-a")
	require.NotNil(t, room)

	participant := rtc.NewMockParticipant("p1", types.CurrentProtocol, false, true, room.LocalParticipantListener())
	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	var closeOnce sync.Once
	participant.CloseCalls(func(bool, types.ParticipantCloseReason, bool) error {
		closeOnce.Do(func() { close(closeStarted) })
		<-releaseClose
		return nil
	})
	require.NoError(t, room.Join(participant, nil, &rtc.ParticipantOptions{AutoSubscribe: true}, nil))

	deleteDone := make(chan error, 1)
	go func() {
		_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: "room-a"})
		deleteDone <- err
	}()

	select {
	case <-closeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteRoom never started closing participants")
	}

	err = rm.StartSession(ctx, routing.ParticipantInit{
		CreateRoom: &livekit.CreateRoomRequest{Name: "room-a"},
	}, nil, nil, false)
	require.NoError(t, err)

	// the explicit create path revived the name with a fresh local room
	recreated := rm.GetRoom(ctx, "room-a")
	require.NotNil(t, recreated)
	require.NotSame(t, room, recreated)

	close(releaseClose)
	require.NoError(t, <-deleteDone)
	recreated.Close(types.RoomCloseReasonUnknown)
}

const roomPresetConfig = `
room:
  room_configurations:
    record:
      egress:
        room:
          layout: grid
          file_outputs:
            - filepath: recordings/{room_name}.mp4
`

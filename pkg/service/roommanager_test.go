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
	"go.uber.org/atomic"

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
	rm, _ := newTestRoomManagerWithStore(t, conf, egressLauncher, nil)
	return rm
}

func newTestRoomManagerWithStore(
	t *testing.T,
	conf *config.Config,
	egressLauncher rtc.EgressLauncher,
	wrapAllocator func(service.RoomAllocator) service.RoomAllocator,
) (*service.RoomManager, *service.LocalStore) {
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
	if wrapAllocator != nil {
		ra = wrapAllocator(ra)
	}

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
	return rm, store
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

// #4972
func TestStartSessionCreatesRoomOnlyWhenAllowed(t *testing.T) {
	t.Run("join to a room that was never created is refused", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm, store := newTestRoomManagerWithStore(t, conf, nil, nil)

		require.ErrorIs(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")), service.ErrRoomNotFound)
		requireRoomGone(t, rm, store, "room-a")
	})

	t.Run("join to an open room uses it", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm := newTestRoomManager(t, conf, nil)
		created, err := rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
		require.NoError(t, err)

		require.NoError(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")))
		require.Equal(t, created.Sid, rm.GetRoom(context.Background(), "room-a").ToProto().Sid)
	})

	t.Run("join to a room only in the store opens it", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm, store := newTestRoomManagerWithStore(t, conf, nil, nil)
		// e.g. its node went away
		require.NoError(t, store.StoreRoom(context.Background(), &livekit.Room{Name: "room-a", Sid: "RM_stored"}, &livekit.RoomInternal{}))

		require.NoError(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")))
		require.Equal(t, "RM_stored", rm.GetRoom(context.Background(), "room-a").ToProto().Sid)
	})

	t.Run("join after DeleteRoom is refused", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm, store := newTestRoomManagerWithStore(t, conf, nil, nil)
		_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
		require.NoError(t, err)
		_, err = rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: "room-a"})
		require.NoError(t, err)

		require.ErrorIs(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")), service.ErrRoomNotFound)
		requireRoomGone(t, rm, store, "room-a")
	})

	t.Run("join while DeleteRoom closes the room is refused", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm, store := newTestRoomManagerWithStore(t, conf, nil, nil)
		_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
		require.NoError(t, err)
		closingRoom := rm.GetRoom(context.Background(), "room-a")

		release := make(chan struct{})
		deleted := startClosingRoom(t, rm, closingRoom, release)

		require.ErrorIs(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")), service.ErrRoomNotFound)
		requireNotReplaced(t, rm, closingRoom)

		close(release)
		require.NoError(t, <-deleted)
		requireRoomGone(t, rm, store, "room-a")
	})

	t.Run("join that loaded a room is refused once the room starts closing", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		hook := &afterJoinLoadAllocator{}
		rm, store := newTestRoomManagerWithStore(t, conf, nil, func(ra service.RoomAllocator) service.RoomAllocator {
			hook.RoomAllocator = ra
			return hook
		})
		require.NoError(t, store.StoreRoom(context.Background(), &livekit.Room{Name: "room-a", Sid: "RM_stored"}, &livekit.RoomInternal{}))

		release := make(chan struct{})
		var deleted <-chan error
		var closingRoom *rtc.Room
		hook.after = func() {
			// as RoomService.DeleteRoom does
			_, err := rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
			require.NoError(t, err)
			closingRoom = rm.GetRoom(context.Background(), "room-a")
			deleted = startClosingRoom(t, rm, closingRoom, release)
		}

		require.ErrorIs(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")), service.ErrRoomNotFound)
		require.NotNil(t, closingRoom)
		requireNotReplaced(t, rm, closingRoom)

		close(release)
		require.NoError(t, <-deleted)
		requireRoomGone(t, rm, store, "room-a")
	})

	t.Run("joins racing DeleteRoom do not recreate the room", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm, store := newTestRoomManagerWithStore(t, conf, nil, nil)
		_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
		require.NoError(t, err)

		var attempts atomic.Int64
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = startSessionWithGrant(rm, "room-a", joinGrant("room-a"))
					attempts.Inc()
				}
			}()
		}

		_, err = rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: "room-a"})
		require.NoError(t, err)
		target := attempts.Load() + 1000
		require.Eventually(t, func() bool { return attempts.Load() >= target }, 5*time.Second, time.Millisecond)
		close(stop)
		wg.Wait()

		requireRoomGone(t, rm, store, "room-a")
	})

	t.Run("token with roomCreate recreates a deleted room", func(t *testing.T) {
		conf, err := config.NewConfig(noAutoCreateConfig, true, nil, nil)
		require.NoError(t, err)
		rm := newTestRoomManager(t, conf, nil)
		created, err := rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
		require.NoError(t, err)
		_, err = rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: "room-a"})
		require.NoError(t, err)

		grant := joinGrant("room-a")
		grant.RoomCreate = true
		require.NoError(t, startSessionWithGrant(rm, "room-a", grant))
		require.NotEqual(t, created.Sid, rm.GetRoom(context.Background(), "room-a").ToProto().Sid)
	})

	t.Run("auto create recreates a deleted room", func(t *testing.T) {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		rm := newTestRoomManager(t, conf, nil)
		created, err := rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
		require.NoError(t, err)
		_, err = rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: "room-a"})
		require.NoError(t, err)

		require.NoError(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")))
		require.NotEqual(t, created.Sid, rm.GetRoom(context.Background(), "room-a").ToProto().Sid)
	})
}

// the old room's teardown still wipes the new room's stored record and routing, see #4726
func TestDeleteRoomKeepsTheRoomThatReplacedIt(t *testing.T) {
	conf, err := config.NewConfig("", true, nil, nil)
	require.NoError(t, err)
	rm := newTestRoomManager(t, conf, nil)
	_, err = rm.CreateRoom(context.Background(), &livekit.CreateRoomRequest{Name: "room-a"})
	require.NoError(t, err)
	closingRoom := rm.GetRoom(context.Background(), "room-a")

	release := make(chan struct{})
	deleted := startClosingRoom(t, rm, closingRoom, release)

	require.NoError(t, startSessionWithGrant(rm, "room-a", joinGrant("room-a")))
	newRoom := rm.GetRoom(context.Background(), "room-a")
	require.NotSame(t, closingRoom, newRoom)

	close(release)
	require.NoError(t, <-deleted)
	require.Same(t, newRoom, rm.GetRoom(context.Background(), "room-a"))
	require.False(t, newRoom.IsClosed())
}

func joinGrant(room livekit.RoomName) *auth.VideoGrant {
	return &auth.VideoGrant{RoomJoin: true, Room: string(room)}
}

// without an identity, the session stops after the room lookup
func startSessionWithGrant(rm *service.RoomManager, room livekit.RoomName, grant *auth.VideoGrant) error {
	return rm.StartSession(context.Background(), routing.ParticipantInit{
		CreateRoom: &livekit.CreateRoomRequest{Name: string(room)},
		Grants:     &auth.ClaimGrants{Video: grant},
	}, nil, nil, false)
}

// startClosingRoom returns once DeleteRoom is blocked closing a participant, until release is closed
func startClosingRoom(t *testing.T, rm *service.RoomManager, room *rtc.Room, release <-chan struct{}) <-chan error {
	t.Helper()
	p := rtc.NewMockParticipant("slow", types.CurrentProtocol, false, false, room.LocalParticipantListener())
	closing := make(chan struct{})
	var once sync.Once
	p.CloseCalls(func(bool, types.ParticipantCloseReason, bool) error {
		once.Do(func() { close(closing) })
		<-release
		return nil
	})
	require.NoError(t, room.Join(p, nil, nil, nil))

	deleted := make(chan error, 1)
	go func() {
		_, err := rm.DeleteRoom(context.Background(), &livekit.DeleteRoomRequest{Room: room.ToProto().Name})
		deleted <- err
	}()
	select {
	case <-closing:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteRoom did not close participants")
	}
	return deleted
}

func requireRoomGone(t *testing.T, rm *service.RoomManager, store *service.LocalStore, room livekit.RoomName) {
	t.Helper()
	if r := rm.GetRoom(context.Background(), room); r != nil {
		t.Fatalf("room is still open, sid %s", r.ToProto().Sid)
	}
	stored, _, err := store.LoadRoom(context.Background(), room, false)
	require.ErrorIs(t, err, service.ErrRoomNotFound, "room is still stored, sid %s", stored.GetSid())
}

func requireNotReplaced(t *testing.T, rm *service.RoomManager, closingRoom *rtc.Room) {
	t.Helper()
	if r := rm.GetRoom(context.Background(), livekit.RoomName(closingRoom.ToProto().Name)); r != nil {
		require.Same(t, closingRoom, r, "a new room replaced the closing room")
	}
}

// afterJoinLoadAllocator calls after once, after the first room load for a session that may not create the room
type afterJoinLoadAllocator struct {
	service.RoomAllocator
	once  sync.Once
	after func()
}

func (a *afterJoinLoadAllocator) CreateRoom(ctx context.Context, req *livekit.CreateRoomRequest, isExplicit bool) (*livekit.Room, *livekit.RoomInternal, *livekit.CreateRoomRequest, bool, error) {
	room, internal, req, created, err := a.RoomAllocator.CreateRoom(ctx, req, isExplicit)
	if !isExplicit {
		a.once.Do(a.after)
	}
	return room, internal, req, created, err
}

const noAutoCreateConfig = `
room:
  auto_create: false
`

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

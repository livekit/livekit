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

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
	sutils "github.com/livekit/livekit-server/pkg/utils"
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

func newTestRoomManager(t *testing.T, conf *config.Config, egressLauncher rtc.EgressLauncher, agentClient agent.Client) *service.RoomManager {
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
		agentClient,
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
		rm := newTestRoomManager(t, conf, launcher, nil)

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
		rm := newTestRoomManager(t, conf, launcher, nil)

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
		rm := newTestRoomManager(t, conf, launcher, nil)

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
		rm := newTestRoomManager(t, conf, nil, nil)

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
			rm := newTestRoomManager(t, conf, nil, nil)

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

type roomManagerJobTermination struct {
	jobID  string
	reason rpc.JobTerminateReason
}

type roomManagerAgentClient struct {
	terminated chan roomManagerJobTermination
}

func (roomManagerAgentClient) LaunchJob(_ context.Context, req *agent.JobRequest) *sutils.IncrementalDispatcher[*livekit.Job] {
	jobs := sutils.NewIncrementalDispatcher[*livekit.Job]()
	if req.AgentName == "replacement-agent" && req.JobType == livekit.JobType_JT_ROOM {
		jobs.Add(&livekit.Job{
			Id:         "job",
			DispatchId: req.DispatchId,
			Type:       req.JobType,
			Room:       req.Room,
			State: &livekit.JobState{
				Status:              livekit.JobStatus_JS_RUNNING,
				ParticipantIdentity: "agent",
				StartedAt:           1,
			},
		})
	}
	jobs.Done()
	return jobs
}

func (c roomManagerAgentClient) TerminateJob(_ context.Context, jobID string, reason rpc.JobTerminateReason) (*livekit.JobState, error) {
	c.terminated <- roomManagerJobTermination{jobID, reason}
	return &livekit.JobState{}, nil
}

func (roomManagerAgentClient) Stop() error { return nil }

func TestStartSessionAgentReplacement(t *testing.T) {
	const roomName = "room"
	const identity = "agent"
	for _, tc := range []struct {
		name         string
		jobID        livekit.JobID
		nonAgent     bool
		failJoin     bool
		failSendJoin bool
	}{
		{name: "same attempt", jobID: "job"},
		{name: "room closes before replacement joins", jobID: "job", failJoin: true},
		{name: "join response fails after replacement joins", jobID: "job", failSendJoin: true},
		{name: "different job", jobID: "other-job"},
		{name: "non-agent with matching attribute", jobID: "job", nonAgent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			conf, err := config.NewConfig("", true, nil, nil)
			require.NoError(t, err)
			client := roomManagerAgentClient{terminated: make(chan roomManagerJobTermination, 4)}
			rm := newTestRoomManager(t, conf, nil, client)
			_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: roomName})
			require.NoError(t, err)
			room := rm.GetRoom(ctx, roomName)
			dispatch, err := rm.CreateDispatch(ctx, &livekit.AgentDispatch{
				Id:        "dispatch",
				Room:      roomName,
				AgentName: "replacement-agent",
			})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				dispatches, err := room.GetAgentDispatches(dispatch.Id)
				return err == nil && len(dispatches) == 1 && len(dispatches[0].GetState().GetJobs()) == 1
			}, time.Second, time.Millisecond)

			start := func(jobID livekit.JobID, isAgent bool, sink *routingfakes.FakeMessageSink) error {
				grants := &auth.ClaimGrants{
					Identity:   identity,
					Video:      &auth.VideoGrant{Room: roomName, RoomJoin: true},
					Attributes: map[string]string{agent.JobAttemptAttributeKey: agent.FormatJobAttempt(jobID, 1)},
				}
				if isAgent {
					grants.SetParticipantKind(livekit.ParticipantInfo_AGENT)
				}
				return rm.StartSession(ctx, routing.ParticipantInit{
					Identity:   identity,
					Grants:     grants,
					Client:     &livekit.ClientInfo{Protocol: types.CurrentProtocol},
					CreateRoom: &livekit.CreateRoomRequest{Name: roomName},
				}, &routingfakes.FakeMessageSource{}, sink, false)
			}

			require.NoError(t, start("job", true, &routingfakes.FakeMessageSink{}))
			old := room.GetParticipant(identity)
			require.NotNil(t, old)
			if tc.failJoin {
				// Close the room after the old session is removed, before the replacement can join.
				old.AddOnClose("closeRoom", func(types.LocalParticipant) {
					room.Close(types.RoomCloseReasonUnknown)
				})
			}
			replacementSink := &routingfakes.FakeMessageSink{}
			sendErr := errors.New("send join response failed")
			if tc.failSendJoin {
				replacementSink.WriteMessageReturns(sendErr)
			}
			err = start(tc.jobID, !tc.nonAgent, replacementSink)
			switch {
			case tc.failJoin:
				require.ErrorIs(t, err, rtc.ErrRoomClosed)
				require.Nil(t, room.GetParticipant(identity))
			case tc.failSendJoin:
				require.ErrorIs(t, err, sendErr)
			default:
				require.NoError(t, err)
				replacement := room.GetParticipant(identity)
				require.NotNil(t, replacement)
				require.NotEqual(t, old.ID(), replacement.ID())
				if tc.jobID == "job" && !tc.nonAgent {
					select {
					case call := <-client.terminated:
						t.Fatalf("unexpected TerminateJob on replacement: %+v", call)
					case <-time.After(20 * time.Millisecond):
					}
					require.NoError(t, replacement.Close(true, types.ParticipantCloseReasonClientRequestLeave, false))
				}
			}
			select {
			case call := <-client.terminated:
				require.Equal(t, roomManagerJobTermination{"job", rpc.JobTerminateReason_AGENT_LEFT_ROOM}, call)
			case <-time.After(time.Second):
				t.Fatal("no TerminateJob call")
			}
			select {
			case call := <-client.terminated:
				t.Fatalf("duplicate TerminateJob call: %+v", call)
			case <-time.After(20 * time.Millisecond):
			}
		})
	}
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

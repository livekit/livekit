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

package rtc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth/authfakes"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/protocol/webhook"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
	sutils "github.com/livekit/livekit-server/pkg/utils"
)

type completingAgentClient struct{}

func (completingAgentClient) LaunchJob(_ context.Context, req *agent.JobRequest) *sutils.IncrementalDispatcher[*livekit.Job] {
	inc := sutils.NewIncrementalDispatcher[*livekit.Job]()
	inc.Add(&livekit.Job{
		Id:         guid.New(guid.AgentJobPrefix),
		DispatchId: req.DispatchId,
		Type:       req.JobType,
		AgentName:  req.AgentName,
		State: &livekit.JobState{
			Status:              livekit.JobStatus_JS_RUNNING,
			ParticipantIdentity: "agent-" + req.DispatchId,
		},
	})
	inc.Done()
	return inc
}

func (completingAgentClient) TerminateJob(context.Context, string, rpc.JobTerminateReason) (*livekit.JobState, error) {
	return &livekit.JobState{}, nil
}

func (completingAgentClient) Stop() error { return nil }

type nopAgentStore struct{}

func (nopAgentStore) StoreAgentDispatch(context.Context, *livekit.AgentDispatch) error  { return nil }
func (nopAgentStore) DeleteAgentDispatch(context.Context, *livekit.AgentDispatch) error { return nil }
func (nopAgentStore) ListAgentDispatches(context.Context, livekit.RoomName) ([]*livekit.AgentDispatch, error) {
	return nil, nil
}
func (nopAgentStore) StoreAgentJob(context.Context, *livekit.Job) error  { return nil }
func (nopAgentStore) DeleteAgentJob(context.Context, *livekit.Job) error { return nil }

// A long-lived room that dispatches an agent per session, where each agent
// finishes and leaves, should not run out of dispatch capacity.
func TestAgentDispatchCapIgnoresFinishedDispatches(t *testing.T) {
	kp := &authfakes.FakeKeyProvider{}
	kp.GetSecretReturns("testkey")
	n, err := webhook.NewDefaultNotifier(webhook.DefaultWebHookConfig, kp)
	require.NoError(t, err)

	room := NewRoom(
		&livekit.Room{Name: "room"},
		nil,
		WebRTCConfig{},
		config.RoomConfig{EmptyTimeout: 5 * 60, DepartureTimeout: 1},
		config.DefaultConfig.Limit,
		&sfu.AudioConfig{},
		&livekit.ServerInfo{NodeId: "testnode", Region: "testregion"},
		telemetry.NewTelemetryService(n, &telemetryfakes.FakeAnalyticsService{}),
		completingAgentClient{},
		nopAgentStore{},
		nil,
	)
	t.Cleanup(func() { room.Close(types.RoomCloseReasonUnknown) })

	for i := 0; i <= config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom; i++ {
		ad, err := room.AddAgentDispatch(&livekit.AgentDispatch{
			Id:        guid.New(guid.AgentDispatchPrefix),
			AgentName: "support-agent",
			Room:      "room",
		})
		require.NoError(t, err, "dispatch %d", i)

		require.Eventually(t, func() bool {
			ads, _ := room.GetAgentDispatches(ad.Id)
			return len(ads) == 1 && len(ads[0].State.Jobs) == 1
		}, time.Second, time.Millisecond)

		identity := livekit.ParticipantIdentity("agent-" + ad.Id)
		p := NewMockParticipant(identity, types.CurrentProtocol, false, true, room.LocalParticipantListener())
		// agent participants are dependent, so they do not launch jobs themselves
		p.IsDependentReturns(true)
		require.NoError(t, room.Join(p, nil, &ParticipantOptions{}, iceServersForRoom), fmt.Sprint(i))
		room.RemoveParticipant(identity, p.ID(), types.ParticipantCloseReasonClientRequestLeave)
	}

	ads, err := room.GetAgentDispatches("")
	require.NoError(t, err)
	require.Len(t, ads, config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom)
}

// At the limit, only a dispatch whose room jobs have all ended is replaced.
func TestAgentDispatchCapKeepsActiveDispatches(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	maxDispatches := config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom
	for i := range maxDispatches {
		_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	addJob := func(dispatchID string, jobType livekit.JobType, identity string) *livekit.Job {
		job := &livekit.Job{Id: "job-" + dispatchID, Type: jobType, State: &livekit.JobState{ParticipantIdentity: identity}}
		room.agentDispatches[dispatchID].State.Jobs = append(room.agentDispatches[dispatchID].State.Jobs, job)
		return job
	}
	// "0" has no jobs; "1" is a participant dispatch; "2" has an agent still in the room
	addJob("1", livekit.JobType_JT_PARTICIPANT, "agent-1")
	room.agentParticpants["agent-2"] = newAgentJob(addJob("2", livekit.JobType_JT_ROOM, "agent-2"))
	_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "new"})
	require.Error(t, err)

	// "3" is a room dispatch whose agent has left
	addJob("3", livekit.JobType_JT_ROOM, "agent-3")
	_, err = room.createAgentDispatch(&livekit.AgentDispatch{Id: "new"})
	require.NoError(t, err)
	require.Len(t, room.agentDispatches, maxDispatches)
	require.NotContains(t, room.agentDispatches, "3")
	require.Contains(t, room.agentDispatches, "2")
}

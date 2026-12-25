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

package rtc

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
	sutils "github.com/livekit/livekit-server/pkg/utils"
)

type recordingAgentClient struct {
	mu       sync.Mutex
	requests []*agent.JobRequest
}

func (c *recordingAgentClient) LaunchJob(_ context.Context, desc *agent.JobRequest) *sutils.IncrementalDispatcher[*livekit.Job] {
	c.mu.Lock()
	c.requests = append(c.requests, desc)
	c.mu.Unlock()
	inc := sutils.NewIncrementalDispatcher[*livekit.Job]()
	inc.Done()
	return inc
}

func (c *recordingAgentClient) TerminateJob(context.Context, string, rpc.JobTerminateReason) (*livekit.JobState, error) {
	return nil, nil
}

func (c *recordingAgentClient) Stop() error { return nil }

func (c *recordingAgentClient) requestFor(agentName string) *agent.JobRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.requests {
		if r.AgentName == agentName {
			return r
		}
	}
	return nil
}

func newRoomWithAgentClient(t *testing.T, internal *livekit.RoomInternal, client agent.Client) *Room {
	rm := NewRoom(
		&livekit.Room{Name: "room"},
		internal,
		WebRTCConfig{},
		config.RoomConfig{EmptyTimeout: 5 * 60, DepartureTimeout: 1},
		config.LimitConfig{},
		&sfu.AudioConfig{},
		&livekit.ServerInfo{NodeId: "testnode"},
		telemetry.NewTelemetryService(nil, &telemetryfakes.FakeAnalyticsService{}),
		client, nil, nil,
	)
	t.Cleanup(func() { rm.Close(types.RoomCloseReasonUnknown) })
	return rm
}

func TestAgentDispatchThreadID(t *testing.T) {
	t.Run("a room configuration dispatch launches its job on the dispatch's thread", func(t *testing.T) {
		threadID := guid.New(guid.AgentThreadPrefix)
		client := &recordingAgentClient{}
		rm := newRoomWithAgentClient(t, &livekit.RoomInternal{
			AgentDispatches: []*livekit.RoomAgentDispatch{{AgentName: "front-desk", ThreadId: threadID, ThreadSessionChannel: livekit.ThreadSessionChannel_TSC_PHONE}},
		}, client)

		dispatches, err := rm.GetAgentDispatches("")
		require.NoError(t, err)
		require.Len(t, dispatches, 1)
		require.Equal(t, threadID, dispatches[0].ThreadId)
		require.Equal(t, livekit.ThreadSessionChannel_TSC_PHONE, dispatches[0].ThreadSessionChannel)

		require.Eventually(t, func() bool { return client.requestFor("front-desk") != nil }, time.Second, 10*time.Millisecond)
		require.Equal(t, threadID, client.requestFor("front-desk").ThreadId)
		require.Equal(t, livekit.ThreadSessionChannel_TSC_PHONE, client.requestFor("front-desk").ThreadSessionChannel)
	})

	t.Run("an added dispatch launches its job on the dispatch's thread", func(t *testing.T) {
		threadID := guid.New(guid.AgentThreadPrefix)
		client := &recordingAgentClient{}
		rm := newRoomWithAgentClient(t, nil, client)

		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_added", AgentName: "back-office", ThreadId: threadID, ThreadSessionChannel: livekit.ThreadSessionChannel_TSC_EMAIL})
		require.NoError(t, err)

		require.Eventually(t, func() bool { return client.requestFor("back-office") != nil }, time.Second, 10*time.Millisecond)
		require.Equal(t, threadID, client.requestFor("back-office").ThreadId)
		require.Equal(t, livekit.ThreadSessionChannel_TSC_EMAIL, client.requestFor("back-office").ThreadSessionChannel)
	})
}

// ctxAgentClient keeps the context of each launch, by agent name. Its jobs wait
// for a worker until that context ends, as jobs of the real client do.
type ctxAgentClient struct {
	recordingAgentClient
	ctxs sync.Map
}

func (c *ctxAgentClient) LaunchJob(ctx context.Context, desc *agent.JobRequest) *sutils.IncrementalDispatcher[*livekit.Job] {
	c.ctxs.Store(desc.AgentName, ctx)
	inc := sutils.NewIncrementalDispatcher[*livekit.Job]()
	go func() {
		<-ctx.Done()
		inc.Done()
	}()
	return inc
}

func (c *ctxAgentClient) ctxFor(t *testing.T, agentName string) context.Context {
	var ctx context.Context
	require.Eventually(t, func() bool {
		v, ok := c.ctxs.Load(agentName)
		if ok {
			ctx = v.(context.Context)
		}
		return ok
	}, time.Second, 10*time.Millisecond)
	return ctx
}

func TestAgentJobsStopWaiting(t *testing.T) {
	// A job may wait minutes for a worker. It must stop when nobody needs it
	// anymore, else an agent can join after the caller hung up.
	t.Run("when the dispatch is deleted", func(t *testing.T) {
		client := &ctxAgentClient{}
		rm := newRoomWithAgentClient(t, nil, client)

		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_deleted", AgentName: "deleted"})
		require.NoError(t, err)
		ctx := client.ctxFor(t, "deleted")
		require.NoError(t, ctx.Err())

		_, err = rm.DeleteAgentDispatch("AD_deleted")
		require.NoError(t, err)
		require.Error(t, ctx.Err())
	})

	t.Run("when the dispatch is replaced", func(t *testing.T) {
		client := &ctxAgentClient{}
		rm := newRoomWithAgentClient(t, nil, client)

		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_same", AgentName: "first"})
		require.NoError(t, err)
		first := client.ctxFor(t, "first")

		_, err = rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_same", AgentName: "second"})
		require.NoError(t, err)
		require.Error(t, first.Err())
		require.NoError(t, client.ctxFor(t, "second").Err())
	})

	t.Run("when its participant leaves", func(t *testing.T) {
		client := &ctxAgentClient{}
		rm := newRoomWithAgentClient(t, nil, client)
		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_participant", AgentName: "per-caller"})
		require.NoError(t, err)
		dispatchCtx := client.ctxFor(t, "per-caller")
		client.ctxs.Delete("per-caller")

		closed := make(chan struct{})
		p := &typesfakes.FakeLocalParticipant{}
		p.IdentityReturns("caller")
		p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "caller"})
		p.CloseDoneReturns(closed)

		rm.lock.RLock()
		ad := rm.agentDispatches["AD_participant"]
		rm.lock.RUnlock()
		rm.launchTargetAgents([]*agentDispatch{ad}, p, livekit.JobType_JT_PARTICIPANT)
		ctx := client.ctxFor(t, "per-caller")
		require.NoError(t, ctx.Err())

		close(closed)
		require.Eventually(t, func() bool { return ctx.Err() != nil }, time.Second, 10*time.Millisecond)
		require.NoError(t, dispatchCtx.Err(), "other jobs of the dispatch keep going")
	})

	t.Run("when the room closes", func(t *testing.T) {
		client := &ctxAgentClient{}
		rm := newRoomWithAgentClient(t, nil, client)

		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_room", AgentName: "room"})
		require.NoError(t, err)
		ctx := client.ctxFor(t, "room")
		require.NoError(t, ctx.Err())

		rm.Close(types.RoomCloseReasonUnknown)
		require.Error(t, ctx.Err())
	})
}

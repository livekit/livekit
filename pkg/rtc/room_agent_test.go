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
	"maps"
	"strconv"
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

// waitingAgentClient keeps every job waiting until its context ends.
type waitingAgentClient struct {
	recordingAgentClient
	reports livekit.JobType // jobs that call OnWait
	waiting chan livekit.JobType
	ended   chan livekit.JobType
}

func newWaitingAgentClient() *waitingAgentClient {
	return &waitingAgentClient{reports: -1, waiting: make(chan livekit.JobType, 10), ended: make(chan livekit.JobType, 10)}
}

func (c *waitingAgentClient) LaunchJob(ctx context.Context, desc *agent.JobRequest) *sutils.IncrementalDispatcher[*livekit.Job] {
	inc := sutils.NewIncrementalDispatcher[*livekit.Job]()
	c.mu.Lock()
	c.requests = append(c.requests, desc)
	c.mu.Unlock()
	go func() {
		if desc.JobType == c.reports {
			desc.OnWait()(agent.JobWaiting)
		}
		c.waiting <- desc.JobType
		<-ctx.Done()
		inc.Done()
		c.ended <- desc.JobType
	}()
	return inc
}

func requireJobs(t *testing.T, c <-chan livekit.JobType, want ...livekit.JobType) {
	t.Helper()
	var got []livekit.JobType
	for range want {
		select {
		case jobType := <-c:
			got = append(got, jobType)
		case <-time.After(2 * time.Second):
			require.Fail(t, "missing job", "want %v, got %v", want, got)
		}
	}
	require.ElementsMatch(t, want, got)
	select {
	case jobType := <-c:
		require.Fail(t, "unexpected job", jobType)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestAgentJobStopsWaiting(t *testing.T) {
	const room, participant = livekit.JobType_JT_ROOM, livekit.JobType_JT_PARTICIPANT

	newRoom := func(t *testing.T) (*Room, *waitingAgentClient, *typesfakes.FakeLocalParticipant, func()) {
		client := newWaitingAgentClient()
		rm := newRoomWithAgentClient(t, &livekit.RoomInternal{
			AgentDispatches: []*livekit.RoomAgentDispatch{{AgentName: "front-desk"}},
		}, client)
		p := NewMockParticipant("caller", types.CurrentProtocol, false, false, rm.LocalParticipantListener())
		disconnected := make(chan struct{})
		p.DisconnectedReturns(disconnected)
		require.NoError(t, rm.Join(p, nil, &ParticipantOptions{}, nil))
		requireJobs(t, client.waiting, room, participant)
		requireJobs(t, client.ended)
		return rm, client, p, func() { close(disconnected) }
	}

	t.Run("when the room closes", func(t *testing.T) {
		rm, client, _, _ := newRoom(t)
		rm.Close(types.RoomCloseReasonUnknown)
		requireJobs(t, client.ended, room, participant)
	})

	t.Run("when the dispatch is deleted", func(t *testing.T) {
		rm, client, _, _ := newRoom(t)
		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_other", AgentName: "other"})
		require.NoError(t, err)
		requireJobs(t, client.waiting, room, participant)

		_, err = rm.DeleteAgentDispatch("AD_other")
		require.NoError(t, err)
		requireJobs(t, client.ended, room, participant)
	})

	t.Run("when the dispatch is created again, and that one is deleted", func(t *testing.T) {
		rm, client, _, _ := newRoom(t)
		for range 2 { // the request to create it is sent again if there is no response
			_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "AD_other", AgentName: "other"})
			require.NoError(t, err)
			requireJobs(t, client.waiting, room, participant)
		}
		requireJobs(t, client.ended, room, participant)

		_, err := rm.DeleteAgentDispatch("AD_other")
		require.NoError(t, err)
		requireJobs(t, client.ended, room, participant)
	})

	t.Run("when the participant leaves", func(t *testing.T) {
		_, client, _, disconnect := newRoom(t)
		disconnect()
		requireJobs(t, client.ended, participant)
	})
}

func TestAgentJobStatus(t *testing.T) {
	const waiting, assigned, failed, cancelled = agent.JobWaiting, agent.JobAssigned, agent.JobFailed, agent.JobCancelled

	// jobs for the dispatches voice and background, one after the other
	type step struct {
		dispatch string
		job      int
		state    agent.JobWaitState
		want     string
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"no job waits", []step{{"voice", 0, assigned, ""}}},
		{"a job that did not wait fails", []step{{"voice", 0, failed, ""}}},
		{"a job waits and gets a worker", []step{{"voice", 0, waiting, "waiting"}, {"voice", 0, assigned, "assigned"}}},
		{"a job waits and fails", []step{{"voice", 0, waiting, "waiting"}, {"voice", 0, failed, "failed"}}},
		{"a job waits and is cancelled", []step{{"voice", 0, waiting, "waiting"}, {"voice", 0, cancelled, ""}}},
		{"a job waits while another one has a worker", []step{
			{"background", 0, assigned, ""},
			{"voice", 0, waiting, "waiting"},
			{"voice", 0, failed, "failed"},
		}},
		{"a job waits after another one got a worker", []step{
			{"background", 0, waiting, "waiting"},
			{"background", 0, assigned, "assigned"},
			{"voice", 0, waiting, "waiting"},
			{"voice", 0, failed, "failed"},
		}},
		{"two jobs wait", []step{
			{"voice", 0, waiting, "waiting"},
			{"background", 0, waiting, "waiting"},
			{"voice", 0, assigned, "waiting"},
			{"background", 0, failed, "assigned"},
		}},
		{"a job waits after another one failed", []step{
			{"voice", 0, waiting, "waiting"},
			{"voice", 0, failed, "failed"},
			{"voice", 1, waiting, "waiting"},
			{"voice", 1, assigned, "assigned"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm := newRoomWithAgentClient(t, nil, &recordingAgentClient{})
			caller := newStatusParticipant(rm, "caller", livekit.ParticipantInfo_SIP)
			web := newStatusParticipant(rm, "web", livekit.ParticipantInfo_STANDARD)
			require.NoError(t, rm.Join(caller, nil, &ParticipantOptions{}, nil))
			require.NoError(t, rm.Join(web, nil, &ParticipantOptions{}, nil))

			dispatches := make(map[string]*agentDispatch)
			for _, name := range []string{"voice", "background"} {
				_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: name, AgentName: name})
				require.NoError(t, err)
				dispatches[name] = rm.agentDispatches[name]
			}
			jobs := make(map[string]func(agent.JobWaitState))
			for _, s := range tc.steps {
				id := s.dispatch + strconv.Itoa(s.job)
				if jobs[id] == nil {
					jobs[id] = rm.trackAgentJob(dispatches[s.dispatch])
				}
				jobs[id](s.state)
				require.Equal(t, s.want, statusOf(caller))
			}
			require.Zero(t, web.SetAttributesCallCount())
			if len(tc.steps) == 1 { // no job waited
				rm.updateAgentJobStatus()
				require.Zero(t, caller.SetAttributesCallCount())
			}

			_, err := rm.DeleteAgentDispatch("voice")
			require.NoError(t, err)
			_, err = rm.DeleteAgentDispatch("background")
			require.NoError(t, err)
			require.Empty(t, statusOf(caller))
			for _, setState := range jobs {
				setState(waiting) // too late, the dispatch is deleted
			}
			require.Empty(t, statusOf(caller))
		})
	}

	t.Run("an agent that failed before a dispatch was deleted does not count", func(t *testing.T) {
		for _, state := range []agent.JobWaitState{waiting, assigned} {
			rm := newRoomWithAgentClient(t, nil, &recordingAgentClient{})
			caller := newStatusParticipant(rm, "caller", livekit.ParticipantInfo_SIP)
			require.NoError(t, rm.Join(caller, nil, &ParticipantOptions{}, nil))
			for _, name := range []string{"voice", "background"} {
				_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: name, AgentName: name})
				require.NoError(t, err)
			}
			voice, background := rm.trackAgentJob(rm.agentDispatches["voice"]), rm.trackAgentJob(rm.agentDispatches["background"])
			voice(waiting)
			background(waiting)
			background(failed)
			if state != waiting {
				voice(state)
			}
			_, err := rm.DeleteAgentDispatch("voice")
			require.NoError(t, err)
			require.Empty(t, statusOf(caller))
		}
	})

	t.Run("a finished dispatch that is replaced at the limit still counts", func(t *testing.T) {
		rm := newRoomWithAgentClient(t, nil, &recordingAgentClient{})
		rm.limitConfig.MaxAgentDispatchesPerRoom = 2
		for _, name := range []string{"voice", "background"} {
			_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: name, AgentName: name})
			require.NoError(t, err)
		}
		voice, background := rm.trackAgentJob(rm.agentDispatches["voice"]), rm.trackAgentJob(rm.agentDispatches["background"])
		voice(waiting)
		background(waiting)
		voice(assigned)
		background(failed)
		require.Eventually(t, func() bool { return !rm.agentDispatches["voice"].hasPendingJobs() }, time.Second, time.Millisecond)
		rm.lock.Lock()
		rm.agentDispatches["voice"].State.Jobs = []*livekit.Job{{Type: livekit.JobType_JT_ROOM, State: &livekit.JobState{Status: livekit.JobStatus_JS_SUCCESS}}}
		rm.lock.Unlock()
		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "next", AgentName: "next"})
		require.NoError(t, err)
		require.NotContains(t, rm.agentDispatches, "voice")

		caller := newStatusParticipant(rm, "caller", livekit.ParticipantInfo_SIP)
		require.NoError(t, rm.Join(caller, nil, &ParticipantOptions{}, nil))
		require.Eventually(t, func() bool { return statusOf(caller) != "" }, time.Second, time.Millisecond)
		require.Equal(t, "assigned", statusOf(caller))
	})

	t.Run("the client reports the state of each kind of job", func(t *testing.T) {
		for _, jobType := range []livekit.JobType{livekit.JobType_JT_ROOM, livekit.JobType_JT_PARTICIPANT} {
			client := newWaitingAgentClient()
			client.reports = jobType
			rm := newRoomWithAgentClient(t, nil, client)
			caller := newStatusParticipant(rm, "caller", livekit.ParticipantInfo_SIP)
			require.NoError(t, rm.Join(caller, nil, &ParticipantOptions{}, nil))
			_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "voice"})
			require.NoError(t, err)
			require.Eventually(t, func() bool { return statusOf(caller) == "waiting" }, time.Second, time.Millisecond, jobType)
		}
	})

	t.Run("a participant that joins later gets the status", func(t *testing.T) {
		rm := newRoomWithAgentClient(t, nil, &recordingAgentClient{})
		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "voice"})
		require.NoError(t, err)
		rm.trackAgentJob(rm.agentDispatches["voice"])(waiting)

		caller := newStatusParticipant(rm, "caller", livekit.ParticipantInfo_SIP)
		require.NoError(t, rm.Join(caller, nil, &ParticipantOptions{}, nil))
		require.Eventually(t, func() bool { return statusOf(caller) == "waiting" }, time.Second, time.Millisecond)
	})

	t.Run("jobs change at the same time", func(t *testing.T) {
		rm := newRoomWithAgentClient(t, nil, &recordingAgentClient{})
		caller := newStatusParticipant(rm, "caller", livekit.ParticipantInfo_SIP)
		require.NoError(t, rm.Join(caller, nil, &ParticipantOptions{}, nil))
		_, err := rm.AddAgentDispatch(&livekit.AgentDispatch{Id: "voice"})
		require.NoError(t, err)
		ad := rm.agentDispatches["voice"]

		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				setState := rm.trackAgentJob(ad)
				setState(waiting)
				setState(assigned)
			})
		}
		wg.Wait()
		require.Equal(t, "assigned", statusOf(caller))
	})
}

func newStatusParticipant(rm *Room, identity livekit.ParticipantIdentity, kind livekit.ParticipantInfo_Kind) *typesfakes.FakeLocalParticipant {
	p := NewMockParticipant(identity, types.CurrentProtocol, false, false, rm.LocalParticipantListener())
	p.KindReturns(kind)
	var mu sync.Mutex
	attributes := make(map[string]string)
	p.ToProtoCalls(func() *livekit.ParticipantInfo {
		mu.Lock()
		defer mu.Unlock()
		return &livekit.ParticipantInfo{Identity: string(identity), Attributes: maps.Clone(attributes)}
	})
	p.SetAttributesCalls(func(attrs map[string]string) {
		mu.Lock()
		maps.Copy(attributes, attrs)
		mu.Unlock()
		rm.onParticipantUpdate(p) // like ParticipantImpl, it needs the room's lock
	})
	return p
}

func statusOf(p *typesfakes.FakeLocalParticipant) string {
	return p.ToProto().Attributes[agent.JobStatusAttributeKey]
}

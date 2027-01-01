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
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/auth"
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

type failingDispatchStore struct {
	nopAgentStore
	room    *Room
	visible bool
	deleted []string
}

func (s *failingDispatchStore) StoreAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	ads, _ := s.room.GetAgentDispatches(dispatch.Id)
	s.visible = len(ads) > 0
	return errors.New("store failed")
}

func (s *failingDispatchStore) DeleteAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	s.deleted = append(s.deleted, dispatch.Id)
	return nil
}

// A dispatch is not visible, so it cannot launch jobs, until it is stored. At the limit, a
// create that fails to store keeps the finished dispatch it would replace.
func TestAgentDispatchFailedStoreChangesNothing(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	maxDispatches := config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom
	for i := range maxDispatches {
		_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	// "0" is a room dispatch whose agent has left
	room.agentDispatches["0"].State.Jobs = []*livekit.Job{
		{Id: "job-0", Type: livekit.JobType_JT_ROOM, State: &livekit.JobState{ParticipantIdentity: "agent-0"}},
	}
	store := &failingDispatchStore{room: room}
	room.agentStore = store

	_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "new"})
	require.Error(t, err)
	require.False(t, store.visible)
	require.Len(t, room.agentDispatches, maxDispatches)
	require.Contains(t, room.agentDispatches, "0")
	require.NotContains(t, room.agentDispatches, "new")
	require.Empty(t, store.deleted)
}

// At the limit, a dispatch that starts a job while the new dispatch is stored is not replaced.
func TestAgentDispatchCapRechecksAfterStore(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	maxDispatches := config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom
	for i := range maxDispatches {
		_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	// "0" is a room dispatch whose agent has left, the only one that can be replaced
	candidate := room.agentDispatches["0"]
	candidate.State.Jobs = []*livekit.Job{
		{Id: "job-0", Type: livekit.JobType_JT_ROOM, State: &livekit.JobState{ParticipantIdentity: "agent-0"}},
	}
	var jobsLaunched func()
	store := &blockingDispatchStore{
		dispatches: make(map[string]*livekit.AgentDispatch),
		// a participant joins during the store call, and a job launch starts on "0"
		beforeStore: func() { jobsLaunched = candidate.jobsLaunching() },
	}
	room.agentStore = store

	_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "new"})
	jobsLaunched()
	require.Error(t, err)
	require.Contains(t, room.agentDispatches, "0")
	require.NotContains(t, room.agentDispatches, "new")
	require.NotContains(t, store.dispatches, "new")
}

type blockingDispatchStore struct {
	nopAgentStore
	mu           sync.Mutex
	dispatches   map[string]*livekit.AgentDispatch
	beforeStore  func()
	beforeDelete func()
}

func (s *blockingDispatchStore) StoreAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	if s.beforeStore != nil {
		s.beforeStore()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatches[dispatch.Id] = proto.CloneOf(dispatch)
	return nil
}

func (s *blockingDispatchStore) DeleteAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	if s.beforeDelete != nil {
		s.beforeDelete()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dispatches, dispatch.Id)
	return nil
}

func TestDeleteAgentDispatchDoesNotDeleteReplacement(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	store := &blockingDispatchStore{dispatches: make(map[string]*livekit.AgentDispatch)}
	room.agentStore = store
	_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "dispatch", Metadata: "original"})
	require.NoError(t, err)

	deleting, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	defer release()
	store.beforeDelete = func() { close(deleting); <-proceed }
	deleted := make(chan struct{})
	var deleteErr error
	go func() {
		_, deleteErr = room.DeleteAgentDispatch("dispatch")
		close(deleted)
	}()
	<-deleting

	created := make(chan struct{})
	var createErr error
	go func() {
		_, createErr = room.createAgentDispatch(&livekit.AgentDispatch{Id: "dispatch", Metadata: "replacement"})
		close(created)
	}()
	// An unprotected create can persist the replacement while the old delete is paused.
	select {
	case <-created:
	case <-time.After(50 * time.Millisecond):
	}
	release()
	<-deleted
	<-created
	require.NoError(t, deleteErr)
	require.NoError(t, createErr)
	dispatches, err := room.GetAgentDispatches("dispatch")
	require.NoError(t, err)
	require.Len(t, dispatches, 1)
	require.Equal(t, "replacement", dispatches[0].Metadata)
	require.NotNil(t, store.dispatches["dispatch"])
	require.Equal(t, "replacement", store.dispatches["dispatch"].Metadata)
}

func TestDeleteAgentDispatchWaitsForPendingStore(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	storing, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	defer release()
	store := &blockingDispatchStore{
		dispatches:  make(map[string]*livekit.AgentDispatch),
		beforeStore: func() { close(storing); <-proceed },
	}
	room.agentStore = store
	created := make(chan struct{})
	var createErr error
	go func() {
		_, createErr = room.createAgentDispatch(&livekit.AgentDispatch{Id: "dispatch"})
		close(created)
	}()
	<-storing

	deleted := make(chan struct{})
	var deleteErr error
	go func() {
		_, deleteErr = room.DeleteAgentDispatch("dispatch")
		close(deleted)
	}()
	// An unprotected delete can finish before the pending store recreates its entry.
	select {
	case <-deleted:
	case <-time.After(50 * time.Millisecond):
	}
	release()
	<-created
	<-deleted
	require.NoError(t, createErr)
	require.NoError(t, deleteErr)
	dispatches, err := room.GetAgentDispatches("dispatch")
	require.NoError(t, err)
	require.Empty(t, dispatches)
	require.Empty(t, store.dispatches)
}

type terminatingAgentClient struct {
	completingAgentClient
	terminated chan string
}

func (c terminatingAgentClient) TerminateJob(_ context.Context, jobID string, _ rpc.JobTerminateReason) (*livekit.JobState, error) {
	c.terminated <- jobID
	return &livekit.JobState{}, nil
}

// An agent whose connection stalls joins again with the same token, its job should keep running.
func TestAgentRejoin(t *testing.T) {
	defaultTimeout := agentRejoinTimeout
	agentRejoinTimeout = 200 * time.Millisecond
	t.Cleanup(func() { agentRejoinTimeout = defaultTimeout })

	const (
		duplicate    = types.ParticipantCloseReasonDuplicateIdentity
		disconnected = types.ParticipantCloseReasonPeerConnectionDisconnected
	)
	attempt, otherAttempt := agent.FormatJobAttempt("job", 1), agent.FormatJobAttempt("job", 2)

	for _, tc := range []struct {
		name       string
		reason     types.ParticipantCloseReason
		wasActive  bool
		rejoin     string
		terminated bool
		newJob     bool
	}{
		{"replaced", duplicate, true, attempt, false, false},
		{"replaced by another attempt", duplicate, true, otherAttempt, true, false},
		{"replacement does not join", duplicate, true, "", true, false},
		{"removed before it joins again", disconnected, false, attempt, false, false},
		{"removed and does not join again", disconnected, false, "", true, false},
		{"disconnected after it was active", disconnected, true, attempt, true, false},
		{"another job takes the identity", duplicate, true, "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := terminatingAgentClient{terminated: make(chan string, 2)}
			room := newRoomWithParticipants(t, testRoomOpts{num: 1})
			room.agentClient = client
			room.agentParticpants["agent"] = newAgentJob(&livekit.Job{Id: "job", State: &livekit.JobState{StartedAt: 1}})
			join := func(jobAttempt string) livekit.ParticipantID {
				p := NewMockParticipant("agent", types.CurrentProtocol, false, true, room.LocalParticipantListener())
				p.IsDependentReturns(true)
				p.ClaimGrantsReturns(&auth.ClaimGrants{Attributes: map[string]string{agent.JobAttemptAttributeKey: jobAttempt}})
				if tc.wasActive {
					p.ActiveAtReturns(time.Now())
				}
				require.NoError(t, room.Join(p, nil, &ParticipantOptions{}, iceServersForRoom))
				return p.ID()
			}

			pID := join(attempt)
			room.RemoveParticipant("agent", pID, tc.reason)
			if tc.rejoin != "" {
				pID = join(tc.rejoin)
			}
			if tc.newJob {
				room.lock.Lock()
				room.agentParticpants["agent"] = newAgentJob(&livekit.Job{Id: "new"})
				room.lock.Unlock()
			}
			time.Sleep(2 * agentRejoinTimeout)
			if !tc.terminated {
				require.Empty(t, client.terminated)
				// the job still ends when the agent leaves
				room.RemoveParticipant("agent", pID, types.ParticipantCloseReasonClientRequestLeave)
			}
			require.Eventually(t, func() bool { return len(client.terminated) == 1 }, time.Second, 10*time.Millisecond)
			require.Equal(t, "job", <-client.terminated)
			require.Equal(t, tc.newJob, room.agentParticpants["agent"] != nil)
		})
	}
}

func TestAgentRejoinRoomClosed(t *testing.T) {
	client := terminatingAgentClient{terminated: make(chan string, 2)}
	room := newRoomWithParticipants(t, testRoomOpts{num: 1})
	room.agentClient = client
	room.agentParticpants["agent"] = newAgentJob(&livekit.Job{Id: "job"})
	p := NewMockParticipant("agent", types.CurrentProtocol, false, true, room.LocalParticipantListener())
	require.NoError(t, room.Join(p, nil, &ParticipantOptions{}, iceServersForRoom))
	room.RemoveParticipant("agent", p.ID(), types.ParticipantCloseReasonDuplicateIdentity)
	require.Never(t, func() bool { return len(client.terminated) > 0 }, 100*time.Millisecond, 10*time.Millisecond)

	room.Close(types.RoomCloseReasonAPIDelete)
	require.Eventually(t, func() bool { return len(client.terminated) == 1 }, time.Second, 10*time.Millisecond)
}

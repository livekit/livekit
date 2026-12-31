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
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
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

type agentTermination struct {
	jobID  string
	reason rpc.JobTerminateReason
}

type replacementAgentClient struct {
	completingAgentClient
	terminated chan agentTermination
}

func (c replacementAgentClient) TerminateJob(_ context.Context, jobID string, reason rpc.JobTerminateReason) (*livekit.JobState, error) {
	c.terminated <- agentTermination{jobID, reason}
	return &livekit.JobState{Status: livekit.JobStatus_JS_SUCCESS, ParticipantIdentity: "agent", StartedAt: 1}, nil
}

func (c replacementAgentClient) requireTermination(t *testing.T, reason rpc.JobTerminateReason) {
	t.Helper()
	select {
	case call := <-c.terminated:
		require.Equal(t, agentTermination{"job", reason}, call)
	case <-time.After(time.Second):
		t.Fatal("no TerminateJob call")
	}
}

func (c replacementAgentClient) requireNoTermination(t *testing.T) {
	t.Helper()
	select {
	case call := <-c.terminated:
		t.Fatalf("unexpected TerminateJob call: %+v", call)
	case <-time.After(20 * time.Millisecond):
	}
}

func newAgentReplacementRoom(t *testing.T) (*Room, *agentJob, replacementAgentClient) {
	t.Helper()
	room := newRoomWithParticipants(t, testRoomOpts{})
	client := replacementAgentClient{terminated: make(chan agentTermination, 4)}
	room.agentClient = client
	ad, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "dispatch"})
	require.NoError(t, err)
	job := newAgentJob(&livekit.Job{
		Id:         "job",
		DispatchId: ad.Id,
		Type:       livekit.JobType_JT_ROOM,
		State: &livekit.JobState{
			Status:              livekit.JobStatus_JS_RUNNING,
			ParticipantIdentity: "agent",
			StartedAt:           1,
		},
	})
	ad.State.Jobs = []*livekit.Job{job.Job}
	room.agentParticpants["agent"] = job
	return room, job, client
}

func agentAttemptGrants(jobID livekit.JobID, attempt int64) *auth.ClaimGrants {
	grants := &auth.ClaimGrants{
		Attributes: map[string]string{agent.JobAttemptAttributeKey: agent.FormatJobAttempt(jobID, attempt)},
	}
	grants.SetParticipantKind(livekit.ParticipantInfo_AGENT)
	return grants
}

func joinAgentReplacementParticipant(t *testing.T, room *Room, grants *auth.ClaimGrants) *typesfakes.FakeLocalParticipant {
	t.Helper()
	p := NewMockParticipant("agent", types.CurrentProtocol, false, true, room.LocalParticipantListener())
	p.IsDependentReturns(true)
	p.ClaimGrantsReturns(grants)
	require.NoError(t, room.Join(p, nil, &ParticipantOptions{}, iceServersForRoom))
	return p
}

func TestAgentReplacementKeepsDispatchUntilNewSessionLeaves(t *testing.T) {
	room, job, client := newAgentReplacementRoom(t)
	for i := 1; i < config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom; i++ {
		_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	old := joinAgentReplacementParticipant(t, room, agentAttemptGrants("job", 1))
	grants := &auth.ClaimGrants{
		Video:      &auth.VideoGrant{Agent: true},
		Attributes: map[string]string{agent.JobAttemptAttributeKey: agent.FormatJobAttempt("job", 1)},
	}

	jobID, attempt, preserved := room.RemoveParticipantForReplacement(old.Identity(), old.ID(), grants)
	require.True(t, preserved)
	require.Equal(t, livekit.JobID("job"), jobID)
	require.EqualValues(t, 1, attempt)
	require.Same(t, job, room.agentParticpants[old.Identity()])
	require.NotNil(t, job.done)
	_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "new"})
	require.Error(t, err)
	require.Contains(t, room.agentDispatches, "dispatch")
	client.requireNoTermination(t)

	replacement := joinAgentReplacementParticipant(t, room, grants)
	room.RemoveParticipant(old.Identity(), old.ID(), types.ParticipantCloseReasonClientRequestLeave)
	require.Same(t, replacement, room.GetParticipant(old.Identity()))
	require.Same(t, job, room.agentParticpants[old.Identity()])
	client.requireNoTermination(t)

	room.RemoveParticipant(replacement.Identity(), replacement.ID(), types.ParticipantCloseReasonClientRequestLeave)
	require.NotContains(t, room.agentParticpants, old.Identity())
	require.Nil(t, job.done)
	client.requireTermination(t, rpc.JobTerminateReason_AGENT_LEFT_ROOM)
	_, err = room.createAgentDispatch(&livekit.AgentDispatch{Id: "new"})
	require.NoError(t, err)
	require.NotContains(t, room.agentDispatches, "dispatch")
	require.Contains(t, room.agentDispatches, "new")
}

func TestAgentReplacementTerminatesUnmatchedOrEndedJob(t *testing.T) {
	nonAgent := agentAttemptGrants("job", 1)
	nonAgent.SetParticipantKind(livekit.ParticipantInfo_STANDARD)
	legacy := agentAttemptGrants("job", 1)
	delete(legacy.Attributes, agent.JobAttemptAttributeKey)

	for _, tc := range []struct {
		name            string
		grants          *auth.ClaimGrants
		dispatchDeleted bool
		status          livekit.JobStatus
	}{
		{name: "different job", grants: agentAttemptGrants("other-job", 1)},
		{name: "different attempt", grants: agentAttemptGrants("job", 2)},
		{name: "non-agent with matching attribute", grants: nonAgent},
		{name: "legacy agent token", grants: legacy},
		{name: "deleted dispatch", grants: agentAttemptGrants("job", 1), dispatchDeleted: true},
		{name: "ended job", grants: agentAttemptGrants("job", 1), status: livekit.JobStatus_JS_FAILED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room, job, client := newAgentReplacementRoom(t)
			if tc.dispatchDeleted {
				delete(room.agentDispatches, job.DispatchId)
			}
			if agent.JobStatusIsEnded(tc.status) {
				job.State.Status = tc.status
			}
			old := joinAgentReplacementParticipant(t, room, agentAttemptGrants("job", 1))

			_, _, preserved := room.RemoveParticipantForReplacement(old.Identity(), old.ID(), tc.grants)
			require.False(t, preserved)
			require.NotContains(t, room.agentParticpants, old.Identity())
			client.requireTermination(t, rpc.JobTerminateReason_AGENT_LEFT_ROOM)
		})
	}
}

func TestAgentDepartureKeepsNewJobForIdentity(t *testing.T) {
	for _, grants := range []*auth.ClaimGrants{agentAttemptGrants("old-job", 1), agentAttemptGrants("job", 0)} {
		t.Run(grants.Attributes[agent.JobAttemptAttributeKey], func(t *testing.T) {
			room, job, client := newAgentReplacementRoom(t)
			old := joinAgentReplacementParticipant(t, room, grants)

			room.RemoveParticipant(old.Identity(), old.ID(), types.ParticipantCloseReasonClientRequestLeave)
			require.Nil(t, room.GetParticipant(old.Identity()))
			require.Same(t, job, room.agentParticpants[old.Identity()])
			client.requireNoTermination(t)
		})
	}
}

func TestAgentReplacementPreservesNewJobForIdentity(t *testing.T) {
	room, job, client := newAgentReplacementRoom(t)
	old := joinAgentReplacementParticipant(t, room, agentAttemptGrants("old-job", 1))

	jobID, attempt, preserved := room.RemoveParticipantForReplacement(old.Identity(), old.ID(), agentAttemptGrants("job", 1))
	require.True(t, preserved)
	require.Equal(t, livekit.JobID(job.Id), jobID)
	require.Equal(t, agent.JobAttempt(job.State), attempt)
	require.Same(t, job, room.agentParticpants[old.Identity()])
	client.requireNoTermination(t)

	room.CleanupPreservedAgentJob(old.Identity(), jobID, attempt)
	require.NotContains(t, room.agentParticpants, old.Identity())
	client.requireTermination(t, rpc.JobTerminateReason_AGENT_LEFT_ROOM)
}

func TestCleanupPreservedAgentJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		grants *auth.ClaimGrants
		closed bool
		kept   bool
	}{
		{name: "no replacement"},
		{name: "same attempt", grants: agentAttemptGrants("job", 1), kept: true},
		{name: "closed same attempt", grants: agentAttemptGrants("job", 1), closed: true},
		{name: "different attempt", grants: agentAttemptGrants("job", 2)},
		{name: "different job", grants: agentAttemptGrants("other-job", 1)},
		{name: "non-agent", grants: &auth.ClaimGrants{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room, job, client := newAgentReplacementRoom(t)
			old := joinAgentReplacementParticipant(t, room, agentAttemptGrants("job", 1))
			jobID, attempt, preserved := room.RemoveParticipantForReplacement(old.Identity(), old.ID(), old.ClaimGrants())
			require.True(t, preserved)
			if tc.grants != nil {
				p := joinAgentReplacementParticipant(t, room, tc.grants)
				p.IsClosedReturns(tc.closed)
			}

			room.CleanupPreservedAgentJob(old.Identity(), jobID, attempt+1)
			require.Same(t, job, room.agentParticpants[old.Identity()])
			room.CleanupPreservedAgentJob(old.Identity(), jobID, attempt)
			room.CleanupPreservedAgentJob(old.Identity(), jobID, attempt)
			if tc.kept {
				require.Same(t, job, room.agentParticpants[old.Identity()])
			} else {
				require.NotContains(t, room.agentParticpants, old.Identity())
				client.requireTermination(t, rpc.JobTerminateReason_AGENT_LEFT_ROOM)
			}
			client.requireNoTermination(t)
		})
	}
}

func TestDeleteAgentDispatchBetweenReplacementSessions(t *testing.T) {
	room, job, client := newAgentReplacementRoom(t)
	old := joinAgentReplacementParticipant(t, room, agentAttemptGrants("job", 1))
	jobID, attempt, preserved := room.RemoveParticipantForReplacement(old.Identity(), old.ID(), old.ClaimGrants())
	require.True(t, preserved)

	_, err := room.DeleteAgentDispatch(job.DispatchId)
	require.NoError(t, err)
	client.requireTermination(t, rpc.JobTerminateReason_TERMINATION_REQUESTED)
	require.Eventually(t, func() bool {
		room.lock.RLock()
		defer room.lock.RUnlock()
		return room.agentParticpants[old.Identity()] == nil && agent.JobStatusIsEnded(job.State.GetStatus())
	}, time.Second, time.Millisecond)
	room.CleanupPreservedAgentJob(old.Identity(), jobID, attempt)
	client.requireNoTermination(t)
}

func TestDeleteAgentDispatchKeepsReplacementParticipant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		jobID    livekit.JobID
		attempt  int64
		trackJob bool
	}{
		{name: "identity assigned to new job", jobID: "new-job", attempt: 1, trackJob: true},
		{name: "untracked new attempt", jobID: "job", attempt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room, oldJob, client := newAgentReplacementRoom(t)
			p := joinAgentReplacementParticipant(t, room, agentAttemptGrants(tc.jobID, tc.attempt))
			var newJob *agentJob
			if tc.trackJob {
				newJob = newAgentJob(&livekit.Job{
					Id: string(tc.jobID),
					State: &livekit.JobState{
						Status:              livekit.JobStatus_JS_RUNNING,
						ParticipantIdentity: string(p.Identity()),
						StartedAt:           tc.attempt,
					},
				})
				room.agentParticpants[p.Identity()] = newJob
			} else {
				delete(room.agentParticpants, p.Identity())
			}

			_, err := room.DeleteAgentDispatch(oldJob.DispatchId)
			require.NoError(t, err)
			client.requireTermination(t, rpc.JobTerminateReason_TERMINATION_REQUESTED)
			require.Eventually(t, func() bool {
				room.lock.RLock()
				defer room.lock.RUnlock()
				return oldJob.State.GetStatus() == livekit.JobStatus_JS_SUCCESS
			}, time.Second, time.Millisecond)
			require.Same(t, p, room.GetParticipant(p.Identity()))
			require.Zero(t, p.CloseCallCount())
			if tc.trackJob {
				require.Same(t, newJob, room.agentParticpants[p.Identity()])
			} else {
				require.NotContains(t, room.agentParticpants, p.Identity())
			}
			client.requireNoTermination(t)
		})
	}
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

// Copyright 2026 LiveKit, Inc.

package agent_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/agent/endpoint/wire"
	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
)

type nopSignalConn struct{}

func (nopSignalConn) WriteServerMessage(*livekit.ServerMessage) (int, error)  { return 0, nil }
func (nopSignalConn) ReadWorkerMessage() (*livekit.WorkerMessage, int, error) { return nil, 0, nil }
func (nopSignalConn) SetReadDeadline(time.Time) error                         { return nil }
func (nopSignalConn) Close() error                                            { return nil }
func (nopSignalConn) CloseWithReason(string) error                            { return nil }

// the name is percent-encoded into a URL path segment.
func TestHandleRegisterEndpointAgentNames(t *testing.T) {
	cases := []struct {
		name      string
		agentName string
		ok        bool
	}{
		{"plain", "test-agent", true},
		{"underscore", "my_agent", true},
		{"spaces", "LODHA Vayam Agent", true},
		{"colon and star", "prod:*", true},
		{"at sign", "charlie@v1.42.0", true},
		{"slash", "models/gemma/v2", true},
		{"brackets", "Nathan [Elara Agent]", true},
		{"non ascii", "Sehhaty الصحة", true},
		{"past the old 64 byte cap", strings.Repeat("n", 77), true},

		{"empty", "", false},
		{"unnamed sentinel", "_", false},
		{"dot", ".", false},
		{"dot dot", "..", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := agent.NewWorkerRegisterer(nopSignalConn{}, &livekit.ServerInfo{}, agent.WorkerRegistration{},
				agent.EndpointRegisterHandler)

			err := h.HandleRegister(&livekit.RegisterWorkerRequest{
				Type:             livekit.JobType_JT_ROOM,
				AgentName:        c.agentName,
				Endpoints:        []*livekit.AgentHttp_AgentEndpoint{{Path: "/hook", Methods: []string{"GET"}}},
				InstanceId:       "AEI_test",
				EndpointProtocol: wire.CurrentProtocol,
			})
			if c.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// the reserved names constrain only workers that declare endpoints.
func TestHandleRegisterWithoutEndpointsIgnoresReservedNames(t *testing.T) {
	for _, name := range []string{"", "_", ".", ".."} {
		h := agent.NewWorkerRegisterer(nopSignalConn{}, &livekit.ServerInfo{}, agent.WorkerRegistration{}, agent.EndpointRegisterHandler)
		require.NoError(t, h.HandleRegister(&livekit.RegisterWorkerRequest{
			Type:      livekit.JobType_JT_ROOM,
			AgentName: name,
		}), name)
	}
}

func TestAttachJob(t *testing.T) {
	w := agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", nopSignalConn{}, logger.GetLogger())
	// the job as another worker was assigned it
	job := &livekit.Job{
		Id:    "AJ_attached",
		State: &livekit.JobState{Status: livekit.JobStatus_JS_RUNNING, StartedAt: 1, UpdatedAt: 1, WorkerId: "AW_previous"},
	}
	attached := w.AttachJob(job)
	require.Equal(t, int64(1), attached.StartedAt, "the job keeps its run")
	require.Equal(t, w.ID, attached.WorkerId)
	require.Greater(t, attached.UpdatedAt, int64(1))

	state, err := w.GetJobState("AJ_attached")
	require.NoError(t, err)
	require.Equal(t, attached, state)

	state, err = w.UpdateJobStatus(&livekit.UpdateJobStatus{JobId: job.Id, Status: livekit.JobStatus_JS_SUCCESS})
	require.NoError(t, err)
	require.Equal(t, livekit.JobStatus_JS_SUCCESS, state.Status)
	require.Equal(t, int64(1), state.StartedAt)
	require.Zero(t, w.RunningJobCount())
}

func TestAttachJobWithoutState(t *testing.T) {
	w := agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", nopSignalConn{}, logger.GetLogger())
	attached := w.AttachJob(&livekit.Job{Id: "AJ_stateless"})
	require.Equal(t, livekit.JobStatus_JS_RUNNING, attached.Status)
	require.NotZero(t, attached.StartedAt)
	require.Equal(t, w.ID, attached.WorkerId)

	state, err := w.TerminateJob("AJ_stateless", rpc.JobTerminateReason_TERMINATION_REQUESTED)
	require.NoError(t, err)
	require.Equal(t, livekit.JobStatus_JS_SUCCESS, state.Status)
	require.Equal(t, attached.StartedAt, state.StartedAt, "a termination is not the job's start")
	require.Zero(t, w.RunningJobCount())
}

func TestParseJobAttempt(t *testing.T) {
	jobID, attempt, ok := agent.ParseJobAttempt(agent.FormatJobAttempt("AJ_abc", 1761700000000000000))
	require.True(t, ok)
	require.EqualValues(t, "AJ_abc", jobID)
	require.EqualValues(t, 1761700000000000000, attempt)

	for _, s := range []string{"", "AJ_abc", ":123", "AJ_abc:", "AJ_abc:x"} {
		_, _, ok := agent.ParseJobAttempt(s)
		require.False(t, ok, s)
	}
}

func TestWorkerRegistrationStringBounds(t *testing.T) {
	worker := &agent.WorkerRegisterer{}
	for _, req := range []*livekit.RegisterWorkerRequest{{AgentName: strings.Repeat("a", limits.MaxIdentifierLength+1)}, {Version: strings.Repeat("v", limits.MaxIdentifierLength+1)}} {
		require.Error(t, worker.HandleRegister(req))
		require.False(t, worker.Registered())
	}
}

func TestSimulationsHaveBoundedConcurrency(t *testing.T) {
	c := &countingSignalConn{}
	w := agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", c, logger.GetLogger())
	defer w.Close()
	req := &livekit.SimulateJobRequest{Room: &livekit.Room{Name: "room"}}
	require.NoError(t, w.HandleSimulateJob(req))
	require.NoError(t, w.HandleSimulateJob(req), "an overlapping simulation must not disconnect the worker")
	require.Eventually(t, func() bool { return c.writes.Load() == 1 }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return c.writes.Load() > 1 }, 50*time.Millisecond, time.Millisecond)
}

type countingSignalConn struct {
	nopSignalConn
	writes atomic.Int32
}

func (c *countingSignalConn) WriteServerMessage(*livekit.ServerMessage) (int, error) {
	c.writes.Add(1)
	return 0, nil
}

func TestJobWithoutRoomIsRejectedBeforeSignalling(t *testing.T) {
	w := agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", nopSignalConn{}, logger.GetLogger())
	defer w.Close()
	for _, job := range []*livekit.Job{nil, {}} {
		_, err := w.AssignJob(context.Background(), job, nil, nil)
		require.ErrorIs(t, err, agent.ErrInvalidJob)
	}
	for _, req := range []*livekit.SimulateJobRequest{nil, {}} {
		require.ErrorIs(t, w.HandleSimulateJob(req), agent.ErrInvalidJob)
	}
}

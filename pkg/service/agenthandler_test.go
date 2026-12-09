package service

import (
	"testing"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/stretchr/testify/require"
)

func TestWorkerCannotDeregisterAnotherWorkersJob(t *testing.T) {
	other := agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", nil, logger.GetLogger())
	owner := agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", nil, logger.GetLogger())
	handler := &AgentHandler{jobToWorker: map[livekit.JobID]*agent.Worker{"job": owner}}
	worker := &agentHandlerWorker{h: handler, Worker: other}
	require.NoError(t, worker.HandleUpdateJob(&livekit.UpdateJobStatus{JobId: "job", Status: livekit.JobStatus_JS_SUCCESS}))
	require.Same(t, owner, handler.jobToWorker["job"])
}

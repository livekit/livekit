// Copyright 2024 LiveKit, Inc.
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

package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.uber.org/atomic"
	"google.golang.org/protobuf/types/known/emptypb"

	serverutils "github.com/livekit/livekit-server/pkg/utils"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"
)

const (
	EnabledCacheTTL         = 1 * time.Minute
	RoomAgentTopic          = "room"
	PublisherAgentTopic     = "publisher"
	ParticipantAgentTopic   = "participant"
	DefaultHandlerNamespace = ""

	CheckEnabledTimeout = 5 * time.Second
)

var jobTypeTopics = map[livekit.JobType]string{
	livekit.JobType_JT_ROOM:        RoomAgentTopic,
	livekit.JobType_JT_PUBLISHER:   PublisherAgentTopic,
	livekit.JobType_JT_PARTICIPANT: ParticipantAgentTopic,
}

type Client interface {
	// LaunchJob starts a room or participant job on an agent.
	// it will launch a job once for each worker in each namespace
	LaunchJob(ctx context.Context, desc *JobRequest) *serverutils.IncrementalDispatcher[*livekit.Job]
	TerminateJob(ctx context.Context, jobID string, reason rpc.JobTerminateReason) (*livekit.JobState, error)
	Stop() error
}

type JobRequest struct {
	DispatchId string
	JobType    livekit.JobType
	Room       *livekit.Room
	// only set for participant jobs
	Participant          *livekit.ParticipantInfo
	Metadata             string
	AgentName            string
	Deployment           string
	Attributes           map[string]string
	ThreadId             string
	ThreadSessionChannel livekit.ThreadSessionChannel
	// OnWait, if set, returns a function that is told how a new job proceeds. That
	// function gets JobWaiting at most once, and one of the other states at the end.
	OnWait func() func(JobWaitState)
	// NoWorkers, if set, is true while the job of a named agent is requested again
	// because no server has workers for it. The job has not been JobWaiting then.
	NoWorkers *atomic.Bool
}

// JobWaitState tells if a job waits for a worker.
type JobWaitState int

const (
	// JobWaiting means that a server has the job, but no worker took it so far.
	JobWaiting JobWaitState = iota
	// JobAssigned means that a worker runs the job.
	JobAssigned
	// JobFailed means that no worker runs the job, and that none will.
	JobFailed
	// JobCancelled means that the job is not needed anymore.
	JobCancelled
)

// jobWaitingAfter is how long a request is open before its job counts as waiting.
// If no server had the job, the request would have failed by then.
const jobWaitingAfter = 2 * psrpc.DefaultAffinityTimeout

type agentClient struct {
	client rpc.AgentInternalClient
	config Config

	mu sync.RWMutex

	// cache response to avoid constantly checking with controllers
	// cache is invalidated with AgentRegistered updates
	roomNamespaces        *serverutils.IncrementalDispatcher[string] // deprecated
	publisherNamespaces   *serverutils.IncrementalDispatcher[string] // deprecated
	participantNamespaces *serverutils.IncrementalDispatcher[string] // deprecated
	roomAgentNames        *serverutils.IncrementalDispatcher[string]
	publisherAgentNames   *serverutils.IncrementalDispatcher[string]
	participantAgentNames *serverutils.IncrementalDispatcher[string]

	enabledExpiresAt time.Time

	invalidateSub psrpc.Subscription[*emptypb.Empty]
	subDone       chan struct{}
}

func NewAgentClient(bus psrpc.MessageBus, config Config) (Client, error) {
	client, err := rpc.NewAgentInternalClient(bus)
	if err != nil {
		return nil, err
	}

	c := &agentClient{
		client:  client,
		config:  config,
		subDone: make(chan struct{}),
	}

	sub, err := c.client.SubscribeWorkerRegistered(context.Background(), DefaultHandlerNamespace)
	if err != nil {
		return nil, err
	}

	c.invalidateSub = sub

	go func() {
		for range sub.Channel() {
			c.mu.Lock()
			c.roomNamespaces = nil
			c.publisherNamespaces = nil
			c.participantNamespaces = nil
			c.roomAgentNames = nil
			c.publisherAgentNames = nil
			c.participantAgentNames = nil
			c.mu.Unlock()
		}

		c.subDone <- struct{}{}
	}()

	return c, nil
}

// maxJobAttemptTimeout caps each individual RPC attempt so that the overall
// job queue budget is not consumed by a single server-side wait. This leaves
// time for the client to retry against other nodes after cross-node capacity
// changes or scale-from-zero recoveries.
//
// It also keeps the wait on a server above maxJobRetryBackoff, so that a job that
// waited is requested again without a pause.
const maxJobAttemptTimeout = 30 * time.Second

const (
	minJobRetryBackoff = 2 * time.Second
	maxJobRetryBackoff = 15 * time.Second
)

func (c *agentClient) LaunchJob(ctx context.Context, desc *JobRequest) *serverutils.IncrementalDispatcher[*livekit.Job] {
	var wg sync.WaitGroup
	ret := serverutils.NewIncrementalDispatcher[*livekit.Job]()
	defer func() {
		go func() {
			wg.Wait()
			ret.Done()
		}()
	}()

	jobTypeTopic, ok := jobTypeTopics[desc.JobType]
	if !ok {
		return ret
	}

	var deadline time.Time // zero if jobs do not wait
	switch timeout := c.config.JobQueueTimeout; {
	case timeout == 0:
		deadline = time.Now().Add(DefaultJobQueueTimeout)
	case timeout > 0:
		deadline = time.Now().Add(timeout)
	}

	if desc.AgentName != "" {
		// Named agent: dispatch directly to the agent topic without running
		// CheckEnabled. Unavailable (no worker subscribed yet) is retriable,
		// which covers scale-from-zero — the retry loop acts as the wait.
		// Workers using named agents are expected to register with an empty
		// namespace (the modern pattern); the namespace fields in agentClient
		// are marked deprecated accordingly.
		topic := GetAgentTopic(desc.AgentName, "", desc.Deployment)
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.dispatchJob(ctx, desc, topic, jobTypeTopic, "", deadline, ret)
		}()
		return ret
	}

	// Unnamed agent (backward compat): discover registered namespaces via
	// CheckEnabled, then fan out one job per namespace.
	dispatcher := c.getDispatcher("", desc.JobType)
	if dispatcher == nil {
		return ret
	}
	dispatcher.ForEach(func(curNs string) {
		topic := GetAgentTopic("", curNs, desc.Deployment)
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.dispatchJob(ctx, desc, topic, jobTypeTopic, curNs, deadline, ret)
		}()
	})

	return ret
}

// dispatchJob requests a worker for one job, and asks again on retriable errors
// until the deadline. It asks only once if deadline is zero. The job is cancelled
// when ctx ends.
func (c *agentClient) dispatchJob(ctx context.Context, desc *JobRequest, topic, jobTypeTopic, namespace string, deadline time.Time, ret *serverutils.IncrementalDispatcher[*livekit.Job]) {
	job := &livekit.Job{
		Id:                   utils.NewGuid(utils.AgentJobPrefix),
		DispatchId:           desc.DispatchId,
		Type:                 desc.JobType,
		Room:                 desc.Room,
		Participant:          desc.Participant,
		Namespace:            namespace,
		AgentName:            desc.AgentName,
		Metadata:             desc.Metadata,
		EnableRecording:      c.config.EnableUserDataRecording,
		EnableRedaction:      c.config.EnableUserDataRedaction,
		Deployment:           desc.Deployment,
		Attributes:           desc.Attributes,
		ThreadId:             desc.ThreadId,
		ThreadSessionChannel: desc.ThreadSessionChannel,
		// keeps the job's place among the waiting jobs when it is requested again
		CreatedAt: time.Now().UnixNano(),
	}

	setNoWorkers := func(v bool) {
		if desc.NoWorkers != nil {
			desc.NoWorkers.Store(v)
		}
	}
	report := func(JobWaitState) {}
	if desc.OnWait != nil {
		report = desc.OnWait()
	}
	result := JobFailed
	defer func() { report(result) }()
	waiting := false
	setWaiting := func() {
		if !waiting {
			waiting = true
			setNoWorkers(false)
			report(JobWaiting)
		}
	}

	backoff := minJobRetryBackoff
	for {
		start := time.Now()
		state, err := c.requestJob(ctx, topic, jobTypeTopic, job, deadline, setWaiting)
		code, _ := psrpc.GetErrorCode(err)
		noWorkers := code == psrpc.Unavailable && !waiting
		setNoWorkers(noWorkers && desc.AgentName != "")
		if err == nil {
			if state.GetStatus() == livekit.JobStatus_JS_RUNNING {
				result = JobAssigned
			}
			job.State = state
			ret.Add(job)
			return
		}
		if ctx.Err() != nil {
			result = JobCancelled
			logger.Infow("job request cancelled", "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		}
		// An agent without a name is only asked if there are workers in its namespace, but
		// they may be for another agent or type of job. A named agent may just be starting.
		if deadline.IsZero() || !isRetriableJobError(err) || noWorkers && desc.AgentName == "" {
			logger.Infow("failed to send job request", "error", err, "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		}

		left := time.Until(deadline)
		wait := backoff - time.Since(start)
		if wait >= left {
			wait = left / 2 // leave time for another request
		}
		if wait > 0 {
			backoff = min(backoff*2, maxJobRetryBackoff)
		} else {
			// A job that already waited on a server goes back at once, to its old place.
			wait = 0
			backoff = minJobRetryBackoff
		}
		if left <= psrpc.DefaultAffinityShortCircuit { // no time to select a server
			logger.Infow("job request timed out after retries", "error", err, "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		}
		logger.Infow("job request failed, retrying", "error", err, "jobID", job.Id, "agentName", desc.AgentName, "wait", wait)

		select {
		case <-ctx.Done():
			result = JobCancelled
			return
		case <-time.After(wait):
		}
	}
}

// requestJob sends one job request. If ctx ends first, it returns at once and
// makes sure that the job does not keep a worker. It calls onWaiting if the job
// has to wait for a worker.
func (c *agentClient) requestJob(ctx context.Context, topic, jobTypeTopic string, job *livekit.Job, deadline time.Time, onWaiting func()) (*livekit.JobState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := maxJobAttemptTimeout
	if !deadline.IsZero() {
		// The server stops waiting before the request expires, so that an offer has
		// its full time, see AgentHandler.JobRequest. Selecting a server takes some time too.
		timeout = min(timeout, time.Until(deadline)+AssignJobTimeout+2*time.Second)
	}

	type result struct {
		resp *rpc.JobRequestResponse
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		resp, err := c.client.JobRequest(context.Background(), topic, jobTypeTopic, job, psrpc.WithRequestTimeout(timeout))
		ch <- result{resp, err}
	}()

	var waiting <-chan time.Time
	if !deadline.IsZero() { // else jobs do not wait, a worker just takes long to answer
		waiting = time.After(jobWaitingAfter)
	}

	for {
		select {
		case r := <-ch:
			return r.resp.GetState(), r.err
		case <-waiting:
			onWaiting()
			continue
		case <-ctx.Done():
		}
		go func() {
			// fails while no server handles the request yet
			for {
				_, err := c.TerminateJob(context.Background(), job.Id, rpc.JobTerminateReason_TERMINATION_REQUESTED)
				if err == nil {
					return
				}
				select {
				case r := <-ch:
					if r.err == nil {
						// the job got a worker in the meantime
						_, _ = c.TerminateJob(context.Background(), job.Id, rpc.JobTerminateReason_TERMINATION_REQUESTED)
					}
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}()
		return nil, ctx.Err()
	}
}

func (c *agentClient) TerminateJob(ctx context.Context, jobID string, reason rpc.JobTerminateReason) (*livekit.JobState, error) {
	resp, err := c.client.JobTerminate(context.Background(), jobID, &rpc.JobTerminateRequest{
		JobId:  jobID,
		Reason: reason,
	})
	if err != nil {
		logger.Debugw("failed to terminate job", "error", err, "jobID", jobID)
		return nil, err
	}

	return resp.State, nil
}

func (c *agentClient) getDispatcher(agName string, jobType livekit.JobType) *serverutils.IncrementalDispatcher[string] {
	c.mu.Lock()

	if time.Since(c.enabledExpiresAt) > EnabledCacheTTL || c.roomNamespaces == nil ||
		c.publisherNamespaces == nil || c.participantNamespaces == nil || c.roomAgentNames == nil || c.publisherAgentNames == nil || c.participantAgentNames == nil {
		c.enabledExpiresAt = time.Now()
		c.roomNamespaces = serverutils.NewIncrementalDispatcher[string]()
		c.publisherNamespaces = serverutils.NewIncrementalDispatcher[string]()
		c.participantNamespaces = serverutils.NewIncrementalDispatcher[string]()
		c.roomAgentNames = serverutils.NewIncrementalDispatcher[string]()
		c.publisherAgentNames = serverutils.NewIncrementalDispatcher[string]()
		c.participantAgentNames = serverutils.NewIncrementalDispatcher[string]()

		go c.checkEnabled(c.roomNamespaces, c.publisherNamespaces, c.participantNamespaces, c.roomAgentNames, c.publisherAgentNames, c.participantAgentNames)
	}

	var target *serverutils.IncrementalDispatcher[string]
	var agentNames *serverutils.IncrementalDispatcher[string]
	switch jobType {
	case livekit.JobType_JT_ROOM:
		target = c.roomNamespaces
		agentNames = c.roomAgentNames
	case livekit.JobType_JT_PUBLISHER:
		target = c.publisherNamespaces
		agentNames = c.publisherAgentNames
	case livekit.JobType_JT_PARTICIPANT:
		target = c.participantNamespaces
		agentNames = c.participantAgentNames
	}
	c.mu.Unlock()

	if agName == "" {
		// if no agent name is given, we would need to dispatch backwards compatible mode
		// which means dispatching to each of the namespaces
		return target
	}

	done := make(chan *serverutils.IncrementalDispatcher[string], 1)
	go func() {
		agentNames.ForEach(func(ag string) {
			if ag == agName {
				select {
				case done <- target:
				default:
				}
			}
		})
		select {
		case done <- nil:
		default:
		}
	}()

	return <-done
}

func (c *agentClient) checkEnabled(roomNamespaces, publisherNamespaces, participantNamespaces, roomAgentNames, publisherAgentNames, participantAgentNames *serverutils.IncrementalDispatcher[string]) {
	defer roomNamespaces.Done()
	defer publisherNamespaces.Done()
	defer participantNamespaces.Done()
	defer roomAgentNames.Done()
	defer publisherAgentNames.Done()
	defer participantAgentNames.Done()

	resChan, err := c.client.CheckEnabled(context.Background(), &rpc.CheckEnabledRequest{}, psrpc.WithRequestTimeout(CheckEnabledTimeout))
	if err != nil {
		logger.Errorw("failed to check enabled", err)
		return
	}

	roomNSMap := make(map[string]bool)
	publisherNSMap := make(map[string]bool)
	participantNSMap := make(map[string]bool)
	roomAgMap := make(map[string]bool)
	publisherAgMap := make(map[string]bool)
	participantAgMap := make(map[string]bool)

	for r := range resChan {
		if r.Result.GetRoomEnabled() {
			for _, ns := range r.Result.GetNamespaces() {
				if _, ok := roomNSMap[ns]; !ok {
					roomNamespaces.Add(ns)
					roomNSMap[ns] = true
				}
			}
			for _, ag := range r.Result.GetAgentNames() {
				if _, ok := roomAgMap[ag]; !ok {
					roomAgentNames.Add(ag)
					roomAgMap[ag] = true
				}
			}
		}
		if r.Result.GetPublisherEnabled() {
			for _, ns := range r.Result.GetNamespaces() {
				if _, ok := publisherNSMap[ns]; !ok {
					publisherNamespaces.Add(ns)
					publisherNSMap[ns] = true
				}
			}
			for _, ag := range r.Result.GetAgentNames() {
				if _, ok := publisherAgMap[ag]; !ok {
					publisherAgentNames.Add(ag)
					publisherAgMap[ag] = true
				}
			}
		}
		if r.Result.GetParticipantEnabled() {
			for _, ns := range r.Result.GetNamespaces() {
				if _, ok := participantNSMap[ns]; !ok {
					participantNamespaces.Add(ns)
					participantNSMap[ns] = true
				}
			}
			for _, ag := range r.Result.GetAgentNames() {
				if _, ok := participantAgMap[ag]; !ok {
					participantAgentNames.Add(ag)
					participantAgMap[ag] = true
				}
			}
		}
	}
}

func (c *agentClient) Stop() error {
	_ = c.invalidateSub.Close()
	<-c.subDone
	c.client.Close()
	return nil
}

// isRetriableJobError returns true for psrpc error codes that allow to request
// the same job again with a fresh affinity bid.
func isRetriableJobError(err error) bool {
	code, _ := psrpc.GetErrorCode(err)
	switch code {
	case psrpc.ResourceExhausted, // all workers at capacity (server-side timeout)
		psrpc.Unavailable, // no server subscribed to topic, or transport error
		// The server went away or lost its last worker, or the response was lost. If a
		// worker has the job, its server answers the next request with that. An older
		// server does not, and may give the job to a second worker. So does any server
		// if the job has ended by then.
		psrpc.DeadlineExceeded:
		return true
	default:
		return false
	}
}

func GetAgentTopic(agentName, namespace, deployment string) string {
	var topic string
	if agentName == "" {
		// Backward compatibility
		topic = namespace
	} else if namespace == "" {
		// Forward compatibility once the namespace field is removed from the worker SDK
		topic = agentName
	} else {
		topic = fmt.Sprintf("%s_%s", agentName, namespace)
	}
	if deployment != "" {
		topic += "_" + deployment
	}
	return topic
}

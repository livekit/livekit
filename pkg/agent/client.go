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
}

type agentClient struct {
	client rpc.AgentInternalClient
	config Config

	mu sync.RWMutex

	// cache response to avoid constantly checking with controllers
	// cache is invalidated with AgentRegistered updates
	roomNamespaces        *serverutils.IncrementalDispatcher[string] // deprecated
	publisherNamespaces   *serverutils.IncrementalDispatcher[string] // deprecated
	participantNamespaces *serverutils.IncrementalDispatcher[string] // deprecated

	// agentNames holds the named agents with workers, by job type, from the last
	// CheckEnabled that completed. namesCurrent is false from a worker
	// registration until the next discovery completes.
	agentNames    map[livekit.JobType]map[string]bool
	namesCurrent  bool
	discoveryGen  uint64
	discoveryDone chan struct{}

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
			c.namesCurrent = false
			c.discoveryGen++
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

	// a negative timeout turns waiting off: each job gets a single attempt
	timeout := c.config.JobQueueTimeout
	if timeout == 0 {
		timeout = DefaultJobQueueTimeout
	}
	deadline := time.Now().Add(timeout)

	if desc.AgentName != "" {
		// Named agent: send to its topic without waiting for CheckEnabled, which
		// takes its full timeout and finds nothing before the first worker
		// connects. Unavailable (no worker yet) is retried, which covers scale
		// from zero. Workers of a named agent that register with a namespace are
		// not reached; namespaces are deprecated.
		topic := GetAgentTopic(desc.AgentName, "", desc.Deployment)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.lacksJobType(ctx, desc.AgentName, desc.JobType) {
				logger.Debugw("not dispatching agent job, the agent has no workers for this job type",
					"agentName", desc.AgentName, "jobType", desc.JobType)
				return
			}
			c.dispatchJob(ctx, desc, topic, jobTypeTopic, "", deadline, ret)
		}()
		return ret
	}

	// Unnamed agent (backward compat): discover registered namespaces via
	// CheckEnabled, then fan out one job per namespace.
	dispatcher := c.getDispatcher(desc.JobType)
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

// dispatchJob requests a worker for the job and retries on errors that prove
// no worker took it, until the deadline. It stops when ctx ends; a job that a
// worker accepts after that is terminated.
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
	}

	backoff := minJobRetryBackoff
	for {
		start := time.Now()
		resp, err := c.requestJob(ctx, topic, jobTypeTopic, job, deadline)
		if err == nil && ctx.Err() != nil {
			// the result and the cancellation arrived together
			c.terminateCancelledJob(job, resp)
			return
		}
		if err == nil {
			job.State = resp.State
			ret.Add(job)
			return
		}
		if ctx.Err() != nil {
			logger.Infow("job request cancelled", "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		}
		if !isRetriableJobError(err) {
			logger.Infow("failed to send job request", "error", err, "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		}

		// A request that already waited on a server goes back at once.
		wait := backoff - time.Since(start)
		if wait > 0 {
			backoff = min(backoff*2, maxJobRetryBackoff)
		} else {
			wait = 0
			backoff = minJobRetryBackoff
		}
		if wait >= time.Until(deadline) {
			logger.Infow("job request gave up, job queue deadline reached", "error", err, "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		}
		logger.Debugw("job request failed, retrying", "error", err, "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName, "wait", wait)

		select {
		case <-ctx.Done():
			logger.Infow("job request cancelled", "jobID", job.Id, "jobType", desc.JobType, "agentName", desc.AgentName)
			return
		case <-time.After(wait):
		}
	}
}

// requestJob sends one JobRequest. The request lives long enough for the
// server to wait until the deadline, make a last offer and answer, but no
// longer than maxJobAttemptTimeout. If ctx ends first it returns at once, and
// terminates the job if a worker accepts it afterwards.
func (c *agentClient) requestJob(ctx context.Context, topic, jobTypeTopic string, job *livekit.Job, deadline time.Time) (*rpc.JobRequestResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Past the deadline, as with a negative job queue timeout, the request is
	// too short for the server to wait, so each worker gets a single offer.
	remaining := max(time.Until(deadline), 0)
	timeout := min(remaining+AssignJobTimeout+2*time.Second, maxJobAttemptTimeout)

	type result struct {
		resp *rpc.JobRequestResponse
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		resp, err := c.client.JobRequest(context.Background(), topic, jobTypeTopic, job, psrpc.WithRequestTimeout(timeout))
		ch <- result{resp, err}
	}()

	select {
	case r := <-ch:
		return r.resp, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.err == nil {
				c.terminateCancelledJob(job, r.resp)
			}
		}()
		return nil, ctx.Err()
	}
}

// terminateCancelledJob ends a job that a worker accepted after its launch was
// cancelled, so that no agent joins a room or serves a participant that is gone.
func (c *agentClient) terminateCancelledJob(job *livekit.Job, resp *rpc.JobRequestResponse) {
	if resp.GetState().GetStatus() != livekit.JobStatus_JS_RUNNING {
		return
	}
	if _, err := c.TerminateJob(context.Background(), job.Id, rpc.JobTerminateReason_TERMINATION_REQUESTED); err != nil {
		logger.Warnw("failed to terminate job assigned after its launch was cancelled", err, "jobID", job.Id, "agentName", job.AgentName)
		return
	}
	logger.Infow("terminated job assigned after its launch was cancelled", "jobID", job.Id, "agentName", job.AgentName)
}

func (c *agentClient) TerminateJob(ctx context.Context, jobID string, reason rpc.JobTerminateReason) (*livekit.JobState, error) {
	resp, err := c.client.JobTerminate(context.Background(), jobID, &rpc.JobTerminateRequest{
		JobId:  jobID,
		Reason: reason,
	})
	if err != nil {
		logger.Infow("failed to terminate job", "error", err, "jobID", jobID)
		return nil, err
	}

	return resp.State, nil
}

// getDispatcher returns the namespaces that have workers for unnamed agents
// of jobType, from a cached CheckEnabled.
func (c *agentClient) getDispatcher(jobType livekit.JobType) *serverutils.IncrementalDispatcher[string] {
	c.mu.Lock()
	defer c.mu.Unlock()

	if time.Since(c.enabledExpiresAt) > EnabledCacheTTL || c.roomNamespaces == nil ||
		c.publisherNamespaces == nil || c.participantNamespaces == nil {
		c.enabledExpiresAt = time.Now()
		c.roomNamespaces = serverutils.NewIncrementalDispatcher[string]()
		c.publisherNamespaces = serverutils.NewIncrementalDispatcher[string]()
		c.participantNamespaces = serverutils.NewIncrementalDispatcher[string]()
		c.discoveryGen++
		c.discoveryDone = make(chan struct{})

		go c.checkEnabled(c.discoveryGen, c.discoveryDone, c.roomNamespaces, c.publisherNamespaces, c.participantNamespaces)
	}

	switch jobType {
	case livekit.JobType_JT_ROOM:
		return c.roomNamespaces
	case livekit.JobType_JT_PUBLISHER:
		return c.publisherNamespaces
	case livekit.JobType_JT_PARTICIPANT:
		return c.participantNamespaces
	}
	return nil
}

// lacksJobType reports whether discovery found workers of agentName, but none
// for jobType. An agent it did not find may have no workers yet, so it does not
// count. When a worker registered since the last discovery, it waits for the
// next one before skipping a job, since that worker may take it. As before,
// discovery reports job types per node and cannot tell a type the agent never
// takes from one whose workers all left.
func (c *agentClient) lacksJobType(ctx context.Context, agentName string, jobType livekit.JobType) bool {
	c.getDispatcher(jobType) // starts a discovery when the cache is stale

	c.mu.RLock()
	lacks, current, done := c.lacksJobTypeLocked(agentName, jobType), c.namesCurrent, c.discoveryDone
	c.mu.RUnlock()
	if !lacks || current {
		return lacks
	}

	select {
	case <-done:
	case <-ctx.Done():
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	// still stale if another worker registered meanwhile, so send the job
	return c.namesCurrent && c.lacksJobTypeLocked(agentName, jobType)
}

func (c *agentClient) lacksJobTypeLocked(agentName string, jobType livekit.JobType) bool {
	if c.agentNames == nil || c.agentNames[jobType][agentName] {
		return false
	}
	for _, names := range c.agentNames {
		if names[agentName] {
			return true
		}
	}
	return false
}

func (c *agentClient) checkEnabled(gen uint64, done chan struct{}, roomNamespaces, publisherNamespaces, participantNamespaces *serverutils.IncrementalDispatcher[string]) {
	defer close(done)
	defer roomNamespaces.Done()
	defer publisherNamespaces.Done()
	defer participantNamespaces.Done()

	resChan, err := c.client.CheckEnabled(context.Background(), &rpc.CheckEnabledRequest{}, psrpc.WithRequestTimeout(CheckEnabledTimeout))
	if err != nil {
		logger.Errorw("failed to check enabled", err)
		return
	}

	roomNSMap := make(map[string]bool)
	publisherNSMap := make(map[string]bool)
	participantNSMap := make(map[string]bool)
	add := func(d *serverutils.IncrementalDispatcher[string], seen map[string]bool, namespaces []string) {
		for _, ns := range namespaces {
			if !seen[ns] {
				seen[ns] = true
				d.Add(ns)
			}
		}
	}

	agentNames := map[livekit.JobType]map[string]bool{
		livekit.JobType_JT_ROOM:        {},
		livekit.JobType_JT_PUBLISHER:   {},
		livekit.JobType_JT_PARTICIPANT: {},
	}
	addNames := func(jobType livekit.JobType, names []string) {
		for _, name := range names {
			agentNames[jobType][name] = true
		}
	}

	for r := range resChan {
		if r.Result.GetRoomEnabled() {
			add(roomNamespaces, roomNSMap, r.Result.GetNamespaces())
			addNames(livekit.JobType_JT_ROOM, r.Result.GetAgentNames())
		}
		if r.Result.GetPublisherEnabled() {
			add(publisherNamespaces, publisherNSMap, r.Result.GetNamespaces())
			addNames(livekit.JobType_JT_PUBLISHER, r.Result.GetAgentNames())
		}
		if r.Result.GetParticipantEnabled() {
			add(participantNamespaces, participantNSMap, r.Result.GetNamespaces())
			addNames(livekit.JobType_JT_PARTICIPANT, r.Result.GetAgentNames())
		}
	}

	// keep it only if no worker registered and no newer discovery started since
	c.mu.Lock()
	if c.discoveryGen == gen {
		c.agentNames = agentNames
		c.namesCurrent = true
	}
	c.mu.Unlock()
}

func (c *agentClient) Stop() error {
	_ = c.invalidateSub.Close()
	<-c.subDone
	return nil
}

// isRetriableJobError reports whether err proves that no worker took the job.
// DeadlineExceeded does not: the response may be lost after an assignment.
func isRetriableJobError(err error) bool {
	code, _ := psrpc.GetErrorCode(err)
	switch code {
	case psrpc.ResourceExhausted, // no worker took the job before the server answered
		psrpc.Unavailable: // no server bid for the request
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

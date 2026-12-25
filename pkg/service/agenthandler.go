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

package service

import (
	"context"
	"errors"
	"math/rand"
	"slices"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/agent/endpoint"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	promutil "github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/livekit-server/version"
)

func DispatchAgentWorkerSignal(c agent.SignalConn, h agent.WorkerSignalHandler, l logger.Logger) bool {
	req, _, err := c.ReadWorkerMessage()
	if err != nil {
		if IsWebSocketCloseError(err) {
			l.Debugw("worker closed WS connection", "wsError", err)
		} else {
			l.Errorw("error reading from websocket", err)
		}
		return false
	}

	if err := agent.DispatchWorkerSignal(req, h); err != nil {
		l.Warnw("unable to handle worker signal", err, "req", logger.Proto(req))
		return false
	}

	return true
}

func HandshakeAgentWorker(c agent.SignalConn, serverInfo *livekit.ServerInfo, registration agent.WorkerRegistration, l logger.Logger, handlers ...agent.WorkerRegisterHandler) (r agent.WorkerRegistration, ok bool) {
	wr := agent.NewWorkerRegisterer(c, serverInfo, registration, handlers...)
	if err := c.SetReadDeadline(wr.Deadline()); err != nil {
		return
	}
	for !wr.Registered() {
		if ok = DispatchAgentWorkerSignal(c, wr, l); !ok {
			return
		}
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		return
	}
	return wr.Registration(), true
}

type AgentHandler struct {
	agentServer rpc.AgentInternalServer
	// the server's only configured api key, when exactly one exists: the
	// unauthenticated identity for public endpoints regardless of which node
	// holds the workers
	singleAPIKey string
	mu           sync.Mutex
	logger       logger.Logger

	serverInfo  *livekit.ServerInfo
	workers     map[string]*agent.Worker
	jobToWorker map[livekit.JobID]*agent.Worker
	keyProvider auth.KeyProvider
	targetLoad  float32

	endpointRegistry *endpoint.Registry
	endpointScopes   *EndpointScopes
	endpointsConfig  agent.EndpointsConfig

	// jobs that have no worker yet
	waitingJobs map[livekit.JobID]*waitingJob
	// the waiting jobs that did not get a worker at once, oldest first
	jobQueues       map[workerKey]jobQueue
	workerCapacity  map[*agent.Worker]*workerCapacity
	jobQueueTimeout time.Duration

	namespaceWorkers    map[workerKey][]*agent.Worker
	roomKeyCount        int
	publisherKeyCount   int
	participantKeyCount int
	namespaces          []string // namespaces deprecated
	agentNames          []string

	roomTopic        string
	publisherTopic   string
	participantTopic string
}

type workerKey struct {
	agentName  string
	namespace  string
	jobType    livekit.JobType
	deployment string
}

func keyOfWorker(w *agent.Worker) workerKey {
	return workerKey{w.AgentName, w.Namespace, w.JobType, w.Deployment}
}

// NewAgentHandler builds the node's agent worker handler, shared by the
// transport services.
func NewAgentHandler(
	conf *config.Config,
	currentNode routing.LocalNode,
	bus psrpc.MessageBus,
	keyProvider auth.KeyProvider,
	registry *endpoint.Registry,
	scopes *EndpointScopes,
) (*AgentHandler, error) {
	jobQueueTimeout := conf.Agents.JobQueueTimeout
	if jobQueueTimeout == 0 {
		jobQueueTimeout = agent.DefaultJobQueueTimeout
	}

	h := &AgentHandler{
		logger:           logger.GetLogger().WithComponent("agents"),
		workers:          make(map[string]*agent.Worker),
		jobToWorker:      make(map[livekit.JobID]*agent.Worker),
		namespaceWorkers: make(map[workerKey][]*agent.Worker),
		serverInfo: &livekit.ServerInfo{
			Edition:       livekit.ServerInfo_Standard,
			Version:       version.Version,
			Protocol:      types.CurrentProtocol,
			AgentProtocol: agent.CurrentProtocol,
			Region:        conf.Region,
			NodeId:        string(currentNode.NodeID()),
		},
		keyProvider:      keyProvider,
		targetLoad:       conf.Agents.TargetLoad,
		jobQueues:        make(map[workerKey]jobQueue),
		waitingJobs:      make(map[livekit.JobID]*waitingJob),
		workerCapacity:   make(map[*agent.Worker]*workerCapacity),
		jobQueueTimeout:  jobQueueTimeout,
		roomTopic:        agent.RoomAgentTopic,
		publisherTopic:   agent.PublisherAgentTopic,
		participantTopic: agent.ParticipantAgentTopic,
		endpointRegistry: registry,
		endpointScopes:   scopes,
		endpointsConfig:  conf.Agents.Endpoints,
	}
	if len(conf.Keys) == 1 {
		for key := range conf.Keys {
			h.singleAPIKey = key
		}
	}

	agentServer, err := rpc.NewAgentInternalServer(h, bus)
	if err != nil {
		return nil, err
	}
	h.agentServer = agentServer

	return h, nil
}

// endpointRegisterHandler negotiates a worker's endpoint settings, refusing any
// declaration when endpoints are turned off.
func (h *AgentHandler) endpointRegisterHandler(req *livekit.RegisterWorkerRequest, res *livekit.RegisterWorkerResponse, reg *agent.WorkerRegistration) error {
	if len(req.GetEndpoints()) > 0 && h.endpointsConfig.Disabled {
		return errors.New("agent HTTP endpoints are disabled on this server")
	}
	return agent.EndpointRegisterHandler(req, res, reg)
}

// HandleConnection serves a worker's control connection with no data-plane
// session (the WebSocket path: control and job dispatch only).
func (h *AgentHandler) HandleConnection(ctx context.Context, conn agent.SignalConn, registration agent.WorkerRegistration) {
	h.handleConnection(ctx, conn, registration, nil)
}

// handleConnection serves a worker's control connection. sess is the worker's
// data-plane session when it registered over WebTransport (control and HTTP
// exchanges share it); nil for a WebSocket control connection, which serves no
// endpoints.
func (h *AgentHandler) handleConnection(ctx context.Context, conn agent.SignalConn, registration agent.WorkerRegistration, sess endpoint.Session) {
	// without a session there is no data plane, so endpoint settings are withheld
	// rather than promising routes nothing will serve
	var handlers []agent.WorkerRegisterHandler
	if sess != nil {
		handlers = append(handlers, h.endpointRegisterHandler)
	}
	registration, ok := HandshakeAgentWorker(conn, h.serverInfo, registration, h.logger, handlers...)
	if !ok {
		return
	}

	apiKey := GetAPIKey(ctx)
	apiSecret := h.keyProvider.GetSecret(apiKey)

	worker := agent.NewWorker(registration, apiKey, apiSecret, conn, h.logger)
	h.registerWorker(worker)

	if sess == nil && len(registration.Endpoints) > 0 {
		worker.Logger().Infow("endpoints ignored, connection has no data plane",
			"agentName", registration.AgentName,
			"deployment", registration.Deployment,
		)
	}

	endpointTeardown := h.registerEndpoints(worker, sess)

	handlerWorker := &agentHandlerWorker{h, worker}
	for ok := true; ok; {
		ok = DispatchAgentWorkerSignal(conn, handlerWorker, worker.Logger())
	}

	if endpointTeardown != nil {
		endpointTeardown()
	}
	h.deregisterWorker(worker)
	worker.Close()
}

// registerEndpoints registers a worker's endpoint manifest into the scope its
// api key, agent name and deployment address, binding it to the worker's
// data-plane session. The registration lives exactly as long as the control
// connection, so the returned teardown must run when that connection ends; it
// is nil when the worker serves no endpoints. A nil session (WebSocket control
// path) registers nothing, since HTTP endpoints require a WebTransport session
// to serve them.
func (h *AgentHandler) registerEndpoints(w *agent.Worker, sess endpoint.Session) func() {
	if sess == nil || w.EndpointSettings == nil {
		return nil
	}
	manifest, err := endpoint.ParseManifest(w.Endpoints)
	if err != nil {
		// validated during the handshake; a failure here is a programming error
		w.Logger().Errorw("endpoint manifest failed to re-parse", err)
		return nil
	}
	reg := endpoint.NewRegistration(endpoint.RegistrationParams{
		WorkerID: w.ID,
		Manifest: manifest,
		Session:  sess,
		Draining: w.Draining,
	})
	key := newEndpointScopeKey(w.APIKey(), w.AgentName, w.Deployment)
	h.endpointRegistry.Register(h.endpointScopes.acquire(key), reg)
	w.Logger().Infow("endpoints registered",
		"namespace", w.Namespace,
		"agentName", w.AgentName,
		"deployment", w.Deployment,
		"workerID", w.ID,
		"manifest", manifest,
	)
	return func() {
		h.endpointRegistry.Deregister(reg)
		h.endpointScopes.release(key)
	}
}

// workerMayTakeJobs offers waiting jobs to a worker that registered or reported
// that it is available.
func (h *AgentHandler) workerMayTakeJobs(w *agent.Worker) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if c := h.workerCapacity[w]; c != nil {
		c.unsettled = false
		h.workerMayTakeJobsLocked(w, c)
	}
}

func (h *AgentHandler) workerMayTakeJobsLocked(w *agent.Worker, c *workerCapacity) {
	c.version++
	c.paused = false
	c.declined = 0
	h.offerWaitingJobsLocked(keyOfWorker(w))
}

func (h *AgentHandler) workerIsFull(w *agent.Worker) {
	h.mu.Lock()
	defer h.mu.Unlock()

	c := h.workerCapacity[w]
	if c == nil {
		return
	}
	c.choosy = false
	c.taken = 0
	h.forgetDeclinesLocked(w)
}

// forgetDeclinesLocked is called when a worker seems to have declined jobs because
// it had no place. Those that it declined with a place stay refused, else it would be
// asked for all of them again, ahead of the others, whenever one of its jobs ends.
func (h *AgentHandler) forgetDeclinesLocked(w *agent.Worker) {
	for _, j := range h.jobQueues[keyOfWorker(w)] {
		if answer, asked := j.asked[w]; asked && !answer.hadPlace {
			answer.declines = 0
			j.asked[w] = answer
		}
	}
}

// offerWaitingJobsLocked picks a worker for each waiting job that can have one,
// starting with the oldest job. A worker gets one waiting job at a time, so that
// jobs do not race for its last free place, unless it seems to have many. The jobs
// that it refused come last.
func (h *AgentHandler) offerWaitingJobsLocked(key workerKey) {
	now := time.Now()
	for _, refused := range []bool{false, true} {
		var away []*waitingJob
		var only *agent.Worker // set while an older job has a head start
		for _, j := range h.jobQueues[key] {
			if j.away || j.offered == nil && !now.Before(j.stop) {
				away = append(away, j)
				continue
			}
			if j.offered != nil {
				if only == nil && now.Before(j.headStart) {
					only = j.offered
				}
				continue
			}
			anyFree := false
			canAsk := func(w *agent.Worker) bool {
				c := h.workerCapacity[w]
				if c.sending != nil || c.paused || only != nil && w != only {
					return false
				}
				reserved := c.offers
				for _, a := range away {
					// it is back in a moment, this one must not take its place
					if !a.refusedByLocked(w) {
						reserved++
					}
				}
				if reserved >= max(1, c.taken) {
					return false
				}
				anyFree = true
				return j.canAskLocked(w, c) && j.refusedByLocked(w) == refused
			}
			// first one that answers and has not declined this job
			w, err := h.selectWorkerWeightedByLoadLocked(key, func(w *agent.Worker) bool {
				return canAsk(w) && j.asked[w].declines == 0 && !h.workerCapacity[w].isSilent()
			})
			if err != nil {
				w, err = h.selectWorkerWeightedByLoadLocked(key, canAsk)
			}
			if err != nil {
				if !anyFree {
					break // no worker is left for the jobs behind this one either
				}
				continue
			}
			c := h.workerCapacity[w]
			c.offers++
			c.sending = j
			j.askLocked(w, c)
			version := c.version
			j.turn = time.AfterFunc(offerTurn, func() { h.endTurn(key, j, w, version) })
			j.offered = w
			if c.unsettled && only == nil {
				only = w
				j.headStart = now.Add(offerHeadStart)
				time.AfterFunc(offerHeadStart, func() {
					h.mu.Lock()
					defer h.mu.Unlock()
					h.offerWaitingJobsLocked(key)
				})
			}
			j.offers <- w
		}
	}
}

// jobTakenLocked records that a worker took a job.
func (h *AgentHandler) jobTakenLocked(w *agent.Worker, c *workerCapacity) {
	c.unsettled = true
	c.taken++
	seemedFull := c.seemsFull()
	c.declined = 0
	if seemedFull {
		return // the place may have become free just now
	}
	for _, j := range h.jobQueues[keyOfWorker(w)] {
		if answer, asked := j.asked[w]; asked && answer.version == c.version && j.offered != w {
			answer.hadPlace = true
			j.asked[w] = answer
		}
	}
}

// jobDeclinedLocked records that a worker did not take a job. SDKs give the same
// answer if the worker is full and if it does not want the job.
//
// If one of its jobs has just started or ended, most likely it is full and has not
// reported it yet. It gets no offers until its next report then. If the next job
// were offered to it, that job could get the place that becomes free in the
// meantime, ahead of this one. Otherwise it seems not to want this job.
func (h *AgentHandler) jobDeclinedLocked(j *waitingJob, w *agent.Worker, reason error) {
	c := h.workerCapacity[w]
	if c == nil {
		return
	}
	noAnswer := isNoAnswer(reason)
	c.silentUntil = time.Time{}
	if noAnswer {
		c.silentUntil = time.Now().Add(silentWorkerPause)
	}
	answer := j.asked[w]
	if noAnswer || !j.refusedByLocked(w) { // else it says nothing new about the places of the worker
		c.taken = 0
	}
	if noAnswer || !c.unsettled { // a full worker would answer
		answer.declines++
		j.asked[w] = answer
		c.choosy = true
	}
	if answer.version != c.version {
		return // it may have a place now
	}
	if !answer.hadPlace {
		c.declined++
	}
	if !c.choosy {
		c.paused = true
	} else if c.seemsFull() {
		c.paused = true
		time.AfterFunc(declinedJobPause, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.workerCapacity[w] == c && c.version == answer.version {
				c.paused = false
				h.offerWaitingJobsLocked(keyOfWorker(w))
			}
		})
	}
	// in case the worker reports its status only when it changes
	time.AfterFunc(declinedWorkerPause, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.workerCapacity[w] == c && c.version == answer.version {
			c.unsettled = false
			h.workerMayTakeJobsLocked(w, c)
		}
	})
}

// offerSent lets the next waiting job ask the worker, if it may have more than one place.
func (h *AgentHandler) offerSent(key workerKey, j *waitingJob, w *agent.Worker) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if c := h.workerCapacity[w]; c != nil && c.sending == j {
		c.sending = nil
		h.offerWaitingJobsLocked(key)
	}
}

// offerAnsweredLocked makes the worker that a waiting job asked available to other jobs.
func (h *AgentHandler) offerAnsweredLocked(j *waitingJob) {
	if j.offered != nil {
		h.endTurnLocked(j)
		j.offered = nil
	}
}

// endTurn lets other waiting jobs ask a worker that has not answered this one yet.
func (h *AgentHandler) endTurn(key workerKey, j *waitingJob, w *agent.Worker, version uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if j.offered == w && j.asked[w].version == version { // else it has answered just now
		h.endTurnLocked(j)
		h.offerWaitingJobsLocked(key)
	}
}

func (h *AgentHandler) endTurnLocked(j *waitingJob) {
	if j.turn == nil {
		return
	}
	j.turn.Stop()
	j.turn = nil
	if c := h.workerCapacity[j.offered]; c != nil {
		c.offers--
		if c.sending == j {
			c.sending = nil
		}
	}
}

// enqueueJob puts a job in the queue. If the job was there before, it continues to
// wait with a new request.
func (h *AgentHandler) enqueueJob(key workerKey, j *waitingJob) {
	h.mu.Lock()
	defer h.mu.Unlock()

	q := h.jobQueues[key]
	i := slices.IndexFunc(q, func(o *waitingJob) bool { return o.away && o.id == j.id })
	if i != -1 {
		j.queuedAt, j.waited, j.asked = q[i].queuedAt, q[i].waited, q[i].asked
		q = slices.Delete(q, i, i+1)
	}
	h.jobQueues[key] = q.insert(j)
	h.offerWaitingJobsLocked(key)
}

// keepPlace puts an entry in the queue that holds the place of a job whose
// request ends now, until it is requested again.
func (h *AgentHandler) keepPlace(key workerKey, j *waitingJob, resolved func(status string)) {
	place := &waitingJob{id: j.id, createdAt: j.createdAt, queuedAt: j.queuedAt, waited: j.waited, asked: j.asked, away: true}
	h.mu.Lock()
	h.jobQueues[key] = h.jobQueues[key].insert(place)
	h.mu.Unlock()
	time.AfterFunc(requestAgainTimeout, func() {
		if h.dequeueJob(key, place) {
			// it went to another node, or was cancelled
			resolved("moved")
		}
	})
}

// dequeueJob removes a job from the queue. It returns false if it was not there.
func (h *AgentHandler) dequeueJob(key workerKey, j *waitingJob) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.offerAnsweredLocked(j)
	i := slices.Index(h.jobQueues[key], j)
	if i == -1 {
		return false
	}
	if q := slices.Delete(h.jobQueues[key], i, i+1); len(q) != 0 {
		h.jobQueues[key] = q
		h.offerWaitingJobsLocked(key)
	} else {
		delete(h.jobQueues, key)
	}
	return true
}

func (h *AgentHandler) registerWorker(w *agent.Worker) {
	h.mu.Lock()

	h.workers[w.ID] = w

	key := keyOfWorker(w)

	workers := h.namespaceWorkers[key]
	created := len(workers) == 0

	if created {
		nameTopic := agent.GetAgentTopic(w.AgentName, w.Namespace, w.Deployment)
		var typeTopic string
		switch w.JobType {
		case livekit.JobType_JT_ROOM:
			typeTopic = h.roomTopic
		case livekit.JobType_JT_PUBLISHER:
			typeTopic = h.publisherTopic
		case livekit.JobType_JT_PARTICIPANT:
			typeTopic = h.participantTopic
		}

		err := h.agentServer.RegisterJobRequestTopic(nameTopic, typeTopic)
		if err != nil {
			h.mu.Unlock()

			w.Logger().Errorw("failed to register job request topic", err)
			w.Close()
			return
		}

		switch w.JobType {
		case livekit.JobType_JT_ROOM:
			h.roomKeyCount++
		case livekit.JobType_JT_PUBLISHER:
			h.publisherKeyCount++
		case livekit.JobType_JT_PARTICIPANT:
			h.participantKeyCount++
		}

		h.namespaces = append(h.namespaces, w.Namespace)
		sort.Strings(h.namespaces)
		h.agentNames = append(h.agentNames, w.AgentName)
		sort.Strings(h.agentNames)
	}

	h.namespaceWorkers[key] = append(workers, w)
	h.workerCapacity[w] = &workerCapacity{}
	h.mu.Unlock()

	h.logger.Infow("worker registered",
		"namespace", w.Namespace,
		"jobType", w.JobType,
		"agentName", w.AgentName,
		"deployment", w.Deployment,
		"workerID", w.ID,
	)
	if created {
		err := h.agentServer.PublishWorkerRegistered(context.Background(), agent.DefaultHandlerNamespace, &emptypb.Empty{})
		// TODO: when this happens, should we disconnect the worker so it'll retry?
		if err != nil {
			w.Logger().Errorw("failed to publish worker registered", err, "namespace", w.Namespace, "jobType", w.JobType, "agentName", w.AgentName)
		}
	}

	h.workerMayTakeJobs(w)
}

func (h *AgentHandler) deregisterWorker(w *agent.Worker) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.workers, w.ID)
	delete(h.workerCapacity, w)

	key := keyOfWorker(w)

	workers, ok := h.namespaceWorkers[key]
	if !ok {
		return
	}
	index := slices.Index(workers, w)
	if index == -1 {
		return
	}

	if len(workers) > 1 {
		h.namespaceWorkers[key] = slices.Delete(workers, index, index+1)
	} else {
		h.logger.Infow("last worker deregistered",
			"namespace", w.Namespace,
			"jobType", w.JobType,
			"agentName", w.AgentName,
			"deployment", w.Deployment,
			"workerID", w.ID,
		)
		delete(h.namespaceWorkers, key)

		topic := agent.GetAgentTopic(w.AgentName, w.Namespace, w.Deployment)

		switch w.JobType {
		case livekit.JobType_JT_ROOM:
			h.roomKeyCount--
			h.agentServer.DeregisterJobRequestTopic(topic, h.roomTopic)
		case livekit.JobType_JT_PUBLISHER:
			h.publisherKeyCount--
			h.agentServer.DeregisterJobRequestTopic(topic, h.publisherTopic)
		case livekit.JobType_JT_PARTICIPANT:
			h.participantKeyCount--
			h.agentServer.DeregisterJobRequestTopic(topic, h.participantTopic)
		}

		// agentNames and namespaces contains repeated entries for each agentNames/namespaces combinations
		if i := slices.Index(h.namespaces, w.Namespace); i != -1 {
			h.namespaces = slices.Delete(h.namespaces, i, i+1)
		}
		if i := slices.Index(h.agentNames, w.AgentName); i != -1 {
			h.agentNames = slices.Delete(h.agentNames, i, i+1)
		}
	}

	jobs := w.RunningJobs()
	for jobID := range jobs {
		// Else the assignment is still being sent. If that fails, the job goes to
		// another worker, and it can still be terminated. JobRequest cleans up.
		if h.jobToWorker[jobID] == w {
			h.deregisterJob(jobID)
		}
	}
}

func (h *AgentHandler) deregisterJob(jobID livekit.JobID) {
	h.agentServer.DeregisterJobTerminateTopic(string(jobID))

	delete(h.jobToWorker, jobID)

	// TODO update dispatch state
}

func (h *AgentHandler) JobRequest(ctx context.Context, job *livekit.Job) (*rpc.JobRequestResponse, error) {
	logger := h.logger.WithUnlikelyValues(
		"jobID", job.Id,
		"namespace", job.Namespace,
		"agentName", job.AgentName,
		"deployment", job.Deployment,
		"jobType", job.Type.String(),
	)
	if job.Room != nil {
		logger = logger.WithValues("room", job.Room.Name, "roomID", job.Room.Sid)
	}
	if job.Participant != nil {
		logger = logger.WithValues("participant", job.Participant.Identity)
	}

	key := workerKey{job.AgentName, job.Namespace, job.Type, job.Deployment}
	jobID := livekit.JobID(job.Id)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	j := newWaitingJob(job, cancel)

	h.mu.Lock()
	if w := h.jobToWorker[jobID]; w != nil {
		// the client did not get the response to its last request
		h.mu.Unlock()
		state, err := w.GetJobState(jobID)
		if err != nil {
			return nil, err
		}
		return &rpc.JobRequestResponse{State: state}, nil
	}
	// from here on the job can be terminated, see JobTerminate
	registered := h.waitingJobs[jobID] != nil // by an older request that is still open
	h.waitingJobs[jobID] = j
	h.mu.Unlock()
	if !registered {
		if err := h.agentServer.RegisterJobTerminateTopic(job.Id); err != nil {
			logger.Errorw("failed to register JobTerminate handler", err)
		}
	}
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.waitingJobs[jobID] != j {
			return // the job was requested again already
		}
		delete(h.waitingJobs, jobID)
		if h.jobToWorker[jobID] == nil {
			h.deregisterJob(jobID)
		}
	}()

	// The queue only offers a job until this time, so that an offer has its full time
	// before the request expires. An older client does not set created_at. Its requests
	// may be too short to leave any time.
	deadline, hasDeadline := ctx.Deadline()
	latest := deadline.Add(-agent.AssignJobTimeout - time.Second)
	canWait := func() bool {
		tooLate := hasDeadline && job.CreatedAt != 0 && !time.Now().Before(latest)
		return h.jobQueueTimeout >= 0 && !tooLate
	}

	// Nobody waits: ask a worker without the queue. Then the job goes to the queue,
	// where later jobs cannot pass it. Without a queue, or if it is too late for that,
	// it asks all workers.
	for {
		wait := canWait()
		h.mu.Lock()
		if wait && len(h.jobQueues[key]) != 0 {
			h.mu.Unlock()
			break
		}
		notAsked := func(w *agent.Worker) bool {
			_, asked := j.asked[w]
			return !asked
		}
		selected, err := h.selectWorkerWeightedByLoadLocked(key, func(w *agent.Worker) bool {
			return notAsked(w) && !h.workerCapacity[w].isSilent()
		})
		if err != nil && !wait {
			// else the queue asks a silent worker if there is no other one
			selected, err = h.selectWorkerWeightedByLoadLocked(key, notAsked)
		}
		if err != nil {
			h.mu.Unlock()
			if h.jobQueueTimeout < 0 {
				logger.Warnw("no worker available to handle job", err)
				return nil, psrpc.NewError(psrpc.ResourceExhausted, err)
			}
			break
		}
		j.askLocked(selected, h.workerCapacity[selected])
		h.mu.Unlock()

		res, retry, err := h.assignJob(ctx, selected, job, nil)
		if !retry {
			return res, err
		}
		h.mu.Lock()
		h.jobDeclinedLocked(j, selected, err)
		h.mu.Unlock()
		if canWait() {
			break
		}
	}

	j.stop = time.Now().Add(h.jobQueueTimeout)
	comesBack := false
	if hasDeadline && latest.Before(j.stop) && (job.CreatedAt != 0 || time.Now().Before(latest)) {
		// The client gets an answer before the request expires, and asks again if there
		// is time left. An older client does not come back at once. The job seems too
		// old here without created_at.
		j.stop = latest
		comesBack = latest.Sub(time.Unix(0, job.CreatedAt)) < h.jobQueueTimeout
	}
	expired := time.NewTimer(time.Until(j.stop))
	defer expired.Stop()

	h.enqueueJob(key, j)
	defer h.dequeueJob(key, j)
	// The metrics only count jobs that had to wait, not those that the next worker is asked for at once.
	countIfWaiting := func() {
		h.mu.Lock()
		waits := j.offered == nil && !j.waited
		j.waited = j.waited || waits
		h.mu.Unlock()
		if waits {
			promutil.AgentJobQueued(job.AgentName)
			logger.Infow("job waits for a worker")
		}
	}
	countIfWaiting()
	resolved := func(status string) {
		if j.waited {
			promutil.AgentJobQueueResolved(job.AgentName, status, float64(time.Since(j.queuedAt).Milliseconds()))
		}
	}

	stopWaiting := func() (*rpc.JobRequestResponse, error) {
		if comesBack {
			h.keepPlace(key, j, resolved)
		} else {
			resolved("timeout")
			logger.Infow("no worker took the job in time")
		}
		return nil, psrpc.NewErrorf(psrpc.ResourceExhausted, "no worker took the job")
	}

	for {
		select {
		case <-ctx.Done():
			if err := context.Cause(ctx); errors.Is(err, errJobCancelled) {
				resolved("cancelled")
				logger.Infow("job cancelled while waiting for a worker")
				return nil, psrpc.NewError(psrpc.Canceled, err)
			}
			resolved("timeout")
			logger.Warnw("job request ended while waiting for a worker", ctx.Err())
			return nil, psrpc.NewErrorf(psrpc.ResourceExhausted, "no worker took the job")
		case <-expired.C:
			h.mu.Lock()
			offered := j.offered != nil
			h.mu.Unlock()
			if !offered {
				return stopWaiting()
			}
			expired.Reset(0) // it still gets the offer that was made in time
		case selected := <-j.offers:
			res, retry, err := h.assignJob(ctx, selected, job, func() { h.offerSent(key, j, selected) })
			if !retry {
				switch {
				case err == nil:
					resolved("assigned")
				case errors.Is(context.Cause(ctx), errJobCancelled):
					resolved("cancelled")
				default:
					resolved("failed")
				}
				return res, err
			}
			h.mu.Lock()
			h.jobDeclinedLocked(j, selected, err)
			h.offerAnsweredLocked(j)
			h.offerWaitingJobsLocked(key)
			h.mu.Unlock()
			countIfWaiting()
		}
	}
}

// assignJob asks the worker to take the job, and calls asked, if set, when the
// question is sent. retry is set if another worker can be asked.
func (h *AgentHandler) assignJob(ctx context.Context, w *agent.Worker, job *livekit.Job, asked func()) (res *rpc.JobRequestResponse, retry bool, err error) {
	logger := w.Logger().WithValues("jobID", job.Id, "room", job.Room.GetName(), "roomID", job.Room.GetSid())

	state, err := w.AssignJob(ctx, job, nil, asked)
	if err == nil { // it took the job or ended it; see jobDeclinedLocked for the other answers
		h.mu.Lock()
		if c := h.workerCapacity[w]; c != nil {
			c.silentUntil = time.Time{}
		}
		h.mu.Unlock()
	}
	switch state.GetStatus() {
	case livekit.JobStatus_JS_RUNNING:
		jobID := livekit.JobID(job.Id)

		// checked under h.mu so that either this or the job/worker cleanup, whichever runs second, releases the
		// JobTerminate handler, and so that either this or JobTerminate ends a job that is cancelled right now.
		h.mu.Lock()
		// If the request timed out, another worker may have the job already.
		requestErr := jobRequestError(ctx)
		if _, err := w.GetJobState(jobID); err == nil && h.workers[w.ID] == w && requestErr == nil {
			h.jobToWorker[jobID] = w
		}
		if c := h.workerCapacity[w]; c != nil {
			h.jobTakenLocked(w, c)
		}
		h.mu.Unlock()

		if requestErr != nil {
			if _, err := w.TerminateJob(jobID, rpc.JobTerminateReason_TERMINATION_REQUESTED); err != nil {
				logger.Infow("failed to terminate job that was assigned too late", "error", err)
			}
			return nil, false, requestErr
		}
		logger.Infow("assigned job to worker", "apiKey", w.APIKey())
		fallthrough
	case livekit.JobStatus_JS_SUCCESS:
		return &rpc.JobRequestResponse{State: state}, false, nil
	default:
		if err := jobRequestError(ctx); err != nil {
			return nil, false, err
		}
		// a worker that did not answer in time has not taken the job, its late answer is ignored
		retry = utils.ErrorIsOneOf(err, agent.ErrWorkerNotAvailable, agent.ErrWorkerClosed) || isNoAnswer(err)
		logger.Warnw("failed to assign job to worker", err, "retry", retry)
		return nil, retry, err
	}
}

// isNoAnswer tells if the worker did not answer in time. It may still be asked for
// this job by an earlier request, which is a duplicate assignment.
func isNoAnswer(err error) bool {
	return utils.ErrorIsOneOf(err, agent.ErrAvailabilityTimeout, agent.ErrDuplicateJobAssignment)
}

// jobRequestError returns why the request for a job has ended, or nil if it has not.
func jobRequestError(ctx context.Context) error {
	switch {
	case ctx.Err() == nil:
		return nil
	case errors.Is(context.Cause(ctx), errJobCancelled):
		return psrpc.NewError(psrpc.Canceled, errJobCancelled)
	default:
		// tells the client that it can request the job again
		return psrpc.NewError(psrpc.DeadlineExceeded, ctx.Err())
	}
}

func (h *AgentHandler) JobRequestAffinity(ctx context.Context, job *livekit.Job) float32 {
	h.mu.Lock()
	defer h.mu.Unlock()

	var affinity float32
	var hasEligibleWorkers bool
	var hasWorkers bool
	if h.jobToWorker[livekit.JobID(job.Id)] != nil {
		return homeAffinity
	}
	var place *waitingJob
	ahead := 0 // jobs that wait here and get a worker first
	key := workerKey{job.AgentName, job.Namespace, job.Type, job.Deployment}
	if i := slices.IndexFunc(h.jobQueues[key], func(j *waitingJob) bool { return string(j.id) == job.Id }); i != -1 {
		place = h.jobQueues[key][i]
		for _, j := range h.jobQueues[key][:i] {
			// Those that are away may go to another node. If this job did so too
			// because of them, the workers here would keep places for nobody.
			if !j.away {
				ahead++
			}
		}
	}
	for _, w := range h.workers {
		if w.AgentName != job.AgentName || w.Namespace != job.Namespace || w.JobType != job.Type || w.Deployment != job.Deployment {
			continue
		}
		hasWorkers = true
		if place != nil && place.refusedByLocked(w) {
			continue // another node may have a worker that takes the job
		}
		c := h.workerCapacity[w]
		if c != nil && (c.isSilent() || c.seemsFull()) {
			continue // another node may have a worker that answers or has a place
		}

		// Use the same eligibility predicate as selectWorkerWeightedByLoadLocked:
		// AVAILABLE status and load < 1.0. This guarantees that any node
		// capable of selecting a worker scores strictly above the full-node
		// fallback, regardless of how close to targetLoad the worker is.
		if w.Status() == livekit.WorkerStatus_WS_AVAILABLE && w.Load() < 1.0 {
			if c != nil && place != nil && !c.paused {
				ahead -= max(1, c.taken) // the free places that it seems to have
				if ahead < 0 {
					// one is kept free for this job, see offerWaitingJobsLocked
					return homeAffinity
				}
			}
			hasEligibleWorkers = true
			affinity += max(0, h.targetLoad-w.Load())
		}
	}

	if hasEligibleWorkers {
		// Add a fixed offset above the full-node fallback (1e-6) so that
		// nodes with selectable workers always win the affinity bid, even
		// when the load-weighted sum is tiny (e.g. worker at load ≈ targetLoad).
		// Concrete: targetLoad=0.9, load=0.9-1e-7 → raw=1e-7; with offset: 1e-5+1e-7 > 1e-6. ✓
		return affinity + 1e-5
	}
	if hasWorkers && place != nil {
		// prefer the node where the job already waited over other full nodes
		return 2e-6
	}
	if hasWorkers {
		// Workers exist but all are at capacity. Return a small positive
		// value so psrpc still routes here, letting JobRequest wait.
		return 1e-6
	}

	return 0
}

func (h *AgentHandler) JobTerminate(ctx context.Context, req *rpc.JobTerminateRequest) (*rpc.JobTerminateResponse, error) {
	h.mu.Lock()
	w := h.jobToWorker[livekit.JobID(req.JobId)]
	j := h.waitingJobs[livekit.JobID(req.JobId)]
	if w == nil && j != nil {
		j.cancel(errJobCancelled)
		h.mu.Unlock()
		return &rpc.JobTerminateResponse{
			State: &livekit.JobState{Status: livekit.JobStatus_JS_CANCELLED},
		}, nil
	}
	h.mu.Unlock()

	if w == nil {
		return nil, psrpc.NewErrorf(psrpc.NotFound, "no worker for jobID")
	}

	state, err := w.TerminateJob(livekit.JobID(req.JobId), req.Reason)

	// the job is no longer tracked as running, and the worker may never send an
	// ended status update for it, so deregister it here. deregistering from
	// inside this handler is safe because psrpc force closes the handler
	// without waiting for in-flight requests.
	h.mu.Lock()
	h.deregisterJob(livekit.JobID(req.JobId))
	h.mu.Unlock()

	if err != nil {
		return nil, err
	}

	return &rpc.JobTerminateResponse{
		State: state,
	}, nil
}

func (h *AgentHandler) CheckEnabled(ctx context.Context, req *rpc.CheckEnabledRequest) (*rpc.CheckEnabledResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// This doesn't return the full agentName -> namespace mapping, which can cause some unnecessary RPC.
	// namespaces are however deprecated.
	return &rpc.CheckEnabledResponse{
		Namespaces:         slices.Compact(slices.Clone(h.namespaces)),
		AgentNames:         slices.Compact(slices.Clone(h.agentNames)),
		RoomEnabled:        h.roomKeyCount != 0,
		PublisherEnabled:   h.publisherKeyCount != 0,
		ParticipantEnabled: h.participantKeyCount != 0,
	}, nil
}

// Stop makes the handler accept no more requests. Open requests go on until they
// end, and workers stay connected. It is for tests.
func (h *AgentHandler) Stop() {
	h.agentServer.Kill()
}

func (h *AgentHandler) DrainConnections(interval time.Duration, force bool) {
	// Snapshot workers and release the lock before Close. Worker.Close closes the
	// signal connection, which unblocks HandleConnection's read loop so it can call
	// deregisterWorker — that needs h.mu. Holding the lock across Close deadlocks drain.
	h.mu.Lock()
	workers := make([]*agent.Worker, 0, len(h.workers))
	for _, w := range h.workers {
		workers = append(workers, w)
	}
	h.mu.Unlock()

	if !force {
		// jitter drain start
		time.Sleep(time.Duration(rand.Int63n(int64(interval))))

		t := time.NewTicker(interval)
		defer t.Stop()

		for _, w := range workers {
			w.Close()
			<-t.C
		}
	} else {
		// drain as quickly as possible when forced
		for _, w := range workers {
			w.Close()
		}
	}
}

func (h *AgentHandler) selectWorkerWeightedByLoadLocked(key workerKey, eligible func(*agent.Worker) bool) (*agent.Worker, error) {
	workers, ok := h.namespaceWorkers[key]
	if !ok {
		return nil, errors.New("no workers available")
	}

	normalizedLoads := make(map[*agent.Worker]float32)
	var availableSum float32
	var selected *agent.Worker
	for _, w := range workers {
		if w.Status() == livekit.WorkerStatus_WS_AVAILABLE && eligible(w) {
			normalizedLoads[w] = max(0, 1-w.Load())
			availableSum += normalizedLoads[w]
			if normalizedLoads[w] > 0 {
				selected = w
			}
		}
	}

	if availableSum == 0 {
		return nil, errors.New("no workers with sufficient capacity")
	}

	currentSum := rand.Float32() * availableSum
	for w, load := range normalizedLoads {
		if currentSum -= load; currentSum <= 0 {
			return w, nil
		}
	}
	return selected, nil // only if rounding left some of currentSum
}

var _ agent.WorkerSignalHandler = (*agentHandlerWorker)(nil)

type agentHandlerWorker struct {
	h *AgentHandler
	*agent.Worker
}

func (w *agentHandlerWorker) HandleUpdateJob(update *livekit.UpdateJobStatus) error {
	if err := w.Worker.HandleUpdateJob(update); err != nil {
		return err
	}

	if agent.JobStatusIsEnded(update.Status) {
		w.h.mu.Lock()
		if w.h.jobToWorker[livekit.JobID(update.JobId)] == w.Worker {
			w.h.deregisterJob(livekit.JobID(update.JobId))
		}
		if c := w.h.workerCapacity[w.Worker]; c != nil {
			if c.taken == 0 {
				// It took none since it last declined one, so it may have been full without
				// reporting it. Else newer jobs would get all places that become free.
				w.h.forgetDeclinesLocked(w.Worker)
			}
			// its load may fall a bit later
			c.unsettled = true
			w.h.workerMayTakeJobsLocked(w.Worker, c)
		}
		w.h.mu.Unlock()
	}
	return nil
}

func (w *agentHandlerWorker) HandleUpdateWorker(update *livekit.UpdateWorkerStatus) error {
	if err := w.Worker.HandleUpdateWorker(update); err != nil {
		return err
	}

	// Also when the status did not change: the worker may have declined a job for
	// a reason that its status does not show, for example while it warms up.
	if w.Worker.Status() == livekit.WorkerStatus_WS_AVAILABLE {
		w.h.workerMayTakeJobs(w.Worker)
	} else {
		w.h.workerIsFull(w.Worker)
	}
	return nil
}

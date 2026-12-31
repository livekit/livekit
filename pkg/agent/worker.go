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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/multierr"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/livekit-server/pkg/agent/endpoint"
	"github.com/livekit/livekit-server/pkg/limits"
	protoagent "github.com/livekit/protocol/agent"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"
)

var (
	ErrUnimplementedWrorkerSignal = errors.New("unimplemented worker signal")
	ErrUnknownWorkerSignal        = errors.New("unknown worker signal")
	ErrUnknownJobType             = errors.New("unknown job type")
	ErrJobNotFound                = psrpc.NewErrorf(psrpc.NotFound, "no running job for given jobID")
	ErrWorkerClosed               = errors.New("worker closed")
	ErrWorkerNotAvailable         = errors.New("worker not available")
	ErrAvailabilityTimeout        = errors.New("agent worker availability timeout")
	ErrDuplicateJobAssignment     = errors.New("duplicate job assignment")
	ErrInvalidJob                 = errors.New("job must include a room")
)

const AgentNameAttributeKey = "lk.agent_name"

// JobStatusAttributeKey is set on the SIP participants of a room in which a job had
// to wait for a worker, see the JobStatus values.
const JobStatusAttributeKey = "lk.agent.job_status"

const (
	// JobStatusWaiting means that a job of the room waits for a worker.
	JobStatusWaiting = "waiting"
	// JobStatusAssigned means that no job of the room waits anymore, and that a
	// worker took one of those that waited.
	JobStatusAssigned = "assigned"
	// JobStatusFailed means that no job of the room waits anymore, and that no
	// worker took any of those that waited.
	JobStatusFailed = "failed"
)

// JobAttemptAttributeKey names the job attempt an agent's token was issued for,
// so the room can turn away the agent of an attempt it has already ended. See
// FormatJobAttempt.
const JobAttemptAttributeKey = "lk.agent.job_attempt"

// JobAttempt returns the attempt of a job that its state describes. An attempt
// is identified by its StartedAt, which AssignJob orders after the job's
// previous attempt; see advance.
func JobAttempt(state *livekit.JobState) int64 {
	return state.GetStartedAt()
}

// FormatJobAttempt identifies a job's attempt by the job ID and the attempt.
func FormatJobAttempt(jobID livekit.JobID, attempt int64) string {
	return string(jobID) + ":" + strconv.FormatInt(attempt, 10)
}

// advance returns a job's StartedAt or UpdatedAt after prev: now, unless the
// node that wrote prev has a clock ahead of this one. A job's attempts, and the
// versions of its state, are then ordered across nodes whatever their clocks.
func advance(prev, now int64) int64 {
	return max(now, prev+1)
}

// ParseJobAttempt reads an attempt that FormatJobAttempt wrote.
func ParseJobAttempt(s string) (livekit.JobID, int64, bool) {
	i := strings.LastIndexByte(s, ':')
	if i <= 0 {
		return "", 0, false
	}
	attempt, err := strconv.ParseInt(s[i+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return livekit.JobID(s[:i]), attempt, true
}

type WorkerProtocolVersion int

// CurrentProtocol is the agent protocol version the server reports to workers
// in ServerInfo.agent_protocol. Version 2 adds CreateJobToken: a worker must
// not send it to a server that reports less.
const CurrentProtocol = 2

const (
	RegisterTimeout  = 10 * time.Second
	AssignJobTimeout = 10 * time.Second
)

type SignalConn interface {
	WriteServerMessage(msg *livekit.ServerMessage) (int, error)
	ReadWorkerMessage() (*livekit.WorkerMessage, int, error)
	SetReadDeadline(time.Time) error
	Close() error
	CloseWithReason(reason string) error
}

func JobStatusIsEnded(s livekit.JobStatus) bool {
	return s == livekit.JobStatus_JS_SUCCESS || s == livekit.JobStatus_JS_FAILED
}

type AssignmentHook func(next func(*livekit.JobAssignment) error) func(*livekit.JobAssignment) error

type WorkerSignalHandler interface {
	HandleRegister(*livekit.RegisterWorkerRequest) error
	HandleAvailability(*livekit.AvailabilityResponse) error
	HandleUpdateJob(*livekit.UpdateJobStatus) error
	HandleSimulateJob(*livekit.SimulateJobRequest) error
	HandlePing(*livekit.WorkerPing) error
	HandleUpdateWorker(*livekit.UpdateWorkerStatus) error
	HandleMigrateJob(*livekit.MigrateJobRequest) error
	HandleCreateJobToken(*livekit.CreateJobTokenRequest) error
}

func DispatchWorkerSignal(req *livekit.WorkerMessage, h WorkerSignalHandler) error {
	switch m := req.Message.(type) {
	case *livekit.WorkerMessage_Register:
		return h.HandleRegister(m.Register)
	case *livekit.WorkerMessage_Availability:
		return h.HandleAvailability(m.Availability)
	case *livekit.WorkerMessage_UpdateJob:
		return h.HandleUpdateJob(m.UpdateJob)
	case *livekit.WorkerMessage_SimulateJob:
		return h.HandleSimulateJob(m.SimulateJob)
	case *livekit.WorkerMessage_Ping:
		return h.HandlePing(m.Ping)
	case *livekit.WorkerMessage_UpdateWorker:
		return h.HandleUpdateWorker(m.UpdateWorker)
	case *livekit.WorkerMessage_MigrateJob:
		return h.HandleMigrateJob(m.MigrateJob)
	case *livekit.WorkerMessage_CreateJobToken:
		return h.HandleCreateJobToken(m.CreateJobToken)
	default:
		return ErrUnknownWorkerSignal
	}
}

var _ WorkerSignalHandler = (*UnimplementedWorkerSignalHandler)(nil)

type UnimplementedWorkerSignalHandler struct{}

func (UnimplementedWorkerSignalHandler) HandleRegister(*livekit.RegisterWorkerRequest) error {
	return fmt.Errorf("%w: Register", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandleAvailability(*livekit.AvailabilityResponse) error {
	return fmt.Errorf("%w: Availability", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandleUpdateJob(*livekit.UpdateJobStatus) error {
	return fmt.Errorf("%w: UpdateJob", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandleSimulateJob(*livekit.SimulateJobRequest) error {
	return fmt.Errorf("%w: SimulateJob", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandlePing(*livekit.WorkerPing) error {
	return fmt.Errorf("%w: Ping", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandleUpdateWorker(*livekit.UpdateWorkerStatus) error {
	return fmt.Errorf("%w: UpdateWorker", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandleMigrateJob(*livekit.MigrateJobRequest) error {
	return fmt.Errorf("%w: MigrateJob", ErrUnimplementedWrorkerSignal)
}
func (UnimplementedWorkerSignalHandler) HandleCreateJobToken(*livekit.CreateJobTokenRequest) error {
	return fmt.Errorf("%w: CreateJobToken", ErrUnimplementedWrorkerSignal)
}

type WorkerPingHandler struct {
	UnimplementedWorkerSignalHandler
	conn SignalConn
}

func (h WorkerPingHandler) HandlePing(ping *livekit.WorkerPing) error {
	_, err := h.conn.WriteServerMessage(&livekit.ServerMessage{
		Message: &livekit.ServerMessage_Pong{
			Pong: &livekit.WorkerPong{
				LastTimestamp: ping.Timestamp,
				Timestamp:     time.Now().UnixMilli(),
			},
		},
	})
	return err
}

type WorkerRegistration struct {
	Protocol    WorkerProtocolVersion
	ID          string
	Version     string
	AgentID     string
	AgentName   string
	Namespace   string
	JobType     livekit.JobType
	Permissions *livekit.ParticipantPermission
	ClientIP    string
	Deployment  string

	// agent HTTP endpoints data plane
	Endpoints        []*livekit.AgentHttp_AgentEndpoint
	InstanceID       string
	EndpointSettings *livekit.AgentHttp_AgentEndpointSettings

	// KindDetails, when set by the server, are stamped onto the participant
	// join token minted for every job assigned to this worker (e.g. marking
	// hosted/cloud agents so they can be distinguished from self-hosted ones in
	// observability). This is server-controlled and never populated from the
	// worker's register request.
	KindDetails []livekit.ParticipantInfo_KindDetail
}

func MakeWorkerRegistration() WorkerRegistration {
	return WorkerRegistration{
		ID:       guid.New(guid.AgentWorkerPrefix),
		Protocol: CurrentProtocol,
	}
}

var _ WorkerSignalHandler = (*WorkerRegisterer)(nil)

// WorkerRegisterHandler takes a turn during a worker's registration: it reads the
// request, validates the part it owns, and fills in its part of the response and
// the registration. Returning an error fails the registration.
type WorkerRegisterHandler func(req *livekit.RegisterWorkerRequest, res *livekit.RegisterWorkerResponse, reg *WorkerRegistration) error

// EndpointRegisterHandler owns a worker's endpoint declaration: it validates the
// declaration and negotiates the data-plane settings. A registration declaring no
// endpoints passes through untouched.
func EndpointRegisterHandler(req *livekit.RegisterWorkerRequest, res *livekit.RegisterWorkerResponse, reg *WorkerRegistration) error {
	if len(req.GetEndpoints()) == 0 {
		return nil
	}
	// endpoints are addressed at /agents/{agent_name}/{deployment}/..., with the
	// name percent-encoded into that segment
	if req.GetAgentName() == "" {
		return errors.New("agent HTTP endpoints require an agent name")
	}
	if protoagent.IsReservedAgentName(req.GetAgentName()) {
		return fmt.Errorf("agent name %q is reserved and cannot serve HTTP endpoints", req.GetAgentName())
	}
	settings, err := endpoint.NegotiateSettings(req)
	if err != nil {
		return err
	}
	res.EndpointSettings = settings
	reg.EndpointSettings = settings
	return nil
}

type WorkerRegisterer struct {
	WorkerPingHandler
	serverInfo *livekit.ServerInfo
	deadline   time.Time
	handlers   []WorkerRegisterHandler

	registration WorkerRegistration
	registered   bool
}

func NewWorkerRegisterer(conn SignalConn, serverInfo *livekit.ServerInfo, base WorkerRegistration, handlers ...WorkerRegisterHandler) *WorkerRegisterer {
	return &WorkerRegisterer{
		WorkerPingHandler: WorkerPingHandler{conn: conn},
		serverInfo:        serverInfo,
		registration:      base,
		deadline:          time.Now().Add(RegisterTimeout),
		handlers:          handlers,
	}
}

func (h *WorkerRegisterer) Deadline() time.Time {
	return h.deadline
}

func (h *WorkerRegisterer) Registration() WorkerRegistration {
	return h.registration
}

func (h *WorkerRegisterer) Registered() bool {
	return h.registered
}

func (h *WorkerRegisterer) HandleRegister(req *livekit.RegisterWorkerRequest) error {
	if len(req.AgentName) > limits.MaxIdentifierLength || len(req.GetNamespace()) > limits.MaxIdentifierLength ||
		len(req.Version) > limits.MaxIdentifierLength || len(req.GetInstanceId()) > limits.MaxIdentifierLength {
		return errors.New("worker registration strings exceed limits")
	}

	if !livekit.IsJobType(req.GetType()) {
		return ErrUnknownJobType
	}

	if err := protoagent.ValidateDeployment(req.GetDeployment()); err != nil {
		return err
	}

	permissions := req.AllowedPermissions
	if permissions == nil {
		permissions = &livekit.ParticipantPermission{
			CanSubscribe:      true,
			CanPublish:        true,
			CanPublishData:    true,
			CanUpdateMetadata: true,
		}
	}

	h.registration.Version = req.Version
	h.registration.AgentName = req.AgentName
	h.registration.Namespace = req.GetNamespace()
	h.registration.JobType = req.GetType()
	h.registration.Permissions = permissions
	h.registration.Deployment = req.GetDeployment()
	h.registration.Endpoints = req.GetEndpoints()
	h.registration.InstanceID = req.GetInstanceId()

	res := &livekit.RegisterWorkerResponse{
		WorkerId:   h.registration.ID,
		ServerInfo: h.serverInfo,
	}
	for _, handle := range h.handlers {
		if err := handle(req, res, &h.registration); err != nil {
			return err
		}
	}
	h.registered = true

	_, err := h.conn.WriteServerMessage(&livekit.ServerMessage{
		Message: &livekit.ServerMessage_Register{Register: res},
	})
	return err
}

var _ WorkerSignalHandler = (*Worker)(nil)

type Worker struct {
	WorkerPingHandler
	WorkerRegistration

	apiKey    string
	apiSecret string
	logger    logger.Logger

	ctx    context.Context
	cancel context.CancelFunc
	closed chan struct{}

	mu        sync.Mutex
	load      float32
	status    livekit.WorkerStatus
	statusSeq uint64
	draining  bool

	runningJobs  map[livekit.JobID]*livekit.Job
	availability map[livekit.JobID]chan *livekit.AvailabilityResponse
	simulating   bool
}

func NewWorker(
	registration WorkerRegistration,
	apiKey string,
	apiSecret string,
	conn SignalConn,
	logger logger.Logger,
) *Worker {
	ctx, cancel := context.WithCancel(context.Background())

	return &Worker{
		WorkerPingHandler:  WorkerPingHandler{conn: conn},
		WorkerRegistration: registration,
		apiKey:             apiKey,
		apiSecret:          apiSecret,
		logger: logger.WithValues(
			"workerID", registration.ID,
			"agentName", registration.AgentName,
			"deployment", registration.Deployment,
			"agentID", registration.AgentID,
			"version", registration.Version,
			"jobType", registration.JobType.String(),
		),

		ctx:    ctx,
		cancel: cancel,
		closed: make(chan struct{}),

		runningJobs:  make(map[livekit.JobID]*livekit.Job),
		availability: make(map[livekit.JobID]chan *livekit.AvailabilityResponse),
	}
}

func (w *Worker) APIKey() string {
	return w.apiKey
}

func (w *Worker) Status() livekit.WorkerStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status
}

func (w *Worker) Load() float32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.load
}

func (w *Worker) Logger() logger.Logger {
	return w.logger
}

func (w *Worker) RunningJobs() map[livekit.JobID]*livekit.Job {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.runningJobs)
}

func (w *Worker) RunningJobCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.runningJobs)
}

func (w *Worker) GetJobState(jobID livekit.JobID) (*livekit.JobState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	j, ok := w.runningJobs[jobID]
	if !ok {
		return nil, ErrJobNotFound
	}
	return proto.CloneOf(j.State), nil
}

// AttachJob tracks a job the worker already runs as if AssignJob had assigned
// it here, so the worker handles its status updates and termination, and
// returns its state. The job keeps the StartedAt it was assigned with, which
// identifies the run. Like AssignJob, it does not route the job to the worker:
// that is the caller's.
func (w *Worker) AttachJob(job *livekit.Job) *livekit.JobState {
	job = proto.CloneOf(job)
	if job.State == nil {
		job.State = &livekit.JobState{}
	}
	now := time.Now().UnixNano()
	job.State.WorkerId = w.ID
	job.State.AgentId = w.AgentID
	job.State.UpdatedAt = advance(job.State.UpdatedAt, now)
	job.State.StartedAt = cmp.Or(job.State.StartedAt, now)
	job.State.Status = livekit.JobStatus_JS_RUNNING

	w.mu.Lock()
	defer w.mu.Unlock()
	w.runningJobs[livekit.JobID(job.Id)] = job
	return proto.CloneOf(job.State)
}

func (w *Worker) AssignJob(ctx context.Context, job *livekit.Job, hook AssignmentHook, asked func()) (*livekit.JobState, error) {
	if job.GetRoom() == nil {
		return nil, ErrInvalidJob
	}
	availCh := make(chan *livekit.AvailabilityResponse, 1)
	job = proto.CloneOf(job)
	jobID := livekit.JobID(job.Id)

	w.mu.Lock()
	if _, ok := w.availability[jobID]; ok {
		w.mu.Unlock()
		return nil, ErrDuplicateJobAssignment
	}

	w.availability[jobID] = availCh
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		delete(w.availability, jobID)
		w.mu.Unlock()
	}()

	if job.State == nil {
		job.State = &livekit.JobState{}
	}
	now := time.Now()
	job.State.WorkerId = w.ID
	job.State.AgentId = w.AgentID
	job.State.UpdatedAt = advance(job.State.UpdatedAt, now.UnixNano())
	// StartedAt identifies the attempt: after the one the request carries, the
	// job's previous attempt or its creation; see advance
	job.State.StartedAt = advance(job.State.StartedAt, now.UnixNano())
	job.State.Status = livekit.JobStatus_JS_RUNNING
	// a retry carries the previous attempt's times
	job.State.AcceptedAt, job.State.AssignedAt = 0, 0

	if _, err := w.conn.WriteServerMessage(&livekit.ServerMessage{Message: &livekit.ServerMessage_Availability{
		Availability: &livekit.AvailabilityRequest{Job: job},
	}}); err != nil {
		// the worker did not get the job, so another one can be asked
		return nil, fmt.Errorf("%w: %w", ErrWorkerClosed, err)
	}
	if asked != nil {
		asked()
	}

	timeout := time.NewTimer(AssignJobTimeout)
	defer timeout.Stop()

	// See handleAvailability for the response
	select {
	case res := <-availCh:
		if res.Terminate {
			// the attempt may have started past this node's clock; see advance
			job.State.EndedAt = advance(job.State.StartedAt, now.UnixNano())
			job.State.Status = livekit.JobStatus_JS_SUCCESS
			return job.State, nil
		}

		if !res.Available {
			return nil, ErrWorkerNotAvailable
		}
		// offset from StartedAt, which may be past this node's clock; see advance
		job.State.AcceptedAt = job.State.StartedAt + time.Since(now).Nanoseconds()

		job.State.ParticipantIdentity = res.ParticipantIdentity
		attributes := res.ParticipantAttributes
		if attributes == nil {
			attributes = make(map[string]string)
		}
		attributes[AgentNameAttributeKey] = w.AgentName
		attributes[JobAttemptAttributeKey] = FormatJobAttempt(jobID, JobAttempt(job.State))

		token, err := protoagent.BuildAgentToken(
			w.apiKey,
			w.apiSecret,
			job.Room.Name,
			res.ParticipantIdentity,
			res.ParticipantName,
			res.ParticipantMetadata,
			attributes,
			w.Permissions,
			w.KindDetails...,
		)
		if err != nil {
			w.logger.Errorw("failed to build agent token", err)
			return nil, err
		}

		send := func(a *livekit.JobAssignment) error {
			_, err := w.conn.WriteServerMessage(&livekit.ServerMessage{
				Message: &livekit.ServerMessage_Assignment{Assignment: a},
			})
			if err != nil {
				// the worker did not get the job, so another one can be asked
				return fmt.Errorf("%w: %w", ErrWorkerClosed, err)
			}
			return nil
		}
		if hook != nil {
			send = hook(send)
		}
		job.State.AssignedAt = job.State.StartedAt + time.Since(now).Nanoseconds()
		state := proto.CloneOf(job.State)

		// must be in runningJobs before the assignment is sent; stored as a copy because send reads job without w.mu.
		w.mu.Lock()
		w.runningJobs[jobID] = proto.CloneOf(job)
		w.mu.Unlock()

		if err := send(&livekit.JobAssignment{Job: job, Token: token}); err != nil {
			w.mu.Lock()
			delete(w.runningJobs, jobID)
			w.mu.Unlock()
			return nil, err
		}

		// TODO sweep jobs that are never started. We can't do this until all SDKs actually update the the JOB state

		return state, nil
	case <-timeout.C:
		return nil, ErrAvailabilityTimeout
	case <-w.ctx.Done():
		return nil, ErrWorkerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *Worker) TerminateJob(jobID livekit.JobID, reason rpc.JobTerminateReason) (*livekit.JobState, error) {
	w.mu.Lock()
	_, ok := w.runningJobs[jobID]
	w.mu.Unlock()

	if !ok {
		return nil, ErrJobNotFound
	}

	_, writeErr := w.conn.WriteServerMessage(&livekit.ServerMessage{Message: &livekit.ServerMessage_Termination{
		Termination: &livekit.JobTermination{
			JobId: string(jobID),
		},
	}})

	status := livekit.JobStatus_JS_SUCCESS
	errorStr := ""
	if reason == rpc.JobTerminateReason_AGENT_LEFT_ROOM {
		status = livekit.JobStatus_JS_FAILED
		errorStr = "agent worker left the room"
	}

	state, updateErr := w.UpdateJobStatus(&livekit.UpdateJobStatus{
		JobId:  string(jobID),
		Status: status,
		Error:  errorStr,
	})
	return state, multierr.Combine(writeErr, updateErr)
}

func (w *Worker) UpdateMetadata(metadata string) {
	w.logger.Debugw("worker metadata updated", nil, "metadata", metadata)
}

func (w *Worker) IsClosed() bool {
	select {
	case <-w.closed:
		return true
	default:
		return false
	}
}

func (w *Worker) Close() {
	w.mu.Lock()
	if w.IsClosed() {
		w.mu.Unlock()
		return
	}

	w.logger.Infow("closing worker", "workerID", w.ID, "jobType", w.JobType, "agentName", w.AgentName)

	close(w.closed)
	w.cancel()
	_ = w.conn.Close()
	w.mu.Unlock()
}

func (w *Worker) HandleAvailability(res *livekit.AvailabilityResponse) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	jobID := livekit.JobID(res.JobId)
	availCh, ok := w.availability[jobID]
	if !ok {
		w.logger.Warnw("received availability response for unknown job", nil, "jobID", jobID)
		return nil
	}

	availCh <- res
	delete(w.availability, jobID)

	return nil
}

func (w *Worker) HandleUpdateJob(update *livekit.UpdateJobStatus) error {
	_, err := w.UpdateJobStatus(update)
	if err != nil {
		// treating this as a debug message only
		// this can happen if the Room closes first, which would delete the agent dispatch
		// that would mark the job as successful. subsequent updates from the same worker
		// would not be able to find the same jobID.
		w.logger.Debugw("received job update for unknown job", "jobID", update.JobId)
	}
	return nil
}

func (w *Worker) UpdateJobStatus(update *livekit.UpdateJobStatus) (*livekit.JobState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	jobID := livekit.JobID(update.JobId)
	job, ok := w.runningJobs[jobID]
	if !ok {
		return nil, psrpc.NewErrorf(psrpc.NotFound, "received job update for unknown job")
	}

	now := time.Now()
	job.State.UpdatedAt = advance(job.State.UpdatedAt, now.UnixNano())

	if job.State.Status == livekit.JobStatus_JS_PENDING && update.Status != livekit.JobStatus_JS_PENDING {
		job.State.StartedAt = now.UnixNano()
	}

	job.State.Status = update.Status
	job.State.Error = update.Error

	if JobStatusIsEnded(update.Status) {
		// the attempt may have started past this node's clock; see advance
		job.State.EndedAt = advance(job.State.StartedAt, now.UnixNano())
		delete(w.runningJobs, jobID)

		w.logger.Infow("job ended", "jobID", update.JobId, "status", update.Status, "error", update.Error)
	}

	return proto.Clone(job.State).(*livekit.JobState), nil
}

func (w *Worker) HandleSimulateJob(simulate *livekit.SimulateJobRequest) error {
	if simulate.GetRoom() == nil {
		return ErrInvalidJob
	}
	w.mu.Lock()
	if w.simulating {
		w.mu.Unlock()
		// an error here would disconnect the worker; drop the request instead
		w.logger.Warnw("dropping job simulation, one is already in progress", nil)
		return nil
	}
	w.simulating = true
	w.mu.Unlock()
	jobType := livekit.JobType_JT_ROOM
	if simulate.Participant != nil {
		jobType = livekit.JobType_JT_PUBLISHER
	}

	job := &livekit.Job{
		Id:          guid.New(guid.AgentJobPrefix),
		Type:        jobType,
		Room:        simulate.Room,
		Participant: simulate.Participant,
		Namespace:   w.Namespace,
		AgentName:   w.AgentName,
	}

	go func() {
		defer func() { w.mu.Lock(); w.simulating = false; w.mu.Unlock() }()
		_, err := w.AssignJob(w.ctx, job, nil, nil)
		if err != nil {
			w.logger.Errorw("unable to simulate job", err, "jobID", job.Id)
		}
	}()

	return nil
}

func (w *Worker) HandleUpdateWorker(update *livekit.UpdateWorkerStatus) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	// status updates may interleave across connections; never regress newer state
	if seq := update.GetSeq(); seq != 0 {
		if seq <= w.statusSeq {
			return nil
		}
		w.statusSeq = seq
	}

	if status := update.Status; status != nil && w.status != *status {
		w.status = *status
		w.Logger().Debugw("worker status changed", "status", w.status)
	}
	w.load = update.GetLoad()
	if !(w.load >= 0) { // also if it is NaN
		w.load = 0 // then only the status tells if the worker has a place
	}
	w.draining = update.GetDraining()

	return nil
}

func (w *Worker) Draining() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.draining
}

func (w *Worker) HandleMigrateJob(req *livekit.MigrateJobRequest) error {
	// unimplemented
	return nil
}

// JobTokenAuthorizer decides the grants of a token a job asks for. It gets the
// job and the grants the job asked for, and returns the grants to sign, or an
// error that refuses the request.
type JobTokenAuthorizer func(job *livekit.Job, grants *auth.ClaimGrants) (*auth.ClaimGrants, error)

func (w *Worker) HandleCreateJobToken(req *livekit.CreateJobTokenRequest) error {
	return w.CreateJobToken(req, w.authorizeJobToken)
}

// CreateJobToken answers a job's request for a token, signed with the worker's
// key. The job must be one this worker runs. authorize, when not nil, decides
// the grants; without it the token carries the grants the job asked for. A
// refusal is sent as the response's error and leaves the connection open.
func (w *Worker) CreateJobToken(req *livekit.CreateJobTokenRequest, authorize JobTokenAuthorizer) error {
	res := &livekit.CreateJobTokenResponse{RequestId: req.RequestId}
	token, expiresAt, err := w.createJobToken(req, authorize)
	if err != nil {
		w.logger.Infow("job token refused", "jobID", req.JobId, "error", err)
		res.Error = err.Error()
	} else {
		res.Token = token
		res.ExpiresAt = expiresAt.Unix()
	}

	_, err = w.conn.WriteServerMessage(&livekit.ServerMessage{
		Message: &livekit.ServerMessage_CreateJobToken{CreateJobToken: res},
	})
	return err
}

func (w *Worker) createJobToken(req *livekit.CreateJobTokenRequest, authorize JobTokenAuthorizer) (string, time.Time, error) {
	w.mu.Lock()
	job, ok := w.runningJobs[livekit.JobID(req.JobId)]
	if ok {
		job = proto.CloneOf(job)
	}
	w.mu.Unlock()
	if !ok {
		return "", time.Time{}, errors.New("job is not running on this worker")
	}

	// A running job may request tokens after the worker's registration token expires.

	grants, err := protoagent.ParseJobTokenClaims(req.Claims)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("invalid claims: %w", err)
	}
	if authorize != nil {
		if grants, err = authorize(job, grants); err != nil {
			return "", time.Time{}, err
		}
	}

	token, expiresAt, err := protoagent.BuildJobToken(w.apiKey, w.apiSecret, grants)
	if err != nil {
		return "", time.Time{}, err
	}
	w.logger.Infow("job token issued", "jobID", job.Id, "identity", grants.Identity, "expiresAt", expiresAt)
	return token, expiresAt, nil
}

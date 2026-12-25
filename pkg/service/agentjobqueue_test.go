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

package service

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/agent/endpoint"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"
)

func newTestAgentHandler(t *testing.T) (*AgentHandler, rpc.AgentInternalClient) {
	localNode, err := routing.NewLocalNode(nil)
	require.NoError(t, err)
	bus := psrpc.NewLocalMessageBus()
	h, err := NewAgentHandler(&config.Config{}, localNode, bus,
		auth.NewSimpleKeyProvider("test", "verysecretsecret"), endpoint.NewRegistry(), NewEndpointScopes())
	require.NoError(t, err)
	client, err := rpc.NewAgentInternalClient(bus)
	require.NoError(t, err)
	t.Cleanup(func() {
		client.Close()
		h.Stop()
	})
	return h, client
}

// run runs a test with a clock that only advances when nothing happens.
func run(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
}

func newTestWorker(t *testing.T, h *AgentHandler, agentName string, status livekit.WorkerStatus) *agent.Worker {
	w := agent.NewWorker(agent.WorkerRegistration{ID: agentName, AgentName: agentName}, "", "", nil, logger.GetLogger())
	require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: &status}))
	h.registerWorker(w)
	return w
}

// Nothing is left of a job after it waited.
type jobCleanupTest struct {
	*AgentHandler
	t      *testing.T
	client rpc.AgentInternalClient
}

func newJobCleanupTest(t *testing.T) *jobCleanupTest {
	h, client := newTestAgentHandler(t)
	return &jobCleanupTest{AgentHandler: h, t: t, client: client}
}

func (h *jobCleanupTest) queued() (queues, waiting int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.jobQueues), len(h.waitingJobs)
}

// request requests a job that waits for the given time.
func (h *jobCleanupTest) request(id string, createdAt int64, wait time.Duration) <-chan error {
	done := make(chan error, 1)
	go func() {
		// the time of an offer is not used for waiting
		ctx, cancel := context.WithTimeout(context.Background(), agent.AssignJobTimeout+time.Second+wait)
		defer cancel()
		_, err := h.JobRequest(ctx, &livekit.Job{Id: id, AgentName: id, CreatedAt: createdAt, Room: &livekit.Room{}})
		done <- err
	}()
	synctest.Wait()
	_, waiting := h.queued()
	require.Equal(h.t, 1, waiting)
	return done
}

func (h *jobCleanupTest) terminate(id string) error {
	_, err := h.client.JobTerminate(context.Background(), id, &rpc.JobTerminateRequest{JobId: id})
	return err
}

func TestJobQueueCleanup(t *testing.T) {
	run(t, "a job that is cancelled", func(t *testing.T) {
		h := newJobCleanupTest(t)
		id := guid.New("AJ_") // the metrics are global
		require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
		done := h.request(id, time.Now().UnixNano(), time.Minute)
		require.NoError(t, h.terminate(id))
		code, _ := psrpc.GetErrorCode(<-done)
		require.Equal(t, psrpc.Canceled, code)
		counts, _ := queueMetrics(t, id)
		require.Equal(t, map[string]float64{"queued": 1, "cancelled": 1}, counts)
		queues, waiting := h.queued()
		require.Zero(t, queues)
		require.Zero(t, waiting)
		require.ErrorIs(t, h.terminate(id), psrpc.ErrNoResponse)
	})

	run(t, "a job that does not come back", func(t *testing.T) {
		h := newJobCleanupTest(t)
		require.Error(t, <-h.request("AJ_moved", time.Now().UnixNano(), 200*time.Millisecond))
		queues, waiting := h.queued()
		require.Equal(t, 1, queues, "it keeps its place for a while")
		require.Zero(t, waiting)

		// this node bids more for it than another node with a full worker
		w := newTestWorker(t, h.AgentHandler, "AJ_moved", livekit.WorkerStatus_WS_FULL)
		require.Greater(t,
			h.JobRequestAffinity(context.Background(), &livekit.Job{Id: "AJ_moved", AgentName: "AJ_moved"}),
			h.JobRequestAffinity(context.Background(), &livekit.Job{Id: "AJ_other", AgentName: "AJ_moved"}))

		require.Eventually(t, func() bool { queues, _ := h.queued(); return queues == 0 }, requestAgainTimeout+time.Second, 10*time.Millisecond)

		h.deregisterWorker(w)
		h.mu.Lock()
		defer h.mu.Unlock()
		require.Empty(t, h.workerCapacity)
	})

	run(t, "a job that comes back still has the answers of the workers", func(t *testing.T) {
		h := newJobCleanupTest(t)
		w := newTestWorker(t, h.AgentHandler, "AJ_answers", livekit.WorkerStatus_WS_FULL)
		defer h.deregisterWorker(w)
		done := h.request("AJ_answers", time.Now().UnixNano(), 200*time.Millisecond)
		require.Eventually(t, func() bool { queues, _ := h.queued(); return queues == 1 }, time.Second, time.Millisecond)
		h.mu.Lock()
		h.waitingJobs["AJ_answers"].asked[w] = workerAnswer{declines: 2}
		h.mu.Unlock()
		require.Error(t, <-done)
		h.mu.Lock()
		place := h.jobQueues[keyOfWorker(w)][0]
		away, refused := place.away, place.refusedByLocked(w)
		h.mu.Unlock()
		require.True(t, away)
		require.True(t, refused)
		require.Eventually(t, func() bool { queues, _ := h.queued(); return queues == 0 }, requestAgainTimeout+time.Second, 10*time.Millisecond)
	})

	run(t, "a job that is declined after its time ends at once and keeps its place", func(t *testing.T) {
		h := newJobCleanupTest(t)
		const id = "AJ_late"
		asked := make(chan struct{}, 2)
		conn := &fakeSignalConn{onWrite: func(*livekit.ServerMessage) { asked <- struct{}{} }}
		w := agent.NewWorker(agent.WorkerRegistration{ID: id, AgentName: id}, "", "", conn, logger.GetLogger())
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
		h.registerWorker(w)
		defer h.deregisterWorker(w)
		done := h.request(id, time.Now().UnixNano(), 300*time.Millisecond)
		<-asked
		require.NoError(t, w.HandleAvailability(&livekit.AvailabilityResponse{JobId: id}))
		require.Eventually(t, func() bool { queues, _ := h.queued(); return queues == 1 }, time.Second, time.Millisecond)
		h.workerMayTakeJobs(w)
		<-asked
		time.Sleep(500 * time.Millisecond)
		h.workerMayTakeJobs(w) // it could be asked again
		require.NoError(t, w.HandleAvailability(&livekit.AvailabilityResponse{JobId: id}))
		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(time.Second):
			require.Fail(t, "the request should end")
		}
		queues, _ := h.queued()
		require.Equal(t, 1, queues)
		require.Eventually(t, func() bool { queues, _ := h.queued(); return queues == 0 }, requestAgainTimeout+time.Second, 10*time.Millisecond)
	})

	run(t, "a job of an older client, which does not come back at once", func(t *testing.T) {
		h := newJobCleanupTest(t)
		require.Error(t, <-h.request("AJ_old", 0, 200*time.Millisecond))
		queues, _ := h.queued()
		require.Zero(t, queues)
	})

	run(t, "a job counts once in the metrics", func(t *testing.T) {
		h := newJobCleanupTest(t)
		id := guid.New("AJ_") // the metrics are global
		require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
		created := time.Now()
		require.Error(t, <-h.request(id, created.UnixNano(), 500*time.Millisecond))
		require.Error(t, <-h.request(id, created.UnixNano(), 100*time.Millisecond))
		waited := time.Since(created)
		require.Eventually(t, func() bool { queues, _ := h.queued(); return queues == 0 }, requestAgainTimeout+time.Second, 10*time.Millisecond)

		synctest.Wait()
		counts, waits := queueMetrics(t, id)
		require.Equal(t, map[string]float64{"queued": 1, "moved": 1}, counts)
		require.EqualValues(t, 1, waits.GetSampleCount())
		// from the first request until the place was given up
		require.Greater(t, waits.GetSampleSum(), float64((waited + requestAgainTimeout - 100*time.Millisecond).Milliseconds()))
	})
}

func TestJobQueueMetricsOfCancelledOffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newJobCleanupTest(t)
		id := guid.New("AJ_") // the metrics are global
		require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
		done := h.request(id, time.Now().UnixNano(), time.Minute)
		asked := false
		conn := &fakeSignalConn{onWrite: func(*livekit.ServerMessage) { asked = true }}
		w := agent.NewWorker(agent.WorkerRegistration{ID: id, AgentName: id}, "", "", conn, logger.GetLogger())
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
		h.registerWorker(w)
		h.workerMayTakeJobs(w)
		synctest.Wait()
		require.True(t, asked)
		require.NoError(t, h.terminate(id))
		require.Error(t, <-done)
		synctest.Wait()
		counts, _ := queueMetrics(t, id)
		require.Equal(t, map[string]float64{"queued": 1, "cancelled": 1}, counts)
	})
}

// queueMetrics returns the metrics of the jobs for an agent: how many there were
// of each status, and how long they waited.
func queueMetrics(t *testing.T, agentName string) (counts map[string]float64, waits *dto.Histogram) {
	families, err := promclient.DefaultGatherer.Gather()
	require.NoError(t, err)
	counts = make(map[string]float64)
	for _, family := range families {
		for _, m := range family.Metric {
			labels := make(map[string]string)
			for _, l := range m.Label {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["agent_name"] != agentName {
				continue
			}
			switch family.GetName() {
			case "livekit_agent_job_queued_total":
				counts[labels["status"]] = m.Counter.GetValue()
			case "livekit_agent_job_queue_wait_ms":
				waits = m.Histogram
			}
		}
	}
	return counts, waits
}

// A worker is not kept free for a job that is requested again if it does not want it.
func TestJobQueueRefusedJobIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, refused := range []bool{false, true} {
			h, _ := newTestAgentHandler(t)
			w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
			away := newWaitingJob(&livekit.Job{Id: "AJ_away", CreatedAt: 1}, nil)
			away.away = true
			if refused {
				away.asked[w] = workerAnswer{declines: 2}
			}
			next := newWaitingJob(&livekit.Job{Id: "AJ_next", CreatedAt: 2}, nil)
			next.stop = time.Now().Add(time.Minute)

			key := keyOfWorker(w)
			h.mu.Lock()
			h.jobQueues[key] = jobQueue{away, next}
			h.offerWaitingJobsLocked(key)
			require.Equal(t, refused, next.offered == w)
			h.offerAnsweredLocked(next)
			h.mu.Unlock()

			back := newWaitingJob(&livekit.Job{Id: "AJ_away", CreatedAt: 1}, nil)
			affinity := h.JobRequestAffinity(context.Background(), &livekit.Job{Id: "AJ_away", AgentName: "agent"})
			require.Equal(t, !refused, affinity == homeAffinity, "the worker is only kept free if it may want the job")
			h.enqueueJob(key, back)
			require.Equal(t, refused, back.refusedByLocked(w))
		}
	})
}

// A worker is asked for a job that it refused if it is kept free for another one.
func TestJobQueueRefusedJobBeforeAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
		stop := time.Now().Add(time.Minute)
		refused := newWaitingJob(&livekit.Job{Id: "AJ_refused", CreatedAt: 1}, nil)
		refused.asked[w] = workerAnswer{declines: 2}
		refused.stop = stop
		away := newWaitingJob(&livekit.Job{Id: "AJ_away", CreatedAt: 2}, nil)
		away.away = true
		next := newWaitingJob(&livekit.Job{Id: "AJ_next", CreatedAt: 3}, nil)
		next.stop = stop

		key := keyOfWorker(w)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.jobQueues[key] = jobQueue{refused, away, next}
		h.offerWaitingJobsLocked(key)
		require.Equal(t, w, refused.offered)
		require.Nil(t, next.offered)
		h.offerAnsweredLocked(refused)
	})
}

// The node that runs a job bids highest for it, in case its response was lost.
func TestJobQueueAffinityOfRunningJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_FULL)
		h.jobToWorker["AJ_running"] = w
		affinity := h.JobRequestAffinity(context.Background(), &livekit.Job{Id: "AJ_running", AgentName: "agent"})
		require.EqualValues(t, homeAffinity, affinity)
	})
}

// A node bids highest for a job that waited there only if a free place is left for it.
func TestJobQueueAffinityOfWaitingJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
		bids := func() (highest []bool) {
			for _, id := range []string{"AJ_0", "AJ_1", "AJ_2"} {
				affinity := h.JobRequestAffinity(context.Background(), &livekit.Job{Id: id, AgentName: "agent"})
				require.Greater(t, affinity, float32(2e-6), "a worker is free")
				highest = append(highest, affinity == homeAffinity)
			}
			return highest
		}
		var jobs jobQueue
		for i, id := range []livekit.JobID{"AJ_0", "AJ_1", "AJ_2"} {
			jobs = append(jobs, &waitingJob{id: id, createdAt: int64(i)})
		}
		h.mu.Lock()
		h.jobQueues[keyOfWorker(w)] = jobs
		h.mu.Unlock()
		require.Equal(t, []bool{true, false, false}, bids())

		h.mu.Lock()
		h.workerCapacity[w].taken = 2
		h.mu.Unlock()
		require.Equal(t, []bool{true, true, false}, bids())

		h.mu.Lock()
		jobs[0].away = true
		h.mu.Unlock()
		require.Equal(t, []bool{true, true, true}, bids(), "a job that is away may go to another node")

		h.mu.Lock()
		h.workerCapacity[w].paused = true
		h.mu.Unlock()
		require.Equal(t, []bool{false, false, false}, bids(), "the worker has just declined a job because it is full")

		h.mu.Lock()
		jobs[1].asked = map[*agent.Worker]workerAnswer{w: {declines: 2}}
		h.mu.Unlock()
		require.Equal(t, float32(2e-6), h.JobRequestAffinity(context.Background(), &livekit.Job{Id: "AJ_1", AgentName: "agent"}),
			"another node may have a worker that wants the job")
	})
}

// A worker that is full declines a job, so one that does not answer has refused it.
func TestJobQueueNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
		j := newWaitingJob(&livekit.Job{Id: "AJ_job"}, nil)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.workerCapacity[w].unsettled = true // one of its jobs has just started
		for range 2 {
			h.jobDeclinedLocked(j, w, agent.ErrWorkerNotAvailable)
		}
		require.False(t, j.refusedByLocked(w))
		for range 2 {
			h.jobDeclinedLocked(j, w, agent.ErrAvailabilityTimeout)
		}
		require.True(t, j.refusedByLocked(w))
	})
}

// A worker that is known not to want a job may still have many places when it
// declines that job again.
func TestJobQueueRefusedJobKeepsPlaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
		h.mu.Lock()
		defer h.mu.Unlock()
		c := h.workerCapacity[w]
		c.taken = 5
		refused := newWaitingJob(&livekit.Job{Id: "AJ_refused"}, nil)
		refused.asked[w] = workerAnswer{declines: 2}
		h.jobDeclinedLocked(refused, w, agent.ErrWorkerNotAvailable)
		require.Equal(t, 5, c.taken)
		h.jobDeclinedLocked(newWaitingJob(&livekit.Job{Id: "AJ_new"}, nil), w, agent.ErrWorkerNotAvailable)
		require.Zero(t, c.taken)
	})
}

// When a job of a worker ends, its declines only count as those of a full worker if
// it took no other job after them.
func TestJobQueueDeclinesWhenJobEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tookNone := range []bool{false, true} {
			h, _ := newTestAgentHandler(t)
			var w *agent.Worker
			conn := &fakeSignalConn{onWrite: func(msg *livekit.ServerMessage) {
				if msg.GetAvailability().GetJob().GetId() == "AJ_job" {
					require.NoError(t, w.HandleAvailability(&livekit.AvailabilityResponse{JobId: "AJ_job", Available: true}))
				}
			}}
			registration := agent.WorkerRegistration{ID: "worker", AgentName: "agent", Permissions: &livekit.ParticipantPermission{}}
			w = agent.NewWorker(registration, "test", "verysecretsecret", conn, logger.GetLogger())
			require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
			h.registerWorker(w)
			_, err := h.JobRequest(context.Background(), &livekit.Job{Id: "AJ_job", AgentName: "agent", Room: &livekit.Room{}})
			require.NoError(t, err)

			refused := newWaitingJob(&livekit.Job{Id: "AJ_refused"}, nil)
			refused.stop = time.Now().Add(time.Minute)
			refused.asked[w] = workerAnswer{declines: 2}
			h.mu.Lock()
			h.jobQueues[keyOfWorker(w)] = jobQueue{refused}
			if tookNone {
				h.workerCapacity[w].taken = 0
			}
			h.mu.Unlock()
			require.NoError(t, (&agentHandlerWorker{h, w}).HandleUpdateJob(&livekit.UpdateJobStatus{JobId: "AJ_job", Status: livekit.JobStatus_JS_SUCCESS}))
			h.mu.Lock()
			stillRefused := refused.refusedByLocked(w)
			h.mu.Unlock()
			require.Equal(t, !tookNone, stillRefused)
		}
	})
}

// An offer that is never sent must not block the worker.
func TestJobQueueOfferNotSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
		var jobs []*waitingJob
		for _, id := range []string{"AJ_first", "AJ_next"} {
			j := newWaitingJob(&livekit.Job{Id: id}, nil)
			j.stop = time.Now().Add(time.Minute)
			h.enqueueJob(keyOfWorker(w), j)
			jobs = append(jobs, j)
		}
		require.Equal(t, w, jobs[0].offered)
		require.Nil(t, jobs[1].offered)
		h.dequeueJob(keyOfWorker(w), jobs[0]) // cancelled right now
		require.Equal(t, w, jobs[1].offered)
	})
}

// A worker that did not answer its last offer is only asked if there is no other one.
func TestJobQueueSilentWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		offers := make(chan string, 100)
		register := func(id string, load float32) *agent.Worker {
			conn := &fakeSignalConn{onWrite: func(msg *livekit.ServerMessage) {
				if msg.GetAvailability() != nil {
					offers <- id
				}
			}}
			registration := agent.WorkerRegistration{ID: id, AgentName: "agent", Permissions: &livekit.ParticipantPermission{}}
			w := agent.NewWorker(registration, "test", "verysecretsecret", conn, logger.GetLogger())
			require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum(), Load: load}))
			h.registerWorker(w)
			return w
		}
		ctx, cancel := context.WithCancel(context.Background())
		var requests sync.WaitGroup
		request := func(id string) {
			requests.Go(func() {
				_, _ = h.JobRequest(ctx, &livekit.Job{Id: id, AgentName: "agent", Room: &livekit.Room{}})
			})
		}
		defer requests.Wait()
		defer cancel()

		silent := register("silent", 0)
		h.mu.Lock()
		h.jobDeclinedLocked(newWaitingJob(&livekit.Job{Id: "AJ_first"}, nil), silent, agent.ErrAvailabilityTimeout)
		h.mu.Unlock()
		h.workerMayTakeJobs(silent)

		// it does not get all jobs at once, others may take them soon
		for i := range 5 {
			go func() {
				ctx, cancel := context.WithTimeout(ctx, offerTurn/2)
				defer cancel()
				_, _ = h.JobRequest(ctx, &livekit.Job{Id: fmt.Sprintf("AJ_%d", i), AgentName: "agent", Room: &livekit.Room{}})
			}()
		}
		synctest.Wait()
		require.Len(t, offers, 1)
		time.Sleep(offerTurn / 2)
		synctest.Wait()
		require.Empty(t, h.jobQueues)
		for len(offers) > 0 { // the next one can be offered before it ends
			<-offers
		}

		other := register("other", 0.99)
		queued := newWaitingJob(&livekit.Job{Id: "AJ_queued"}, nil)
		queued.stop = time.Now().Add(time.Minute)
		h.enqueueJob(keyOfWorker(silent), queued)
		require.Equal(t, other, queued.offered)
		h.dequeueJob(keyOfWorker(silent), queued)

		request("AJ_job")
		require.Equal(t, "other", <-offers)
		require.NoError(t, other.HandleAvailability(&livekit.AvailabilityResponse{JobId: "AJ_job"}))
		require.Equal(t, "silent", <-offers) // nobody else is left for it
		h.deregisterWorker(other)

		request("AJ_next")
		require.Equal(t, "silent", <-offers) // it may only ignore the last one
		require.NoError(t, silent.HandleAvailability(&livekit.AvailabilityResponse{JobId: "AJ_job", Available: true}))
		require.Eventually(t, func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return !h.workerCapacity[silent].isSilent()
		}, time.Second, time.Millisecond)

		h.mu.Lock()
		defer h.mu.Unlock()
		j := newWaitingJob(&livekit.Job{Id: "AJ_last"}, nil)
		h.jobDeclinedLocked(j, silent, agent.ErrAvailabilityTimeout)
		require.True(t, h.workerCapacity[silent].isSilent())
		h.jobDeclinedLocked(j, silent, agent.ErrWorkerNotAvailable)
		require.False(t, h.workerCapacity[silent].isSilent(), "a decline is an answer")
	})
}

// A worker with many places is asked for several jobs at the same time.
func TestJobQueueOffersAreSentInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		var sent []string
		conn := &fakeSignalConn{onWrite: func(msg *livekit.ServerMessage) {
			if len(sent) == 0 {
				time.Sleep(10 * time.Millisecond) // the others could pass it now
			}
			sent = append(sent, msg.GetAvailability().Job.Id)
		}}
		w := agent.NewWorker(agent.WorkerRegistration{ID: "worker", AgentName: "agent"}, "", "", conn, logger.GetLogger())
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_FULL.Enum()}))
		h.registerWorker(w)
		ctx, cancel := context.WithCancel(context.Background())
		var requests sync.WaitGroup
		defer requests.Wait()
		defer cancel()
		want := []string{"AJ_0", "AJ_1", "AJ_2"}
		for i, id := range want {
			requests.Go(func() {
				_, _ = h.JobRequest(ctx, &livekit.Job{Id: id, AgentName: "agent", CreatedAt: int64(i + 1), Room: &livekit.Room{}})
			})
		}
		synctest.Wait()

		h.mu.Lock()
		h.workerCapacity[w].taken = 3
		h.mu.Unlock()
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
		h.workerMayTakeJobs(w)
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, want, sent)
	})
}

// A worker that declines many jobs in a row has no place, although it reports that it
// is available. This happens if the application limits the jobs of a worker.
func TestJobQueueWorkerSeemsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		var asked []string
		var w *agent.Worker
		conn := &fakeSignalConn{onWrite: func(msg *livekit.ServerMessage) {
			job := msg.GetAvailability().GetJob()
			asked = append(asked, job.Id)
			go func() { _ = w.HandleAvailability(&livekit.AvailabilityResponse{JobId: job.Id}) }()
		}}
		w = agent.NewWorker(agent.WorkerRegistration{ID: "worker", AgentName: "agent"}, "", "", conn, logger.GetLogger())
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
		h.registerWorker(w)
		bid := func() float32 {
			return h.JobRequestAffinity(context.Background(), &livekit.Job{Id: "AJ_new", AgentName: "agent"})
		}
		free := bid()

		ctx, cancel := context.WithCancel(context.Background())
		var requests sync.WaitGroup
		defer requests.Wait()
		defer cancel()
		for i := range 20 {
			requests.Go(func() {
				_, _ = h.JobRequest(ctx, &livekit.Job{Id: fmt.Sprintf("AJ_%d", i), AgentName: "agent", CreatedAt: int64(i + 1), Room: &livekit.Room{}})
			})
			synctest.Wait()
		}
		require.Equal(t, []string{"AJ_0", "AJ_1", "AJ_2", "AJ_3", "AJ_4"}, asked)
		require.Equal(t, float32(1e-6), bid(), "another node may have a free worker")
		time.Sleep(3*declinedJobPause + time.Millisecond)
		synctest.Wait()
		require.Equal(t, []string{"AJ_5", "AJ_6", "AJ_7"}, asked[5:], "it may refuse only some jobs")

		asked = nil
		h.workerIsFull(w)
		h.workerMayTakeJobs(w)
		synctest.Wait()
		require.Len(t, asked, 5)
		require.Equal(t, "AJ_0", asked[0])
		time.Sleep(declinedJobPause - time.Millisecond/2)
		synctest.Wait()
		require.Len(t, asked, 5, "the last pause before the report does not end this one")
		require.Equal(t, float32(1e-6), bid())

		h.mu.Lock()
		h.jobTakenLocked(w, h.workerCapacity[w])
		h.mu.Unlock()
		require.Equal(t, free, bid(), "it has a place again")
	})
}

// If a worker takes a job, it had a place when it declined others shortly before.
func TestJobQueueKnownRefusals(t *testing.T) {
	h, _ := newTestAgentHandler(t)
	w := newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_AVAILABLE)
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.workerCapacity[w]
	var jobs jobQueue
	for i := range 10 {
		jobs = append(jobs, newWaitingJob(&livekit.Job{Id: fmt.Sprintf("AJ_%d", i)}, nil))
	}
	decline := func(jobs ...*waitingJob) {
		for _, j := range jobs {
			j.askLocked(w, c)
			h.jobDeclinedLocked(j, w, agent.ErrWorkerNotAvailable)
		}
	}
	report := func() {
		h.jobQueues = make(map[workerKey]jobQueue) // makes no offers
		h.workerMayTakeJobsLocked(w, c)
		h.jobQueues[keyOfWorker(w)] = jobs
	}

	report()
	decline(jobs[:4]...)
	jobs[4].askLocked(w, c)
	jobs[4].offered = w // no answer yet
	h.jobTakenLocked(w, c)
	jobs[4].offered = nil
	report()
	decline(jobs[:4]...)
	require.Zero(t, c.declined)
	decline(jobs[4:9]...)
	require.True(t, c.seemsFull())

	h.jobTakenLocked(w, c) // the place may be free only since then
	report()
	decline(jobs[4:9]...)
	require.True(t, c.seemsFull())
}

// Any answer shows that a worker does not hang.
func TestJobQueueSilentWorkerAnswers(t *testing.T) {
	for name, answer := range map[string]*livekit.AvailabilityResponse{
		"it takes the job":    {Available: true},
		"it declines the job": {},
		"it ends the job":     {Terminate: true},
	} {
		run(t, name, func(t *testing.T) {
			h, _ := newTestAgentHandler(t)
			var w *agent.Worker
			conn := &fakeSignalConn{onWrite: func(msg *livekit.ServerMessage) {
				if job := msg.GetAvailability().GetJob(); job != nil {
					go func() {
						_ = w.HandleAvailability(&livekit.AvailabilityResponse{
							JobId: job.Id, Available: answer.Available, Terminate: answer.Terminate,
						})
					}()
				}
			}}
			registration := agent.WorkerRegistration{ID: "worker", AgentName: "agent", Permissions: &livekit.ParticipantPermission{}}
			w = agent.NewWorker(registration, "test", "verysecretsecret", conn, logger.GetLogger())
			require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
			h.registerWorker(w)
			h.mu.Lock()
			h.workerCapacity[w].silentUntil = time.Now() // its trial is due
			h.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = h.JobRequest(ctx, &livekit.Job{Id: "AJ_trial", AgentName: "agent", Room: &livekit.Room{}})
			h.mu.Lock()
			defer h.mu.Unlock()
			require.False(t, h.workerCapacity[w].isSilent())
		})
	}
}

// A job that was declined by the first worker is in the queue while the next one is
// asked, so that newer jobs do not pass it.
func TestJobQueueSecondWorkerIsAskedFromQueue(t *testing.T) {
	test := func(t *testing.T, terminates bool) {
		h, _ := newTestAgentHandler(t)
		require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
		agentName := guid.New("agent-") // the metrics are global
		status := livekit.WorkerStatus_WS_AVAILABLE
		asked := make(chan *agent.Worker, 2)
		for _, id := range []string{"1", "2"} {
			conn := &fakeSignalConn{}
			w := agent.NewWorker(agent.WorkerRegistration{ID: id, AgentName: agentName}, "", "", conn, logger.GetLogger())
			conn.onWrite = func(*livekit.ServerMessage) { asked <- w }
			require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: &status}))
			h.registerWorker(w)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = h.JobRequest(ctx, &livekit.Job{Id: "AJ_job", AgentName: agentName, Room: &livekit.Room{}})
		}()
		first := <-asked
		require.NoError(t, first.HandleAvailability(&livekit.AvailabilityResponse{JobId: "AJ_job"}))
		second := <-asked
		require.NotSame(t, first, second)
		h.mu.Lock()
		require.Len(t, h.jobQueues[keyOfWorker(first)], 1)
		h.mu.Unlock()

		if terminates {
			require.NoError(t, second.HandleAvailability(&livekit.AvailabilityResponse{JobId: "AJ_job", Terminate: true}))
			<-done
			counts, _ := queueMetrics(t, agentName)
			require.Empty(t, counts, "it did not have to wait")
			return
		}

		// only now it has to wait
		counts, _ := queueMetrics(t, agentName)
		require.Empty(t, counts)
		require.NoError(t, second.HandleAvailability(&livekit.AvailabilityResponse{JobId: "AJ_job"}))
		require.Eventually(t, func() bool {
			counts, _ = queueMetrics(t, agentName)
			return counts["queued"] == 1
		}, time.Second, time.Millisecond)
		cancel()
		<-done
	}
	run(t, "and ends the job", func(t *testing.T) { test(t, true) })
	run(t, "and declines it", func(t *testing.T) { test(t, false) })
}

// The client can request a job again if its request expired while a worker was asked.
func TestJobQueueRequestExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newTestAgentHandler(t)
		status := livekit.WorkerStatus_WS_AVAILABLE
		conn := &fakeSignalConn{onWrite: func(*livekit.ServerMessage) {}} // no answer
		w := agent.NewWorker(agent.WorkerRegistration{ID: "agent", AgentName: "agent"}, "", "", conn, logger.GetLogger())
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: &status}))
		h.registerWorker(w)

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := h.JobRequest(ctx, &livekit.Job{Id: "AJ_expired", AgentName: "agent", CreatedAt: time.Now().UnixNano(), Room: &livekit.Room{}})
		code, _ := psrpc.GetErrorCode(err)
		require.Equal(t, psrpc.DeadlineExceeded, code)
	})
}

type fakeSignalConn struct {
	agent.SignalConn
	onWrite func(*livekit.ServerMessage)
	err     error
}

func (c *fakeSignalConn) WriteServerMessage(msg *livekit.ServerMessage) (int, error) {
	c.onWrite(msg)
	return 0, c.err
}

// A job can still be terminated after its first worker disconnected during the assignment.
func TestJobTerminateAfterBrokenAssignment(t *testing.T) {
	const id = "AJ_job"
	terminate := func(client rpc.AgentInternalClient) (livekit.JobStatus, error) {
		res, err := client.JobTerminate(context.Background(), id, &rpc.JobTerminateRequest{JobId: id})
		return res.GetState().GetStatus(), err
	}
	// start requests a job that waits after its first worker has disconnected.
	start := func(t *testing.T) (*AgentHandler, rpc.AgentInternalClient, func(onTerminate func()) *agent.Worker, <-chan error) {
		h, client := newTestAgentHandler(t)
		register := func(workerID string, breaks bool, onTerminate func()) *agent.Worker {
			var w *agent.Worker
			conn := &fakeSignalConn{}
			conn.onWrite = func(msg *livekit.ServerMessage) {
				switch msg.Message.(type) {
				case *livekit.ServerMessage_Availability:
					require.NoError(t, w.HandleAvailability(&livekit.AvailabilityResponse{JobId: id, Available: true}))
				case *livekit.ServerMessage_Assignment:
					if breaks {
						h.deregisterWorker(w)
						conn.err = net.ErrClosed
					}
				case *livekit.ServerMessage_Termination:
					onTerminate()
				}
			}
			registration := agent.WorkerRegistration{ID: workerID, AgentName: "agent", Permissions: &livekit.ParticipantPermission{}}
			w = agent.NewWorker(registration, "test", "verysecretsecret", conn, logger.GetLogger())
			require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
			h.registerWorker(w)
			return w
		}
		register("first", true, nil)
		done := make(chan error, 1)
		go func() {
			_, err := h.JobRequest(context.Background(), &livekit.Job{Id: id, AgentName: "agent", Room: &livekit.Room{}})
			done <- err
		}()
		require.Eventually(t, func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return len(h.workers) == 0 && len(h.jobQueues) == 1
		}, time.Second, time.Millisecond)
		return h, client, func(onTerminate func()) *agent.Worker { return register("second", false, onTerminate) }, done
	}

	run(t, "while it waits", func(t *testing.T) {
		_, client, _, done := start(t)
		status, err := terminate(client)
		require.NoError(t, err)
		require.Equal(t, livekit.JobStatus_JS_CANCELLED, status)
		require.Error(t, <-done)
		_, err = terminate(client)
		require.ErrorIs(t, err, psrpc.ErrNoResponse)
	})

	run(t, "while another worker runs it", func(t *testing.T) {
		h, client, registerSecond, done := start(t)
		terminated := false
		registerSecond(func() { terminated = true })
		require.NoError(t, <-done)
		_, err := terminate(client)
		require.NoError(t, err)
		require.True(t, terminated)
		_, err = terminate(client)
		require.ErrorIs(t, err, psrpc.ErrNoResponse)
		require.Empty(t, h.jobToWorker)
	})

	run(t, "not after its worker has disconnected", func(t *testing.T) {
		h, client, registerSecond, done := start(t)
		second := registerSecond(nil)
		require.NoError(t, <-done)
		h.deregisterWorker(second)
		_, err := terminate(client)
		require.ErrorIs(t, err, psrpc.ErrNoResponse)
		require.Empty(t, h.jobToWorker)
	})
}

// A job that is cancelled while the assignment is sent ends on the worker.
func TestJobCancelledWhenAssigned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, client := newTestAgentHandler(t)
		const id = "AJ_job"
		var w *agent.Worker
		var cancelled *rpc.JobTerminateResponse
		terminated := false
		conn := &fakeSignalConn{onWrite: func(msg *livekit.ServerMessage) {
			switch msg.Message.(type) {
			case *livekit.ServerMessage_Availability:
				require.NoError(t, w.HandleAvailability(&livekit.AvailabilityResponse{JobId: id, Available: true}))
			case *livekit.ServerMessage_Assignment:
				var err error
				cancelled, err = client.JobTerminate(context.Background(), id, &rpc.JobTerminateRequest{JobId: id})
				require.NoError(t, err)
			case *livekit.ServerMessage_Termination:
				terminated = true
			}
		}}
		registration := agent.WorkerRegistration{ID: "worker", AgentName: "agent", Permissions: &livekit.ParticipantPermission{}}
		w = agent.NewWorker(registration, "test", "verysecretsecret", conn, logger.GetLogger())
		require.NoError(t, w.HandleUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()}))
		h.registerWorker(w)

		_, err := h.JobRequest(context.Background(), &livekit.Job{Id: id, AgentName: "agent", Room: &livekit.Room{}})
		require.ErrorIs(t, err, errJobCancelled)
		require.Equal(t, livekit.JobStatus_JS_CANCELLED, cancelled.GetState().GetStatus())
		require.True(t, terminated)
		h.mu.Lock()
		defer h.mu.Unlock()
		require.Empty(t, h.jobToWorker)
	})
}

// The end of a request does not affect a newer request for the same job.
func TestJobQueueOverlappingRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, client := newTestAgentHandler(t)
		newTestWorker(t, h, "agent", livekit.WorkerStatus_WS_FULL)
		job := &livekit.Job{Id: "AJ_job", AgentName: "agent", CreatedAt: time.Now().UnixNano(), Room: &livekit.Room{}}
		request := func() (cancel context.CancelFunc, done chan error) {
			ctx, cancel := context.WithCancel(context.Background())
			done = make(chan error, 1)
			before := h.waitingJob("AJ_job")
			go func() {
				_, err := h.JobRequest(ctx, job)
				done <- err
			}()
			require.Eventually(t, func() bool { return h.waitingJob("AJ_job") != before }, time.Second, time.Millisecond)
			return cancel, done
		}
		endFirst, first := request()
		endSecond, second := request()
		defer endSecond()
		endFirst()
		require.Error(t, <-first)

		_, err := client.JobTerminate(context.Background(), "AJ_job", &rpc.JobTerminateRequest{JobId: "AJ_job"})
		require.NoError(t, err)
		select {
		case err := <-second:
			require.Error(t, err)
		case <-time.After(time.Second):
			require.Fail(t, "the second request cannot be cancelled")
		}
	})
}

func (h *AgentHandler) waitingJob(id livekit.JobID) *waitingJob {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waitingJobs[id]
}

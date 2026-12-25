package agent_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/agent/endpoint"
	"github.com/livekit/livekit-server/pkg/agent/testutils"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/protocol/utils/must"
	"github.com/livekit/psrpc"
)

func TestAgent(t *testing.T) {
	testAgentName := "test_agent"
	t.Run("dispatched jobs are assigned to a worker", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		worker := server.SimulateAgentWorker()
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)
		jobAssignments := worker.JobAssignments.Observe()

		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  testAgentName,
		}
		// registration is async and the job topic is subscribed after the register response, so retry until a worker is there
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, err := client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job)
			assert.NoError(c, err)
		}, 5*time.Second, 50*time.Millisecond)

		select {
		case a := <-jobAssignments.Events():
			require.EqualValues(t, job.Id, a.Job.Id)
			v, err := auth.ParseAPIToken(a.Token)
			require.NoError(t, err)
			_, claims, err := v.Verify(server.TestAPISecret)
			require.NoError(t, err)
			require.Equal(t, testAgentName, claims.Attributes[agent.AgentNameAttributeKey])
		case <-time.After(time.Second):
			require.Fail(t, "job assignment timeout")
		}
	})

	t.Run("the token of an assigned job names the job's attempt", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		worker := server.SimulateAgentWorker()
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)
		jobAssignments := worker.JobAssignments.Observe()

		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  testAgentName,
		}
		var res *rpc.JobRequestResponse
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var err error
			res, err = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job)
			assert.NoError(c, err)
		}, 5*time.Second, 50*time.Millisecond)

		var a *livekit.JobAssignment
		select {
		case a = <-jobAssignments.Events():
		case <-time.After(time.Second):
			require.Fail(t, "job assignment timeout")
		}
		v, err := auth.ParseAPIToken(a.Token)
		require.NoError(t, err)
		_, claims, err := v.Verify(server.TestAPISecret)
		require.NoError(t, err)

		// the room knows the attempt by the StartedAt of the state it is answered with
		jobID, attempt, ok := agent.ParseJobAttempt(claims.Attributes[agent.JobAttemptAttributeKey])
		require.True(t, ok)
		require.EqualValues(t, job.Id, jobID)
		require.NotZero(t, attempt)
		require.Equal(t, agent.JobAttempt(res.State), attempt)
	})

	t.Run("an attempt follows the one its job request carries, whatever the clock", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		worker := server.SimulateAgentWorker()
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)
		jobAssignments := worker.JobAssignments.Observe()

		// the previous attempt started, and its state was last written, on a node
		// whose clock is ahead of this one
		previous := time.Now().Add(time.Hour).UnixNano()
		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  testAgentName,
			State:      &livekit.JobState{StartedAt: previous, UpdatedAt: previous, AcceptedAt: previous, AssignedAt: previous},
		}
		var res *rpc.JobRequestResponse
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var err error
			res, err = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job)
			assert.NoError(c, err)
		}, 5*time.Second, 50*time.Millisecond)
		require.Greater(t, res.State.StartedAt, previous)
		require.Greater(t, res.State.UpdatedAt, previous, "the assignment is a later version of the job's state")
		require.Greater(t, res.State.AcceptedAt, res.State.StartedAt, "the accept is this attempt's")
		require.GreaterOrEqual(t, res.State.AssignedAt, res.State.AcceptedAt)

		var a *livekit.JobAssignment
		select {
		case a = <-jobAssignments.Events():
		case <-time.After(time.Second):
			require.Fail(t, "job assignment timeout")
		}
		v, err := auth.ParseAPIToken(a.Token)
		require.NoError(t, err)
		_, claims, err := v.Verify(server.TestAPISecret)
		require.NoError(t, err)
		_, attempt, ok := agent.ParseJobAttempt(claims.Attributes[agent.JobAttemptAttributeKey])
		require.True(t, ok)
		require.Equal(t, agent.JobAttempt(res.State), attempt, "the token names the attempt the room is answered with")
	})

	t.Run("an attempt that started past this node's clock ends after it started", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		// the worker ends the job as soon as it is offered
		var worker *testutils.AgentWorker
		worker = server.SimulateAgentWorker(testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
			worker.SendAvailability(&livekit.AvailabilityResponse{JobId: r.Job.Id, Terminate: true})
		}))
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)

		previous := time.Now().Add(time.Hour).UnixNano()
		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  testAgentName,
			State:      &livekit.JobState{StartedAt: previous, UpdatedAt: previous},
		}
		var res *rpc.JobRequestResponse
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var err error
			res, err = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job)
			assert.NoError(c, err)
		}, 5*time.Second, 50*time.Millisecond)

		require.Equal(t, livekit.JobStatus_JS_SUCCESS, res.State.Status)
		require.Greater(t, res.State.StartedAt, previous)
		require.Greater(t, res.State.EndedAt, res.State.StartedAt)
	})

	t.Run("a launched job carries the dispatch's thread", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		rpcClient := must.Get(rpc.NewAgentInternalClient(bus))
		registered := must.Get(rpcClient.SubscribeWorkerRegistered(context.Background(), agent.DefaultHandlerNamespace))
		defer registered.Close()

		worker := server.SimulateAgentWorker()
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)
		select {
		case <-registered.Channel():
		case <-time.After(time.Second):
			require.Fail(t, "registration timeout")
		}

		client := must.Get(agent.NewAgentClient(bus, agent.Config{}))
		t.Cleanup(func() { _ = client.Stop() })

		threadID := guid.New(guid.AgentThreadPrefix)
		var launched []*livekit.Job
		client.LaunchJob(context.Background(), &agent.JobRequest{
			JobType:              livekit.JobType_JT_ROOM,
			Room:                 &livekit.Room{},
			AgentName:            testAgentName,
			ThreadId:             threadID,
			ThreadSessionChannel: livekit.ThreadSessionChannel_TSC_SMS,
		}).ForEach(func(job *livekit.Job) { launched = append(launched, job) })
		require.Len(t, launched, 1)
		require.Equal(t, threadID, launched[0].ThreadId)
		require.Equal(t, livekit.ThreadSessionChannel_TSC_SMS, launched[0].ThreadSessionChannel)

		jobs := worker.Jobs()
		require.Len(t, jobs, 1)
		require.Equal(t, threadID, jobs[0].ThreadId)
		require.Equal(t, livekit.ThreadSessionChannel_TSC_SMS, jobs[0].ThreadSessionChannel)
	})

	t.Run("dispatch burst does not wait for the CheckEnabled timeout", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		rpcClient := must.Get(rpc.NewAgentInternalClient(bus))
		registered := must.Get(rpcClient.SubscribeWorkerRegistered(context.Background(), agent.DefaultHandlerNamespace))
		defer registered.Close()

		worker := server.SimulateAgentWorker(testutils.WithJobLoad(testutils.NewStableJobLoad(0)))
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)
		select {
		case <-registered.Channel():
		case <-time.After(time.Second):
			require.Fail(t, "registration timeout")
		}

		client := must.Get(agent.NewAgentClient(bus, agent.Config{}))
		t.Cleanup(func() { _ = client.Stop() })

		const jobCount = 60 // more than the client's 50 pool workers
		start := time.Now()
		for range jobCount {
			go client.LaunchJob(context.Background(), &agent.JobRequest{
				JobType:   livekit.JobType_JT_ROOM,
				Room:      &livekit.Room{},
				AgentName: testAgentName,
			})
		}
		require.Eventually(t, func() bool {
			return len(worker.Jobs()) == jobCount
		}, 2*agent.CheckEnabledTimeout, 10*time.Millisecond)
		require.Less(t, time.Since(start), 2*time.Second)
	})
}

func TestJobRequestWaitsForWorker(t *testing.T) {
	testAgentName := "wait_agent"

	t.Run("job is assigned when a new worker registers while waiting", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		// Register a worker that rejects all availability requests so that
		// selectWorkerWeightedByLoad exhausts it and JobRequest enters the
		// wait-for-notification path.
		rejectWorker := server.SimulateAgentWorker(testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
			r.Reject()
		}))
		rejectWorker.Register(testAgentName, livekit.JobType_JT_ROOM)
		declined := rejectWorker.AvailabilityRequests.Observe()
		defer declined.Stop()

		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  testAgentName,
		}

		done := make(chan *rpc.JobRequestResponse, 1)
		errCh := make(chan error, 1)
		go func() {
			// Retry until the worker's topic is subscribed.
			var resp *rpc.JobRequestResponse
			var lastErr error
			for i := 0; i < 100; i++ {
				// long enough for the server to wait, see AgentHandler.JobRequest
				resp, lastErr = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job,
					psrpc.WithRequestTimeout(20*time.Second))
				if lastErr == nil {
					done <- resp
					return
				}
				// If topic not subscribed yet, psrpc returns NotFound or
				// Unavailable ("no response from servers") — retry.
				code, _ := psrpc.GetErrorCode(lastErr)
				if code != psrpc.NotFound && code != psrpc.Unavailable {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			errCh <- lastErr
		}()

		// Once the only worker has declined, the request waits.
		select {
		case <-declined.Events():
		case <-time.After(5 * time.Second):
			t.Fatal("the job was never offered to the rejecting worker")
		}

		// Register an available worker — the notification should wake the waiter.
		worker := server.SimulateAgentWorker(testutils.WithJobLoad(testutils.NewStableJobLoad(0)))
		worker.Register(testAgentName, livekit.JobType_JT_ROOM)

		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, livekit.JobStatus_JS_RUNNING, resp.State.Status)
		case err := <-errCh:
			require.NoError(t, err, "job request should succeed after available worker registered")
		case <-time.After(10 * time.Second):
			require.Fail(t, "job request should have been assigned after worker registered")
		}
	})

	t.Run("job request times out when no worker becomes available", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		// Register a worker that rejects all jobs.
		rejectWorker := server.SimulateAgentWorker(testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
			r.Reject()
		}))
		rejectWorker.Register(testAgentName, livekit.JobType_JT_ROOM)

		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  testAgentName,
		}

		start := time.Now()
		var err error
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			// 13 s leaves the server about 2 s to wait before its last offer
			_, err = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job,
				psrpc.WithRequestTimeout(13*time.Second))
			// Keep retrying until the topic is subscribed and the request goes through.
			// psrpc answers NotFound or Unavailable until then.
			code, ok := psrpc.GetErrorCode(err)
			if ok && (code == psrpc.NotFound || code == psrpc.Unavailable) {
				assert.Fail(c, "topic not subscribed yet")
			}
		}, 10*time.Second, 50*time.Millisecond)
		elapsed := time.Since(start)

		// ResourceExhausted, not DeadlineExceeded: the server answers before the
		// request expires, so the caller knows that no worker took the job.
		code, _ := psrpc.GetErrorCode(err)
		require.Equal(t, psrpc.ResourceExhausted, code, "got: %v", err)
		require.GreaterOrEqual(t, elapsed, 1500*time.Millisecond, "should have waited before timing out")
	})
}

func TestLaunchJobWaitsForFirstWorker(t *testing.T) {
	// Tests LaunchJob end-to-end (not the low-level RPC). Verifies that the
	// discovery gate does not silently drop a dispatch when no worker has
	// connected yet (scale-from-zero).
	const agentName = "scale_zero_agent"
	bus := psrpc.NewLocalMessageBus()
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)

	client := must.Get(agent.NewAgentClient(bus, agent.Config{
		JobQueueTimeout: 10 * time.Second,
	}))
	t.Cleanup(func() { _ = client.Stop() })

	launched := make(chan *livekit.Job, 1)
	start := time.Now()
	go func() {
		client.LaunchJob(context.Background(), &agent.JobRequest{
			JobType:   livekit.JobType_JT_ROOM,
			Room:      &livekit.Room{},
			AgentName: agentName,
		}).ForEach(func(job *livekit.Job) {
			launched <- job
		})
	}()

	// Let the first request fail with Unavailable, as no worker is registered yet.
	time.Sleep(300 * time.Millisecond)

	// Register the first matching worker. The client retries Unavailable with
	// backoff, so its next request finds the worker.
	worker := server.SimulateAgentWorker(testutils.WithJobLoad(testutils.NewStableJobLoad(0)))
	worker.Register(agentName, livekit.JobType_JT_ROOM)

	select {
	case job := <-launched:
		require.NotNil(t, job)
		require.GreaterOrEqual(t, time.Since(start), time.Second, "the job should come from a retry")
	case <-time.After(8 * time.Second):
		t.Fatal("LaunchJob should have dispatched after first worker registered")
	}
}

func testBatchJobRequest(t require.TestingT, batchSize int, totalJobs int, client rpc.AgentInternalClient, workers []*testutils.AgentWorker) <-chan struct{} {
	var assigned atomic.Uint32
	done := make(chan struct{})
	for _, w := range workers {
		assignments := w.JobAssignments.Observe()
		go func() {
			defer assignments.Stop()
			for {
				select {
				case <-done:
				case <-assignments.Events():
					if assigned.Inc() == uint32(totalJobs) {
						close(done)
					}
				}
			}
		}()
	}

	// wait for agent registration
	time.Sleep(100 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < totalJobs; i += batchSize {
		wg.Add(1)
		go func(start int) {
			defer wg.Done()
			for j := start; j < start+batchSize && j < totalJobs; j++ {
				job := &livekit.Job{
					Id:         guid.New(guid.AgentJobPrefix),
					DispatchId: guid.New(guid.AgentDispatchPrefix),
					Type:       livekit.JobType_JT_ROOM,
					Room:       &livekit.Room{},
					AgentName:  "test",
				}
				_, err := client.JobRequest(context.Background(), "test", agent.RoomAgentTopic, job)
				require.NoError(t, err)
			}
		}(i)
	}
	wg.Wait()

	return done
}

func TestAgentLoadBalancing(t *testing.T) {
	t.Run("jobs are distributed normally with baseline worker load", func(t *testing.T) {
		totalWorkers := 5
		totalJobs := 100

		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		t.Cleanup(client.Close)
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		agents := make([]*testutils.AgentWorker, totalWorkers)
		for i := range totalWorkers {
			agents[i] = server.SimulateAgentWorker(
				testutils.WithLabel(fmt.Sprintf("agent-%d", i)),
				testutils.WithJobLoad(testutils.NewStableJobLoad(0.01)),
			)
			agents[i].Register("test", livekit.JobType_JT_ROOM)
		}

		select {
		case <-testBatchJobRequest(t, 10, totalJobs, client, agents):
		case <-time.After(time.Second):
			require.Fail(t, "job assignment timeout")
		}

		jobCount := make(map[string]int)
		for _, w := range agents {
			jobCount[w.Label] = len(w.Jobs())
		}

		// check that jobs are distributed normally
		for i := range totalWorkers {
			label := fmt.Sprintf("agent-%d", i)
			require.GreaterOrEqual(t, jobCount[label], 0)
			require.Less(t, jobCount[label], 35) // three std deviations from the mean is 32
		}
	})

	t.Run("jobs are distributed with variable and overloaded worker load", func(t *testing.T) {
		totalWorkers := 4
		totalJobs := 15

		bus := psrpc.NewLocalMessageBus()

		client := must.Get(rpc.NewAgentInternalClient(bus))
		t.Cleanup(client.Close)
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		agents := make([]*testutils.AgentWorker, totalWorkers)
		for i := range totalWorkers {
			label := fmt.Sprintf("agent-%d", i)
			if i%2 == 0 {
				// make sure we have some workers that can accept jobs
				agents[i] = server.SimulateAgentWorker(testutils.WithLabel(label))
			} else {
				agents[i] = server.SimulateAgentWorker(testutils.WithLabel(label), testutils.WithDefaultWorkerLoad(0.9))
			}
			agents[i].Register("test", livekit.JobType_JT_ROOM)
		}

		select {
		case <-testBatchJobRequest(t, 1, totalJobs, client, agents):
		case <-time.After(time.Second):
			require.Fail(t, "job assignment timeout")
		}

		jobCount := make(map[string]int)
		for _, w := range agents {
			jobCount[w.Label] = len(w.Jobs())
		}

		for i := range totalWorkers {
			label := fmt.Sprintf("agent-%d", i)

			if i%2 == 0 {
				require.GreaterOrEqual(t, jobCount[label], 2)
			} else {
				require.Equal(t, 0, jobCount[label])
			}
			require.GreaterOrEqual(t, jobCount[label], 0)
		}
	})
}

func TestJobTerminateReleasesJob(t *testing.T) {
	const agentName = "test_agent"

	// starts a server with a worker whose job request topic is registered
	newWorker := func(t *testing.T) (rpc.AgentInternalClient, *testutils.AgentWorker) {
		bus := psrpc.NewLocalMessageBus()
		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		registered := must.Get(client.SubscribeWorkerRegistered(context.Background(), agent.DefaultHandlerNamespace))
		defer registered.Close()

		worker := server.SimulateAgentWorker()
		worker.Register(agentName, livekit.JobType_JT_ROOM)
		select {
		case <-registered.Channel():
		case <-time.After(time.Second):
			require.Fail(t, "registration timeout")
		}
		return client, worker
	}

	// assigns a job, then terminates it as Room.RemoveParticipant does when
	// the agent participant leaves
	runJob := func(t *testing.T, client rpc.AgentInternalClient) *livekit.Job {
		job := &livekit.Job{
			Id:         guid.New(guid.AgentJobPrefix),
			DispatchId: guid.New(guid.AgentDispatchPrefix),
			Type:       livekit.JobType_JT_ROOM,
			Room:       &livekit.Room{},
			AgentName:  agentName,
		}
		_, err := client.JobRequest(context.Background(), agentName, agent.RoomAgentTopic, job)
		require.NoError(t, err)

		res, err := client.JobTerminate(context.Background(), job.Id, &rpc.JobTerminateRequest{
			JobId:  job.Id,
			Reason: rpc.JobTerminateReason_AGENT_LEFT_ROOM,
		})
		require.NoError(t, err)
		require.Equal(t, livekit.JobStatus_JS_FAILED, res.State.Status)
		return job
	}

	// no server should still be handling JobTerminate for the job
	requireReleased := func(t *testing.T, client rpc.AgentInternalClient, job *livekit.Job) {
		_, err := client.JobTerminate(context.Background(), job.Id, &rpc.JobTerminateRequest{JobId: job.Id}, psrpc.WithRequestTimeout(500*time.Millisecond))
		require.ErrorIs(t, err, psrpc.ErrNoResponse)
	}

	t.Run("worker does not report job status", func(t *testing.T) {
		// workers are not required to report job status after a termination
		// (e.g. agents-js does not currently send UpdateJobStatus), and a
		// worker disconnect does not release jobs that are no longer running
		client, worker := newWorker(t)
		job := runJob(t, client)
		require.NoError(t, worker.Close())
		requireReleased(t, client, job)
	})

	t.Run("worker reports ended status after termination", func(t *testing.T) {
		client, worker := newWorker(t)
		job := runJob(t, client)
		worker.SendUpdateJob(&livekit.UpdateJobStatus{
			JobId:  job.Id,
			Status: livekit.JobStatus_JS_SUCCESS,
		})

		// worker messages are handled in order, so the pong confirms the
		// update was handled
		pongs := worker.WorkerPongs.Observe()
		defer pongs.Stop()
		worker.SendPing(&livekit.WorkerPing{})
		select {
		case <-pongs.Events():
		case <-time.After(time.Second):
			require.Fail(t, "pong timeout")
		}

		require.NoError(t, worker.Close())
		requireReleased(t, client, job)
	})
}

func TestConnectionClosedOnDispatchError(t *testing.T) {
	t.Run("connection closed when unknown message type received", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		// register agent
		worker := server.SimulateAgentWorker()
		worker.Register("test_agent", livekit.JobType_JT_ROOM)
		responses := worker.RegisterWorkerResponses.Observe()
		select {
		case <-responses.Events():
			// registered
		case <-time.After(time.Second):
			require.Fail(t, "registration timeout")
		}
		responses.Stop()

		// send invalid message (nil Message field triggers ErrUnknownWorkerSignal)
		worker.SendMessage(&livekit.WorkerMessage{Message: nil})

		select {
		case <-worker.Closed():
			// connection closed
		case <-time.After(time.Second):
			require.Fail(t, "connection should have been closed after dispatch error")
		}
	})
}

func TestDrainConnectionsDoesNotDeadlock(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			bus := psrpc.NewLocalMessageBus()
			server := testutils.NewTestServer(bus)
			t.Cleanup(server.Close)

			worker := server.SimulateAgentWorker()
			worker.Register("drain_agent", livekit.JobType_JT_ROOM)
			responses := worker.RegisterWorkerResponses.Observe()
			select {
			case <-responses.Events():
			case <-time.After(time.Second):
				require.Fail(t, "registration timeout")
			}
			responses.Stop()

			// the register response is sent before the handler adds the worker, so a drain right
			// after it can miss the worker; drain again until it is closed, a deadlocked drain never returns
			require.Eventually(t, func() bool {
				server.DrainConnections(time.Millisecond, force)
				select {
				case <-worker.Closed():
					return true
				default:
					return false
				}
			}, 5*time.Second, 10*time.Millisecond, "worker should be closed after drain without deadlock")
		})
	}
}

func TestJobTerminateHandlerReleased(t *testing.T) {
	const jobCount = 50

	requestJobs := func(t *testing.T, client rpc.AgentInternalClient, agentName func(i int) string) []string {
		jobIDs := make([]string, jobCount)
		errs := make([]error, jobCount)
		var wg sync.WaitGroup
		for i := range jobCount {
			job := &livekit.Job{
				Id:         guid.New(guid.AgentJobPrefix),
				DispatchId: guid.New(guid.AgentDispatchPrefix),
				Type:       livekit.JobType_JT_ROOM,
				Room:       &livekit.Room{},
				AgentName:  agentName(i),
			}
			jobIDs[i] = job.Id
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = client.JobRequest(context.Background(), job.AgentName, agent.RoomAgentTopic, job)
			}()
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		return jobIDs
	}

	// the server reads the ping only after registering the worker's job request topic.
	waitRegistered := func(t *testing.T, w *testutils.AgentWorker, agentName string) {
		pongs := w.WorkerPongs.Observe()
		defer pongs.Stop()
		w.Register(agentName, livekit.JobType_JT_ROOM)
		w.SendPing(&livekit.WorkerPing{Timestamp: time.Now().UnixMilli()})
		select {
		case <-pongs.Events():
		case <-time.After(5 * time.Second):
			require.Fail(t, "registration timeout")
		}
	}

	// any response means a JobTerminate handler is still registered.
	countAnswered := func(client rpc.AgentInternalClient, jobIDs []string) int32 {
		var answered atomic.Int32
		var wg sync.WaitGroup
		for _, id := range jobIDs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := client.JobTerminate(context.Background(), id, &rpc.JobTerminateRequest{JobId: id}, psrpc.WithRequestTimeout(200*time.Millisecond))
				if !errors.Is(err, psrpc.ErrRequestTimedOut) && !errors.Is(err, psrpc.ErrNoResponse) {
					answered.Inc()
				}
			}()
		}
		wg.Wait()
		return answered.Load()
	}

	// handlers are released as the server processes the worker's messages; a leaked one never is.
	requireHandlersReleased := func(t *testing.T, client rpc.AgentInternalClient, jobIDs []string) {
		var answered int32
		require.Eventually(t, func() bool {
			answered = countAnswered(client, jobIDs)
			return answered == 0
		}, 10*time.Second, 100*time.Millisecond, "jobs with leaked JobTerminate handlers: %d", answered)
	}

	t.Run("job fails on assignment", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()
		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		var worker *testutils.AgentWorker
		worker = server.SimulateAgentWorker(testutils.WithJobAssignmentHandler(func(j *livekit.Job) testutils.JobLoad {
			worker.SendUpdateJob(&livekit.UpdateJobStatus{JobId: j.Id, Status: livekit.JobStatus_JS_FAILED})
			return testutils.NewStableJobLoad(0)
		}))
		waitRegistered(t, worker, "fail_agent")

		jobIDs := requestJobs(t, client, func(int) string { return "fail_agent" })

		requireHandlersReleased(t, client, jobIDs)
	})

	t.Run("worker disconnects on assignment", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()
		client := must.Get(rpc.NewAgentInternalClient(bus))
		server := testutils.NewTestServer(bus)
		t.Cleanup(server.Close)

		agentName := func(i int) string { return fmt.Sprintf("disconnect_agent_%d", i) }
		for i := range jobCount {
			var worker *testutils.AgentWorker
			worker = server.SimulateAgentWorker(testutils.WithJobAssignmentHandler(func(j *livekit.Job) testutils.JobLoad {
				worker.Close()
				return nil
			}))
			waitRegistered(t, worker, agentName(i))
		}

		jobIDs := requestJobs(t, client, agentName)

		requireHandlersReleased(t, client, jobIDs)
	})
}

// waitForFullWorker registers a worker that declines every job for agentName and
// returns once its job topic answers. Such a worker makes job requests wait.
func waitForFullWorker(t *testing.T, server *testutils.TestServer, client rpc.AgentInternalClient, agentName string) {
	worker := server.SimulateAgentWorker(testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
		r.Reject()
	}))
	worker.Register(agentName, livekit.JobType_JT_ROOM)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := client.JobRequest(context.Background(), agentName, agent.RoomAgentTopic, &livekit.Job{
			Id:        guid.New(guid.AgentJobPrefix),
			Type:      livekit.JobType_JT_ROOM,
			Room:      &livekit.Room{},
			AgentName: agentName,
		}, psrpc.WithRequestTimeout(2*time.Second))
		code, _ := psrpc.GetErrorCode(err)
		assert.Equal(c, psrpc.ResourceExhausted, code)
	}, 5*time.Second, 50*time.Millisecond)
}

func TestJobRequestAnswersBeforeRequestExpires(t *testing.T) {
	const agentName = "full_agent"
	bus := psrpc.NewLocalMessageBus()
	client := must.Get(rpc.NewAgentInternalClient(bus))
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)
	waitForFullWorker(t, server, client, agentName)

	// With 14 s, the server can wait about 3 s and still leave AssignJobTimeout
	// for a last offer. It must answer ResourceExhausted, which the caller can
	// retry, and not let the request expire with DeadlineExceeded, which it cannot.
	start := time.Now()
	_, err := client.JobRequest(context.Background(), agentName, agent.RoomAgentTopic, &livekit.Job{
		Id:        guid.New(guid.AgentJobPrefix),
		Type:      livekit.JobType_JT_ROOM,
		Room:      &livekit.Room{},
		AgentName: agentName,
	}, psrpc.WithRequestTimeout(14*time.Second))
	elapsed := time.Since(start)

	code, _ := psrpc.GetErrorCode(err)
	require.Equal(t, psrpc.ResourceExhausted, code, "got %v", err)
	require.GreaterOrEqual(t, elapsed, 2*time.Second, "the server should have waited")
	require.Less(t, elapsed, 14*time.Second-agent.AssignJobTimeout/2, "the server should leave time for a last offer")
}

func TestLaunchJobDoesNotBlockOtherAgents(t *testing.T) {
	const busyAgent, freeAgent = "busy_agent", "free_agent"
	bus := psrpc.NewLocalMessageBus()
	rpcClient := must.Get(rpc.NewAgentInternalClient(bus))
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)
	waitForFullWorker(t, server, rpcClient, busyAgent)

	free := server.SimulateAgentWorker()
	free.Register(freeAgent, livekit.JobType_JT_ROOM)

	// A short budget keeps the server-side waits from outliving the test for long.
	client := must.Get(agent.NewAgentClient(bus, agent.Config{JobQueueTimeout: 5 * time.Second}))
	t.Cleanup(func() { _ = client.Stop() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// More waiting jobs than a pool of 50 requests would let through.
	for range 60 {
		client.LaunchJob(ctx, &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: busyAgent})
	}
	time.Sleep(500 * time.Millisecond)

	launched := make(chan *livekit.Job, 1)
	start := time.Now()
	go client.LaunchJob(ctx, &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: freeAgent}).
		ForEach(func(job *livekit.Job) { launched <- job })

	select {
	case job := <-launched:
		require.Equal(t, freeAgent, job.AgentName)
		require.Less(t, time.Since(start), 3*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("a job for a free agent waited behind jobs for a busy agent")
	}
}

func TestLaunchJobTerminatesJobAssignedAfterCancel(t *testing.T) {
	const agentName = "cancel_agent"
	bus := psrpc.NewLocalMessageBus()
	rpcClient := must.Get(rpc.NewAgentInternalClient(bus))
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)
	waitForFullWorker(t, server, rpcClient, agentName)

	// The server waits about 6 s with this budget, long enough for the steps below.
	client := must.Get(agent.NewAgentClient(bus, agent.Config{JobQueueTimeout: 5 * time.Second}))
	t.Cleanup(func() { _ = client.Stop() })
	ctx, cancel := context.WithCancel(context.Background())

	var launched atomic.Int32
	done := make(chan struct{})
	go func() {
		client.LaunchJob(ctx, &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: agentName}).
			ForEach(func(*livekit.Job) { launched.Inc() })
		close(done)
	}()

	// the job now waits on the server; the room closes
	time.Sleep(500 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("LaunchJob should end when its context ends")
	}
	require.Zero(t, launched.Load())

	// The server is still waiting, so a worker that frees up gets the job. The
	// client must take it back, else an agent joins a room that is gone.
	worker := server.SimulateAgentWorker()
	terminations := worker.JobTerminations.Observe()
	defer terminations.Stop()
	worker.Register(agentName, livekit.JobType_JT_ROOM)

	select {
	case <-terminations.Events():
	case <-time.After(10 * time.Second):
		t.Fatal("a job assigned after its launch was cancelled should be terminated")
	}
}

func TestLaunchJobSkipsJobTypesWithoutWorkers(t *testing.T) {
	// Every join launches participant jobs for every dispatch. An agent that
	// only takes room jobs must not have them requested until the queue times
	// out: that is wasted load, and the dispatch would count as unfinished.
	const agentName = "room_only_agent"
	bus := psrpc.NewLocalMessageBus()
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)

	// A registration resets the client's discovery, so let it happen first.
	registered := must.Get(must.Get(rpc.NewAgentInternalClient(bus)).SubscribeWorkerRegistered(context.Background(), agent.DefaultHandlerNamespace))
	defer registered.Close()
	worker := server.SimulateAgentWorker()
	worker.Register(agentName, livekit.JobType_JT_ROOM)
	select {
	case <-registered.Channel():
	case <-time.After(time.Second):
		t.Fatal("registration timeout")
	}

	client := must.Get(agent.NewAgentClient(bus, agent.Config{JobQueueTimeout: time.Minute}))
	t.Cleanup(func() { _ = client.Stop() })

	var roomJobs atomic.Int32
	require.Eventually(t, func() bool {
		client.LaunchJob(context.Background(), &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: agentName}).
			ForEach(func(*livekit.Job) { roomJobs.Inc() })
		return roomJobs.Load() > 0
	}, 5*time.Second, 100*time.Millisecond)

	// wait for the discovery that the launch started to complete
	require.Eventually(t, func() bool { return agent.DiscoveryCurrent(client) }, agent.CheckEnabledTimeout+2*time.Second, 50*time.Millisecond)

	launchParticipantJob := func() int32 {
		var n atomic.Int32
		client.LaunchJob(context.Background(), &agent.JobRequest{
			JobType:     livekit.JobType_JT_PARTICIPANT,
			Room:        &livekit.Room{},
			Participant: &livekit.ParticipantInfo{Identity: "caller"},
			AgentName:   agentName,
		}).ForEach(func(*livekit.Job) { n.Inc() })
		return n.Load()
	}

	start := time.Now()
	require.Zero(t, launchParticipantJob())
	require.Less(t, time.Since(start), time.Second, "the participant job should not be requested at all")

	// A registration of another agent makes the discovery stale. The job
	// waits for the next discovery rather than going out and retrying.
	// Discovery reports job types per node, so the other agent takes room jobs
	// too: a participant worker on this node would enable that type for all.
	server.SimulateAgentWorker().Register("other_agent", livekit.JobType_JT_ROOM)
	require.Eventually(t, func() bool { return !agent.DiscoveryCurrent(client) }, 5*time.Second, 10*time.Millisecond)
	start = time.Now()
	require.Zero(t, launchParticipantJob())
	require.Less(t, time.Since(start), agent.CheckEnabledTimeout+2*time.Second, "the participant job should not be retried")
}

func TestLaunchJobWithNegativeQueueTimeoutDoesNotWait(t *testing.T) {
	const agentName = "no_queue_agent"
	bus := psrpc.NewLocalMessageBus()
	rpcClient := must.Get(rpc.NewAgentInternalClient(bus))
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)
	server.SimulateAgentWorker().Register(agentName, livekit.JobType_JT_ROOM)
	waitForFullWorker(t, server, rpcClient, "full_"+agentName)

	client := must.Get(agent.NewAgentClient(bus, agent.Config{JobQueueTimeout: -time.Second}))
	t.Cleanup(func() { _ = client.Stop() })
	launch := func(name string) int32 {
		var n atomic.Int32
		client.LaunchJob(context.Background(), &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: name}).
			ForEach(func(*livekit.Job) { n.Inc() })
		return n.Load()
	}

	// a worker is free: the job gets its single attempt
	require.EqualValues(t, 1, launch(agentName))

	// no worker is free: the job fails without waiting or retrying
	start := time.Now()
	require.Zero(t, launch("full_"+agentName))
	require.Less(t, time.Since(start), 2*time.Second, "the job should not wait or retry")
}

func TestJobRequestDoesNotReofferDeclinedJob(t *testing.T) {
	const agentName = "picky_agent"
	bus := psrpc.NewLocalMessageBus()
	client := must.Get(rpc.NewAgentInternalClient(bus))
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)

	var offers atomic.Int32
	picky := server.SimulateAgentWorker(testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
		offers.Inc()
		r.Reject()
	}))
	picky.Register(agentName, livekit.JobType_JT_ROOM)

	// Another agent's worker reports its status often, and each report wakes
	// the waiting request.
	chatty := server.SimulateAgentWorker()
	chatty.Register("chatty_agent", livekit.JobType_JT_ROOM)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				chatty.SendUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum()})
			}
		}
	}()

	var err error
	require.Eventually(t, func() bool {
		offers.Store(0)
		job := &livekit.Job{Id: guid.New(guid.AgentJobPrefix), Type: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: agentName}
		// 14 s lets the server wait about 3 s, through many status reports
		_, err = client.JobRequest(context.Background(), agentName, agent.RoomAgentTopic, job, psrpc.WithRequestTimeout(14*time.Second))
		code, _ := psrpc.GetErrorCode(err)
		return code != psrpc.Unavailable && code != psrpc.NotFound
	}, 30*time.Second, 50*time.Millisecond)

	code, _ := psrpc.GetErrorCode(err)
	require.Equal(t, psrpc.ResourceExhausted, code, "got %v", err)
	require.EqualValues(t, 1, offers.Load(), "the worker declined the job, it should not get it again")
}

func TestLaunchJobWaitsForAgentMissingFromDiscovery(t *testing.T) {
	// Discovery found other agents but not this one: it may have no workers yet,
	// so its job is still requested until one registers.
	const agentName = "late_agent"
	bus := psrpc.NewLocalMessageBus()
	server := testutils.NewTestServer(bus)
	t.Cleanup(server.Close)
	// A registration resets the client's discovery, so let it happen first.
	registered := must.Get(must.Get(rpc.NewAgentInternalClient(bus)).SubscribeWorkerRegistered(context.Background(), agent.DefaultHandlerNamespace))
	defer registered.Close()
	server.SimulateAgentWorker().Register("early_agent", livekit.JobType_JT_ROOM)
	select {
	case <-registered.Channel():
	case <-time.After(time.Second):
		t.Fatal("registration timeout")
	}

	client := must.Get(agent.NewAgentClient(bus, agent.Config{JobQueueTimeout: 20 * time.Second}))
	t.Cleanup(func() { _ = client.Stop() })
	client.LaunchJob(context.Background(), &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: "early_agent"})
	require.Eventually(t, func() bool { return agent.DiscoveryCurrent(client) }, agent.CheckEnabledTimeout+2*time.Second, 50*time.Millisecond)

	launched := make(chan *livekit.Job, 1)
	go client.LaunchJob(context.Background(), &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: agentName}).
		ForEach(func(job *livekit.Job) { launched <- job })
	time.Sleep(300 * time.Millisecond)
	server.SimulateAgentWorker().Register(agentName, livekit.JobType_JT_ROOM)

	select {
	case job := <-launched:
		require.Equal(t, agentName, job.AgentName)
	case <-time.After(10 * time.Second):
		t.Fatal("the job of an agent missing from discovery was dropped")
	}
}

func TestJobRequestOffersReadyWorkerAfterQueueTimeout(t *testing.T) {
	// The job queue timeout ends the wait for a worker, but a worker that is
	// ready still gets the job while the request leaves time for the offer.
	const agentName = "fallback_agent"
	bus := psrpc.NewLocalMessageBus()
	localNode, _ := routing.NewLocalNode(nil)
	handler := must.Get(service.NewAgentHandler(
		&config.Config{Region: "test", Agents: agent.Config{TargetLoad: agent.DefaultTargetLoad, JobQueueTimeout: time.Second}},
		localNode, bus, auth.NewSimpleKeyProvider("test", "verysecretsecret"), endpoint.NewRegistry(), service.NewEndpointScopes(),
	))
	server := testutils.NewTestServerWithService(handler)
	t.Cleanup(server.Close)
	client := must.Get(rpc.NewAgentInternalClient(bus))

	// The first worker declines after the queue timeout. While it thinks, a
	// second worker that accepts comes online.
	var once sync.Once
	var fallback *testutils.AgentWorker
	registered := make(chan struct{})
	slow := server.SimulateAgentWorker(testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
		once.Do(func() {
			fallback = server.SimulateAgentWorker()
			fallback.Register(agentName, livekit.JobType_JT_ROOM)
			close(registered)
		})
		time.Sleep(1200 * time.Millisecond)
		r.Reject()
	}))
	slow.Register(agentName, livekit.JobType_JT_ROOM)

	var resp *rpc.JobRequestResponse
	var err error
	require.Eventually(t, func() bool {
		job := &livekit.Job{Id: guid.New(guid.AgentJobPrefix), Type: livekit.JobType_JT_ROOM, Room: &livekit.Room{}, AgentName: agentName}
		// what the client sends with a 1 s job queue timeout
		resp, err = client.JobRequest(context.Background(), agentName, agent.RoomAgentTopic, job, psrpc.WithRequestTimeout(13*time.Second))
		code, _ := psrpc.GetErrorCode(err)
		return code != psrpc.Unavailable && code != psrpc.NotFound
	}, 10*time.Second, 50*time.Millisecond)
	<-registered

	require.NoError(t, err)
	require.Equal(t, livekit.JobStatus_JS_RUNNING, resp.State.Status)
	require.Eventually(t, func() bool { return len(fallback.Jobs()) == 1 }, time.Second, 10*time.Millisecond, "the ready worker should have taken the job")
}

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
	"github.com/livekit/livekit-server/pkg/agent/testutils"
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
			// Use EventuallyWithT to wait for topic subscription.
			var resp *rpc.JobRequestResponse
			var lastErr error
			for i := 0; i < 100; i++ {
				resp, lastErr = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job,
					psrpc.WithRequestTimeout(10*time.Second))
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

		// Give the job request time to exhaust the rejecting worker and enter wait.
		time.Sleep(500 * time.Millisecond)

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
			_, err = client.JobRequest(context.Background(), testAgentName, agent.RoomAgentTopic, job,
				psrpc.WithRequestTimeout(500*time.Millisecond))
			// Keep retrying until the topic is subscribed and the request goes through.
			code, ok := psrpc.GetErrorCode(err)
			if ok && code == psrpc.NotFound {
				assert.Fail(c, "topic not subscribed yet")
			}
		}, 5*time.Second, 50*time.Millisecond)
		elapsed := time.Since(start)

		require.Error(t, err)
		code, ok := psrpc.GetErrorCode(err)
		require.True(t, ok, "expected psrpc error, got: %v", err)
		require.True(t, code == psrpc.ResourceExhausted || code == psrpc.DeadlineExceeded || code == psrpc.Unavailable,
			"expected ResourceExhausted, DeadlineExceeded or Unavailable, got: %v", code)
		require.GreaterOrEqual(t, elapsed, 400*time.Millisecond, "should have waited before timing out")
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
	go func() {
		client.LaunchJob(context.Background(), &agent.JobRequest{
			JobType:   livekit.JobType_JT_ROOM,
			Room:      &livekit.Room{},
			AgentName: agentName,
		}).ForEach(func(job *livekit.Job) {
			launched <- job
		})
	}()

	// No worker registered yet — give the dispatch time to reach the wait.
	time.Sleep(300 * time.Millisecond)

	// Register the first matching worker. WorkerRegistered should wake the
	// pending LaunchJob and dispatch the job.
	worker := server.SimulateAgentWorker(testutils.WithJobLoad(testutils.NewStableJobLoad(0)))
	worker.Register(agentName, livekit.JobType_JT_ROOM)

	select {
	case job := <-launched:
		require.NotNil(t, job)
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

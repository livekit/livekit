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

package agent_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	uatomic "go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/agent/testutils"
)

const queueTestAgent = "queue-test"

// jobAttempt is how long a client waits for the answer to one job request, and
// jobServerWait is how long a job waits on a server for each of them. The server
// takes a moment to be selected.
const (
	jobAttempt    = 30 * time.Second
	jobServerWait = jobAttempt - agent.AssignJobTimeout - time.Second
)

// run runs a subtest with a clock that only moves when all goroutines wait.
func run(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, f) })
}

// slotWorker is a worker that takes as many jobs as it has free slots. It starts without any.
type slotWorker struct {
	*testutils.AgentWorker

	reportMu sync.Mutex
	mu       sync.Mutex
	slots    int
	offered  []string
	assigned []string
	// reportEvery is how often the worker reports its status
	reportEvery atomic.Int64
	// manual is set if the test sends the reports
	manual atomic.Bool
	// onOffer, if set, answers offers instead of the free slots
	onOffer func(r testutils.AgentJobRequest) (handled bool)
}

func newSlotWorker(server *testutils.TestServer, agentName string, onOffer func(r testutils.AgentJobRequest) bool) *slotWorker {
	sw := &slotWorker{onOffer: onOffer}
	sw.reportEvery.Store(int64(200 * time.Millisecond))
	created := make(chan struct{})
	sw.AgentWorker = server.SimulateAgentWorker(
		testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
			<-created
			sw.mu.Lock()
			sw.offered = append(sw.offered, r.Job.Room.Name)
			sw.mu.Unlock()
			if sw.onOffer != nil && sw.onOffer(r) {
				return
			}
			sw.mu.Lock()
			free := sw.slots > 0
			if free {
				sw.slots--
			}
			sw.mu.Unlock()
			if free {
				r.Accept()
			} else {
				r.Reject()
			}
		}),
		testutils.WithJobAssignmentHandler(func(j *livekit.Job) testutils.JobLoad {
			sw.mu.Lock()
			sw.assigned = append(sw.assigned, j.Room.Name)
			sw.mu.Unlock()
			if !sw.manual.Load() {
				sw.report()
			}
			return testutils.NewStableJobLoad(1)
		}),
	)
	close(created)
	// not with Register, that worker would also report a status of its own
	sw.SendRegister(&livekit.RegisterWorkerRequest{Type: livekit.JobType_JT_ROOM, AgentName: agentName})
	sw.report()
	// like a real worker, also report the status when it does not change
	go func() {
		for {
			select {
			case <-sw.Closed():
				return
			case <-time.After(time.Duration(sw.reportEvery.Load())):
				if !sw.manual.Load() {
					sw.report()
				}
			}
		}
	}()
	time.Sleep(100 * time.Millisecond) // the worker has reported its status
	return sw
}

func (w *slotWorker) report() {
	go func() {
		w.reportMu.Lock()
		defer w.reportMu.Unlock()
		w.mu.Lock()
		status := livekit.WorkerStatus_WS_FULL
		if w.slots > 0 {
			status = livekit.WorkerStatus_WS_AVAILABLE
		}
		w.mu.Unlock()
		w.SendUpdateWorker(&livekit.UpdateWorkerStatus{Status: &status})
	}()
}

func (w *slotWorker) release() {
	w.mu.Lock()
	w.slots++
	w.mu.Unlock()
	w.report()
}

// reportManually sends a status, and waits until the server and the worker are done with it.
func (w *slotWorker) reportManually(freeSlots int, status livekit.WorkerStatus) {
	w.mu.Lock()
	w.slots += freeSlots
	w.mu.Unlock()
	w.SendUpdateWorker(&livekit.UpdateWorkerStatus{Status: &status})
	time.Sleep(100 * time.Millisecond)
}

func (w *slotWorker) jobs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.assigned)
}

func (w *slotWorker) offers() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.offered)
}

// brokenConnService handles workers whose connection can break without notice, or
// is slow to send some messages.
type brokenConnService struct {
	testutils.AgentService
	broken *atomic.Bool
	delay  func(msg *livekit.ServerMessage) time.Duration
}

func (s *brokenConnService) HandleConnection(ctx context.Context, conn agent.SignalConn, registration agent.WorkerRegistration) {
	s.AgentService.HandleConnection(ctx, &brokenConn{conn, s.broken, s.delay}, registration)
}

type brokenConn struct {
	agent.SignalConn
	broken *atomic.Bool
	delay  func(msg *livekit.ServerMessage) time.Duration
}

func (c *brokenConn) WriteServerMessage(msg *livekit.ServerMessage) (int, error) {
	if c.broken.Load() {
		return 0, errors.New("broken pipe")
	}
	if c.delay != nil {
		time.Sleep(c.delay(msg))
	}
	return c.SignalConn.WriteServerMessage(msg)
}

// lossyBus loses the next response to a request if dropResponse is set.
type lossyBus struct {
	psrpc.MessageBus
	dropResponse atomic.Bool
}

func (b *lossyBus) Publish(ctx context.Context, channel psrpc.Channel, msg proto.Message) error {
	if msg.ProtoReflect().Descriptor().Name() == "Response" && b.dropResponse.CompareAndSwap(true, false) {
		return nil
	}
	return b.MessageBus.Publish(ctx, channel, msg)
}

type queueTest struct {
	*testing.T
	bus    psrpc.MessageBus
	server *testutils.TestServer
	client agent.Client
}

func newQueueTest(t *testing.T, conf agent.Config) *queueTest {
	return newQueueTestWithBus(t, psrpc.NewLocalMessageBus(), conf)
}

func newQueueTestWithBus(t *testing.T, bus psrpc.MessageBus, conf agent.Config) *queueTest {
	conf.TargetLoad = agent.DefaultTargetLoad
	server := testutils.NewTestServerWithConfig(bus, conf)
	client, err := agent.NewAgentClient(bus, conf)
	require.NoError(t, err)
	t.Cleanup(func() {
		server.DrainConnections(1, true)
		time.Sleep(2 * agent.DefaultJobQueueTimeout) // all jobs have ended
		_ = client.Stop()
		stopServer(server)
	})
	return &queueTest{T: t, bus: bus, server: server, client: client}
}

func stopServer(server *testutils.TestServer) {
	server.AgentService.(interface{ Stop() }).Stop()
}

// launch requests a job and returns a channel that gets true if it was assigned, else false.
func (t *queueTest) launch(ctx context.Context, agentName, room string) <-chan bool {
	return t.launchJob(ctx, agentName, room, func(*livekit.Job) {})
}

func (t *queueTest) launchJob(ctx context.Context, agentName, room string, onAssigned func(*livekit.Job)) <-chan bool {
	res := make(chan bool, 1)
	inc := t.client.LaunchJob(ctx, &agent.JobRequest{
		JobType:   livekit.JobType_JT_ROOM,
		AgentName: agentName,
		Room:      &livekit.Room{Name: room},
	})
	go func() {
		assigned := false
		inc.ForEach(func(j *livekit.Job) {
			assigned = true
			onAssigned(j)
		})
		res <- assigned
	}()
	time.Sleep(20 * time.Millisecond) // the next job is newer
	return res
}

// allQueued waits until the launched jobs are in the queue. The client takes some time to select a server.
func (t *queueTest) allQueued() {
	time.Sleep(500 * time.Millisecond)
}

func (t *queueTest) requireResult(want bool, res <-chan bool) {
	t.Helper()
	select {
	case got := <-res:
		require.Equal(t, want, got)
		synctest.Wait() // the worker has recorded the job
	case <-time.After(5 * time.Second):
		require.Fail(t, "job is still waiting")
	}
}

func (t *queueTest) requireWaiting(res <-chan bool) {
	t.Helper()
	select {
	case got := <-res:
		require.Fail(t, "job is not waiting", "assigned: %v", got)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestJobQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	run(t, "jobs get a worker in the order in which they were created", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)

		var want []string
		for i := range 12 {
			want = append(want, strconv.Itoa(i))
			qt.requireNotDone(qt.launch(ctx, queueTestAgent, strconv.Itoa(i)))
		}
		qt.allQueued()
		for i := range want {
			w.release()
			require.Eventually(t, func() bool { return len(w.jobs()) == i+1 }, 5*time.Second, time.Millisecond)
		}
		require.Equal(t, want, w.jobs())
	})

	run(t, "a new job does not pass the jobs that wait", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		first := qt.launch(ctx, queueTestAgent, "first")
		qt.requireWaiting(first)

		w.release()
		second := qt.launch(ctx, queueTestAgent, "second")
		qt.requireResult(true, first)
		qt.requireWaiting(second)
		w.release()
		qt.requireResult(true, second)
	})

	run(t, "several workers take waiting jobs at the same time", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		answer := make(chan struct{})
		hold := func(r testutils.AgentJobRequest) bool {
			<-answer
			return false
		}
		workers := []*slotWorker{newSlotWorker(qt.server, queueTestAgent, hold), newSlotWorker(qt.server, queueTestAgent, hold)}
		var res []<-chan bool
		for i := range 3 {
			res = append(res, qt.launch(ctx, queueTestAgent, strconv.Itoa(i)))
		}
		qt.allQueued()
		for _, w := range workers {
			w.release()
		}
		require.Eventually(t, func() bool {
			return len(workers[0].offers()) == 1 && len(workers[1].offers()) == 1
		}, 50*time.Millisecond, time.Millisecond)
		require.ElementsMatch(t, []string{"0", "1"}, append(workers[0].offers(), workers[1].offers()...))
		close(answer)
		qt.requireResult(true, res[0])
		qt.requireResult(true, res[1])
		qt.requireWaiting(res[2])
	})

	run(t, "a job does not lose the last place while a full worker declines it", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		slow := func(testutils.AgentJobRequest) bool { time.Sleep(30 * time.Millisecond); return false }
		workers := []*slotWorker{newSlotWorker(qt.server, queueTestAgent, slow), newSlotWorker(qt.server, queueTestAgent, slow)}
		for _, w := range workers {
			w.manual.Store(true)
		}
		// one worker has one free place and the other one has two, who gets which job is random
		for range 20 {
			for i := range 4 {
				qt.launch(context.Background(), queueTestAgent, strconv.Itoa(i))
				qt.allQueued()
			}
			go workers[0].reportManually(1, livekit.WorkerStatus_WS_AVAILABLE)
			go workers[1].reportManually(2, livekit.WorkerStatus_WS_AVAILABLE)
			time.Sleep(time.Second)
			require.NotContains(t, append(workers[0].jobs(), workers[1].jobs()...), "3")

			workers[0].reportManually(1, livekit.WorkerStatus_WS_AVAILABLE)
			time.Sleep(time.Second)
			require.Len(t, append(workers[0].jobs(), workers[1].jobs()...), 4)
			for _, w := range workers {
				w.reportManually(0, livekit.WorkerStatus_WS_FULL)
				w.mu.Lock()
				w.assigned = nil
				w.mu.Unlock()
			}
		}
	})

	run(t, "a worker that answers late does not hold up the others for long", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		first := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name == "0" {
				return false
			}
			time.Sleep(5 * time.Second)
			return false
		})
		other := newSlotWorker(qt.server, queueTestAgent, nil)
		first.manual.Store(true)
		other.manual.Store(true)
		for i := range 3 {
			qt.launch(context.Background(), queueTestAgent, strconv.Itoa(i))
			qt.allQueued()
		}
		go first.reportManually(2, livekit.WorkerStatus_WS_AVAILABLE)
		time.Sleep(50 * time.Millisecond) // it took the first job and is asked for the second one
		other.reportManually(1, livekit.WorkerStatus_WS_AVAILABLE)
		time.Sleep(100 * time.Millisecond)
		require.Equal(t, []string{"2"}, other.jobs())
	})

	run(t, "a job that a worker declines does not block the jobs behind it", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name == "unwanted" {
				r.Reject()
				return true
			}
			return false
		})
		unwanted := qt.launch(ctx, queueTestAgent, "unwanted")
		wanted := qt.launch(ctx, queueTestAgent, "wanted")
		qt.allQueued()
		w.release()
		qt.requireResult(true, wanted)
		qt.requireWaiting(unwanted)
		require.Equal(t, []string{"unwanted", "wanted"}, w.offers()[:2])
	})

	run(t, "a job goes to another worker when the one that was asked disconnects", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		asked := make(chan struct{})
		lost := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool {
			close(asked)
			return true // never answers
		})
		res := qt.launch(ctx, queueTestAgent, "job")
		qt.allQueued()
		lost.release()
		<-asked
		other := newSlotWorker(qt.server, queueTestAgent, nil)
		other.release()
		qt.requireWaiting(res)
		require.NoError(t, lost.Close())
		qt.requireResult(true, res)
		require.Equal(t, []string{"job"}, other.jobs())
	})

	run(t, "a job goes to another worker when the one that was asked does not answer", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		stuck := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool { return true })
		res := qt.launch(ctx, queueTestAgent, "job")
		qt.allQueued()
		stuck.release()
		require.Eventually(t, func() bool { return len(stuck.offers()) == 1 }, 5*time.Second, time.Millisecond)
		other := newSlotWorker(qt.server, queueTestAgent, nil)
		other.release()
		require.Eventually(t, func() bool { return len(other.jobs()) == 1 }, agent.AssignJobTimeout+2*time.Second, 10*time.Millisecond)
		qt.requireResult(true, res)
	})

	for _, sameNode := range []bool{true, false} {
		run(t, fmt.Sprintf("a worker that hangs gets few jobs if another one is free, sameNode=%v", sameNode), func(t *testing.T) {
			qt := newQueueTest(t, agent.Config{})
			server := qt.server
			if !sameNode {
				server = testutils.NewTestServerWithConfig(qt.bus, agent.Config{TargetLoad: agent.DefaultTargetLoad})
				t.Cleanup(func() {
					server.DrainConnections(1, true)
					time.Sleep(jobAttempt)
					stopServer(server)
				})
			}
			var hangs atomic.Bool
			hangs.Store(true)
			hung := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool { return hangs.Load() })
			hung.manual.Store(true) // now, else a report that it is full could come at the same time as the next one
			hung.reportManually(1000, livekit.WorkerStatus_WS_AVAILABLE)
			free := newSlotWorker(server, queueTestAgent, nil)
			free.manual.Store(true)
			free.reportManually(1000, livekit.WorkerStatus_WS_AVAILABLE)
			// the node of the worker that hangs is preferred
			free.SendUpdateWorker(&livekit.UpdateWorkerStatus{Status: livekit.WorkerStatus_WS_AVAILABLE.Enum(), Load: 0.3})
			time.Sleep(100 * time.Millisecond)
			n := 0
			launch := func(seconds int) {
				for range seconds {
					qt.launch(context.Background(), queueTestAgent, strconv.Itoa(n))
					n++
					time.Sleep(time.Second)
				}
			}
			launch(30) // until it has not answered the first one in time, it gets others
			time.Sleep(jobAttempt)
			require.Len(t, free.jobs(), n)

			before := len(hung.offers())
			require.Greater(t, before, 0)
			launch(4 * 60)
			time.Sleep(jobAttempt)
			require.Len(t, free.jobs(), n)
			offers := len(hung.offers()) - before
			require.Greater(t, offers, 0)
			require.LessOrEqual(t, offers, 2*4) // about one job per minute, asked up to twice

			hangs.Store(false)
			time.Sleep(time.Minute)
			launch(60)
			require.Greater(t, len(hung.jobs()), 10, "it gets its share of the jobs again")
		})
	}

	run(t, "waiting jobs do not delay jobs for another agent", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		newSlotWorker(qt.server, queueTestAgent, nil)
		free := newSlotWorker(qt.server, "free", nil)
		free.release()
		time.Sleep(100 * time.Millisecond)
		for i := range 80 {
			go qt.launch(ctx, queueTestAgent, strconv.Itoa(i))
		}
		qt.allQueued()
		start := time.Now()
		qt.requireResult(true, qt.launch(ctx, "free", "job"))
		require.Less(t, time.Since(start), 2*time.Second)
	})

	run(t, "a job fails when it waited for too long", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 2 * time.Second})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		start := time.Now()
		qt.requireResult(false, qt.launch(ctx, queueTestAgent, "job"))
		require.GreaterOrEqual(t, time.Since(start), 2*time.Second)

		// and leaves the queue
		next := qt.launch(ctx, queueTestAgent, "next")
		qt.allQueued()
		w.release()
		qt.requireResult(true, next)
		require.Equal(t, []string{"next"}, w.offers())
	})

	run(t, "jobs that waited for too long do not hold up the others", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 25 * time.Second}) // two requests for each job
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		for i := range 270 { // from the 250th on, a job fails every 100ms
			qt.launch(ctx, queueTestAgent, strconv.Itoa(i))
			time.Sleep(80 * time.Millisecond)
		}
		for range 5 {
			w.release()
		}
		require.Eventually(t, func() bool { return len(w.jobs()) == 5 }, 500*time.Millisecond, time.Millisecond)
	})

	run(t, "jobs that a worker does not want do not hold up the others", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			switch r.Job.Metadata {
			case "refuse":
				r.Reject()
			case "ignore":
				// no answer
			default:
				return false
			}
			return true
		})
		w.reportEvery.Store(int64(1500 * time.Millisecond)) // as the SDKs do
		for range 100 {
			w.release()
		}
		for i := range 21 {
			answer := "refuse"
			if i == 20 {
				answer = "ignore"
			}
			qt.client.LaunchJob(ctx, &agent.JobRequest{
				JobType:   livekit.JobType_JT_ROOM,
				AgentName: queueTestAgent,
				Room:      &livekit.Room{Name: answer},
				Metadata:  answer,
			})
		}
		time.Sleep(agent.AssignJobTimeout + time.Second) // each of them was asked, and is asked again
		for i := range 10 {
			start := time.Now()
			qt.requireResult(true, qt.launch(ctx, queueTestAgent, strconv.Itoa(i)))
			require.Less(t, time.Since(start), time.Second)
		}
	})

	run(t, "a job keeps its turn when the worker declines it because it is full", func(t *testing.T) {
		const available, full = livekit.WorkerStatus_WS_AVAILABLE, livekit.WorkerStatus_WS_FULL
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		for _, room := range []string{"0", "1", "2"} {
			qt.launch(ctx, queueTestAgent, room)
		}
		qt.allQueued()

		w.reportManually(1, available)
		require.Equal(t, []string{"0", "1"}, w.offers()) // 1 is declined, and 2 is not asked
		w.reportManually(0, available)                   // it did not notice yet that it is full
		require.Equal(t, []string{"0", "1", "1", "2"}, w.offers())
		w.reportManually(1, available)
		require.Equal(t, []string{"0", "1", "1", "2", "1", "2"}, w.offers())
		require.Equal(t, []string{"0", "1"}, w.jobs())

		for range 3 {
			w.reportManually(0, available)
		}
		w.reportManually(0, full)
		qt.launch(ctx, queueTestAgent, "3")
		qt.allQueued()
		asked := len(w.offers())
		w.reportManually(0, available)
		require.Equal(t, []string{"2", "3"}, w.offers()[asked:], "what it declined before it was full does not count")
		w.reportManually(1, available)
		require.Equal(t, []string{"0", "1", "2"}, w.jobs())
	})

	run(t, "a worker that declined a job is asked once for each of its reports", func(t *testing.T) {
		const available, full = livekit.WorkerStatus_WS_AVAILABLE, livekit.WorkerStatus_WS_FULL
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		for _, room := range []string{"0", "1", "2"} {
			qt.launch(ctx, queueTestAgent, room)
		}
		qt.allQueued()
		w.reportManually(1, available)
		time.Sleep(1400 * time.Millisecond)
		w.reportManually(0, full)
		time.Sleep(1300 * time.Millisecond)
		w.reportManually(1, available)
		time.Sleep(500 * time.Millisecond) // 3s after the first decline
		require.Equal(t, []string{"0", "1", "1", "2"}, w.offers())

		// if it reports nothing, it is asked again after a while
		w.mu.Lock()
		w.slots++
		w.mu.Unlock()
		require.Eventually(t, func() bool { return len(w.jobs()) == 3 }, 4*time.Second, 10*time.Millisecond)
	})

	run(t, "a worker that had many places is asked for one job at a time when it is full", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		var silent atomic.Bool
		w := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool { return silent.Load() })
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		for i := range 10 {
			qt.launch(ctx, queueTestAgent, strconv.Itoa(i))
		}
		qt.allQueued()
		w.reportManually(4, available)
		require.Len(t, w.jobs(), 4)
		asked := len(w.offers())
		silent.Store(true)
		w.reportManually(0, available)
		require.Equal(t, []string{"4"}, w.offers()[asked:])
	})

	run(t, "a worker that had many places is asked for one job at a time after it was full", func(t *testing.T) {
		const available, full = livekit.WorkerStatus_WS_AVAILABLE, livekit.WorkerStatus_WS_FULL
		qt := newQueueTest(t, agent.Config{})
		var silent atomic.Bool
		w := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool { return silent.Load() })
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(4, available)
		for i := range 4 {
			qt.requireResult(true, qt.launch(ctx, queueTestAgent, strconv.Itoa(i)))
		}
		w.reportManually(0, full)
		for i := range 4 {
			qt.launch(ctx, queueTestAgent, strconv.Itoa(i+4))
		}
		qt.allQueued()
		silent.Store(true)
		w.reportManually(0, available)
		require.Equal(t, []string{"0", "1", "2", "3", "4"}, w.offers())
	})

	run(t, "a job keeps its turn when the load of a worker falls after its jobs ended", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(2, available)
		var running []*livekit.Job
		for _, room := range []string{"0", "1"} {
			qt.requireResult(true, qt.launchJob(ctx, queueTestAgent, room, func(j *livekit.Job) { running = append(running, j) }))
		}
		w.reportManually(0, available)
		end := func(j *livekit.Job) {
			w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: j.Id, Status: livekit.JobStatus_JS_SUCCESS})
			time.Sleep(100 * time.Millisecond)
		}
		end(running[0])
		for _, room := range []string{"2", "3"} {
			qt.launch(ctx, queueTestAgent, room)
			time.Sleep(50 * time.Millisecond)
		}
		qt.allQueued()
		require.Equal(t, []string{"0", "1", "2"}, w.offers())
		end(running[1])
		require.Equal(t, []string{"0", "1", "2", "2"}, w.offers())
	})

	run(t, "a worker gets as many offers at once as it took jobs", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var offers atomic.Int32
		w := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool {
			return offers.Add(1) > 3 // no answer
		})
		for i := range 20 {
			qt.launch(ctx, queueTestAgent, strconv.Itoa(i))
		}
		qt.allQueued()
		w.mu.Lock()
		w.slots = 20
		w.mu.Unlock()
		w.report()
		time.Sleep(300 * time.Millisecond)
		require.Len(t, w.jobs(), 3)
		require.Len(t, w.offers(), 3+3)
	})

	run(t, "a job goes to another worker when the connection breaks before the assignment", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var broken atomic.Bool
		bad := newSlotWorker(testutils.NewTestServerWithService(&brokenConnService{AgentService: qt.server.AgentService, broken: &broken}), queueTestAgent, func(testutils.AgentJobRequest) bool {
			broken.Store(true)
			return false
		})
		bad.release()
		time.Sleep(100 * time.Millisecond)
		res := qt.launch(ctx, queueTestAgent, "job")
		require.Eventually(t, broken.Load, time.Second, time.Millisecond)
		good := newSlotWorker(qt.server, queueTestAgent, nil)
		good.release()
		qt.requireResult(true, res)
		require.Len(t, good.jobs(), 1)
	})

	run(t, "jobs that a worker refuses do not go ahead of others when one of its jobs ends", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			answer := r.Accept
			if strings.HasPrefix(r.Job.Room.Name, "unwanted") {
				answer = r.Reject
			}
			time.AfterFunc(200*time.Millisecond, answer)
			return true
		})
		w.manual.Store(true)
		w.reportManually(100, available)
		for i := range 3 {
			qt.launch(ctx, queueTestAgent, fmt.Sprintf("unwanted %d", i))
		}
		time.Sleep(time.Second)
		var running *livekit.Job
		qt.requireResult(true, qt.launchJob(ctx, queueTestAgent, "running", func(j *livekit.Job) { running = j }))
		w.reportManually(0, available)
		time.Sleep(time.Second) // it refuses them again

		asked := len(w.offers())
		next := qt.launch(ctx, queueTestAgent, "next")
		time.Sleep(130 * time.Millisecond) // the client still selects a server
		w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: running.Id, Status: livekit.JobStatus_JS_SUCCESS})
		qt.requireResult(true, next)
		time.Sleep(time.Second)
		require.Equal(t, []string{"unwanted 0", "next", "unwanted 1", "unwanted 2"}, w.offers()[asked:])
	})

	run(t, "a worker that did not want a job keeps the turn of others after it was full", func(t *testing.T) {
		const available, full = livekit.WorkerStatus_WS_AVAILABLE, livekit.WorkerStatus_WS_FULL
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name != "unwanted" {
				return false
			}
			r.Reject()
			return true
		})
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(1, available)
		unwanted, cancel := context.WithCancel(ctx)
		qt.launch(unwanted, queueTestAgent, "unwanted")
		qt.allQueued()
		cancel()
		var running *livekit.Job
		qt.requireResult(true, qt.launchJob(ctx, queueTestAgent, "0", func(j *livekit.Job) { running = j }))
		w.reportManually(0, full)
		w.reportManually(0, available)
		w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: running.Id, Status: livekit.JobStatus_JS_SUCCESS})
		time.Sleep(100 * time.Millisecond)
		asked := len(w.offers())
		for _, room := range []string{"1", "2"} {
			qt.launch(ctx, queueTestAgent, room)
			time.Sleep(50 * time.Millisecond)
		}
		qt.allQueued()
		require.Equal(t, []string{"1"}, w.offers()[asked:], "it may have no place yet")
	})

	run(t, "a job is offered again at once if a place became free while the worker declined it", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		var hold atomic.Bool
		held := make(chan testutils.AgentJobRequest, 1)
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if hold.CompareAndSwap(true, false) {
				held <- r
				return true
			}
			return false
		})
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(1, available)
		var running *livekit.Job
		qt.requireResult(true, qt.launchJob(ctx, queueTestAgent, "0", func(j *livekit.Job) { running = j }))
		waiting := qt.launch(ctx, queueTestAgent, "1")
		qt.allQueued()

		hold.Store(true)
		w.reportManually(0, available)
		declined := <-held
		w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: running.Id, Status: livekit.JobStatus_JS_SUCCESS})
		time.Sleep(100 * time.Millisecond)
		w.mu.Lock()
		w.slots++
		w.mu.Unlock()
		declined.Reject()
		select {
		case ok := <-waiting:
			require.True(t, ok)
		case <-time.After(time.Second):
			require.Fail(t, "the worker is not asked again")
		}
	})

	run(t, "a worker with many places empties the queue quickly", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			time.AfterFunc(100*time.Millisecond, r.Accept)
			return true
		})
		var want []string
		for i := range 40 {
			want = append(want, strconv.Itoa(i))
			qt.launch(ctx, queueTestAgent, strconv.Itoa(i))
		}
		qt.allQueued()
		w.mu.Lock()
		w.slots = 50
		w.mu.Unlock()
		w.report()
		require.Eventually(t, func() bool { return len(w.jobs()) == 40 }, 2*time.Second, time.Millisecond)
		require.Equal(t, want, w.offers(), "also offers at the same time are sent in order")
	})

	run(t, "a worker that does not answer still gets other jobs", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			return r.Job.Room.Name == "ignored"
		})
		qt.launch(ctx, queueTestAgent, "ignored")
		other := qt.launch(ctx, queueTestAgent, "other")
		qt.allQueued()
		w.release()
		qt.requireResult(true, other)
	})

	run(t, "a job that is not wanted does not hold up the others if the worker only reports changes", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var takesAll atomic.Bool
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name != "unwanted" || takesAll.Load() {
				return false
			}
			r.Reject()
			return true
		})
		w.manual.Store(true)
		w.reportManually(10, livekit.WorkerStatus_WS_AVAILABLE)
		qt.requireResult(true, qt.launch(ctx, queueTestAgent, "running")) // there is no report after this
		unwanted := qt.launch(ctx, queueTestAgent, "unwanted")
		time.Sleep(50 * time.Millisecond)
		other := qt.launch(ctx, queueTestAgent, "other")
		select {
		case got := <-other:
			require.True(t, got)
		case <-time.After(5 * time.Second): // there is a pause of 3s after the first decline
			require.Fail(t, "job is held up")
		}
		qt.requireNotDone(unwanted)
		takesAll.Store(true)
		qt.requireResult(true, unwanted) // it is asked again after the same pause
	})

	run(t, "the end of a job is enough to offer the next one", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var busy atomic.Bool
		ids := make(chan string, 2)
		// never reports its status
		w := qt.server.SimulateAgentWorker(
			testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
				if busy.Swap(true) {
					r.Reject()
				} else {
					r.Accept()
				}
			}),
			testutils.WithJobAssignmentHandler(func(j *livekit.Job) testutils.JobLoad {
				ids <- j.Id
				return nil
			}),
		)
		w.SendRegister(&livekit.RegisterWorkerRequest{Type: livekit.JobType_JT_ROOM, AgentName: queueTestAgent})
		time.Sleep(100 * time.Millisecond)
		qt.requireResult(true, qt.launch(ctx, queueTestAgent, "first"))
		second := qt.launch(ctx, queueTestAgent, "second")
		qt.allQueued()
		busy.Store(false)
		w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: <-ids, Status: livekit.JobStatus_JS_SUCCESS})
		start := time.Now()
		qt.requireResult(true, second)
		require.Less(t, time.Since(start), time.Second)
	})

	run(t, "an offer has its full time when it comes late", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 2 * time.Second})
		w := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool {
			time.Sleep(3 * time.Second)
			return false
		})
		res := qt.launch(ctx, queueTestAgent, "job")
		time.Sleep(1500 * time.Millisecond)
		w.release()
		qt.requireResult(true, res)
	})

	run(t, "a job keeps waiting when workers do not answer", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		silent := func(testutils.AgentJobRequest) bool { return true }
		newSlotWorker(qt.server, queueTestAgent, silent).release()
		time.Sleep(100 * time.Millisecond)
		res := qt.launch(ctx, queueTestAgent, "job")
		time.Sleep(jobAttempt + 5*time.Second)
		qt.requireNotDone(res)
		newSlotWorker(qt.server, queueTestAgent, nil).release()
		select {
		case got := <-res:
			require.True(t, got)
		case <-time.After(agent.AssignJobTimeout + 5*time.Second):
			require.Fail(t, "job is still waiting")
		}
	})

	run(t, "the order is that of created_at, not of the requests", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		client, err := rpc.NewAgentInternalClient(qt.bus)
		require.NoError(t, err)
		t.Cleanup(client.Close)
		now := time.Now()
		for i := range 5 {
			go func() {
				_, _ = client.JobRequest(ctx, agent.GetAgentTopic(queueTestAgent, "", ""), agent.RoomAgentTopic, &livekit.Job{
					Id:        "AJ_" + strconv.Itoa(i),
					Type:      livekit.JobType_JT_ROOM,
					AgentName: queueTestAgent,
					Room:      &livekit.Room{Name: strconv.Itoa(i)},
					CreatedAt: now.Add(-time.Duration(i) * time.Second).UnixNano(),
				}, psrpc.WithRequestTimeout(30*time.Second))
			}()
			time.Sleep(20 * time.Millisecond)
		}
		qt.allQueued()
		for i := range 5 {
			w.release()
			require.Eventually(t, func() bool { return len(w.jobs()) == i+1 }, 5*time.Second, time.Millisecond)
		}
		require.Equal(t, []string{"4", "3", "2", "1", "0"}, w.jobs())
	})

	run(t, "a job of an older client waits behind the others", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		client, err := rpc.NewAgentInternalClient(qt.bus)
		require.NoError(t, err)
		t.Cleanup(client.Close)
		res := qt.launch(ctx, queueTestAgent, "new")
		time.Sleep(300 * time.Millisecond)
		old := make(chan error, 1)
		go func() {
			// no created_at, and the default timeout of 3s
			_, err := client.JobRequest(ctx, agent.GetAgentTopic(queueTestAgent, "", ""), agent.RoomAgentTopic, &livekit.Job{
				Id:        "AJ_old",
				Type:      livekit.JobType_JT_ROOM,
				AgentName: queueTestAgent,
				Room:      &livekit.Room{Name: "old"},
			})
			old <- err
		}()
		time.Sleep(time.Second)
		w.release()
		qt.requireResult(true, res)
		w.release()
		require.NoError(t, <-old)
		require.Eventually(t, func() bool { return len(w.jobs()) == 2 }, time.Second, time.Millisecond)
		require.Equal(t, []string{"new", "old"}, w.jobs())
	})

	run(t, "a worker is asked last for the jobs that it refused", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			r.Reject()
			return true
		})
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(0, available)
		qt.launch(ctx, queueTestAgent, "0")
		qt.launch(ctx, queueTestAgent, "1")
		qt.allQueued()
		for range 3 {
			w.reportManually(0, available)
		}
		qt.launch(ctx, queueTestAgent, "2")
		qt.allQueued()
		asked := len(w.offers())
		w.reportManually(0, available)
		require.Equal(t, []string{"2", "0", "1"}, w.offers()[asked:])
	})

	run(t, "a full worker that reports that it is available takes the oldest job next", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(1, available)
		running := make(chan *livekit.Job, 1)
		run := func(room string) {
			qt.launchJob(ctx, queueTestAgent, room, func(j *livekit.Job) { running <- j })
		}
		run("first")
		job := <-running
		run("oldest")
		qt.allQueued()
		for range 3 {
			w.reportManually(0, available)
		}
		run("newer")
		qt.allQueued()
		w.mu.Lock()
		w.slots++
		w.mu.Unlock()
		w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: job.Id, Status: livekit.JobStatus_JS_SUCCESS})
		<-running
		synctest.Wait() // the worker got the assignment
		require.Equal(t, []string{"first", "oldest"}, w.jobs())
	})

	run(t, "a job that is refused does not hold up others when jobs end", func(t *testing.T) {
		const available = livekit.WorkerStatus_WS_AVAILABLE
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name != "refused" {
				return false
			}
			r.Reject()
			return true
		})
		w.manual.Store(true)
		time.Sleep(50 * time.Millisecond)
		w.reportManually(5, available)
		running := make(chan *livekit.Job, 10)
		run := func(room string) {
			qt.launchJob(ctx, queueTestAgent, room, func(j *livekit.Job) { running <- j })
		}
		run("0")
		job := <-running
		run("refused")
		qt.allQueued()
		for range 3 {
			w.reportManually(0, available)
		}
		start := time.Now()
		for i := range 5 {
			w.mu.Lock()
			w.slots++
			w.mu.Unlock()
			w.SendUpdateJob(&livekit.UpdateJobStatus{JobId: job.Id, Status: livekit.JobStatus_JS_SUCCESS})
			run(strconv.Itoa(i + 1))
			job = <-running
		}
		require.Less(t, time.Since(start), 2500*time.Millisecond, "the worker was paused")
	})

	run(t, "a worker that reports an invalid load gets jobs if it is available", func(t *testing.T) {
		available := livekit.WorkerStatus_WS_AVAILABLE
		for _, load := range []float64{math.NaN(), math.Inf(-1), -1} {
			qt := newQueueTest(t, agent.Config{})
			w := newSlotWorker(qt.server, queueTestAgent, nil)
			w.manual.Store(true)
			w.reportManually(2, available)
			w.SendUpdateWorker(&livekit.UpdateWorkerStatus{Status: &available, Load: float32(load)})
			time.Sleep(100 * time.Millisecond)
			qt.requireResult(true, qt.launch(ctx, queueTestAgent, "alone"))

			other := newSlotWorker(qt.server, queueTestAgent, nil)
			other.release()
			time.Sleep(100 * time.Millisecond)
			qt.requireResult(true, qt.launch(ctx, queueTestAgent, "with another worker"))
		}
	})

	run(t, "a job fails at once if waiting is turned off", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: -1})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		start := time.Now()
		qt.requireResult(false, qt.launch(ctx, queueTestAgent, "job"))
		require.Less(t, time.Since(start), 2*time.Second)
		w.release()
		time.Sleep(50 * time.Millisecond)
		qt.requireResult(true, qt.launch(ctx, queueTestAgent, "next"))
	})

	run(t, "a job asks all workers if waiting is turned off", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: -1})
		var asked atomic.Int32
		for range 3 {
			w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
				if asked.Add(1) < 3 {
					r.Reject()
				} else {
					r.Accept()
				}
				return true
			})
			w.release()
		}
		time.Sleep(50 * time.Millisecond)
		qt.requireResult(true, qt.launch(ctx, queueTestAgent, "job"))
		require.EqualValues(t, 3, asked.Load())
	})

	run(t, "a worker that hangs is asked last if waiting is turned off", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: -1})
		var hangs atomic.Bool
		hangs.Store(true)
		hung := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool { return hangs.Load() })
		hung.release()
		time.Sleep(100 * time.Millisecond)
		missed := qt.launch(context.Background(), queueTestAgent, "missed")
		time.Sleep(agent.AssignJobTimeout)
		qt.requireResult(false, missed)
		require.Equal(t, []string{"missed"}, hung.offers())

		free := newSlotWorker(qt.server, queueTestAgent, nil)
		for i := range 20 {
			free.release()
			time.Sleep(100 * time.Millisecond)
			qt.requireResult(true, qt.launch(context.Background(), queueTestAgent, strconv.Itoa(i)))
		}
		require.Len(t, hung.offers(), 1)

		// it is the only one with a free place
		hangs.Store(false)
		qt.requireResult(true, qt.launch(context.Background(), queueTestAgent, "last"))
		require.Equal(t, []string{"last"}, hung.jobs())
	})

	run(t, "jobs go to another worker when the connection of the first one is broken", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var broken atomic.Bool
		bad := newSlotWorker(testutils.NewTestServerWithService(&brokenConnService{AgentService: qt.server.AgentService, broken: &broken}), queueTestAgent, nil)
		good := newSlotWorker(qt.server, queueTestAgent, nil)
		var res []<-chan bool
		for i := range 3 {
			res = append(res, qt.launch(ctx, queueTestAgent, strconv.Itoa(i)))
		}
		qt.allQueued()
		broken.Store(true)
		bad.release()
		time.Sleep(100 * time.Millisecond)
		for range 3 {
			good.release()
		}
		for _, r := range res {
			qt.requireResult(true, r)
		}
	})
}

func (t *queueTest) requireNotDone(res <-chan bool) {
	t.Helper()
	select {
	case got := <-res:
		require.Fail(t, "job is not waiting", "assigned: %v", got)
	default:
	}
}

// Jobs that wait for longer than one request keep their place.
func TestJobQueueLongWait(t *testing.T) {
	t.Parallel()
	launch := func(qt *queueTest, n int) (want []string, res []<-chan bool) {
		for i := range n {
			want = append(want, strconv.Itoa(i))
			res = append(res, qt.launch(context.Background(), queueTestAgent, strconv.Itoa(i)))
			time.Sleep(100 * time.Millisecond)
		}
		return want, res
	}

	run(t, "on one node", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		start := time.Now()
		want, res := launch(qt, 20)
		time.Sleep(time.Until(start.Add(jobServerWait)))
		for i := range want {
			// also at a time at which the job is between two requests
			time.Sleep(130 * time.Millisecond)
			w.release()
			require.Eventually(t, func() bool { return len(w.jobs()) == i+1 }, 5*time.Second, time.Millisecond)
		}
		for _, r := range res {
			qt.requireResult(true, r)
		}
		require.Equal(t, want, w.jobs())
	})

	run(t, "when the only worker is replaced while the jobs are requested again", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		start := time.Now()
		want, res := launch(qt, 10)
		time.Sleep(time.Until(start.Add(jobServerWait + 600*time.Millisecond)))
		w.Close()
		time.Sleep(300 * time.Millisecond)
		w = newSlotWorker(qt.server, queueTestAgent, nil)
		for range want {
			w.release()
		}
		for _, r := range res {
			select {
			case assigned := <-r:
				require.True(t, assigned)
			case <-time.After(jobAttempt):
				require.Fail(t, "job still waits")
			}
		}
	})

	run(t, "is requested again soon when all workers were replaced", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		start := time.Now()
		res := qt.launch(context.Background(), queueTestAgent, "job")
		at := func(d time.Duration) { time.Sleep(time.Until(start.Add(d))) }
		at(time.Second)
		w := newSlotWorker(qt.server, queueTestAgent, nil) // for the second request, after 2s
		at(jobServerWait)
		w.Close()
		at(jobServerWait + 3*time.Second) // the third request found no worker. The next one is 2s after it, not 4s
		newSlotWorker(qt.server, queueTestAgent, nil).release()
		qt.requireResult(true, res)
		require.Less(t, time.Since(start), jobServerWait+5500*time.Millisecond)
	})

	run(t, "a worker that declines after the limit does not extend it", func(t *testing.T) {
		for _, free := range []bool{true, false} {
			qt := newQueueTest(t, agent.Config{JobQueueTimeout: 2 * time.Second})
			slow := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
				time.Sleep(5 * time.Second)
				r.Reject()
				return true
			})
			slow.release()
			time.Sleep(50 * time.Millisecond)
			start := time.Now()
			res := qt.launch(context.Background(), queueTestAgent, "job")
			time.Sleep(time.Second)
			other := newSlotWorker(qt.server, queueTestAgent, nil)
			if free {
				other.release()
			}
			qt.requireResult(free, res) // a free worker is still asked
			require.Less(t, time.Since(start), 5500*time.Millisecond)
			require.Len(t, slow.offers(), 1)
		}
	})

	run(t, "a worker that does not answer until the limit is not the only one that is asked", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 5 * time.Second})
		silent := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool { return true })
		silent.release()
		time.Sleep(50 * time.Millisecond)
		res := qt.launch(context.Background(), queueTestAgent, "job")
		time.Sleep(time.Second)
		other := newSlotWorker(qt.server, queueTestAgent, nil)
		other.release()
		time.Sleep(jobAttempt)
		qt.requireResult(true, res)
		require.Equal(t, []string{"job"}, other.jobs())
	})

	// declineLate declines all jobs, "job" only after the limit
	declineLate := func(r testutils.AgentJobRequest) bool {
		go func() { // the worker answers other offers in the meantime
			if r.Job.Room.Name == "job" {
				time.Sleep(9 * time.Second)
			}
			r.Reject()
		}()
		return true
	}

	run(t, "a free worker is asked after the limit although another job waits", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 5 * time.Second})
		newSlotWorker(qt.server, queueTestAgent, declineLate).release()
		start := time.Now()
		res := qt.launch(context.Background(), queueTestAgent, "job")
		time.Sleep(time.Second)
		free := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name == "job" {
				return false
			}
			r.Reject()
			return true
		})
		free.release()
		time.Sleep(time.Until(start.Add(6 * time.Second)))
		other := qt.launch(context.Background(), queueTestAgent, "other")
		time.Sleep(6 * time.Second)
		qt.requireResult(true, res)
		require.Equal(t, []string{"job"}, free.jobs())
		time.Sleep(jobAttempt)
		qt.requireResult(false, other)
	})

	run(t, "a worker that did not answer before is asked after the limit", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 5 * time.Second})
		silent := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			return r.Job.Room.Name == "old"
		})
		silent.release()
		time.Sleep(50 * time.Millisecond)
		old := qt.launch(context.Background(), queueTestAgent, "old")
		time.Sleep(jobAttempt)
		qt.requireResult(false, old)
		slow := newSlotWorker(qt.server, queueTestAgent, declineLate)
		slow.release()
		time.Sleep(50 * time.Millisecond)
		res := qt.launch(context.Background(), queueTestAgent, "job")
		time.Sleep(jobAttempt)
		qt.requireResult(true, res)
		require.Equal(t, []string{"job"}, slow.offers())
		require.Equal(t, []string{"job"}, silent.jobs())
	})

	run(t, "is requested once more before the limit", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 5 * time.Second})
		start := time.Now()
		res := qt.launch(context.Background(), queueTestAgent, "job")
		// it was requested twice, the next pause would be 4s
		time.Sleep(2500 * time.Millisecond)
		newSlotWorker(qt.server, queueTestAgent, nil).release()
		qt.requireResult(true, res)
		require.Less(t, time.Since(start), 5*time.Second)
	})

	run(t, "when another node gets free workers", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		start := time.Now()
		var res []<-chan bool
		for i := range 30 {
			res = append(res, qt.launch(context.Background(), queueTestAgent, strconv.Itoa(i)))
			time.Sleep(time.Until(start.Add(time.Duration(i+1) * 100 * time.Millisecond)))
		}
		time.Sleep(time.Until(start.Add(jobServerWait)))
		other := testutils.NewTestServerWithConfig(qt.bus, agent.Config{TargetLoad: agent.DefaultTargetLoad})
		t.Cleanup(func() {
			other.DrainConnections(1, true)
			time.Sleep(jobAttempt)
			stopServer(other)
		})
		w2 := newSlotWorker(other, queueTestAgent, nil)
		for range res {
			w2.release()
		}
		time.Sleep(time.Second) // some jobs went to the other node
		for range res {
			w.release()
		}
		// the others do not have to wait until they are requested again
		require.Eventually(t, func() bool { return len(w.jobs())+len(w2.jobs()) == len(res) }, 1500*time.Millisecond, 10*time.Millisecond)
		require.NotEmpty(t, w.jobs())
		require.NotEmpty(t, w2.jobs())
	})

	run(t, "an offer has its full time at the end of a request", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool {
			time.Sleep(2 * time.Second)
			return false
		})
		start := time.Now()
		res := qt.launch(context.Background(), queueTestAgent, "job")
		time.Sleep(time.Until(start.Add(jobAttempt - time.Second)))
		w.release()
		qt.requireResult(true, res)
		require.Equal(t, []string{"job"}, w.offers())
	})

	run(t, "a job keeps its worker when the response is lost", func(t *testing.T) {
		bus := &lossyBus{MessageBus: psrpc.NewLocalMessageBus()}
		qt := newQueueTestWithBus(t, bus, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		w.release()
		w.release()
		w.JobTerminations.On(func(*livekit.JobTermination) { t.Error("the job was terminated") })
		time.Sleep(50 * time.Millisecond)
		bus.dropResponse.Store(true)
		res := qt.launch(context.Background(), queueTestAgent, "job")
		time.Sleep(jobAttempt)
		qt.requireResult(true, res)
		require.False(t, bus.dropResponse.Load())
		require.Equal(t, []string{"job"}, w.jobs())
	})

	run(t, "with a second full node", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		want, res := launch(qt, 10)
		qt.allQueued()
		other := testutils.NewTestServerWithConfig(qt.bus, agent.Config{TargetLoad: agent.DefaultTargetLoad})
		t.Cleanup(func() {
			other.DrainConnections(1, true)
			time.Sleep(jobAttempt)
			stopServer(other)
		})
		newSlotWorker(other, queueTestAgent, nil)
		time.Sleep(2*jobServerWait + time.Second) // more than two requests
		for i := range want {
			w.release()
			require.Eventually(t, func() bool { return len(w.jobs()) == i+1 }, 5*time.Second, time.Millisecond)
		}
		for _, r := range res {
			qt.requireResult(true, r)
		}
		require.Equal(t, want, w.jobs())
	})
}

// The request for a job ends while the job is still being sent to a worker, so the
// client requests it again.
func TestJobQueueSlowAssignment(t *testing.T) {
	t.Parallel()
	run(t, "the job runs on one worker, which the client can reach", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var slow *slotWorker
		slow = newSlotWorker(testutils.NewTestServerWithService(&brokenConnService{
			AgentService: qt.server.AgentService,
			broken:       &atomic.Bool{},
			delay: func(msg *livekit.ServerMessage) time.Duration {
				if msg.GetAssignment() != nil {
					return 9 * time.Second
				}
				return 0
			},
		}), queueTestAgent, func(r testutils.AgentJobRequest) bool {
			slow.mu.Lock()
			slow.slots--
			slow.mu.Unlock()
			time.AfterFunc(4*time.Second, r.Accept)
			return true
		})
		terminated := make(chan string, 2)
		slow.JobTerminations.On(func(*livekit.JobTermination) { terminated <- "slow" })
		var job *livekit.Job
		res := qt.launchJob(context.Background(), queueTestAgent, "job", func(j *livekit.Job) { job = j })
		time.Sleep(18 * time.Second)
		slow.release()
		time.Sleep(5 * time.Second)
		require.Empty(t, slow.jobs(), "the job is still being sent")
		other := newSlotWorker(qt.server, queueTestAgent, nil)
		other.JobTerminations.On(func(*livekit.JobTermination) { terminated <- "other" })
		other.release()

		time.Sleep(10 * time.Second)
		qt.requireResult(true, res)
		require.Len(t, slow.jobs(), 1)
		require.Len(t, other.jobs(), 1)
		require.Len(t, terminated, 1)
		require.Equal(t, "slow", <-terminated)

		_, err := qt.client.TerminateJob(context.Background(), job.Id, rpc.JobTerminateReason_TERMINATION_REQUESTED)
		require.NoError(t, err)
		synctest.Wait()
		require.Len(t, terminated, 1)
		require.Equal(t, "other", <-terminated)
	})
}

// An offer is still being sent to a worker when the client requests the job again.
func TestJobQueueSlowOffer(t *testing.T) {
	t.Parallel()
	run(t, "the job is not lost", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var slowOffers atomic.Bool
		slow := newSlotWorker(testutils.NewTestServerWithService(&brokenConnService{
			AgentService: qt.server.AgentService,
			broken:       &atomic.Bool{},
			delay: func(msg *livekit.ServerMessage) time.Duration {
				if msg.GetAvailability() != nil && slowOffers.Load() {
					return 13 * time.Second // other messages are sent before it
				}
				return 0
			},
		}), queueTestAgent, func(testutils.AgentJobRequest) bool { return slowOffers.Load() }) // no answer
		slowOffers.Store(true)
		res := qt.launch(context.Background(), queueTestAgent, "job")
		time.Sleep(18 * time.Second)
		slow.release()
		time.Sleep(17 * time.Second)
		qt.requireWaiting(res)
		good := newSlotWorker(qt.server, queueTestAgent, nil)
		good.release()
		time.Sleep(20 * time.Second) // the slow worker was asked once more
		qt.requireResult(true, res)
		require.Len(t, good.jobs(), 1)
	})
}

// A worker that answers after the offer timed out may have been asked again by then.
func TestJobQueueLateAnswer(t *testing.T) {
	t.Parallel()
	for _, accepts := range []bool{true, false} {
		run(t, fmt.Sprintf("the job runs once, accepts=%v", accepts), func(t *testing.T) {
			qt := newQueueTest(t, agent.Config{})
			first := true
			w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
				if !first {
					time.Sleep(time.Second) // the late answer is there before this one
					return false
				}
				first = false
				go func() {
					time.Sleep(agent.AssignJobTimeout + 500*time.Millisecond)
					if accepts {
						r.Accept()
					} else {
						r.Reject()
					}
				}()
				return true
			})
			w.release()
			res := qt.launch(context.Background(), queueTestAgent, "job")
			time.Sleep(agent.DefaultJobQueueTimeout)
			qt.requireResult(true, res)
			require.Len(t, w.jobs(), 1)
			require.Greater(t, len(w.offers()), 1)
		})
	}
}

func TestJobQueueCancel(t *testing.T) {
	t.Parallel()
	run(t, "a job that waits", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancelled := qt.launch(ctx, queueTestAgent, "cancelled")
		next := qt.launch(context.Background(), queueTestAgent, "next")
		qt.allQueued()

		cancel()
		qt.requireResult(false, cancelled)
		time.Sleep(50 * time.Millisecond)
		w.release()
		qt.requireResult(true, next)
		require.Equal(t, []string{"next"}, w.offers(), "the cancelled job must not be offered")
	})

	run(t, "a job that is on its way to a server", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancelled := qt.launch(ctx, queueTestAgent, "cancelled")
		time.Sleep(80 * time.Millisecond) // the client selects a server
		cancel()
		qt.requireResult(false, cancelled)
		time.Sleep(2 * time.Second) // the client cancels it again until a server has it
		w.release()
		time.Sleep(300 * time.Millisecond)
		require.Empty(t, w.offers())
	})

	run(t, "a job that was not sent yet", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		w.release()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		qt.requireResult(false, qt.launch(ctx, queueTestAgent, "cancelled"))
		qt.allQueued()
		require.Empty(t, w.offers())
	})

	run(t, "a job that is offered to a worker", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		offered := make(chan testutils.AgentJobRequest, 1)
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			if r.Job.Room.Name == "cancelled" {
				offered <- r
				return true
			}
			return false
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancelled := qt.launch(ctx, queueTestAgent, "cancelled")
		next := qt.launch(context.Background(), queueTestAgent, "next")
		qt.allQueued()
		w.release()
		r := <-offered

		cancel()
		qt.requireResult(false, cancelled)
		qt.requireResult(true, next)
		r.Accept() // too late
		time.Sleep(100 * time.Millisecond)
		require.Equal(t, []string{"next"}, w.jobs())
	})
}

// A job that is cancelled at any time around its assignment does not keep a worker.
func TestJobQueueCancelDuringAssignment(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var mu sync.Mutex
		running := make(map[string]bool)
		assigned := 0
		w := qt.server.SimulateAgentWorker(
			testutils.WithJobAvailabilityHandler(func(r testutils.AgentJobRequest) {
				time.AfterFunc(rand.N(100*time.Millisecond), r.Accept)
			}),
			testutils.WithJobAssignmentHandler(func(j *livekit.Job) testutils.JobLoad {
				mu.Lock()
				defer mu.Unlock()
				running[j.Id] = true
				assigned++
				return testutils.NewStableJobLoad(0)
			}),
		)
		w.JobTerminations.On(func(m *livekit.JobTermination) {
			mu.Lock()
			defer mu.Unlock()
			delete(running, m.JobId)
		})
		w.Register(queueTestAgent, livekit.JobType_JT_ROOM)
		time.Sleep(100 * time.Millisecond)

		var kept atomic.Int32
		var wg sync.WaitGroup
		for range 400 {
			wg.Go(func() {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				inc := qt.client.LaunchJob(ctx, &agent.JobRequest{JobType: livekit.JobType_JT_ROOM, AgentName: queueTestAgent, Room: &livekit.Room{}})
				// it takes 200ms to select a server
				time.AfterFunc(rand.N(400*time.Millisecond), cancel)
				inc.ForEach(func(*livekit.Job) { kept.Add(1) })
			})
			time.Sleep(2 * time.Millisecond)
		}
		wg.Wait()
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(running) == int(kept.Load())
		}, 5*time.Second, 10*time.Millisecond)
		require.Greater(t, assigned, int(kept.Load()), "no job was cancelled late")
	})
}

func TestJobWaitState(t *testing.T) {
	t.Parallel()
	launch := func(qt *queueTest, ctx context.Context) <-chan agent.JobWaitState {
		states := make(chan agent.JobWaitState, 10)
		qt.client.LaunchJob(ctx, &agent.JobRequest{
			JobType:   livekit.JobType_JT_ROOM,
			AgentName: queueTestAgent,
			Room:      &livekit.Room{Name: "room"},
			OnWait:    func() func(agent.JobWaitState) { return func(s agent.JobWaitState) { states <- s } },
		})
		return states
	}
	requireState := func(t *testing.T, want agent.JobWaitState, states <-chan agent.JobWaitState) {
		t.Helper()
		select {
		case got := <-states:
			require.Equal(t, want, got)
		case <-time.After(5 * time.Second):
			require.Fail(t, "no state", "want %v", want)
		}
	}
	requireNoState := func(t *testing.T, states <-chan agent.JobWaitState) {
		t.Helper()
		select {
		case got := <-states:
			require.Fail(t, "unexpected state", "got %v", got)
		case <-time.After(2 * jobAttempt): // also not when it is requested again
		}
	}

	run(t, "a job that gets a worker at once does not wait", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		newSlotWorker(qt.server, queueTestAgent, nil).release()
		states := launch(qt, context.Background())
		requireState(t, agent.JobAssigned, states)
		requireNoState(t, states)
	})

	run(t, "a job waits and gets a worker", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		states := launch(qt, context.Background())
		requireState(t, agent.JobWaiting, states)
		requireNoState(t, states)
		w.release()
		requireState(t, agent.JobAssigned, states)
	})

	run(t, "a job waits and gets no worker", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 3 * time.Second})
		newSlotWorker(qt.server, queueTestAgent, nil)
		states := launch(qt, context.Background())
		requireState(t, agent.JobWaiting, states)
		requireState(t, agent.JobFailed, states)
	})

	run(t, "a job does not wait if waiting is turned off", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: -1})
		w := newSlotWorker(qt.server, queueTestAgent, func(testutils.AgentJobRequest) bool {
			time.Sleep(3 * time.Second)
			return false
		})
		w.release()
		time.Sleep(50 * time.Millisecond)
		requireState(t, agent.JobAssigned, launch(qt, context.Background()))
	})

	run(t, "a job waits and is cancelled", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		newSlotWorker(qt.server, queueTestAgent, nil)
		ctx, cancel := context.WithCancel(context.Background())
		states := launch(qt, ctx)
		requireState(t, agent.JobWaiting, states)
		cancel()
		requireState(t, agent.JobCancelled, states)
	})

	run(t, "a job that an agent refuses for good has failed", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, queueTestAgent, func(r testutils.AgentJobRequest) bool {
			r.Terminate()
			return true
		})
		w.release()
		requireState(t, agent.JobFailed, launch(qt, context.Background()))
	})

	run(t, "the client tells if the agent has no workers", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		var noWorkers uatomic.Bool
		req := &agent.JobRequest{
			JobType:   livekit.JobType_JT_ROOM,
			AgentName: queueTestAgent,
			Room:      &livekit.Room{Name: "room"},
			NoWorkers: &noWorkers,
		}
		qt.client.LaunchJob(context.Background(), req)
		time.Sleep(3 * time.Second)
		for range 100 { // also while the job is requested again
			require.True(t, noWorkers.Load())
			time.Sleep(100 * time.Millisecond)
		}
		w := newSlotWorker(qt.server, queueTestAgent, nil)
		time.Sleep(15 * time.Second)
		require.False(t, noWorkers.Load(), "the job waits on a server")
		w.Close()
		time.Sleep(20 * time.Second)
		require.False(t, noWorkers.Load(), "the job has been waiting")

		time.Sleep(agent.DefaultJobQueueTimeout)
		qt.client.LaunchJob(context.Background(), req)
		time.Sleep(3 * time.Second)
		require.True(t, noWorkers.Load())
		newSlotWorker(qt.server, queueTestAgent, nil).release()
		time.Sleep(15 * time.Second)
		require.False(t, noWorkers.Load(), "a worker took the job at once")
	})

	run(t, "an agent without a name gets a job when it is back after a restart", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{})
		w := newSlotWorker(qt.server, "", nil)
		w.release()
		qt.requireResult(true, qt.launch(context.Background(), "", "first")) // the client knows the agent now
		w.Close()
		time.Sleep(100 * time.Millisecond)
		res := qt.launch(context.Background(), "", "second")
		var noWorkers uatomic.Bool
		qt.client.LaunchJob(context.Background(), &agent.JobRequest{
			JobType:   livekit.JobType_JT_ROOM,
			Room:      &livekit.Room{Name: "third"},
			NoWorkers: &noWorkers,
		})
		time.Sleep(3 * time.Second)
		require.False(t, noWorkers.Load(), "it is only for named agents")
		w = newSlotWorker(qt.server, "", nil)
		w.release()
		w.release()
		time.Sleep(10 * time.Second)
		qt.requireResult(true, res)
		require.ElementsMatch(t, []string{"second", "third"}, w.jobs())
	})

	run(t, "a job for an agent without workers does not wait", func(t *testing.T) {
		qt := newQueueTest(t, agent.Config{JobQueueTimeout: 2500 * time.Millisecond})
		// it takes the time in which a server is selected to find out
		newSlotWorker(qt.server, "other", nil)
		requireState(t, agent.JobFailed, launch(qt, context.Background()))
	})
}

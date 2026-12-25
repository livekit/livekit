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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

func newSelectorTestWorkers(n int) []*agent.Worker {
	workers := make([]*agent.Worker, n)
	for i := range workers {
		workers[i] = agent.NewWorker(agent.MakeWorkerRegistration(), "key", "secret", nil, logger.GetLogger())
	}
	return workers
}

func evenCandidates(workers ...*agent.Worker) []workerCandidate {
	var candidates []workerCandidate
	for _, w := range workers {
		candidates = append(candidates, workerCandidate{w, 1})
	}
	return candidates
}

// pickN picks n times, with every job answered before the next is offered.
func pickN(s *workerSelector, candidates []workerCandidate, n int) []*agent.Worker {
	var picked []*agent.Worker
	for range n {
		w := s.pick(candidates, false)
		s.release(w, true)
		picked = append(picked, w)
	}
	return picked
}

func TestWorkerSelectorRoundRobin(t *testing.T) {
	w := newSelectorTestWorkers(4)

	t.Run("workers take turns whatever their load", func(t *testing.T) {
		s := newWorkerSelector(agent.WorkerSelectionRoundRobin)
		candidates := []workerCandidate{{w[0], 0.1}, {w[1], 1}, {w[2], 0.5}}
		require.Equal(t, []*agent.Worker{w[0], w[1], w[2], w[0], w[1], w[2]}, pickN(s, candidates, 6))
	})

	t.Run("the order holds when workers come and go", func(t *testing.T) {
		s := newWorkerSelector(agent.WorkerSelectionRoundRobin)
		require.Equal(t, []*agent.Worker{w[0], w[1]}, pickN(s, evenCandidates(w[0], w[1], w[2]), 2))
		// the next in line leaves
		s.remove(w[2])
		require.Equal(t, []*agent.Worker{w[0], w[1]}, pickN(s, evenCandidates(w[0], w[1]), 2))
		// a new worker gets one turn, not all the turns it was not there for
		require.Equal(t, []*agent.Worker{w[3], w[0], w[1], w[3]}, pickN(s, evenCandidates(w[0], w[1], w[3]), 4))
	})
}

func TestWorkerSelectorWeightedRoundRobin(t *testing.T) {
	w := newSelectorTestWorkers(3)
	s := newWorkerSelector(agent.WorkerSelectionWeightedRoundRobin)
	// powers of two add up without rounding
	candidates := []workerCandidate{{w[0], 0.5}, {w[1], 0.25}, {w[2], 0.25}}
	// the turns are shared 2:1:1, and w[0] does not take its two in a row
	require.Equal(t, []*agent.Worker{w[0], w[1], w[2], w[0], w[0], w[1], w[2], w[0]}, pickN(s, candidates, 8))
}

func TestWorkerSelectorWeightedRoundRobinKeepsSharesOnRetry(t *testing.T) {
	w := newSelectorTestWorkers(3)
	s := newWorkerSelector(agent.WorkerSelectionWeightedRoundRobin)
	candidates := []workerCandidate{{w[0], 0.25}, {w[1], 0.5}, {w[2], 0.75}}

	const jobs = 12000
	counts := make(map[*agent.Worker]int)
	for range jobs {
		picked := s.pick(candidates, false)
		if picked == w[2] {
			// declines every job
			s.release(picked, false)
			picked = s.pick(candidates[:2], true)
		}
		s.release(picked, true)
		counts[picked]++
	}
	require.InDelta(t, jobs/3, counts[w[0]], jobs*0.02)
	require.InDelta(t, jobs*2/3, counts[w[1]], jobs*0.02)
}

func TestWorkerSelectorLeastConnections(t *testing.T) {
	t.Run("the worker with the fewest running jobs is picked", func(t *testing.T) {
		w := newSelectorTestWorkers(3)
		w[0].AttachJob(&livekit.Job{Id: "a"})
		w[0].AttachJob(&livekit.Job{Id: "b"})
		w[2].AttachJob(&livekit.Job{Id: "c"})
		s := newWorkerSelector(agent.WorkerSelectionLeastConnections)
		// the capacity a worker reports does not matter
		candidates := []workerCandidate{{w[0], 1}, {w[1], 0.1}, {w[2], 1}}
		require.Equal(t, []*agent.Worker{w[1], w[1]}, pickN(s, candidates, 2))

		_, err := w[0].UpdateJobStatus(&livekit.UpdateJobStatus{JobId: "a", Status: livekit.JobStatus_JS_SUCCESS})
		require.NoError(t, err)
		_, err = w[0].UpdateJobStatus(&livekit.UpdateJobStatus{JobId: "b", Status: livekit.JobStatus_JS_SUCCESS})
		require.NoError(t, err)
		// now tied with w[1], which had the last turn
		require.Equal(t, []*agent.Worker{w[0], w[1], w[0]}, pickN(s, candidates, 3))
	})

	t.Run("a burst is spread before any worker answers", func(t *testing.T) {
		w := newSelectorTestWorkers(3)
		s := newWorkerSelector(agent.WorkerSelectionLeastConnections)
		counts := make(map[*agent.Worker]int)
		for range 9 {
			counts[s.pick(evenCandidates(w...), false)]++
		}
		require.Equal(t, map[*agent.Worker]int{w[0]: 3, w[1]: 3, w[2]: 3}, counts)
	})

	t.Run("a burst fills up the least busy worker first", func(t *testing.T) {
		w := newSelectorTestWorkers(2)
		w[0].AttachJob(&livekit.Job{Id: "a"})
		w[0].AttachJob(&livekit.Job{Id: "b"})
		s := newWorkerSelector(agent.WorkerSelectionLeastConnections)
		var picked []*agent.Worker
		for range 4 {
			picked = append(picked, s.pick(evenCandidates(w...), false))
		}
		// w[1] catches up, and then they take turns
		require.Equal(t, []*agent.Worker{w[1], w[1], w[0], w[1]}, picked)
	})
}

func TestWorkerSelectorLeastConnectionsAvoidsFailingWorker(t *testing.T) {
	w := newSelectorTestWorkers(2)
	w[1].AttachJob(&livekit.Job{Id: "a"})
	s := newWorkerSelector(agent.WorkerSelectionLeastConnections)

	require.Same(t, w[0], s.pick(evenCandidates(w...), false))
	s.release(w[0], false)
	// w[0] still runs fewer jobs, but it does not take them
	require.Equal(t, []*agent.Worker{w[1], w[1]}, pickN(s, evenCandidates(w...), 2))
	// it is better than none
	require.Same(t, w[0], s.pick(evenCandidates(w[0]), false))
	s.release(w[0], false)

	s.state(w[0]).lastFailed = time.Now().Add(-failedOfferCooldown)
	require.Equal(t, []*agent.Worker{w[0], w[0]}, pickN(s, evenCandidates(w...), 2))
}

func TestWorkerSelectorWeightedRandom(t *testing.T) {
	w := newSelectorTestWorkers(2)
	for _, strategy := range []agent.WorkerSelection{"", agent.WorkerSelectionWeightedRandom} {
		s := newWorkerSelector(strategy)
		counts := make(map[*agent.Worker]int)
		for _, picked := range pickN(s, []workerCandidate{{w[0], 0.9}, {w[1], 0.1}}, 10000) {
			counts[picked]++
		}
		require.InDelta(t, 9000, counts[w[0]], 300)
	}
}

func TestWorkerSelectorKeepsNoStateOfRemovedWorkers(t *testing.T) {
	w := newSelectorTestWorkers(1)
	s := newWorkerSelector(agent.WorkerSelectionLeastConnections)
	s.pick(evenCandidates(w...), false)
	s.remove(w[0])
	// the worker disconnected while it was answering
	s.release(w[0], false)
	require.Empty(t, s.states)
}

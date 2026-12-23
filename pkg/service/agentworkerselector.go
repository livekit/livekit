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
	"math/rand"
	"slices"
	"time"

	"github.com/livekit/livekit-server/pkg/agent"
)

// failedOfferCooldown is how long least connections prefers other workers over
// one that did not take a job.
const failedOfferCooldown = 10 * time.Second

// workerCandidate is a worker that can take a job, with the capacity it has
// left, which is always positive.
type workerCandidate struct {
	worker   *agent.Worker
	capacity float32
}

type workerSelectionState struct {
	// the turn the worker was last picked on, 0 if never
	lastPicked uint64
	// smooth weighted round robin credit
	credit float32
	// jobs offered to the worker that it has not answered yet
	pending int
	// when the worker last did not take a job it was offered
	lastFailed time.Time
}

// workerSelector picks workers by the configured strategy. It is not safe for
// concurrent use; AgentHandler guards it with its mutex.
type workerSelector struct {
	strategy agent.WorkerSelection
	turn     uint64
	states   map[*agent.Worker]*workerSelectionState
}

func newWorkerSelector(strategy agent.WorkerSelection) *workerSelector {
	return &workerSelector{
		strategy: strategy,
		states:   make(map[*agent.Worker]*workerSelectionState),
	}
}

func (s *workerSelector) state(w *agent.Worker) *workerSelectionState {
	st, ok := s.states[w]
	if !ok {
		st = &workerSelectionState{}
		s.states[w] = st
	}
	return st
}

// pick returns one of the candidates, which must not be empty. The job counts
// against the worker until release is called. retry is set if other workers did
// not take the job and are no longer candidates.
func (s *workerSelector) pick(candidates []workerCandidate, retry bool) *agent.Worker {
	var picked *agent.Worker
	switch s.strategy {
	case agent.WorkerSelectionRoundRobin:
		picked = s.pickRoundRobin(candidates)
	case agent.WorkerSelectionWeightedRoundRobin:
		if retry {
			// The first pick settled the credits of this job. Settling them again
			// without the workers that did not take it would skew the shares.
			picked = pickWeightedRandom(candidates)
		} else {
			picked = s.pickWeightedRoundRobin(candidates)
		}
	case agent.WorkerSelectionLeastConnections:
		picked = s.pickLeastConnections(candidates)
	default:
		picked = pickWeightedRandom(candidates)
	}

	s.turn++
	st := s.state(picked)
	st.lastPicked = s.turn
	st.pending++
	return picked
}

// release ends the count pick started, once the worker tracks the job as running
// or failed to take it.
func (s *workerSelector) release(w *agent.Worker, taken bool) {
	// the worker may have been removed while it was answering
	st, ok := s.states[w]
	if !ok {
		return
	}
	st.pending--
	if taken {
		st.lastFailed = time.Time{}
	} else {
		st.lastFailed = time.Now()
	}
}

func (s *workerSelector) remove(w *agent.Worker) {
	delete(s.states, w)
}

func pickWeightedRandom(candidates []workerCandidate) *agent.Worker {
	var total float32
	for _, c := range candidates {
		total += c.capacity
	}
	remaining := rand.Float32() * total
	for _, c := range candidates {
		if remaining -= c.capacity; remaining <= 0 {
			return c.worker
		}
	}
	return candidates[len(candidates)-1].worker
}

// pickRoundRobin picks the worker that has waited longest for a turn, so the
// order holds as workers come, go and fill up.
func (s *workerSelector) pickRoundRobin(candidates []workerCandidate) *agent.Worker {
	picked := candidates[0].worker
	for _, c := range candidates[1:] {
		if s.state(c.worker).lastPicked < s.state(picked).lastPicked {
			picked = c.worker
		}
	}
	return picked
}

// pickWeightedRoundRobin is smooth weighted round robin: every candidate earns
// its capacity as credit, and the one with the most credit pays the total. The
// turns of a worker are spread out instead of coming in a row.
func (s *workerSelector) pickWeightedRoundRobin(candidates []workerCandidate) *agent.Worker {
	var total float32
	var picked *agent.Worker
	for _, c := range candidates {
		total += c.capacity
		s.state(c.worker).credit += c.capacity
		if picked == nil || s.state(c.worker).credit > s.state(picked).credit {
			picked = c.worker
		}
	}
	s.state(picked).credit -= total
	return picked
}

// pickLeastConnections counts the jobs a worker was offered as well as those it
// runs, so that a burst does not all land on the same worker. Workers with the
// same count take turns.
//
// A worker that does not take jobs keeps the lowest count, so it would get every
// job. It is picked only if there is no other until failedOfferCooldown passes.
func (s *workerSelector) pickLeastConnections(candidates []workerCandidate) *agent.Worker {
	var picked *agent.Worker
	var best [3]uint64
	for _, c := range candidates {
		st := s.state(c.worker)
		var cooling uint64
		if !st.lastFailed.IsZero() && time.Since(st.lastFailed) < failedOfferCooldown {
			cooling = 1
		}
		rank := [3]uint64{cooling, uint64(c.worker.RunningJobCount() + st.pending), st.lastPicked}
		if picked == nil || slices.Compare(rank[:], best[:]) < 0 {
			picked, best = c.worker, rank
		}
	}
	return picked
}

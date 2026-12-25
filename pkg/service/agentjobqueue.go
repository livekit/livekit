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
	"errors"
	"slices"
	"time"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/protocol/livekit"
)

var errJobCancelled = errors.New("job was cancelled")

// waitingJob is a job that has no worker yet. It waits in a jobQueue if no
// worker takes it at once.
type waitingJob struct {
	id        livekit.JobID
	createdAt int64
	queuedAt  time.Time
	// waited is set when no worker could be asked, so that the job had to wait.
	waited bool
	// asked holds what each worker that was asked to take this job answered.
	asked map[*agent.Worker]workerAnswer
	// offered is the worker that was picked for this job, until it has answered.
	offered *agent.Worker
	// headStart is until when newer jobs may only ask offered, see offerHeadStart.
	headStart time.Time
	// turn is set as long as the offer counts in workerCapacity.offers. It ends
	// that after offerTurn.
	turn *time.Timer
	// offers delivers offered to the job's request.
	offers chan *agent.Worker
	// cancel ends the job's request.
	cancel context.CancelCauseFunc
	// stop is when the job's request stops waiting.
	stop time.Time
	// away is set while the job keeps its place in the queue without a request,
	// see requestAgainTimeout.
	away bool
}

func newWaitingJob(job *livekit.Job, cancel context.CancelCauseFunc) *waitingJob {
	createdAt := job.CreatedAt
	if createdAt == 0 {
		// from a node that does not set it
		createdAt = time.Now().UnixNano()
	}
	return &waitingJob{
		id:        livekit.JobID(job.Id),
		createdAt: createdAt,
		queuedAt:  time.Now(),
		asked:     make(map[*agent.Worker]workerAnswer),
		offers:    make(chan *agent.Worker, 1),
		cancel:    cancel,
	}
}

func (j *waitingJob) canAskLocked(w *agent.Worker, c *workerCapacity) bool {
	answer, asked := j.asked[w]
	return !asked || answer.version != c.version
}

// refusedByLocked tells if the worker seems not to want this job. One decline is
// not enough, because its last report may have been sent before it became full.
func (j *waitingJob) refusedByLocked(w *agent.Worker) bool {
	return j.asked[w].declines > 1
}

func (j *waitingJob) askLocked(w *agent.Worker, c *workerCapacity) {
	answer := j.asked[w]
	answer.version = c.version
	j.asked[w] = answer
	if !c.silentUntil.IsZero() {
		c.silentUntil = time.Now().Add(silentWorkerPause) // until it answers this one
	}
}

// jobQueue holds the jobs that wait for the same kind of worker, oldest first.
type jobQueue []*waitingJob

func (q jobQueue) insert(j *waitingJob) jobQueue {
	i := len(q)
	for i > 0 && q[i-1].createdAt > j.createdAt {
		i--
	}
	return slices.Insert(q, i, j)
}

// workerAnswer is how a worker answered a job.
type workerAnswer struct {
	// version is the workerCapacity.version when the worker was asked. It is not
	// asked again before that changes.
	version uint64
	// declines counts how often it declined although it seemed to have a place,
	// since it was full or seemed to be. With hadPlace, all of them count.
	declines int
	// hadPlace is set when it took another job after it declined this one, and did
	// not seem full. So it did not decline because it was full.
	hadPlace bool
}

// requestAgainTimeout is how long a job keeps its place in the queue after its
// request ended without a worker. A job that waits for longer than one request
// is requested again at once, and selecting a server takes 200ms.
const requestAgainTimeout = 500 * time.Millisecond

// homeAffinity is the bid of a node that runs a job, or that has a free worker for
// a job that waited there. It is higher than that of a node with any number of
// free workers.
const homeAffinity = 1e6

// declinedWorkerPause is how long a worker that declined a job gets no waiting
// jobs, unless it reports that it is available before. It is longer than the
// interval at which the SDKs report.
const declinedWorkerPause = 3 * time.Second

// declinedJobPause is how long a worker that seems full gets no other job after it
// declined one. Else it would be asked for all waiting jobs without a break, and a
// place that becomes free would go to the job that it is asked for just then.
const declinedJobPause = 100 * time.Millisecond

// silentWorkerPause is how long other workers, also those of other nodes, go before
// a worker that did not answer an offer in time. After that it gets one job, in case
// it only missed that offer.
const silentWorkerPause = time.Minute

// offerTurn is how long an offer that is not answered keeps others from the worker.
const offerTurn = 500 * time.Millisecond

// offerHeadStart is how long newer jobs wait while a job asks a worker that may
// have become full. Otherwise they could take the last places of the other workers
// before it is declined. A full worker declines at once, taking a job can last longer.
const offerHeadStart = 100 * time.Millisecond

// workerCapacity is what the job queue knows about a worker.
type workerCapacity struct {
	// version changes whenever the worker may have become able to take a job.
	version uint64
	// unsettled is set when a job of the worker started or ended, until its next
	// report, or until declinedWorkerPause after it declined a job. If it declines
	// a job then, it may just have no place.
	unsettled bool
	// offers is how many waiting jobs ask this worker now.
	offers int
	// sending is the job whose offer is being sent. The next one has to wait, so
	// that the worker gets them in order.
	sending *waitingJob
	// silentUntil is set when the worker did not answer an offer in time, until it
	// answers one, see silentWorkerPause.
	silentUntil time.Time
	// taken counts the jobs that it took since it was full or last declined a job
	// that it had not refused before. It seems to have as many free places.
	taken int
	// paused is set after the worker declined a job because it may have no place,
	// until version changes.
	paused bool
	// choosy is set after the worker declined a job although it seemed to have a
	// place, until it is full. It is not paused then.
	choosy bool
	// declined counts the jobs that it declined since version changed or it took
	// one, without those that it is known to refuse, see workerAnswer.hadPlace.
	declined int
}

// seemsFull tells if the worker declined so many jobs in a row that it most likely
// has no place, although it reports that it is available.
func (c *workerCapacity) seemsFull() bool {
	return c.declined >= 5
}

func (c *workerCapacity) isSilent() bool {
	return time.Now().Before(c.silentUntil)
}

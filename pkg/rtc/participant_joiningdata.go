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

package rtc

import (
	"sync"
	"time"

	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
)

const (
	// reliable data held for participants still joining, across the node
	cMaxJoiningReliableNodeBytes = 64_000_000

	// at most one log per reason in this interval across the node
	joiningDropLogInterval = 10 * time.Second
)

// why reliable data for a joining participant was dropped
const (
	// unsequenced data refused past the participant's allowance
	joiningDropReasonParticipantLimit = "participant_limit"
	// unsequenced data refused past the node's budget for it
	joiningDropReasonNodeLimit = "node_limit"
	// refused sequenced data, or a migration's backlog, no longer in the room's cache at the replay
	joiningDropReasonCacheAgedOut = "cache_aged_out"
	// held or refused data of a participant that closed before its data channel opened
	joiningDropReasonNeverConnected = "never_connected"
	// the replay's write failed
	joiningDropReasonReplayWriteFailed = "replay_write_failed"
)

var (
	nodeJoiningDataBudget = newJoiningDataBudget(cMaxJoiningReliableNodeBytes)
	// unsequenced data has a budget of its own, so sequenced data can't crowd it out
	nodeJoiningUnsequencedDataBudget = newJoiningDataBudget(cMaxJoiningReliableNodeBytes)
)

type joiningDataKey struct {
	first *byte
	len   int
}

// joiningDataBudget bounds the reliable data held for joining participants. A buffer held by
// several participants, a broadcast's, is counted once. It also counts what is dropped and limits
// how often that is logged.
type joiningDataBudget struct {
	lock     sync.Mutex
	maxBytes int
	bytes    int
	refs     map[joiningDataKey]int

	dropped       map[string]int
	lastLoggedAt  map[string]time.Time
	logSuppressed map[string]int
}

func newJoiningDataBudget(maxBytes int) *joiningDataBudget {
	return &joiningDataBudget{
		maxBytes:      maxBytes,
		refs:          make(map[joiningDataKey]int),
		dropped:       make(map[string]int),
		lastLoggedAt:  make(map[string]time.Time),
		logSuppressed: make(map[string]int),
	}
}

// recordDrop counts n dropped messages, and says whether to log it and how many logs were held
// back since the last one
func (b *joiningDataBudget) recordDrop(reason string, n int) (shouldLog bool, suppressed int) {
	prometheus.RecordDataPacketDroppedWhileJoining(reason, n)

	b.lock.Lock()
	defer b.lock.Unlock()

	b.dropped[reason] += n
	if now := time.Now(); now.Sub(b.lastLoggedAt[reason]) >= joiningDropLogInterval {
		b.lastLoggedAt[reason] = now
		suppressed = b.logSuppressed[reason]
		b.logSuppressed[reason] = 0
		return true, suppressed
	}
	b.logSuppressed[reason]++
	return false, 0
}

func (b *joiningDataBudget) droppedCount(reason string) int {
	b.lock.Lock()
	defer b.lock.Unlock()

	return b.dropped[reason]
}

// acquire counts data as held, false if it is not held already and does not fit
func (b *joiningDataBudget) acquire(data []byte) bool {
	if len(data) == 0 {
		return true
	}

	key := joiningDataKey{first: &data[0], len: len(data)}
	b.lock.Lock()
	defer b.lock.Unlock()

	if n, ok := b.refs[key]; ok {
		b.refs[key] = n + 1
		return true
	}
	if b.bytes+len(data) > b.maxBytes {
		return false
	}
	b.refs[key] = 1
	b.bytes += len(data)
	return true
}

func (b *joiningDataBudget) release(data []byte) {
	if len(data) == 0 {
		return
	}

	key := joiningDataKey{first: &data[0], len: len(data)}
	b.lock.Lock()
	defer b.lock.Unlock()

	switch n := b.refs[key]; n {
	case 0:
	case 1:
		delete(b.refs, key)
		b.bytes -= len(data)
	default:
		b.refs[key] = n - 1
	}
}

func (b *joiningDataBudget) heldBytes() int {
	b.lock.Lock()
	defer b.lock.Unlock()

	return b.bytes
}

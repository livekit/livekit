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
	"fmt"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"

	"github.com/livekit/protocol/logger"
)

// A selected pair with no STUN request or response for this long is treated as dead.
// Above the 2 s keepalive interval and libwebrtc's 2.5 s ping interval on a stable pair.
const nominationFollowStaleAfter = 3 * time.Second

// A pair other than the selected one is dropped after no STUN for this long, which releases
// pairs of earlier ICE generations. Far longer than pion takes to report a selection.
const nominationFollowForgetAfter = 30 * time.Second

// nominationFollower lets a full ICE controlled agent follow a USE-CANDIDATE on a
// lower-priority pair once the selected pair has gone quiet. pion/ice ignores such a
// nomination, so a client whose UDP path dies cannot move to its ICE-TCP pair.
type nominationFollower struct {
	logger     logger.Logger
	staleAfter time.Duration
	now        func() time.Time

	lock     sync.Mutex
	pairs    map[string]*ice.CandidatePair
	selected string
}

func newNominationFollower(logger logger.Logger) *nominationFollower {
	return &nominationFollower{
		logger:     logger,
		staleAfter: nominationFollowStaleAfter,
		now:        time.Now,
		pairs:      make(map[string]*ice.CandidatePair),
	}
}

// handleBindingRequest runs on the ICE agent loop and must not call back into the agent.
// Returning true makes pion select the pair.
func (f *nominationFollower) handleBindingRequest(m *stun.Message, local, remote ice.Candidate, pair *ice.CandidatePair) bool {
	key := iceCandidatePairKey(local, remote)

	f.lock.Lock()
	now := f.now()
	f.pairs[key] = pair
	for k, p := range f.pairs {
		if k != key && k != f.selected && now.Sub(lastSTUNReceivedAt(p)) > nominationFollowForgetAfter {
			delete(f.pairs, k)
		}
	}
	selected := f.pairs[f.selected]
	f.lock.Unlock()

	// pion's built-in check already handled a nomination of a higher-priority pair
	if !m.Contains(stun.AttrUseCandidate) || selected == nil || selected == pair || pair.ResponsesReceived() == 0 {
		return false
	}

	// STUN only: pion credits received media to the selected pair whatever path it came on
	idle := now.Sub(lastSTUNReceivedAt(selected))
	if idle < f.staleAfter {
		return false
	}

	f.logger.Infow(
		"following nomination away from idle selected pair",
		"selectedPair", selected,
		"nominatedPair", pair,
		"selectedIdle", idle,
	)

	// pion reports the new selection on another goroutine, so record it now
	f.lock.Lock()
	f.selected = key
	f.lock.Unlock()
	return true
}

func (f *nominationFollower) setSelectedPair(pair *webrtc.ICECandidatePair) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.selected = webrtcCandidatePairKey(pair)
}

// -----------------------------------------------------------

func lastSTUNReceivedAt(pair *ice.CandidatePair) time.Time {
	last := pair.LastRequestReceivedAt()
	if t := pair.LastResponseReceivedAt(); t.After(last) {
		last = t
	}
	return last
}

func iceCandidatePairKey(local, remote ice.Candidate) string {
	return fmt.Sprintf(
		"%s|%s:%d|%s:%d",
		local.NetworkType().NetworkShort(), local.Address(), local.Port(), remote.Address(), remote.Port(),
	)
}

func webrtcCandidatePairKey(pair *webrtc.ICECandidatePair) string {
	if pair == nil || pair.Local == nil || pair.Remote == nil {
		return ""
	}
	return fmt.Sprintf(
		"%s|%s:%d|%s:%d",
		pair.Local.Protocol, pair.Local.Address, pair.Local.Port, pair.Remote.Address, pair.Remote.Port,
	)
}

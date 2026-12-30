// Copyright 2023 LiveKit, Inc.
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

package streamallocator

import (
	"bytes"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/sfu/bwe"
	"github.com/livekit/livekit-server/pkg/sfu/pacer"
	"github.com/livekit/protocol/logger"
)

type testNullBWE struct {
	*bwe.NullBWE
}

func (testNullBWE) Type() bwe.BWEType { return bwe.BWETypeNone }

func newTestStreamAllocator() *StreamAllocator {
	b := &testNullBWE{NullBWE: &bwe.NullBWE{}}
	p := pacer.NewPassThrough(logger.GetLogger(), b)
	return NewStreamAllocator(StreamAllocatorParams{
		Config:    DefaultStreamAllocatorConfig,
		BWE:       b,
		Pacer:     p,
		RTTGetter: func() (float64, bool) { return 0, false },
		Logger:    logger.GetLogger(),
	}, true, true)
}

func countPingGoroutines() int {
	buf := make([]byte, 1<<18)
	n := runtime.Stack(buf, true)
	return bytes.Count(buf[:n], []byte("(*StreamAllocator).ping"))
}

func TestStreamAllocatorStopCancelsPingImmediately(t *testing.T) {
	require.Equal(t, 0, countPingGoroutines())

	// Before fix, each Stop() left ping() blocked on cPingLong (15s) ticker
	for i := 0; i < 20; i++ {
		sa := newTestStreamAllocator()
		sa.Start()
		require.Eventually(t, func() bool {
			return countPingGoroutines() == 1
		}, 200*time.Millisecond, 5*time.Millisecond)
		sa.Stop()
	}

	require.Eventually(t, func() bool {
		return countPingGoroutines() == 0
	}, 500*time.Millisecond, 10*time.Millisecond, "ping goroutines leaked after Stop()")
}

func TestStreamAllocatorStateTransitionsCancelPreviousPing(t *testing.T) {
	sa := newTestStreamAllocator()
	sa.Start()

	// Repeatedly toggling state spawns new ping loops; old generations must exit immediately
	for i := 0; i < 20; i++ {
		sa.setState(streamAllocatorStateDeficient)
		sa.setState(streamAllocatorStateStable)
	}

	require.Eventually(t, func() bool {
		return countPingGoroutines() == 1
	}, 500*time.Millisecond, 10*time.Millisecond, "previous ping generations did not exit on state change")

	sa.Stop()

	require.Eventually(t, func() bool {
		return countPingGoroutines() == 0
	}, 500*time.Millisecond, 10*time.Millisecond, "ping goroutine remained active after Stop()")
}

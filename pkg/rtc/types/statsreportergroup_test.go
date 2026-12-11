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

package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

type countingReporter struct {
	reports atomic.Int32
}

func (r *countingReporter) Report() {
	r.reports.Inc()
}

func TestStatsReporterGroupReportsMembersUntilRemoved(t *testing.T) {
	g := NewStatsReporterGroup(5 * time.Millisecond)
	defer g.Stop()

	a, b := &countingReporter{}, &countingReporter{}
	g.Add(a)
	g.Add(b)
	require.Eventually(t, func() bool { return a.reports.Load() >= 2 && b.reports.Load() >= 2 }, time.Second, time.Millisecond)

	// a tick that started before Remove can still report a once, so wait for it to finish
	g.Remove(a)
	waitTicks := func(n int32) {
		at := b.reports.Load()
		require.Eventually(t, func() bool { return b.reports.Load() >= at+n }, time.Second, time.Millisecond)
	}
	waitTicks(2)
	removedAt := a.reports.Load()
	waitTicks(2)
	require.Equal(t, removedAt, a.reports.Load())
}

func TestNilStatsReporterGroupIsNoop(t *testing.T) {
	var g *StatsReporterGroup
	r := &countingReporter{}
	g.Add(r)
	g.Remove(r)
	g.Stop()
	require.Zero(t, r.reports.Load())
}

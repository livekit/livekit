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
	"sync"
	"time"

	"github.com/frostbyte73/core"
)

type PeriodicReporter interface {
	Report()
}

// StatsReporterGroup reports all its members from one goroutine, instead of one goroutine per member.
// A nil group is valid and never reports.
type StatsReporterGroup struct {
	mu      sync.Mutex
	members map[PeriodicReporter]struct{}
	done    core.Fuse
}

func NewStatsReporterGroup(interval time.Duration) *StatsReporterGroup {
	g := &StatsReporterGroup{
		members: make(map[PeriodicReporter]struct{}),
	}
	go g.worker(interval)
	return g
}

func (g *StatsReporterGroup) Add(r PeriodicReporter) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.members[r] = struct{}{}
	g.mu.Unlock()
}

// Remove waits for a running report of r to finish, so the caller can report r once more without a race.
func (g *StatsReporterGroup) Remove(r PeriodicReporter) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.members, r)
	g.mu.Unlock()
}

func (g *StatsReporterGroup) Stop() {
	if g == nil {
		return
	}
	g.done.Break()
}

func (g *StatsReporterGroup) worker(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-g.done.Watch():
			return
		case <-ticker.C:
			g.mu.Lock()
			for r := range g.members {
				r.Report()
			}
			g.mu.Unlock()
		}
	}
}

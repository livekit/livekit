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

package routing_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
)

type countingNode struct {
	routing.LocalNode
	updates atomic.Int32
}

func (n *countingNode) UpdateNodeStats() bool {
	n.updates.Inc()
	return true
}

// A stopped router no longer updates node stats.
func TestLocalRouterStopEndsStatsUpdates(t *testing.T) {
	node := &countingNode{}
	r := routing.NewLocalRouter(node, nil, nil, config.NodeStatsConfig{StatsUpdateInterval: time.Millisecond})
	require.NoError(t, r.Start())
	require.Eventually(t, func() bool { return node.updates.Load() > 0 }, time.Second, time.Millisecond)

	r.Stop()
	// One update can be in progress when Stop is called.
	stopped := node.updates.Load()
	require.Never(t, func() bool { return node.updates.Load() > stopped+1 }, 100*time.Millisecond, time.Millisecond)
}

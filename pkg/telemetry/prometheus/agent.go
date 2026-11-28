// Copyright 2024 LiveKit, Inc.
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

package prometheus

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/livekit/protocol/livekit"
)

var (
	promAgentJobQueueWait *prometheus.HistogramVec
	promAgentJobQueued    *prometheus.CounterVec
)

func initAgentStats(nodeID string, nodeType livekit.NodeType) {
	promAgentJobQueueWait = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace:   livekitNamespace,
			Subsystem:   "agent",
			Name:        "job_queue_wait_ms",
			ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
			Buckets:     []float64{10, 50, 100, 500, 1000, 5000, 10000, 30000, 60000, 120000},
		},
		[]string{"agent_name", "status"},
	)

	promAgentJobQueued = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace:   livekitNamespace,
			Subsystem:   "agent",
			Name:        "job_queued_total",
			ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		},
		[]string{"agent_name", "status"},
	)

	prometheus.MustRegister(promAgentJobQueueWait)
	prometheus.MustRegister(promAgentJobQueued)
}

func AgentJobQueued(agentName string) {
	if promAgentJobQueued != nil {
		promAgentJobQueued.WithLabelValues(agentName, "queued").Inc()
	}
}

func AgentJobQueueResolved(agentName, status string, waitMs float64) {
	if promAgentJobQueued != nil {
		promAgentJobQueued.WithLabelValues(agentName, status).Inc()
	}
	if promAgentJobQueueWait != nil {
		promAgentJobQueueWait.WithLabelValues(agentName, status).Observe(waitMs)
	}
}

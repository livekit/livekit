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

package prometheus

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/atomic"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/protocol/livekit"
)

var (
	roomCurrent            atomic.Int32
	participantCurrent     atomic.Int32
	trackPublishedCurrent  atomic.Int32
	trackSubscribedCurrent atomic.Int32
	trackPublishAttempts   atomic.Int32
	trackPublishSuccess    atomic.Int32
	trackPublishCancels    atomic.Int32
	trackSubscribeAttempts atomic.Int32
	trackSubscribeSuccess  atomic.Int32
	trackSubscribeCancels  atomic.Int32
	// count the number of failures that are due to user error (permissions, track doesn't exist), so we could compute
	// success rate by subtracting this from total attempts
	trackSubscribeUserError atomic.Int32

	promRoomCurrent                        prometheus.Gauge
	promRoomDuration                       prometheus.Histogram
	promParticipantCurrent                 prometheus.Gauge
	promTrackPublishedCurrent              *prometheus.GaugeVec
	promTrackSubscribedCurrent             *prometheus.GaugeVec
	promTrackPacketTrailerCurrent          prometheus.Gauge
	promTrackPacketTrailerByFeatureCurrent *prometheus.GaugeVec
	promTrackPublishCounter                *prometheus.CounterVec
	promTrackSubscribeCounter              *prometheus.CounterVec
	promSessionJoinLatency                 *prometheus.HistogramVec
	promSessionStartTime                   *prometheus.HistogramVec
	promSessionDuration                    *prometheus.HistogramVec
	promPubSubTime                         *prometheus.HistogramVec
	promPubSubOutcome                      *prometheus.HistogramVec
	promSubscribePaceShadow                *prometheus.HistogramVec

	promPeerConnection *prometheus.CounterVec

	// milliseconds
	pubSubTimeBuckets = []float64{20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000}
)

func initRoomStats(nodeID string, nodeType livekit.NodeType) {
	promRoomCurrent = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "room",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	})
	promRoomDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "room",
		Name:        "duration_seconds",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets: []float64{
			5, 10, 60, 5 * 60, 10 * 60, 30 * 60, 60 * 60, 2 * 60 * 60, 5 * 60 * 60, 10 * 60 * 60,
		},
	})
	promParticipantCurrent = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "participant",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	})
	promTrackPublishedCurrent = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "track",
		Name:        "published_total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"kind"})
	promTrackSubscribedCurrent = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "track",
		Name:        "subscribed_total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"kind"})
	promTrackPacketTrailerCurrent = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "track",
		Name:        "packet_trailer_total",
		Help:        "Current number of published video tracks with packet trailers enabled.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	})
	promTrackPacketTrailerByFeatureCurrent = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "track",
		Name:        "packet_trailer_feature_total",
		Help:        "Current number of published video tracks by enabled packet trailer feature.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"feature"})
	for value := range livekit.PacketTrailerFeature_name {
		feature := livekit.PacketTrailerFeature(value)
		promTrackPacketTrailerByFeatureCurrent.WithLabelValues(feature.String()).Set(0)
	}
	promTrackPublishCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "track",
		Name:        "publish_counter",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"kind", "state"})
	promTrackSubscribeCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "track",
		Name:        "subscribe_counter",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"state", "error", "user_error"})
	promSessionJoinLatency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "session",
		Name:        "join_latency_ms",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     prometheus.ExponentialBucketsRange(10, 10000, 15),
	}, []string{"protocol_version"})
	promSessionStartTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "session",
		Name:        "start_time_ms",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     prometheus.ExponentialBucketsRange(100, 10000, 15),
	}, []string{"protocol_version", "warp", "sdk"})
	promSessionDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "session",
		Name:        "duration_ms",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     prometheus.ExponentialBucketsRange(100, 4*60*60*1000, 15),
	}, []string{"protocol_version"})
	promPubSubTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "pubsubtime",
		Name:        "ms",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     pubSubTimeBuckets,
	}, append(promStreamLabels, "sdk", "kind", "count"))
	promPubSubOutcome = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "pubsub",
		Name:        "outcome_ms",
		Help:        "Time to publish or subscribe a track, one sample per attempt. A failed attempt records the time it failed at.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     pubSubTimeBuckets,
	}, []string{"direction", "type", "outcome"})
	promSubscribePaceShadow = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "subscribe_pace",
		Name:        "shadow_delay_ms",
		Help:        "Wait that pacing video subscribes at each rate would add, per video subscribe.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     []float64{0, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000, 60000, 120000},
	}, []string{"rate"})
	promPeerConnection = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "peer_connection",
		Name:        "state",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"transport", "state"})

	prometheus.MustRegister(promRoomCurrent)
	prometheus.MustRegister(promRoomDuration)
	prometheus.MustRegister(promParticipantCurrent)
	prometheus.MustRegister(promTrackPublishedCurrent)
	prometheus.MustRegister(promTrackSubscribedCurrent)
	prometheus.MustRegister(promTrackPacketTrailerCurrent)
	prometheus.MustRegister(promTrackPacketTrailerByFeatureCurrent)
	prometheus.MustRegister(promTrackPublishCounter)
	prometheus.MustRegister(promTrackSubscribeCounter)
	prometheus.MustRegister(promSessionJoinLatency)
	prometheus.MustRegister(promSessionStartTime)
	prometheus.MustRegister(promSessionDuration)
	prometheus.MustRegister(promPubSubTime)
	prometheus.MustRegister(promPubSubOutcome)
	prometheus.MustRegister(promPeerConnection)
	prometheus.MustRegister(promSubscribePaceShadow)
}

func RoomStarted() {
	promRoomCurrent.Add(1)
	roomCurrent.Inc()
}

func RoomEnded(startedAt time.Time) {
	if !startedAt.IsZero() {
		promRoomDuration.Observe(float64(time.Since(startedAt)) / float64(time.Second))
	}
	promRoomCurrent.Sub(1)
	roomCurrent.Dec()
}

func AddParticipant() {
	promParticipantCurrent.Add(1)
	participantCurrent.Inc()
}

func SubParticipant() {
	promParticipantCurrent.Sub(1)
	participantCurrent.Dec()
}

func AddPublishedTrack(kind string) {
	promTrackPublishedCurrent.WithLabelValues(kind).Add(1)
	trackPublishedCurrent.Inc()
}

func SubPublishedTrack(kind string) {
	promTrackPublishedCurrent.WithLabelValues(kind).Sub(1)
	trackPublishedCurrent.Dec()
}

func AddPacketTrailerTrack(track *livekit.TrackInfo) {
	updatePacketTrailerTracks(track, 1)
}

func SubPacketTrailerTrack(track *livekit.TrackInfo) {
	updatePacketTrailerTracks(track, -1)
}

func updatePacketTrailerTracks(track *livekit.TrackInfo, delta float64) {
	if track.GetType() != livekit.TrackType_VIDEO {
		return
	}

	features := packetTrailerFeatureLabels(track.GetPacketTrailerFeatures())
	if len(features) == 0 {
		return
	}

	promTrackPacketTrailerCurrent.Add(delta)
	for _, feature := range features {
		promTrackPacketTrailerByFeatureCurrent.WithLabelValues(feature).Add(delta)
	}
}

func packetTrailerFeatureLabels(features []livekit.PacketTrailerFeature) []string {
	labels := make([]string, 0, len(features))
	seen := make(map[string]struct{}, len(features))
	for _, feature := range features {
		label := "UNKNOWN"
		if _, ok := livekit.PacketTrailerFeature_name[int32(feature)]; ok {
			label = feature.String()
		}

		if _, ok := seen[label]; ok {
			continue
		}
		seen[label] = struct{}{}
		labels = append(labels, label)
	}
	return labels
}

func RecordTrackPublishAttempt(kind string) {
	trackPublishAttempts.Inc()
	promTrackPublishCounter.WithLabelValues(kind, "attempt").Inc()
}

func RecordTrackPublishSuccess(kind string) {
	trackPublishSuccess.Inc()
	promTrackPublishCounter.WithLabelValues(kind, "success").Inc()
}

func RecordTrackPublishCancels(kind string, numCancels int32) {
	trackPublishCancels.Add(numCancels)
	promTrackPublishCounter.WithLabelValues(kind, "cancel").Add(float64(numCancels))
}

func RecordTrackPublishFailures(kind string, numFailures int) {
	promTrackPublishCounter.WithLabelValues(kind, "failure").Add(float64(numFailures))
}

func RecordPublishTime(
	country string,
	source livekit.TrackSource,
	trackType livekit.TrackType,
	d time.Duration,
	sdk livekit.ClientInfo_SDK,
	kind livekit.ParticipantInfo_Kind,
) {
	recordPubSubStreamStartTime("publish", country, source, trackType, d, sdk, kind, 1)
}

func RecordSubscribeTime(
	country string,
	source livekit.TrackSource,
	trackType livekit.TrackType,
	d time.Duration,
	sdk livekit.ClientInfo_SDK,
	kind livekit.ParticipantInfo_Kind,
	count int,
) {
	recordPubSubStreamStartTime("subscribe", country, source, trackType, d, sdk, kind, count)
}

func RecordSubscribeStreamStartTime(
	country string,
	source livekit.TrackSource,
	trackType livekit.TrackType,
	d time.Duration,
	sdk livekit.ClientInfo_SDK,
	kind livekit.ParticipantInfo_Kind,
) {
	recordPubSubStreamStartTime("subscribe-stream-start", country, source, trackType, d, sdk, kind, 1)
}

// RecordPubSubOutcome records how long one publish or subscribe attempt took, or the time it failed at.
func RecordPubSubOutcome(direction string, trackType livekit.TrackType, success bool, d time.Duration) {
	outcome := "failure"
	if success {
		outcome = "success"
	}
	promPubSubOutcome.WithLabelValues(direction, trackType.String(), outcome).Observe(float64(d.Milliseconds()))
}

func recordPubSubStreamStartTime(
	direction string,
	country string,
	source livekit.TrackSource,
	trackType livekit.TrackType,
	d time.Duration,
	sdk livekit.ClientInfo_SDK,
	kind livekit.ParticipantInfo_Kind,
	count int,
) {
	promPubSubTime.WithLabelValues(
		direction,
		source.String(),
		trackType.String(),
		country,
		sdk.String(),
		kind.String(),
		subscribeCountLabel(count),
	).Observe(float64(d.Milliseconds()))
}

// RecordSubscribePaceShadow records, per shadow pacing rate, the wait one video subscribe would have had.
func RecordSubscribePaceShadow(delays map[string]time.Duration) {
	for rate, delay := range delays {
		promSubscribePaceShadow.WithLabelValues(rate).Observe(float64(delay) / float64(time.Millisecond))
	}
}

func RecordTrackSubscribeSuccess(kind string) {
	// modify both current and total counters
	promTrackSubscribedCurrent.WithLabelValues(kind).Add(1)
	trackSubscribedCurrent.Inc()

	promTrackSubscribeCounter.WithLabelValues("success", "", "").Inc()
	trackSubscribeSuccess.Inc()
}

func RecordTrackUnsubscribed(kind string) {
	// unsubscribed modifies current counter, but we leave the total values alone since they
	// are used to compute rate
	promTrackSubscribedCurrent.WithLabelValues(kind).Sub(1)
	trackSubscribedCurrent.Dec()
}

func RecordTrackSubscribeAttempt() {
	trackSubscribeAttempts.Inc()
	promTrackSubscribeCounter.WithLabelValues("attempt", "", "").Inc()
}

func RecordTrackSubscribeFailure(err error, isUserError bool) {
	promTrackSubscribeCounter.WithLabelValues("failure", err.Error(), strconv.FormatBool(isUserError)).Inc()

	if isUserError {
		trackSubscribeUserError.Inc()
		trackSubscribeCancels.Inc()
	}
}

func RecordTrackSubscribeCancels(numCancels int32) {
	trackSubscribeCancels.Add(numCancels)
	promTrackSubscribeCounter.WithLabelValues("cancel", "", "").Add(float64(numCancels))
}

func RecordSessionJoinLatency(protocolVersion string, d time.Duration) {
	promSessionJoinLatency.WithLabelValues(protocolVersion).Observe(float64(d.Milliseconds()))
}

func RecordSessionStartTime(protocolVersion string, warp bool, sdk livekit.ClientInfo_SDK, d time.Duration) {
	promSessionStartTime.WithLabelValues(protocolVersion, strconv.FormatBool(warp), sdk.String()).Observe(float64(d.Milliseconds()))
}

func RecordSessionDuration(protocolVersion string, d time.Duration) {
	promSessionDuration.WithLabelValues(protocolVersion).Observe(float64(d.Milliseconds()))
}

func RecordPeerConnectionState(transport livekit.SignalTarget, state string) {
	promPeerConnection.WithLabelValues(transport.String(), state).Inc()
}

func subscribeCountLabel(count int) string {
	if count >= limits.MaxSubscribeCountLabel {
		return strconv.Itoa(limits.MaxSubscribeCountLabel) + "+"
	}
	return strconv.Itoa(max(count, 0))
}

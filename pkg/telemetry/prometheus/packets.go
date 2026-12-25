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

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/atomic"

	"github.com/livekit/protocol/livekit"
)

type Direction string

const (
	Incoming Direction = "incoming"
	Outgoing Direction = "outgoing"
)

type TransmissionType string

const (
	TransmissionInitial    TransmissionType = "initial"
	TransmissionRetransmit TransmissionType = "retransmit"
)

var (
	bytesIn                    atomic.Uint64
	bytesOut                   atomic.Uint64
	packetsIn                  atomic.Uint64
	packetsOut                 atomic.Uint64
	nackTotal                  atomic.Uint64
	retransmitBytes            atomic.Uint64
	retransmitPackets          atomic.Uint64
	participantSignalConnected atomic.Uint64
	participantRTCConnected    atomic.Uint64
	participantRTCInit         atomic.Uint64
	participantRTCCanceled     atomic.Uint64
	participantRTCActive       atomic.Uint64
	forwardLatency             atomic.Uint32
	forwardProcessingPerWrite  atomic.Uint32

	promPacketLabels   = []string{"direction", "transmission", "country"}
	promPacketTotal    *prometheus.CounterVec
	promPacketBytes    *prometheus.CounterVec
	promFECLabels      = []string{"direction", "type"}
	promFECPacketTotal *prometheus.CounterVec
	promFECPacketBytes *prometheus.CounterVec
	// FEC counters with fixed labels, resolved once; downstream is on the pacer path
	promFECUpstreamReceived           prometheus.Counter
	promFECUpstreamRecovered          prometheus.Counter
	promFECUpstreamDiscarded          prometheus.Counter
	promFECUpstreamBytesReceived      prometheus.Counter
	promFECDownstreamSent             prometheus.Counter
	promFECDownstreamBytesSent        prometheus.Counter
	promRTCPLabels                    = []string{"direction", "country"}
	promStreamLabels                  = []string{"direction", "source", "type", "country"}
	promNackTotal                     *prometheus.CounterVec
	promRTXCappedTotal                *prometheus.CounterVec
	promKeyFrameTotal                 *prometheus.CounterVec
	promPliTotal                      *prometheus.CounterVec
	promFirTotal                      *prometheus.CounterVec
	promPacketLossTotal               *prometheus.CounterVec
	promPacketLoss                    *prometheus.HistogramVec
	promPacketOutOfOrderTotal         *prometheus.CounterVec
	promPacketOutOfOrder              *prometheus.HistogramVec
	promJitter                        *prometheus.HistogramVec
	promRTT                           *prometheus.HistogramVec
	promParticipantJoin               *prometheus.CounterVec
	promConnections                   *prometheus.GaugeVec
	promForwardLatency                prometheus.Gauge
	promForwardProcessingPerWrite     prometheus.Gauge
	promForwardProcessingPerWriteHist prometheus.Histogram
	promForwardLatencyHist            prometheus.Histogram
)

func initPacketStats(nodeID string, nodeType livekit.NodeType) {
	promPacketTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "packet",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promPacketLabels)
	promPacketBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "packet",
		Name:        "bytes",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promPacketLabels)
	promFECPacketTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "fec",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promFECLabels)
	promFECPacketBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "fec",
		Name:        "bytes",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promFECLabels)
	promFECUpstreamReceived = promFECPacketTotal.WithLabelValues(string(Incoming), "received")
	promFECUpstreamRecovered = promFECPacketTotal.WithLabelValues(string(Incoming), "recovered")
	promFECUpstreamDiscarded = promFECPacketTotal.WithLabelValues(string(Incoming), "discarded")
	promFECUpstreamBytesReceived = promFECPacketBytes.WithLabelValues(string(Incoming), "received")
	promFECDownstreamSent = promFECPacketTotal.WithLabelValues(string(Outgoing), "sent")
	promFECDownstreamBytesSent = promFECPacketBytes.WithLabelValues(string(Outgoing), "sent")
	promNackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "nack",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promRTCPLabels)
	promRTXCappedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "rtx_capped",
		Name:        "total",
		Help:        "NACKed packets not retransmitted because the down track was over its retransmission budget.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"kind"})
	promKeyFrameTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "keyframe",
		Name:        "total",
		Help:        "Key frames received from publishers (incoming) and forwarded to subscribers (outgoing, once per subscriber).",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"direction"})
	promPliTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "pli",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promRTCPLabels)
	promFirTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "fir",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promRTCPLabels)
	promPacketLossTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "packet_loss",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promStreamLabels)
	promPacketLoss = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "packet_loss",
		Name:        "percent",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     []float64{0.0, 0.1, 0.3, 0.5, 0.7, 1, 5, 10, 40, 100},
	}, promStreamLabels)
	promPacketOutOfOrderTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "packet_out_of_order",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, promStreamLabels)
	promPacketOutOfOrder = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "packet_out_of_order",
		Name:        "percent",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     []float64{0.0, 0.1, 0.3, 0.5, 0.7, 1, 5, 10, 40, 100},
	}, promStreamLabels)
	promJitter = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "jitter",
		Name:        "us",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		// 1ms, 10ms, 30ms, 50ms, 70ms, 100ms, 300ms, 600ms, 1s
		Buckets: []float64{1000, 10000, 30000, 50000, 70000, 100000, 300000, 600000, 1000000},
	}, promStreamLabels)
	promRTT = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "rtt",
		Name:        "ms",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		Buckets:     []float64{50, 100, 150, 200, 250, 500, 750, 1000, 5000, 10000},
	}, promStreamLabels)
	promParticipantJoin = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "participant_join",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"state", "warp", "sdk"})
	promConnections = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "connection",
		Name:        "total",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	}, []string{"kind"})
	promForwardLatency = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "forward",
		Name:        "latency",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	})
	promForwardProcessingPerWrite = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "forward",
		Name:        "processing_per_write",
		Help:        "Mean forwarding work per write to a subscriber, in ns: (end of fan-out - dequeue) / writes.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
	})
	promForwardProcessingPerWriteHist = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "forward_processing_per_write",
		Name:        "ns",
		Help:        "Forwarding work per write to a subscriber of each forwarded packet, in ns: (end of fan-out - dequeue) / writes.",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		// fine below 20us, where this sits, so quantiles resolve to about a microsecond
		Buckets: []float64{
			500, 1000, 2000, 3000, 4000, 5000, 6000, 8000, 10000,
			12000, 15000, 20000, 30000, 50000, 100000, 250000, 1000000,
		},
	})
	promForwardLatencyHist = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace:   livekitNamespace,
		Subsystem:   "forward_latency",
		Name:        "ns",
		ConstLabels: prometheus.Labels{"node_id": nodeID, "node_type": nodeType.String()},
		// 50us, 100us, 250us, 500us, 1ms, 2ms, 3ms, 5ms, 10ms, 20ms
		Buckets: []float64{
			50 * 1000,
			100 * 1000,
			250 * 1000,
			500 * 1000,
			1 * 1000 * 1000,
			2 * 1000 * 1000,
			3 * 1000 * 1000,
			5 * 1000 * 1000,
			10 * 1000 * 1000,
			20 * 1000 * 1000,
		},
	})

	prometheus.MustRegister(promPacketTotal)
	prometheus.MustRegister(promPacketBytes)
	prometheus.MustRegister(promFECPacketTotal)
	prometheus.MustRegister(promFECPacketBytes)
	prometheus.MustRegister(promNackTotal)
	prometheus.MustRegister(promRTXCappedTotal)
	prometheus.MustRegister(promKeyFrameTotal)
	prometheus.MustRegister(promPliTotal)
	prometheus.MustRegister(promFirTotal)
	prometheus.MustRegister(promPacketLossTotal)
	prometheus.MustRegister(promPacketLoss)
	prometheus.MustRegister(promPacketOutOfOrderTotal)
	prometheus.MustRegister(promPacketOutOfOrder)
	prometheus.MustRegister(promJitter)
	prometheus.MustRegister(promRTT)
	prometheus.MustRegister(promParticipantJoin)
	prometheus.MustRegister(promConnections)
	prometheus.MustRegister(promForwardLatency)
	prometheus.MustRegister(promForwardProcessingPerWrite)
	prometheus.MustRegister(promForwardProcessingPerWriteHist)
	prometheus.MustRegister(promForwardLatencyHist)
}

// RecordFECUpstream tracks FlexFEC activity on the publisher leg: FEC
// packets received from publishers, media packets recovered with them and
// FEC packets that could not be used.
func RecordFECUpstream(received int, recovered int, discarded int, bytesReceived uint64) {
	if received > 0 {
		promFECUpstreamReceived.Add(float64(received))
	}
	if recovered > 0 {
		promFECUpstreamRecovered.Add(float64(recovered))
	}
	if discarded > 0 {
		promFECUpstreamDiscarded.Add(float64(discarded))
	}
	if bytesReceived > 0 {
		promFECUpstreamBytesReceived.Add(float64(bytesReceived))
	}
}

// RecordFECDownstream tracks successfully sent repair packets and RTP payload bytes.
func RecordFECDownstream(packets int, bytes int) {
	promFECDownstreamSent.Add(float64(packets))
	promFECDownstreamBytesSent.Add(float64(bytes))
	// Node traffic counts repairs sent, like retransmissions and padding.
	// Repairs received are not added to node ingress: media they recover is
	// already counted as received, and it stands in for the repairs.
	packetsOut.Add(uint64(packets))
	bytesOut.Add(uint64(bytes))
}

func IncrementPackets(country string, direction Direction, count uint64, retransmit bool) {
	var transmission TransmissionType
	if retransmit {
		transmission = TransmissionRetransmit
	} else {
		transmission = TransmissionInitial
	}
	promPacketTotal.WithLabelValues(string(direction), string(transmission), country).Add(float64(count))

	if direction == Incoming {
		packetsIn.Add(count)
	} else {
		packetsOut.Add(count)
		if retransmit {
			retransmitPackets.Add(count)
		}
	}
}

func IncrementBytes(country string, direction Direction, count uint64, retransmit bool) {
	var transmission TransmissionType
	if retransmit {
		transmission = TransmissionRetransmit
	} else {
		transmission = TransmissionInitial
	}
	promPacketBytes.WithLabelValues(string(direction), string(transmission), country).Add(float64(count))

	if direction == Incoming {
		bytesIn.Add(count)
	} else {
		bytesOut.Add(count)
		if retransmit {
			retransmitBytes.Add(count)
		}
	}
}

func RecordRTXCapped(kind string, packets uint32) {
	if promRTXCappedTotal == nil {
		return
	}
	promRTXCappedTotal.WithLabelValues(kind).Add(float64(packets))
}

func IncrementKeyFrames(direction Direction) {
	if promKeyFrameTotal == nil {
		return
	}
	promKeyFrameTotal.WithLabelValues(string(direction)).Inc()
}

func IncrementRTCP(country string, direction Direction, nack, pli, fir uint32) {
	if nack > 0 {
		promNackTotal.WithLabelValues(string(direction), country).Add(float64(nack))
		nackTotal.Add(uint64(nack))
	}
	if pli > 0 {
		promPliTotal.WithLabelValues(string(direction), country).Add(float64(pli))
	}
	if fir > 0 {
		promFirTotal.WithLabelValues(string(direction), country).Add(float64(fir))
	}
}

func RecordPacketLoss(
	country string,
	direction Direction,
	trackSource livekit.TrackSource,
	trackType livekit.TrackType,
	lost uint32,
	total uint32,
) {
	if total > 0 {
		promPacketLoss.WithLabelValues(string(direction), trackSource.String(), trackType.String(), country).Observe(float64(lost) / float64(total) * 100)
	}
	if lost > 0 {
		promPacketLossTotal.WithLabelValues(string(direction), trackSource.String(), trackType.String(), country).Add(float64(lost))
	}
}

func RecordPacketOutOfOrder(country string, direction Direction, trackSource livekit.TrackSource, trackType livekit.TrackType, ooo, total uint32) {
	if total > 0 {
		promPacketOutOfOrder.WithLabelValues(string(direction), trackSource.String(), trackType.String(), country).Observe(float64(ooo) / float64(total) * 100)
	}
	if ooo > 0 {
		promPacketOutOfOrderTotal.WithLabelValues(string(direction), trackSource.String(), trackType.String(), country).Add(float64(ooo))
	}
}

func RecordJitter(country string, direction Direction, trackSource livekit.TrackSource, trackType livekit.TrackType, jitter uint32) {
	if jitter > 0 {
		promJitter.WithLabelValues(string(direction), trackSource.String(), trackType.String(), country).Observe(float64(jitter))
	}
}

func RecordRTT(country string, direction Direction, trackSource livekit.TrackSource, trackType livekit.TrackType, rtt uint32) {
	if rtt > 0 {
		promRTT.WithLabelValues(string(direction), trackSource.String(), trackType.String(), country).Observe(float64(rtt))
	}
}

func IncrementParticipantJoin(join uint32) {
	if join > 0 {
		participantSignalConnected.Add(uint64(join))
		promParticipantJoin.WithLabelValues("signal_connected", "", "").Add(float64(join))
	}
}

func IncrementParticipantJoinFail(fail uint32) {
	if fail > 0 {
		promParticipantJoin.WithLabelValues("signal_failed", "", "").Add(float64(fail))
	}
}

func IncrementParticipantJoinValidationFail(validationFail uint32) {
	if validationFail > 0 {
		promParticipantJoin.WithLabelValues("signal_validation_failed", "", "").Add(float64(validationFail))
	}
}

func IncrementParticipantJoinValidationServerFail(validationServerFail uint32) {
	if validationServerFail > 0 {
		promParticipantJoin.WithLabelValues("signal_validation_server_failed", "", "").Add(float64(validationServerFail))
	}
}

func IncrementParticipantJoinUpgradeFail(upgradeFail uint32) {
	if upgradeFail > 0 {
		promParticipantJoin.WithLabelValues("signal_upgrade_failed", "", "").Add(float64(upgradeFail))
	}
}

func IncrementParticipantJoinWriteInitialResponseFail(writeInitialResponseFail uint32) {
	if writeInitialResponseFail > 0 {
		promParticipantJoin.WithLabelValues("signal_write_initial_response_failed", "", "").Add(float64(writeInitialResponseFail))
	}
}

func IncrementParticipantRtcInit(init uint32) {
	if init > 0 {
		participantRTCInit.Add(uint64(init))
		promParticipantJoin.WithLabelValues("rtc_init", "", "").Add(float64(init))
	}
}

func IncrementParticipantRtcConnected(connected uint32, sdk livekit.ClientInfo_SDK) {
	if connected > 0 {
		participantRTCConnected.Add(uint64(connected))
		promParticipantJoin.WithLabelValues("rtc_connected", "", sdk.String()).Add(float64(connected))
	}
}

func IncrementParticipantRtcActive(active uint32, warp bool) {
	if active > 0 {
		participantRTCActive.Add(uint64(active))
		promParticipantJoin.WithLabelValues("rtc_active", strconv.FormatBool(warp), "").Add(float64(active))
	}
}

func IncrementParticipantRtcCanceled(canceled uint64, warp bool, sdk livekit.ClientInfo_SDK) {
	if canceled > 0 {
		participantRTCCanceled.Add(canceled)
		promParticipantJoin.WithLabelValues("rtc_canceled", strconv.FormatBool(warp), sdk.String()).Add(float64(canceled))
	}
}

// todo: check if need to record warp to rtcSucc/Failure
func IncrementParticipantRtcSuccess(success uint64, warp bool, sdk livekit.ClientInfo_SDK) {
	if success > 0 {
		promParticipantJoin.WithLabelValues("rtc_success", strconv.FormatBool(warp), sdk.String()).Add(float64(success))
	}
}

func IncrementParticipantRtcFailure(failure uint64, warp bool, sdk livekit.ClientInfo_SDK) {
	if failure > 0 {
		promParticipantJoin.WithLabelValues("rtc_failure", strconv.FormatBool(warp), sdk.String()).Add(float64(failure))
	}
}

func AddConnection(direction Direction) {
	promConnections.WithLabelValues(string(direction)).Add(1)
}

func SubConnection(direction Direction) {
	promConnections.WithLabelValues(string(direction)).Sub(1)
}

func RecordForwardLatencySample(forwardLatency int64) {
	promForwardLatencyHist.Observe(float64(forwardLatency))
}

func RecordForwardLatency(p90 uint32) {
	forwardLatency.Store(p90)
	promForwardLatency.Set(float64(p90))
}

func RecordForwardProcessingPerWrite(mean uint32) {
	forwardProcessingPerWrite.Store(mean)
	promForwardProcessingPerWrite.Set(float64(mean))
}

func RecordForwardProcessingPerWriteSample(processingNs int64) {
	promForwardProcessingPerWriteHist.Observe(float64(processingNs))
}

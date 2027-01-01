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

package rtc

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability/roomobs"

	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/sfufakes"
)

// The tests below drive a real DownTrack (sfu.NewDownTrack + Bind on a fake context) through a
// SubscribedTrack whose OnSubscriberMaxQualityChange feeds a recorder with dynacast semantics
// (InvalidLayerSpatial deletes the subscriber's entry for that mime, any other layer sets it).
// Setup: an H.264 camera (primary) with a lazy VP8 backup, both with 2 layers, and a subscriber
// that negotiates VP8 only (the no-H.264 viewer).

const stSubscriberID = livekit.ParticipantID("PA_vn")

var (
	stH264Codec = webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    mime.MimeTypeH264.String(),
			ClockRate:   90000,
			SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		},
		PayloadType: 125,
	}
	stVP8Codec = webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: mime.MimeTypeVP8.String(), ClockRate: 90000},
		PayloadType:        96,
	}
)

type stQualityCall struct {
	mime  mime.MimeType
	layer int32
}

type stQualityRecorder struct {
	mu      sync.Mutex
	entries map[mime.MimeType]int32
	calls   []stQualityCall
	// hook runs before the call is recorded; it may block
	hook func(m mime.MimeType, layer int32)
}

func (r *stQualityRecorder) notify(subscriberID livekit.ParticipantID, m mime.MimeType, layer int32) {
	// DownTrack.SubscriberID() is "<SubID>:<createdAt>"
	if !strings.HasPrefix(string(subscriberID), string(stSubscriberID)+":") {
		panic("unexpected subscriber " + string(subscriberID))
	}
	if r.hook != nil {
		r.hook(m, layer)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, stQualityCall{mime: m, layer: layer})
	if layer == buffer.InvalidLayerSpatial {
		delete(r.entries, m)
	} else {
		r.entries[m] = layer
	}
}

func (r *stQualityRecorder) entry(m mime.MimeType) (int32, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.entries[m]
	return l, ok
}

func (r *stQualityRecorder) snapshot() map[mime.MimeType]int32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[mime.MimeType]int32, len(r.entries))
	for k, v := range r.entries {
		out[k] = v
	}
	return out
}

func (r *stQualityRecorder) sawCall(m mime.MimeType, layer int32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if c.mime == m && c.layer == layer {
			return true
		}
	}
	return false
}

type stFakeTrackLocalContext struct {
	codecs []webrtc.RTPCodecParameters
}

func (c *stFakeTrackLocalContext) CodecParameters() []webrtc.RTPCodecParameters { return c.codecs }
func (c *stFakeTrackLocalContext) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter {
	return nil
}
func (c *stFakeTrackLocalContext) SSRC() webrtc.SSRC                       { return 0x11223344 }
func (c *stFakeTrackLocalContext) SSRCRetransmission() webrtc.SSRC         { return 0 }
func (c *stFakeTrackLocalContext) SSRCForwardErrorCorrection() webrtc.SSRC { return 0 }
func (c *stFakeTrackLocalContext) WriteStream() webrtc.TrackLocalWriter    { return stDiscardWriter{} }
func (c *stFakeTrackLocalContext) ID() string                              { return "fake-track" }
func (c *stFakeTrackLocalContext) RTCPReader() interceptor.RTCPReader      { return nil }

type stDiscardWriter struct{}

func (stDiscardWriter) WriteRTP(_ *rtp.Header, payload []byte) (int, error) { return len(payload), nil }
func (stDiscardWriter) Write(b []byte) (int, error)                         { return len(b), nil }

type stHarness struct {
	st       *SubscribedTrack
	dt       *sfu.DownTrack
	rec      *stQualityRecorder
	mt       *typesfakes.FakeMediaTrack
	readyMu  sync.Mutex
	vp8Ready []func() // AddOnReady callbacks parked on the unpublished VP8 backup
}

func stFakeReceiver(c webrtc.RTPCodecParameters, onAddOnReady func(f func())) *sfufakes.FakeTrackReceiver {
	r := &sfufakes.FakeTrackReceiver{}
	r.TrackIDReturns("TR_cam")
	r.StreamIDReturns("cam-stream")
	r.CodecReturns(c)
	r.MimeReturns(mime.NormalizeMimeType(c.MimeType))
	r.VideoLayerModeReturns(livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM)
	r.HeaderExtensionsReturns(nil)
	r.TrackInfoReturns(&livekit.TrackInfo{})
	r.AddOnReadyCalls(onAddOnReady)
	return r
}

func newSTHarness(t *testing.T) *stHarness {
	t.Helper()
	h := &stHarness{rec: &stQualityRecorder{entries: map[mime.MimeType]int32{}}}

	layers := func() []*livekit.VideoLayer {
		return []*livekit.VideoLayer{
			{Quality: livekit.VideoQuality_LOW, Width: 320, Height: 180, SpatialLayer: 0},
			{Quality: livekit.VideoQuality_MEDIUM, Width: 640, Height: 360, SpatialLayer: 1},
		}
	}
	ti := &livekit.TrackInfo{
		Sid:    "TR_cam",
		Type:   livekit.TrackType_VIDEO,
		Source: livekit.TrackSource_CAMERA,
		Codecs: []*livekit.SimulcastCodecInfo{
			{MimeType: mime.MimeTypeH264.String(), Layers: layers()},
			{MimeType: mime.MimeTypeVP8.String(), Layers: layers()},
		},
	}
	h.mt = &typesfakes.FakeMediaTrack{}
	h.mt.KindReturns(livekit.TrackType_VIDEO)
	h.mt.ToProtoReturns(ti)

	// the H.264 primary is published, the VP8 backup is not: its ready callbacks are parked
	h264Receiver := stFakeReceiver(stH264Codec, func(f func()) { f() })
	vp8Receiver := stFakeReceiver(stVP8Codec, func(f func()) {
		h.readyMu.Lock()
		h.vp8Ready = append(h.vp8Ready, f)
		h.readyMu.Unlock()
	})
	wr := NewWrappedReceiver(WrappedReceiverParams{
		Receivers: []*simulcastReceiver{
			{TrackReceiver: h264Receiver},
			{TrackReceiver: vp8Receiver},
		},
		TrackID:        "TR_cam",
		StreamId:       "cam-stream",
		UpstreamCodecs: []webrtc.RTPCodecParameters{stH264Codec, stVP8Codec},
		Logger:         logger.GetLogger(),
	})

	h.st = &SubscribedTrack{
		params: SubscribedTrackParams{
			MediaTrack:                   h.mt,
			WrappedReceiver:              wr,
			TelemetryListener:            &typesfakes.FakeParticipantTelemetryListener{},
			OnSubscriberMaxQualityChange: h.rec.notify,
		},
		logger:   logger.GetLogger(),
		reporter: roomobs.NewNoopParticipantSessionReporter().WithTrack("TR_cam"),
	}

	dt, err := sfu.NewDownTrack(sfu.DownTrackParams{
		Codecs:        wr.Codecs(),
		Source:        livekit.TrackSource_CAMERA,
		Receiver:      wr,
		BufferFactory: buffer.NewFactoryOfBufferFactory(500, 500).CreateBufferFactory(),
		SubID:         stSubscriberID,
		StreamID:      "cam-stream",
		MaxTrack:      500,
		Logger:        logger.GetLogger(),
		Listener:      h.st,
	})
	require.NoError(t, err)
	h.st.downTrack = dt
	h.dt = dt
	t.Cleanup(func() { dt.CloseWithFlush(false, true) })
	return h
}

// bindVP8 binds the down track for a subscriber that negotiated VP8 only. The backup is not
// published yet, so the down track waits for its receiver (bindStateWaitForReceiverReady).
func (h *stHarness) bindVP8(t *testing.T) {
	t.Helper()
	_, err := h.dt.Bind(&stFakeTrackLocalContext{codecs: []webrtc.RTPCodecParameters{stVP8Codec}})
	require.NoError(t, err)
}

// publishBackup fires the parked VP8 ready callbacks (the publisher started sending VP8).
func (h *stHarness) publishBackup(t *testing.T) {
	t.Helper()
	h.readyMu.Lock()
	cbs := h.vp8Ready
	h.vp8Ready = nil
	h.readyMu.Unlock()
	require.NotEmpty(t, cbs, "no ready callback parked on the VP8 backup")
	for _, f := range cbs {
		f()
	}
}

const (
	stWait = 2 * time.Second
	stTick = 5 * time.Millisecond
)

// The backup request set at negotiation must be withdrawn when the
// subscriber leaves before the backup binds.
func TestSubscribedTrackCloseBeforeBindWithdrawsBackupRequest(t *testing.T) {
	h := newSTHarness(t)

	h.bindVP8(t)
	// pre-state: the negotiation requested the backup at its top layer (2 layers: spatial 1 = MEDIUM),
	// and the down track is still waiting for it (its codec is still the primary)
	require.Eventually(t, func() bool { l, ok := h.rec.entry(mime.MimeTypeVP8); return ok && l == 1 }, stWait, stTick)
	require.Equal(t, mime.MimeTypeH264, h.dt.Mime())
	require.False(t, h.dt.IsClosed())

	h.dt.Close()

	require.Eventually(t, func() bool { return h.rec.sawCall(mime.MimeTypeH264, buffer.InvalidLayerSpatial) }, stWait, stTick,
		"close OFF for the primary never arrived")
	require.Eventually(t, func() bool { return len(h.rec.snapshot()) == 0 }, stWait, stTick,
		"entries left after close: %v", h.rec.snapshot())
}

// The negotiation goroutine is still pending when the down track closes: the request it carries
// arrives after the close and must not be applied.
func TestSubscribedTrackNegotiationLandingAfterCloseIsDropped(t *testing.T) {
	h := newSTHarness(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	ti := h.mt.ToProto()
	h.mt.ToProtoCalls(func() *livekit.TrackInfo {
		once.Do(func() {
			close(entered)
			<-release
		})
		return ti
	})

	h.bindVP8(t)
	select {
	case <-entered:
	case <-time.After(stWait):
		require.FailNow(t, "negotiation goroutine never started")
	}
	// pre-state: no backup request yet
	_, ok := h.rec.entry(mime.MimeTypeVP8)
	require.False(t, ok)

	h.dt.Close()
	require.True(t, h.dt.IsClosed())
	require.Eventually(t, func() bool { return h.rec.sawCall(mime.MimeTypeH264, buffer.InvalidLayerSpatial) }, stWait, stTick,
		"close OFF for the primary never arrived")

	close(release)
	require.Never(t, func() bool { _, ok := h.rec.entry(mime.MimeTypeVP8); return ok }, 300*time.Millisecond, stTick,
		"backup requested after the subscriber closed")
}

// The negotiation goroutine is inside its notification when the down track closes: the close's
// OFF must land after it.
func TestSubscribedTrackCloseRacingNegotiationWithdrawsBackupRequest(t *testing.T) {
	h := newSTHarness(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.rec.hook = func(m mime.MimeType, layer int32) {
		if m == mime.MimeTypeVP8 && layer != buffer.InvalidLayerSpatial {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	}

	h.bindVP8(t)
	select {
	case <-entered:
	case <-time.After(stWait):
		require.FailNow(t, "negotiation notification never started")
	}

	h.dt.Close()
	// pre-state of the race: the close happened while the negotiation was notifying
	require.True(t, h.dt.IsClosed())
	// Give the close's last notification a chance to land before the negotiation's (it does when
	// nothing orders the two). Correct code holds it back, so this wait only times out there.
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(stTick) {
		if h.rec.sawCall(mime.MimeTypeH264, buffer.InvalidLayerSpatial) || h.rec.sawCall(mime.MimeTypeVP8, buffer.InvalidLayerSpatial) {
			break
		}
	}

	close(release)
	require.Eventually(t, func() bool { return h.rec.sawCall(mime.MimeTypeVP8, 1) }, stWait, stTick)
	require.Eventually(t, func() bool { return len(h.rec.snapshot()) == 0 }, stWait, stTick,
		"entries left after close: %v", h.rec.snapshot())
}

// The subscriber's settings while unbound were credited to the primary;
// after it binds to the backup and leaves, the primary entry must be withdrawn too.
func TestSubscribedTrackCloseAfterBindWithdrawsEveryCreditedCodec(t *testing.T) {
	h := newSTHarness(t)

	h.dt.SetMaxSpatialLayer(1)
	require.Eventually(t, func() bool { l, ok := h.rec.entry(mime.MimeTypeH264); return ok && l == 1 }, stWait, stTick)

	h.bindVP8(t)
	require.Eventually(t, func() bool { l, ok := h.rec.entry(mime.MimeTypeVP8); return ok && l == 1 }, stWait, stTick)

	h.publishBackup(t)
	// pre-state: bound to the backup, both codecs still carry an entry for this subscriber
	require.Eventually(t, func() bool { return h.dt.Mime() == mime.MimeTypeVP8 }, stWait, stTick)
	require.Equal(t, map[mime.MimeType]int32{mime.MimeTypeH264: 1, mime.MimeTypeVP8: 1}, h.rec.snapshot())

	h.dt.CloseWithFlush(false, true)

	require.Eventually(t, func() bool { return h.rec.sawCall(mime.MimeTypeVP8, buffer.InvalidLayerSpatial) }, stWait, stTick)
	require.Eventually(t, func() bool { return len(h.rec.snapshot()) == 0 }, stWait, stTick,
		"entries left after close: %v", h.rec.snapshot())
}

// Control: a pause (subscriber mute) while waiting for the backup is not a close. It must not
// withdraw the backup request, or the down track would never bind.
func TestSubscribedTrackPauseBeforeBindKeepsBackupRequest(t *testing.T) {
	h := newSTHarness(t)

	h.bindVP8(t)
	require.Eventually(t, func() bool { l, ok := h.rec.entry(mime.MimeTypeVP8); return ok && l == 1 }, stWait, stTick)
	h.dt.SetMaxSpatialLayer(1)
	require.Eventually(t, func() bool { l, ok := h.rec.entry(mime.MimeTypeH264); return ok && l == 1 }, stWait, stTick)

	h.dt.Mute(true)
	require.Eventually(t, func() bool { _, ok := h.rec.entry(mime.MimeTypeH264); return !ok }, stWait, stTick,
		"pause OFF for the primary never arrived")
	require.False(t, h.dt.IsClosed())

	l, ok := h.rec.entry(mime.MimeTypeVP8)
	require.True(t, ok, "pause withdrew the backup request: %v", h.rec.snapshot())
	require.Equal(t, int32(1), l)
}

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
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/sfu"
	sfutestutils "github.com/livekit/livekit-server/pkg/sfu/testutils"
	"github.com/livekit/livekit-server/pkg/testutils/vnettest"
	"github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/livekit/protocol/codecs"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability/roomobs"

	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/pacer"
	"github.com/livekit/livekit-server/pkg/sfu/sfufakes"
)

func TestTrackInfo(t *testing.T) {
	// ensures that persisted trackinfo is being returned
	ti := livekit.TrackInfo{
		Sid:       "testsid",
		Name:      "testtrack",
		Source:    livekit.TrackSource_SCREEN_SHARE,
		Type:      livekit.TrackType_VIDEO,
		Simulcast: false,
		Width:     100,
		Height:    80,
		Muted:     true,
	}

	mt := NewMediaTrack(MediaTrackParams{}, &ti)
	outInfo := mt.ToProto()
	require.Equal(t, ti.Muted, outInfo.Muted)
	require.Equal(t, ti.Name, outInfo.Name)
	require.Equal(t, ti.Name, mt.Name())
	require.Equal(t, livekit.TrackID(ti.Sid), mt.ID())
	require.Equal(t, ti.Type, outInfo.Type)
	require.Equal(t, ti.Type, mt.Kind())
	require.Equal(t, ti.Source, outInfo.Source)
	require.Equal(t, ti.Width, outInfo.Width)
	require.Equal(t, ti.Height, outInfo.Height)
	require.Equal(t, ti.Simulcast, outInfo.Simulcast)
}

func TestIsNewerDLRR(t *testing.T) {
	// LRR is the middle 32 bits of an NTP timestamp: 16 bits of seconds, 16 bits of fraction
	const second = uint32(1 << 16)

	tests := []struct {
		name    string
		lrr     uint32
		lastLRR uint32
		newer   bool
	}{
		{name: "remote has not received a report yet", lrr: 0, lastLRR: 0, newer: false},
		{name: "no report, after an earlier one", lrr: 0, lastLRR: 100 * second, newer: false},
		{name: "first report", lrr: 100 * second, lastLRR: 0, newer: true},
		{name: "first report in upper half of range", lrr: 50000 * second, lastLRR: 0, newer: true},
		{name: "next report", lrr: 101 * second, lastLRR: 100 * second, newer: true},
		{name: "duplicate report", lrr: 100 * second, lastLRR: 100 * second, newer: false},
		{name: "older report", lrr: 99 * second, lastLRR: 100 * second, newer: false},
		{name: "next report after wrap around", lrr: second / 2, lastLRR: 65535 * second, newer: true},
		{name: "older report from before wrap around", lrr: 65535 * second, lastLRR: second / 2, newer: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.newer, isNewerDLRR(test.lrr, test.lastLRR))
		})
	}

	// reports sent once a second keep getting accepted across a wrap around
	lastLRR := uint32(0)
	for i := uint32(0); i < 10; i++ {
		lrr := (65530+i)*second + second/2
		require.True(t, isNewerDLRR(lrr, lastLRR), "report %d, lrr: 0x%x, lastLRR: 0x%x", i, lrr, lastLRR)
		lastLRR = lrr
	}
}

func TestGetQualityForDimension(t *testing.T) {
	t.Run("landscape source", func(t *testing.T) {
		mt := NewMediaTrack(MediaTrackParams{
			Logger: logger.GetLogger(),
		}, &livekit.TrackInfo{
			Type:   livekit.TrackType_VIDEO,
			Width:  1080,
			Height: 720,
		})

		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeVP8, 120, 120))
		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeVP8, 300, 200))
		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeVP8, 200, 250))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeVP8, 700, 480))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeVP8, 500, 1000))
	})

	t.Run("portrait source", func(t *testing.T) {
		mt := NewMediaTrack(MediaTrackParams{
			Logger: logger.GetLogger(),
		}, &livekit.TrackInfo{
			Type:   livekit.TrackType_VIDEO,
			Width:  540,
			Height: 960,
		})

		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeVP8, 200, 400))
		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeVP8, 400, 400))
		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeVP8, 400, 700))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeVP8, 600, 900))
	})

	t.Run("layers provided", func(t *testing.T) {
		mt := NewMediaTrack(MediaTrackParams{
			Logger: logger.GetLogger(),
		}, &livekit.TrackInfo{
			Type:   livekit.TrackType_VIDEO,
			Width:  1080,
			Height: 720,
			Codecs: []*livekit.SimulcastCodecInfo{
				{
					MimeType: mime.MimeTypeH264.String(),
					Layers: []*livekit.VideoLayer{
						{
							Quality: livekit.VideoQuality_LOW,
							Width:   480,
							Height:  270,
						},
						{
							Quality: livekit.VideoQuality_MEDIUM,
							Width:   960,
							Height:  540,
						},
						{
							Quality: livekit.VideoQuality_HIGH,
							Width:   1080,
							Height:  720,
						},
					},
				},
			},
		})

		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeH264, 120, 120))
		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeH264, 300, 300))
		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeH264, 800, 500))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 1000, 700))
	})

	t.Run("highest layer with smallest dimensions", func(t *testing.T) {
		mt := NewMediaTrack(MediaTrackParams{
			Logger: logger.GetLogger(),
		}, &livekit.TrackInfo{
			Type:   livekit.TrackType_VIDEO,
			Width:  1080,
			Height: 720,
			Codecs: []*livekit.SimulcastCodecInfo{
				{
					MimeType: mime.MimeTypeH264.String(),
					Layers: []*livekit.VideoLayer{
						{
							Quality: livekit.VideoQuality_LOW,
							Width:   480,
							Height:  270,
						},
						{
							Quality: livekit.VideoQuality_MEDIUM,
							Width:   1080,
							Height:  720,
						},
						{
							Quality: livekit.VideoQuality_HIGH,
							Width:   1080,
							Height:  720,
						},
					},
				},
			},
		})

		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeH264, 120, 120))
		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeH264, 300, 300))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 800, 500))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 1000, 700))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 1200, 800))

		mt = NewMediaTrack(MediaTrackParams{
			Logger: logger.GetLogger(),
		}, &livekit.TrackInfo{
			Type:   livekit.TrackType_VIDEO,
			Width:  1080,
			Height: 720,
			Codecs: []*livekit.SimulcastCodecInfo{
				{
					MimeType: mime.MimeTypeH264.String(),
					Layers: []*livekit.VideoLayer{
						{
							Quality: livekit.VideoQuality_LOW,
							Width:   480,
							Height:  270,
						},
						{
							Quality: livekit.VideoQuality_MEDIUM,
							Width:   480,
							Height:  270,
						},
						{
							Quality: livekit.VideoQuality_HIGH,
							Width:   1080,
							Height:  720,
						},
					},
				},
			},
		})

		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeH264, 120, 120))
		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeH264, 300, 300))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 800, 500))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 1000, 700))
		require.Equal(t, livekit.VideoQuality_HIGH, mt.GetQualityForDimension(mime.MimeTypeH264, 1200, 800))
	})

}

type revokeTestParticipant struct {
	types.LocalParticipant
	id         livekit.ParticipantID
	identity   livekit.ParticipantIdentity
	isRecorder bool
}

func (p *revokeTestParticipant) ID() livekit.ParticipantID { return p.id }
func (p *revokeTestParticipant) Identity() livekit.ParticipantIdentity {
	return p.identity
}
func (p *revokeTestParticipant) IsRecorder() bool { return p.isRecorder }

type revokeTestSubscribedTrack struct {
	types.SubscribedTrack
	subscriber *revokeTestParticipant
}

func (s *revokeTestSubscribedTrack) Subscriber() types.LocalParticipant { return s.subscriber }
func (s *revokeTestSubscribedTrack) SubscriberID() livekit.ParticipantID {
	return s.subscriber.id
}
func (s *revokeTestSubscribedTrack) SubscriberIdentity() livekit.ParticipantIdentity {
	return s.subscriber.identity
}
func (s *revokeTestSubscribedTrack) DownTrack() *sfu.DownTrack { return nil }

func newTestMediaTrackReceiverWithSubscribers(n int, includeRecorder bool) *MediaTrackReceiver {
	mtr := NewMediaTrackReceiver(MediaTrackReceiverParams{
		MediaTrack: NewMediaTrack(MediaTrackParams{Logger: logger.GetLogger()}, &livekit.TrackInfo{
			Sid:  "TR_test",
			Type: livekit.TrackType_VIDEO,
		}),
		Logger: logger.GetLogger(),
	}, &livekit.TrackInfo{
		Sid:  "TR_test",
		Type: livekit.TrackType_VIDEO,
	})
	for i := range n {
		id := livekit.ParticipantID(fmt.Sprintf("PA_%04d", i))
		identity := livekit.ParticipantIdentity(fmt.Sprintf("sub_%04d", i))
		mtr.MediaTrackSubscriptions.subscribedTracks[id] = &revokeTestSubscribedTrack{
			subscriber: &revokeTestParticipant{id: id, identity: identity},
		}
	}
	if includeRecorder {
		mtr.MediaTrackSubscriptions.subscribedTracks["PA_rec"] = &revokeTestSubscribedTrack{
			subscriber: &revokeTestParticipant{id: "PA_rec", identity: "rec", isRecorder: true},
		}
	}
	return mtr
}

func newTestAllowedSubscriberIdentities(n int) []livekit.ParticipantIdentity {
	allowed := make([]livekit.ParticipantIdentity, 0, n)
	for i := range n {
		allowed = append(allowed, livekit.ParticipantIdentity(fmt.Sprintf("sub_%04d", i)))
	}
	return allowed
}

func TestMediaTrackReceiverRevokeDisallowedSubscribers(t *testing.T) {
	t.Run("empty subscribers", func(t *testing.T) {
		mtr := newTestMediaTrackReceiverWithSubscribers(0, false)
		revoked := mtr.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{"sub_0000"})
		require.Empty(t, revoked)
	})

	t.Run("single subscriber with large allowlist", func(t *testing.T) {
		allowed := newTestAllowedSubscriberIdentities(15)
		mtr := newTestMediaTrackReceiverWithSubscribers(1, false)
		require.Empty(t, mtr.RevokeDisallowedSubscribers(allowed))

		disallowedMTR := newTestMediaTrackReceiverWithSubscribers(0, false)
		disallowedMTR.MediaTrackSubscriptions.subscribedTracks["PA_9999"] = &revokeTestSubscribedTrack{
			subscriber: &revokeTestParticipant{id: "PA_9999", identity: "sub_9999"},
		}
		require.Equal(t, []livekit.ParticipantIdentity{"sub_9999"}, disallowedMTR.RevokeDisallowedSubscribers(allowed))
	})

	t.Run("small allowlist and exempt recorder", func(t *testing.T) {
		mtr := newTestMediaTrackReceiverWithSubscribers(2, true)
		revoked := mtr.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{"sub_0000"})
		require.Equal(t, []livekit.ParticipantIdentity{"sub_0001"}, revoked)
	})

	t.Run("non-nil empty allowlist revokes all non-exempt", func(t *testing.T) {
		mtr := newTestMediaTrackReceiverWithSubscribers(3, true)
		revoked := mtr.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{})
		require.ElementsMatch(t, []livekit.ParticipantIdentity{"sub_0000", "sub_0001", "sub_0002"}, revoked)
	})

	t.Run("threshold boundary and duplicate allowlist entries", func(t *testing.T) {
		above := newTestAllowedSubscriberIdentities(allowedSubscribersMapThreshold + 1)
		require.Nil(t, buildAllowedSubscriberSet(0, above))
		require.Nil(t, buildAllowedSubscriberSet(1, above))
		require.Nil(t, buildAllowedSubscriberSet(2, newTestAllowedSubscriberIdentities(allowedSubscribersMapThreshold)))
		require.NotNil(t, buildAllowedSubscriberSet(2, above))

		mtr := newTestMediaTrackReceiverWithSubscribers(10, true)
		atThreshold := append(newTestAllowedSubscriberIdentities(allowedSubscribersMapThreshold-1), "sub_0000")
		require.Len(t, atThreshold, allowedSubscribersMapThreshold)
		require.ElementsMatch(t, []livekit.ParticipantIdentity{"sub_0007", "sub_0008", "sub_0009"}, mtr.RevokeDisallowedSubscribers(atThreshold))

		aboveThreshold := newTestAllowedSubscriberIdentities(allowedSubscribersMapThreshold + 1)
		require.Equal(t, []livekit.ParticipantIdentity{"sub_0009"}, mtr.RevokeDisallowedSubscribers(aboveThreshold))
	})

	t.Run("large allowlist above map threshold and all allowed", func(t *testing.T) {
		mtr := newTestMediaTrackReceiverWithSubscribers(20, true)
		revoked := mtr.RevokeDisallowedSubscribers(newTestAllowedSubscriberIdentities(15))
		expected := []livekit.ParticipantIdentity{"sub_0015", "sub_0016", "sub_0017", "sub_0018", "sub_0019"}
		require.ElementsMatch(t, expected, revoked)

		noOpMTR := newTestMediaTrackReceiverWithSubscribers(15, true)
		require.Empty(t, noOpMTR.RevokeDisallowedSubscribers(newTestAllowedSubscriberIdentities(15)))
	})
}

func BenchmarkMediaTrackReceiverRevokeDisallowedSubscribers(b *testing.B) {
	for _, size := range []int{100, 500, 1000} {
		b.Run(fmt.Sprintf("subscribers_%d", size), func(b *testing.B) {
			mtr := newTestMediaTrackReceiverWithSubscribers(size, false)
			allowed := newTestAllowedSubscriberIdentities(size)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_ = mtr.RevokeDisallowedSubscribers(allowed)
			}
		})
	}
}

func TestUpdateVideoSize(t *testing.T) {
	newTrack := func() *MediaTrack {
		return NewMediaTrack(MediaTrackParams{
			Logger:            logger.GetLogger(),
			ParticipantID:     func() livekit.ParticipantID { return "PA_test" },
			TelemetryListener: func() types.ParticipantTelemetryListener { return types.NullParticipantTelemetryListener{} },
		}, &livekit.TrackInfo{
			Type:   livekit.TrackType_VIDEO,
			Source: livekit.TrackSource_SCREEN_SHARE,
			Width:  1920,
			Height: 1080,
			Layers: []*livekit.VideoLayer{
				{Quality: livekit.VideoQuality_LOW, Width: 960, Height: 540},
				{Quality: livekit.VideoQuality_HIGH, Width: 1920, Height: 1080},
			},
			Codecs: []*livekit.SimulcastCodecInfo{
				{
					MimeType: mime.MimeTypeVP8.String(),
					Layers: []*livekit.VideoLayer{
						{Quality: livekit.VideoQuality_LOW, Width: 960, Height: 540},
						{Quality: livekit.VideoQuality_HIGH, Width: 1920, Height: 1080},
					},
				},
			},
		})
	}

	setupReceiver := func(mt *MediaTrack, sizes ...codec.VideoSize) *sfufakes.FakeTrackReceiver {
		receiver := &sfufakes.FakeTrackReceiver{}
		receiver.MimeReturns(mime.MimeTypeVP8)
		receiver.VideoSizesReturns(sizes)
		mt.SetupReceiver(receiver, 0, "")
		return receiver
	}

	t.Run("measured sizes replace the announced ones", func(t *testing.T) {
		mt := newTrack()
		require.Equal(t, livekit.VideoQuality_LOW, mt.GetQualityForDimension(mime.MimeTypeVP8, 889, 500))

		setupReceiver(mt, codec.VideoSize{Width: 834, Height: 407}, codec.VideoSize{Width: 1668, Height: 814})

		mt.UpdateVideoSize(mime.MimeTypeVP8)

		info := mt.ToProto()
		require.Equal(t, uint32(1668), info.Width)
		require.Equal(t, uint32(814), info.Height)
		require.Equal(t, uint32(834), info.Codecs[0].Layers[0].Width)
		require.Equal(t, uint32(407), info.Codecs[0].Layers[0].Height)
		require.Equal(t, uint32(834), info.Layers[0].Width)
		require.Equal(t, uint32(407), info.Layers[0].Height)
		require.Equal(t, uint32(1668), info.Layers[1].Width)
		require.Equal(t, uint32(814), info.Layers[1].Height)
		require.Equal(t, livekit.VideoQuality_MEDIUM, mt.GetQualityForDimension(mime.MimeTypeVP8, 889, 500))
	})

	t.Run("fewer measured sizes than announced layers change nothing", func(t *testing.T) {
		mt := newTrack()

		setupReceiver(mt, codec.VideoSize{Width: 834, Height: 407})

		mt.UpdateVideoSize(mime.MimeTypeVP8)

		info := mt.ToProto()
		require.Equal(t, uint32(1920), info.Width)
		require.Equal(t, uint32(1080), info.Height)
		require.Equal(t, uint32(960), info.Codecs[0].Layers[0].Width)
		require.Equal(t, uint32(540), info.Codecs[0].Layers[0].Height)
	})

	t.Run("the receiver sizes are read while holding the track lock", func(t *testing.T) {
		mt := newTrack()
		receiver := setupReceiver(mt, codec.VideoSize{Width: 834, Height: 407}, codec.VideoSize{Width: 1668, Height: 814})
		lockHeld := false
		receiver.VideoSizesCalls(func() []codec.VideoSize {
			// from another goroutine, the lock detector reports a recursive lock otherwise
			acquired := make(chan bool)
			go func() {
				ok := mt.MediaTrackReceiver.lock.TryLock()
				if ok {
					mt.MediaTrackReceiver.lock.Unlock()
				}
				acquired <- ok
			}()
			lockHeld = !<-acquired
			return []codec.VideoSize{{Width: 834, Height: 407}, {Width: 1668, Height: 814}}
		})

		mt.UpdateVideoSize(mime.MimeTypeVP8)

		require.True(t, lockHeld)
	})

	t.Run("an unknown codec changes nothing", func(t *testing.T) {
		mt := newTrack()
		setupReceiver(mt, codec.VideoSize{Width: 834, Height: 407}, codec.VideoSize{Width: 1668, Height: 814})

		mt.UpdateVideoSize(mime.MimeTypeVP9)

		require.Equal(t, uint32(960), mt.ToProto().Codecs[0].Layers[0].Width)
	})
}

func TestClearAllReceiversClosesPrimaryREDSubscribers(t *testing.T) {
	receiver := &sfufakes.FakeTrackReceiver{}
	receiver.TrackIDReturns("track")
	down, err := sfu.NewDownTrack(sfu.DownTrackParams{Codecs: []webrtc.RTPCodecParameters{codecs.OpusCodecParameters}, Receiver: receiver, Logger: logger.GetLogger(), Listener: &sfufakes.FakeDownTrackListener{}})
	require.NoError(t, err)
	defer down.CloseWithFlush(false, true)
	require.Equal(t, mime.MimeTypeOpus, down.Mime())
	red := &sfufakes.FakeTrackReceiver{}
	red.MimeReturns(mime.MimeTypeRED)
	st := &typesfakes.FakeSubscribedTrack{}
	st.DownTrackReturns(down)
	subscriptions := NewMediaTrackSubscriptions(MediaTrackSubscriptionsParams{Logger: logger.GetLogger()})
	subscriptions.subscribedTracks["subscriber"] = st
	media := &MediaTrackReceiver{params: MediaTrackReceiverParams{Logger: logger.GetLogger()}, receivers: []*simulcastReceiver{{TrackReceiver: red}}, MediaTrackSubscriptions: subscriptions}
	media.ClearAllReceivers(true)
	require.True(t, down.IsClosed(), "Opus primary downtrack was skipped when clearing RED receiver")
	require.Equal(t, 1, receiver.DeleteDownTrackCallCount())
}

// unboundAudioTrack carries a codec that its receiver negotiated, so it passes the codec
// check, but it cannot bind: the buffer factory has no buffer for its SSRC.
type unboundAudioTrack struct {
	codec webrtc.RTPCodecParameters
}

func newUnboundAudioTrack(t *testing.T, receiver *webrtc.RTPReceiver) unboundAudioTrack {
	for _, c := range receiver.GetParameters().Codecs {
		if mime.IsMimeTypeStringOpus(c.MimeType) {
			return unboundAudioTrack{codec: c}
		}
	}
	t.Fatal("opus is not negotiated on the receiver")
	return unboundAudioTrack{}
}

func (unboundAudioTrack) ID() string { return "cid" }

func (unboundAudioTrack) RID() string { return "" }

func (unboundAudioTrack) Msid() string { return "stream cid" }

func (unboundAudioTrack) SSRC() webrtc.SSRC { return 1 }

func (unboundAudioTrack) RtxSSRC() webrtc.SSRC { return 0 }

func (unboundAudioTrack) StreamID() string { return "stream" }

func (unboundAudioTrack) Kind() webrtc.RTPCodecType { return webrtc.RTPCodecTypeAudio }

func (u unboundAudioTrack) Codec() webrtc.RTPCodecParameters { return u.codec }

func (unboundAudioTrack) RTCTrack() *webrtc.TrackRemote { return nil }

func TestFailedMediaBindDoesNotAnnounceTrack(t *testing.T) {
	p := newParticipantForTestWithOpts("publisher", &participantOpts{protocolVersion: types.CurrentProtocol})
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	transceiver := addRecvonlyAudioTransceiver(t, p)
	p.AddTrack(&livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_AUDIO})
	sid := p.pendingTracks["cid"].trackInfos[0].Sid

	track, isNew, added, _ := p.mediaTrackReceived(newUnboundAudioTrack(t, transceiver.Receiver()), transceiver.Receiver())
	require.Nil(t, track)
	require.False(t, isNew)
	require.False(t, added)
	require.Zero(t, p.params.ParticipantListener.(*typesfakes.FakeLocalParticipantListener).OnTrackPublishedCallCount())
	require.Empty(t, p.GetPublishedTracks())
	require.Empty(t, p.pendingPublishingTracks)
	tl := p.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Equal(t, 1, tl.OnTrackPublishUnfinishedCallCount())
	_, _, publish := tl.OnTrackPublishUnfinishedArgsForCall(0)
	require.Equal(t, sid, publish.Track.Sid)
	require.Equal(t, "RECEIVER_NOT_BOUND", publish.Reason)
	require.False(t, publish.StartedAt.IsZero())

	// the publisher was told the track was published, so it must be told that it is removed
	sink := p.params.Sink.(*routingfakes.FakeMessageSink)
	var unpublished bool
	for i := range sink.WriteMessageCallCount() {
		res := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse)
		if u, ok := res.Message.(*livekit.SignalResponse_TrackUnpublished); ok && u.TrackUnpublished.TrackSid == sid {
			unpublished = true
		}
	}
	require.True(t, unpublished, "publisher not told that the track was removed")
}

func TestFailedMediaBindUnpublishesBeforeQueuedReplacement(t *testing.T) {
	p := newParticipantForTestWithOpts("publisher", &participantOpts{protocolVersion: types.CurrentProtocol})
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	transceiver := addRecvonlyAudioTransceiver(t, p)
	p.AddTrack(&livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_AUDIO, Name: "first"})
	p.AddTrack(&livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_AUDIO, Name: "replacement"})
	sid := p.pendingTracks["cid"].trackInfos[0].Sid
	require.Equal(t, sid, p.pendingTracks["cid"].trackInfos[1].Sid)

	track, _, _, _ := p.mediaTrackReceived(newUnboundAudioTrack(t, transceiver.Receiver()), transceiver.Receiver())
	require.Nil(t, track)

	sink := p.params.Sink.(*routingfakes.FakeMessageSink)
	unpublishedAt, replacementAt := -1, -1
	for i := range sink.WriteMessageCallCount() {
		res := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse)
		if u := res.GetTrackUnpublished(); u != nil && u.TrackSid == sid {
			unpublishedAt = i
		}
		if published := res.GetTrackPublished(); published != nil && published.GetTrack().GetName() == "replacement" {
			replacementAt = i
		}
	}
	require.GreaterOrEqual(t, unpublishedAt, 0)
	require.GreaterOrEqual(t, replacementAt, 0)
	require.Less(t, unpublishedAt, replacementAt, "do not unpublish the SID after acknowledging its replacement")
}

func addRecvonlyAudioTransceiver(t *testing.T, p *ParticipantImpl) *webrtc.RTPTransceiver {
	transceiver, err := p.TransportManager.publisher.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	require.NoError(t, err)
	require.NoError(t, transceiver.SetMid("0"))
	return transceiver
}

func previousSubscriberSdp(t *testing.T) (*webrtc.SessionDescription, *webrtc.SessionDescription) {
	offerer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer offerer.Close()
	answerer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer answerer.Close()

	_, err = offerer.CreateDataChannel("_reliable", nil)
	require.NoError(t, err)
	offer, err := offerer.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, offerer.SetLocalDescription(offer))
	require.NoError(t, answerer.SetRemoteDescription(offer))
	answer, err := answerer.CreateAnswer(nil)
	require.NoError(t, err)
	return &offer, &answer
}

func TestFailedMediaBindSendsNoUnmatchedUnpublish(t *testing.T) {
	p := newParticipantForTest("publisher")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	transceiver := addRecvonlyAudioTransceiver(t, p)
	p.AddTrack(&livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_AUDIO})

	track, _, _, _ := p.mediaTrackReceived(newUnboundAudioTrack(t, transceiver.Receiver()), transceiver.Receiver())
	require.Nil(t, track)

	tl := p.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Eventually(t, func() bool { return tl.OnTrackUnpublishedCallCount() > 0 }, 2*time.Second, 10*time.Millisecond)
	require.Zero(t, tl.OnTrackPublishedCallCount())
	for i := range tl.OnTrackUnpublishedCallCount() {
		_, _, ti, wasPublished, shouldSendEvent := tl.OnTrackUnpublishedArgsForCall(i)
		require.False(t, wasPublished, "track_unpublished reported for %s, which was never announced as published", ti.Sid)
		require.False(t, shouldSendEvent, "track_unpublished event sent for %s, which was never announced as published", ti.Sid)
	}
}

func TestFailedMigratedMediaBindClearsPendingTrack(t *testing.T) {
	p := newParticipantForTest("publisher")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	transceiver := addRecvonlyAudioTransceiver(t, p)

	const sid = "TR_migrated"
	prevOffer, prevAnswer := previousSubscriberSdp(t)
	p.SetMigrateInfo(prevOffer, prevAnswer, []*livekit.TrackPublishedResponse{
		{Cid: "cid", Track: &livekit.TrackInfo{Sid: sid, Type: livekit.TrackType_AUDIO}},
	}, nil, nil, nil)
	require.True(t, p.hasPendingMigratedTrack())

	track, _, _, _ := p.mediaTrackReceived(newUnboundAudioTrack(t, transceiver.Receiver()), transceiver.Receiver())
	require.Nil(t, track)

	tl := p.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Eventually(t, func() bool { return tl.OnTrackUnpublishedCallCount() > 0 }, 2*time.Second, 10*time.Millisecond)
	// the previous node announced the migrated track, so its end is reported, but it was
	// not counted as published on this node
	_, _, ti, wasPublished, shouldSendEvent := tl.OnTrackUnpublishedArgsForCall(0)
	require.Equal(t, sid, ti.Sid)
	require.False(t, wasPublished)
	require.True(t, shouldSendEvent)

	for _, ti := range p.ToProto().Tracks {
		require.NotEqual(t, sid, ti.Sid, "closed migrated track still advertised in participant info")
	}
	require.False(t, p.hasPendingMigratedTrack())
}

func TestConcurrentMediaSubscriberDoesNotCreateDuplicateDownTrack(t *testing.T) {
	publisherTrack := NewMockTrack(livekit.TrackType_AUDIO, "mic")
	subscriptions := NewMediaTrackSubscriptions(MediaTrackSubscriptionsParams{MediaTrack: publisherTrack, Logger: logger.GetLogger()})
	subscriber := NewMockParticipant("sub", types.CurrentProtocol, false, false, &types.NullLocalParticipantListener{})
	subscriber.GetTelemetryListenerReturns(&typesfakes.FakeParticipantTelemetryListener{})
	wrapper := NewWrappedReceiver(WrappedReceiverParams{TrackID: publisherTrack.ID(), StreamId: "stream", UpstreamCodecs: []webrtc.RTPCodecParameters{codecs.OpusCodecParameters}, Logger: logger.GetLogger(), DisableRed: true})
	entered, release := make(chan struct{}), make(chan struct{})
	subscriber.AddTransceiverFromTrackLocalCalls(func(webrtc.TrackLocal, types.AddTrackParams) (*webrtc.RTPSender, *webrtc.RTPTransceiver, error) {
		close(entered)
		<-release
		return nil, nil, nil
	})
	done := make(chan types.SubscribedTrack, 1)
	go func() {
		st, err := subscriptions.AddSubscriber(subscriber, wrapper)
		if err != nil {
			done <- nil
		} else {
			done <- st
		}
	}()
	<-entered
	_, err := subscriptions.AddSubscriber(subscriber, wrapper)
	require.ErrorIs(t, err, errAlreadySubscribed)
	close(release)
	st := <-done
	require.NotNil(t, st)
	require.Equal(t, 1, subscriber.AddTransceiverFromTrackLocalCallCount())
	st.DownTrack().CloseWithFlush(false, true)
	require.Empty(t, subscriptions.GetAllSubscribers())
}

type resumeCachedDownTrack struct {
	tr    *webrtc.RTPTransceiver
	state sfu.DownTrackState
}

// resumeSubscriber is a subscriber with real pion peer connections and the participant's down track cache.
type resumeSubscriber struct {
	sub    *typesfakes.FakeLocalParticipant
	sender *webrtc.PeerConnection
	client *webrtc.PeerConnection

	mu    sync.Mutex
	cache map[livekit.TrackID]resumeCachedDownTrack
	sns   []uint16
}

func newResumeSubscriber(t *testing.T) *resumeSubscriber {
	h := vnettest.NewHosts(t)
	factory := buffer.NewFactoryOfBufferFactory(500, 500).CreateBufferFactory()
	r := &resumeSubscriber{
		sub:    NewMockParticipant("sub", types.CurrentProtocol, false, false, &types.NullLocalParticipantListener{}),
		sender: vnettest.NewPeerConnection(t, vnettest.PCConfig{Net: h.OfferNet, BufferFactory: factory.GetOrNew}),
		client: vnettest.NewPeerConnection(t, vnettest.PCConfig{Net: h.AnswerNet}),
		cache:  map[livekit.TrackID]resumeCachedDownTrack{},
	}
	r.client.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		go func() {
			for {
				pkt, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				r.mu.Lock()
				r.sns = append(r.sns, pkt.SequenceNumber)
				r.mu.Unlock()
			}
		}()
	})

	sub := r.sub
	sub.GetLoggerReturns(logger.GetLogger())
	sub.GetTelemetryListenerReturns(&typesfakes.FakeParticipantTelemetryListener{})
	sub.GetReporterReturns(roomobs.NewNoopParticipantSessionReporter())
	sub.GetBufferFactoryReturns(factory)
	sub.GetPacerReturns(pacer.NewPassThrough(logger.GetLogger(), nil))
	sub.SupportsTransceiverReuseReturns(true)
	sub.AddTrackLocalCalls(func(tl webrtc.TrackLocal, _ types.AddTrackParams) (*webrtc.RTPSender, *webrtc.RTPTransceiver, error) {
		tr, err := r.sender.AddTransceiverFromTrack(tl, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
		if err != nil {
			return nil, nil, err
		}
		return tr.Sender(), tr, nil
	})
	sub.CacheDownTrackCalls(func(id livekit.TrackID, tr *webrtc.RTPTransceiver, state sfu.DownTrackState) {
		r.mu.Lock()
		r.cache[id] = resumeCachedDownTrack{tr, state}
		r.mu.Unlock()
	})
	sub.GetCachedDownTrackCalls(func(id livekit.TrackID) (*webrtc.RTPTransceiver, sfu.DownTrackState) {
		r.mu.Lock()
		defer r.mu.Unlock()
		c := r.cache[id]
		return c.tr, c.state
	})
	sub.UncacheDownTrackCalls(func(tr *webrtc.RTPTransceiver) {
		r.mu.Lock()
		for id, c := range r.cache {
			if c.tr == tr {
				delete(r.cache, id)
			}
		}
		r.mu.Unlock()
	})
	return r
}

func (r *resumeSubscriber) cached(id livekit.TrackID) (resumeCachedDownTrack, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.cache[id]
	return c, ok
}

func (r *resumeSubscriber) received() []uint16 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uint16{}, r.sns...)
}

func newResumeOpusReceiver(trackID livekit.TrackID) *sfufakes.FakeTrackReceiver {
	rcv := &sfufakes.FakeTrackReceiver{}
	rcv.TrackIDReturns(trackID)
	rcv.StreamIDReturns("stream")
	rcv.CodecReturns(codecs.OpusCodecParameters)
	rcv.MimeReturns(mime.MimeTypeOpus)
	rcv.VideoLayerModeReturns(livekit.VideoLayer_MODE_UNUSED)
	rcv.TrackInfoReturns(&livekit.TrackInfo{})
	rcv.CodecStateReturns(sfu.ReceiverCodecStateNormal)
	rcv.GetPrimaryReceiverForRedReturns(rcv)
	rcv.GetRedReceiverReturns(rcv)
	rcv.ReadRTPReturns(0, io.EOF)
	rcv.AddOnReadyCalls(func(f func()) { f() })
	return rcv
}

func newResumeWrappedReceiver(trackID livekit.TrackID, r sfu.TrackReceiver) *WrappedReceiver {
	return NewWrappedReceiver(WrappedReceiverParams{
		Receivers:      []*simulcastReceiver{{TrackReceiver: r}},
		TrackID:        trackID,
		StreamId:       "stream",
		UpstreamCodecs: []webrtc.RTPCodecParameters{codecs.OpusCodecParameters},
		Logger:         logger.GetLogger(),
		DisableRed:     true,
	})
}

// newSource is one publication of the track: same track ID, its own MediaTrack, like a relay track
// replaced by a migrated local one.
func newResumeSource(trackID livekit.TrackID) *MediaTrackSubscriptions {
	mt := NewMockTrack(livekit.TrackType_AUDIO, "mic")
	mt.IDReturns(trackID)
	return NewMediaTrackSubscriptions(MediaTrackSubscriptionsParams{
		MediaTrack:     mt,
		ReceiverConfig: ReceiverConfig{PacketBufferSizeAudio: 500},
		Logger:         logger.GetLogger(),
	})
}

func writeResumeOpus(t *testing.T, dt *sfu.DownTrack, ssrc uint32, sn uint16, ts uint32, n int) {
	for i := range n {
		ep, err := sfutestutils.GetTestExtPacket(&sfutestutils.TestExtPacketParams{
			SequenceNumber: sn + uint16(i),
			Timestamp:      ts + uint32(i*960),
			SSRC:           ssrc,
			PayloadType:    111,
			PayloadSize:    40,
		})
		require.NoError(t, err)
		dt.WriteRTP(ep, 0)
	}
}

// waitWritable connects after bind, SetConnected takes the bind lock so the down track is writable when it returns.
func waitResumeWritable(t *testing.T, st types.SubscribedTrack) *sfu.DownTrack {
	require.Eventually(t, st.IsBound, 10*time.Second, 10*time.Millisecond, "down track did not bind")
	st.DownTrack().SetConnected()
	return st.DownTrack()
}

// startForwarding subscribes on the first source and forwards from a raw start far from the resumed one.
func startResumeForwarding(t *testing.T, r *resumeSubscriber, trackID livekit.TrackID) (*MediaTrackSubscriptions, *sfu.DownTrack) {
	src := newResumeSource(trackID)
	st, err := src.AddSubscriber(r.sub, newResumeWrappedReceiver(trackID, newResumeOpusReceiver(trackID)))
	require.NoError(t, err)
	vnettest.SignalPair(t, r.sender, r.client)
	dt := waitResumeWritable(t, st)
	writeResumeOpus(t, dt, 0x1111, 40000, 1000, 20)
	require.Eventually(t, func() bool { return len(r.received()) >= 20 }, 10*time.Second, 10*time.Millisecond)
	require.True(t, dt.GetState().ForwarderState.GetStarted())
	return src, dt
}

func requireResumeSeededConsistently(t *testing.T, state sfu.DownTrackState) {
	t.Helper()
	if state.RTPStats != nil && state.RTPStats.ExtHighestSequenceNumber() != 0 {
		require.True(t, state.ForwarderState.GetStarted(), "cached stats without a started forwarder state")
	}
}

// A subscription that resumes on a cached transceiver, from a new source of the same track ID, continues the sequence numbers.
func TestMediaTrackSubscriptionsResumeSeedsDownTrack(t *testing.T) {
	// Plain resume: the old down track closes with resume, a new source subscribes on the cached transceiver.
	t.Run("plain", func(t *testing.T) {
		r := newResumeSubscriber(t)
		trackID := livekit.TrackID("TR_resume")
		srcA, _ := startResumeForwarding(t, r, trackID)

		require.NoError(t, srcA.RemoveSubscriber(r.sub.ID(), true))
		c, ok := r.cached(trackID)
		require.True(t, ok)
		requireResumeSeededConsistently(t, c.state)

		srcB := newResumeSource(trackID)
		st, err := srcB.AddSubscriber(r.sub, newResumeWrappedReceiver(trackID, newResumeOpusReceiver(trackID)))
		require.NoError(t, err)
		dt := waitResumeWritable(t, st)
		require.True(t, dt.GetState().ForwarderState.GetStarted(), "resumed forwarder not seeded")
		writeResumeOpus(t, dt, 0x2222, 12855, 5000, 20)
		require.Eventually(t, func() bool { return len(r.received()) >= 40 }, 10*time.Second, 10*time.Millisecond)
		sns := r.received()
		require.Equal(t, sns[19]+1, sns[20], "sequence numbers restarted on resume")
	})

	// Migration in: the new source has no receiver yet, so its bind waits for the upgrade.
	t.Run("pending receiver", func(t *testing.T) {
		r := newResumeSubscriber(t)
		trackID := livekit.TrackID("TR_resume")
		srcA, _ := startResumeForwarding(t, r, trackID)
		require.NoError(t, srcA.RemoveSubscriber(r.sub.ID(), true))

		dummy := NewDummyReceiver(&livekit.TrackInfo{Sid: string(trackID)}, "stream", codecs.OpusCodecParameters, nil)
		srcB := newResumeSource(trackID)
		st, err := srcB.AddSubscriber(r.sub, newResumeWrappedReceiver(trackID, dummy))
		require.NoError(t, err)
		time.Sleep(100 * time.Millisecond)
		require.False(t, st.IsBound())

		dummy.Upgrade(newResumeOpusReceiver(trackID))
		dt := waitResumeWritable(t, st)
		require.True(t, dt.GetState().ForwarderState.GetStarted(), "resumed forwarder not seeded")
	})

	// The pending down track closes with resume before its receiver is ready, then a third source subscribes.
	t.Run("pending receiver closed before bind", func(t *testing.T) {
		r := newResumeSubscriber(t)
		trackID := livekit.TrackID("TR_resume")
		srcA, _ := startResumeForwarding(t, r, trackID)
		require.NoError(t, srcA.RemoveSubscriber(r.sub.ID(), true))
		handed, ok := r.cached(trackID)
		require.True(t, ok)

		dummy := NewDummyReceiver(&livekit.TrackInfo{Sid: string(trackID)}, "stream", codecs.OpusCodecParameters, nil)
		srcB := newResumeSource(trackID)
		_, err := srcB.AddSubscriber(r.sub, newResumeWrappedReceiver(trackID, dummy))
		require.NoError(t, err)
		require.NoError(t, srcB.RemoveSubscriber(r.sub.ID(), true))

		c, ok := r.cached(trackID)
		require.True(t, ok)
		requireResumeSeededConsistently(t, c.state)
		// the whole handed state passes through, codec munger state included
		require.Same(t, handed.state.ForwarderState, c.state.ForwarderState)

		srcC := newResumeSource(trackID)
		st, err := srcC.AddSubscriber(r.sub, newResumeWrappedReceiver(trackID, newResumeOpusReceiver(trackID)))
		require.NoError(t, err)
		dt := waitResumeWritable(t, st)
		writeResumeOpus(t, dt, 0x3333, 12855, 5000, 20)
		// a restart below the last sent sequence number is dropped by the subscriber's SRTP replay window
		require.Eventually(t, func() bool { return len(r.received()) >= 40 }, 5*time.Second, 10*time.Millisecond, "resumed packets not received")
		sns := r.received()
		require.Equal(t, sns[19]+1, sns[20], "sequence numbers restarted on resume")
	})
}

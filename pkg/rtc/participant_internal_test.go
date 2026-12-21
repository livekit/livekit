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
	"errors"
	"fmt"
	"net"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/twitchtv/twirp"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/protocol/auth"
	protoCodecs "github.com/livekit/protocol/codecs"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/zaputil"
	"github.com/livekit/protocol/observability/roomobs"
	lksdp "github.com/livekit/protocol/sdp"
	"github.com/livekit/protocol/signalling"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	rtcsignalling "github.com/livekit/livekit-server/pkg/rtc/signalling"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/testutils"
)

func TestIsReady(t *testing.T) {
	tests := []struct {
		state livekit.ParticipantInfo_State
		ready bool
	}{
		{
			state: livekit.ParticipantInfo_JOINING,
			ready: false,
		},
		{
			state: livekit.ParticipantInfo_JOINED,
			ready: true,
		},
		{
			state: livekit.ParticipantInfo_ACTIVE,
			ready: true,
		},
		{
			state: livekit.ParticipantInfo_DISCONNECTED,
			ready: false,
		},
	}

	for _, test := range tests {
		t.Run(test.state.String(), func(t *testing.T) {
			p := &ParticipantImpl{}
			p.state.Store(test.state)
			require.Equal(t, test.ready, p.IsReady())
		})
	}
}

// Disabling a codec can leave the publish list with only RTX and FEC. The
// fallback must still pick a real codec, or the track registers as RTX and
// subscribers see a blank tile.
func TestPublishCodecFallbackSkipsRTX(t *testing.T) {
	h264 := &livekit.Codec{Mime: mime.MimeTypeH264.String()}
	rtx := &livekit.Codec{Mime: mime.MimeTypeRTX.String()}

	newParticipant := func() *ParticipantImpl {
		return &ParticipantImpl{params: ParticipantParams{Logger: logger.GetLogger()}}
	}

	t.Run("h264 enabled, rtx is last and not chosen", func(t *testing.T) {
		p := newParticipant()
		p.setupEnabledCodecs([]*livekit.Codec{h264, rtx}, nil, nil)

		require.Equal(t, mime.MimeTypeH264.String(), selectAlternativeVideoCodec(p.enabledPublishCodecs))
	})

	t.Run("h264 disabled leaves rtx only, fallback avoids rtx", func(t *testing.T) {
		p := newParticipant()
		disabled := &livekit.DisabledCodecs{Publish: []*livekit.Codec{{Mime: mime.MimeTypeH264.String()}}}
		p.setupEnabledCodecs([]*livekit.Codec{h264, rtx}, nil, disabled)

		require.Len(t, p.enabledPublishCodecs, 1)
		require.True(t, mime.IsMimeTypeStringRTX(p.enabledPublishCodecs[0].Mime))

		alt := selectAlternativeVideoCodec(p.enabledPublishCodecs)
		require.False(t, mime.IsMimeTypeStringRTX(alt), "fallback must not be rtx, got %q", alt)
		require.Equal(t, mime.MimeTypeVP8.String(), alt)
	})
}

func TestSupportsTransceiverReuse(t *testing.T) {
	// Browser / Os values are what the server's user agent parser sets for desktop Safari
	safari := &livekit.ClientInfo{Browser: "Safari", Os: "Mac OS X"}
	track := &typesfakes.FakeMediaTrack{}

	// a one shot client, i. e. WHIP, cannot negotiate again, so the transceivers of its offer are
	// the only place for a subscribed track, also on a client that does not re-use otherwise
	t.Run("one shot signalling re-uses on Safari", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{clientInfo: safari, oneShot: true})
		require.True(t, p.SupportsTransceiverReuse(track))
	})

	t.Run("regular signalling does not re-use on Safari", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{clientInfo: safari})
		require.False(t, p.SupportsTransceiverReuse(track))
	})
}

func TestSupportsMoving(t *testing.T) {
	t.Run("current protocol version", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			protocolVersion: types.CurrentProtocol,
			clientInfo:      &livekit.ClientInfo{},
		})
		require.NoError(t, p.SupportsMoving())
	})

	// a move rejected because of what the participant is cannot be retried into working, but it is
	// still a caller error, so it has to surface as a 4xx rather than a 500
	t.Run("client version that cannot be moved", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{protocolVersion: 6})

		err := p.SupportsMoving()
		require.ErrorIs(t, err, ErrMoveOldClientVersion)

		var twirpErr twirp.Error
		require.ErrorAs(t, err, &twirpErr)
		require.Equal(t, twirp.FailedPrecondition, twirpErr.Code())
	})
}

func TestTrackPublishing(t *testing.T) {
	t.Run("should send the correct events", func(t *testing.T) {
		p := newParticipantForTest("test")
		track := &typesfakes.FakeMediaTrack{}
		track.IDReturns("id")
		published := false
		updated := false
		p.listener().(*typesfakes.FakeLocalParticipantListener).OnTrackUpdatedCalls(func(p types.Participant, track types.MediaTrack) {
			updated = true
		})
		p.listener().(*typesfakes.FakeLocalParticipantListener).OnTrackPublishedCalls(func(p types.Participant, track types.MediaTrack) {
			published = true
		})
		p.UpTrackManager.AddPublishedTrack(track)
		p.handleTrackPublished(track, false, false)
		require.True(t, published)
		require.False(t, updated)
		require.Len(t, p.UpTrackManager.publishedTracks, 1)
	})

	t.Run("sends back trackPublished event", func(t *testing.T) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:    "cid",
			Name:   "webcam",
			Type:   livekit.TrackType_VIDEO,
			Width:  1024,
			Height: 768,
		})
		require.Equal(t, 1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
		require.IsType(t, &livekit.SignalResponse_TrackPublished{}, res.Message)
		published := res.Message.(*livekit.SignalResponse_TrackPublished).TrackPublished
		require.Equal(t, "cid", published.Cid)
		require.Equal(t, "webcam", published.Track.Name)
		require.Equal(t, livekit.TrackType_VIDEO, published.Track.Type)
		require.Equal(t, uint32(1024), published.Track.Width)
		require.Equal(t, uint32(768), published.Track.Height)
	})

	t.Run("bounds track source", func(t *testing.T) {
		for source, want := range map[livekit.TrackSource]livekit.TrackSource{
			livekit.TrackSource_CAMERA:   livekit.TrackSource_CAMERA,
			MaxTrackSource - 1:           MaxTrackSource - 1, // newer source, passes through
			MaxTrackSource:               livekit.TrackSource_UNKNOWN,
			livekit.TrackSource(-1):      livekit.TrackSource_UNKNOWN,
			livekit.TrackSource(1 << 30): livekit.TrackSource_UNKNOWN,
		} {
			p := newParticipantForTest("test")
			sink := p.params.Sink.(*routingfakes.FakeMessageSink)
			p.AddTrack(&livekit.AddTrackRequest{
				Cid:    "cid",
				Name:   "webcam",
				Type:   livekit.TrackType_VIDEO,
				Source: source,
			})
			require.Equal(t, 1, sink.WriteMessageCallCount())
			res := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
			published := res.Message.(*livekit.SignalResponse_TrackPublished).TrackPublished
			require.Equal(t, want, published.Track.Source, "source %d", source)
		}
	})

	t.Run("should not allow adding of duplicate tracks", func(t *testing.T) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:  "cid",
			Name: "webcam",
			Type: livekit.TrackType_VIDEO,
		})
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:  "cid",
			Name: "duplicate",
			Type: livekit.TrackType_AUDIO,
		})

		// error response on duplicate adds a message
		require.Equal(t, 2, sink.WriteMessageCallCount())
	})

	t.Run("should queue adding of duplicate tracks if already published by client id in signalling", func(t *testing.T) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)

		track := &typesfakes.FakeLocalMediaTrack{}
		track.HasSignalCidCalls(func(s string) bool { return s == "cid" })
		track.ToProtoReturns(&livekit.TrackInfo{})
		track.IsOpenReturns(true)
		// directly add to publishedTracks without lock - for testing purpose only
		p.UpTrackManager.publishedTracks["cid"] = track

		p.AddTrack(&livekit.AddTrackRequest{
			Cid:  "cid",
			Name: "webcam",
			Type: livekit.TrackType_VIDEO,
		})
		// `queued` `RequestResponse` should add a message
		require.Equal(t, 1, sink.WriteMessageCallCount())
		require.Equal(t, 1, len(p.pendingTracks["cid"].trackInfos))

		// add again - it should be added to the queue
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:  "cid",
			Name: "webcam",
			Type: livekit.TrackType_VIDEO,
		})
		// `queued` `RequestResponse`s should have been sent for duplicate additions
		require.Equal(t, 2, sink.WriteMessageCallCount())
		require.Equal(t, 2, len(p.pendingTracks["cid"].trackInfos))

		// check SID is the same
		require.Equal(t, p.pendingTracks["cid"].trackInfos[0].Sid, p.pendingTracks["cid"].trackInfos[1].Sid)
	})

	t.Run("should queue adding of duplicate tracks if already published by client id in sdp", func(t *testing.T) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)

		track := &typesfakes.FakeLocalMediaTrack{}
		track.ToProtoReturns(&livekit.TrackInfo{})
		track.IsOpenReturns(true)
		track.HasSdpCidCalls(func(s string) bool { return s == "cid" })
		// directly add to publishedTracks without lock - for testing purpose only
		p.UpTrackManager.publishedTracks["cid"] = track

		p.AddTrack(&livekit.AddTrackRequest{
			Cid:  "cid",
			Name: "webcam",
			Type: livekit.TrackType_VIDEO,
		})
		// `queued` `RequestResponse` should add a message
		require.Equal(t, 1, sink.WriteMessageCallCount())
		require.Equal(t, 1, len(p.pendingTracks["cid"].trackInfos))

		// add again - it should be added to the queue
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:  "cid",
			Name: "webcam",
			Type: livekit.TrackType_VIDEO,
		})
		// `queued` `RequestResponse`s should have been sent for duplicate additions
		require.Equal(t, 2, sink.WriteMessageCallCount())
		require.Equal(t, 2, len(p.pendingTracks["cid"].trackInfos))

		// check SID is the same
		require.Equal(t, p.pendingTracks["cid"].trackInfos[0].Sid, p.pendingTracks["cid"].trackInfos[1].Sid)
	})

	t.Run("should not queue a republish behind a track that is still closing", func(t *testing.T) {
		p, _ := newParticipantWithPendingTrack(t, livekit.TrackType_VIDEO)
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		closing := publishPendingTrack(p, livekit.TrackType_VIDEO)
		require.True(t, closing.HasSdpCid(pendingTrackCid))
		// the receiver closed, the track leaves publishedTracks once its subscribers flush
		closing.MediaTrackReceiver.SetClosing(false)
		require.Nil(t, p.getPublishedTrackBySignalCid(pendingTrackCid))
		require.Nil(t, p.getPublishedTrackBySdpCid(pendingTrackCid))

		written := sink.WriteMessageCallCount()
		p.AddTrack(&livekit.AddTrackRequest{Cid: pendingTrackCid, Name: "track", Type: livekit.TrackType_VIDEO})
		require.Equal(t, written+1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(written).(*livekit.SignalResponse)
		require.IsType(t, &livekit.SignalResponse_TrackPublished{}, res.Message)
		require.False(t, p.pendingTracks[pendingTrackCid].queued)

		// the closing track finishing its close does not answer the republish again
		closing.Close(false)
		require.Equal(t, written+1, sink.WriteMessageCallCount())
		require.NotNil(t, p.pendingTracks[pendingTrackCid])

		// media with the same sdp cid lands on the republished track, not the closed one
		republished := publishPendingTrack(p, livekit.TrackType_VIDEO)
		require.NotNil(t, republished)
		require.NotEqual(t, closing.ID(), republished.ID())
		require.Len(t, p.UpTrackManager.publishedTracks, 1)
	})

	t.Run("a queued replacement waits for the open track that holds its cid, not an earlier closing one", func(t *testing.T) {
		p, _ := newParticipantWithPendingTrack(t, livekit.TrackType_VIDEO)
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		first := publishPendingTrack(p, livekit.TrackType_VIDEO)
		first.MediaTrackReceiver.SetClosing(false)

		p.AddTrack(&livekit.AddTrackRequest{Cid: pendingTrackCid, Name: "track", Type: livekit.TrackType_VIDEO})
		second := publishPendingTrack(p, livekit.TrackType_VIDEO)
		require.NotNil(t, second)

		// a third publish of the cid queues behind the open second track
		p.AddTrack(&livekit.AddTrackRequest{Cid: pendingTrackCid, Name: "track", Type: livekit.TrackType_VIDEO})
		require.True(t, p.pendingTracks[pendingTrackCid].queued)
		written := sink.WriteMessageCallCount()

		first.Close(false)
		require.Equal(t, written, sink.WriteMessageCallCount())
		require.True(t, p.pendingTracks[pendingTrackCid].queued)

		second.Close(false)
		require.Equal(t, written+1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(written).(*livekit.SignalResponse)
		require.IsType(t, &livekit.SignalResponse_TrackPublished{}, res.Message)
		require.False(t, p.pendingTracks[pendingTrackCid].queued)
	})

	t.Run("a queued replacement matched only by SDP cid is released when that track closes", func(t *testing.T) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		p.AddTrack(&livekit.AddTrackRequest{
			Cid: "y", Name: "track", Type: livekit.TrackType_VIDEO,
			SimulcastCodecs: []*livekit.SimulcastCodec{{Codec: "vp8", Cid: "y"}},
		})
		p.pendingTracksLock.Lock()
		signalCid, ti, _, _, _ := p.getPendingTrack("y", livekit.TrackType_VIDEO, true)
		alias := p.addMediaTrack(signalCid, ti)
		p.pendingTracksLock.Unlock()
		alias.MediaTrackReceiver.UpdateCodecSdpCid(mime.MimeTypeVP8, "x")
		require.True(t, alias.HasSdpCid("x"))
		require.False(t, alias.HasSignalCid("x"))

		// a publish of x queues behind the track whose SDP cid is x
		p.AddTrack(&livekit.AddTrackRequest{Cid: "x", Name: "track", Type: livekit.TrackType_VIDEO})
		require.True(t, p.pendingTracks["x"].queued)
		written := sink.WriteMessageCallCount()

		alias.Close(false)
		require.Equal(t, written+1, sink.WriteMessageCallCount())
		require.False(t, p.pendingTracks["x"].queued)
	})

	t.Run("should release timed out pending tracks when at the pending track limit", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{protocolVersion: 7})
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)

		// one slot holds two queued entries that share a track id, both before any media
		queued := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "cidq", Name: "q0", Type: livekit.TrackType_VIDEO})
		require.NotNil(t, queued)
		p.addPendingTrack(&livekit.AddTrackRequest{Cid: "cidq", Name: "q1", Type: livekit.TrackType_VIDEO}) // queued, returns nil
		require.Len(t, p.pendingTracks["cidq"].trackInfos, 2)

		var sids []livekit.TrackID
		for i := 0; i < cMaxPendingTracks-1; i++ {
			ti := p.addPendingTrack(&livekit.AddTrackRequest{
				Cid:  fmt.Sprintf("cid%d", i),
				Name: fmt.Sprintf("track%d", i),
				Type: livekit.TrackType_VIDEO,
			})
			require.NotNil(t, ti)
			sids = append(sids, livekit.TrackID(ti.Sid))
		}
		require.Len(t, p.pendingTracks, cMaxPendingTracks)

		// nothing timed out, so a new publish is rejected
		require.Nil(t, p.addPendingTrack(&livekit.AddTrackRequest{Cid: "fresh", Name: "fresh", Type: livekit.TrackType_VIDEO}))

		// one lone track times out, a new publish takes its slot
		p.supervisor.SetPublicationTimedOutForTest(sids[0])
		numMessages := sink.WriteMessageCallCount()
		require.NotNil(t, p.addPendingTrack(&livekit.AddTrackRequest{Cid: "fresh", Name: "fresh", Type: livekit.TrackType_VIDEO}))
		require.Nil(t, p.pendingTracks["cid0"])
		require.NotNil(t, p.pendingTracks["fresh"])
		require.Len(t, p.pendingTracks, cMaxPendingTracks)
		require.Empty(t, p.supervisor.TimedOutPublications())

		require.Equal(t, numMessages+1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(numMessages).(*livekit.SignalResponse)
		require.IsType(t, &livekit.SignalResponse_TrackUnpublished{}, res.Message)
		require.Equal(t, string(sids[0]), res.Message.(*livekit.SignalResponse_TrackUnpublished).TrackUnpublished.TrackSid)

		// the queued track id times out, both entries are released together
		p.supervisor.SetPublicationTimedOutForTest(livekit.TrackID(queued.Sid))
		require.NotNil(t, p.addPendingTrack(&livekit.AddTrackRequest{Cid: "fresh2", Name: "fresh2", Type: livekit.TrackType_VIDEO}))
		require.Nil(t, p.pendingTracks["cidq"])
		require.NotNil(t, p.pendingTracks["fresh2"])
		require.Len(t, p.pendingTracks, cMaxPendingTracks)
	})

	t.Run("should not match late media of a released pending track to another pending track", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{protocolVersion: 7})

		released := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "cidA", Name: "a", Type: livekit.TrackType_VIDEO})
		require.NotNil(t, released)
		// SDP client id that an offer would set, as Firefox does
		p.pendingTracks["cidA"].trackInfos[0].Codecs[0].SdpCid = "sdpA"

		p.pendingTracksLock.Lock()
		p.releasePendingTrackLocked(livekit.TrackID(released.Sid))
		p.pendingTracksLock.Unlock()

		other := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "cidB", Name: "b", Type: livekit.TrackType_VIDEO})
		require.NotNil(t, other)

		// media for the released track, by signal or SDP client id, does not fall back to the other track by type
		for _, cid := range []string{"cidA", "sdpA"} {
			_, ti, _, _, _ := p.getPendingTrack(cid, livekit.TrackType_VIDEO, true)
			require.Nil(t, ti, cid)
		}
		// an unknown client id still falls back by type, as before
		_, ti, _, _, _ := p.getPendingTrack("unknown", livekit.TrackType_VIDEO, true)
		require.NotNil(t, ti)
		require.Equal(t, other.Sid, ti.Sid)

		// reusing the released client id publishes on it again
		reused := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "cidA", Name: "a2", Type: livekit.TrackType_VIDEO})
		require.NotNil(t, reused)
		_, ti, _, _, _ = p.getPendingTrack("cidA", livekit.TrackType_VIDEO, true)
		require.NotNil(t, ti)
		require.Equal(t, reused.Sid, ti.Sid)
		// the old SDP id is cleared too, a reused transceiver keeps it
		p.pendingTracksLock.Lock()
		require.False(t, p.isReleasedTrackCidLocked("sdpA"))
		p.pendingTracksLock.Unlock()
	})

	t.Run("should clear a released track when a new request reuses one of its codec client ids", func(t *testing.T) {
		p := newParticipantForTest("test")

		p.pendingTracksLock.Lock()
		p.addReleasedTrackCidsLocked([]string{"cidA", "codecA", "sdpA"})
		p.addReleasedTrackCidsLocked([]string{"cidB"})
		p.clearReleasedTrackCidsLocked(&livekit.AddTrackRequest{
			Cid:             "cidC",
			SimulcastCodecs: []*livekit.SimulcastCodec{{Codec: "vp8", Cid: "codecA"}},
		})
		for _, cid := range []string{"cidA", "codecA", "sdpA"} {
			require.False(t, p.isReleasedTrackCidLocked(cid), cid)
		}
		require.True(t, p.isReleasedTrackCidLocked("cidB"))
		p.pendingTracksLock.Unlock()
	})

	t.Run("should bound released track client ids", func(t *testing.T) {
		p := newParticipantForTest("test")

		p.pendingTracksLock.Lock()
		for i := 0; i <= cMaxReleasedTracks; i++ {
			p.addReleasedTrackCidsLocked([]string{fmt.Sprintf("cid%d", i), fmt.Sprintf("sdp%d", i)})
		}
		require.Len(t, p.releasedTrackCids, cMaxReleasedTracks)
		// the oldest track ages out with all of its ids
		require.False(t, p.isReleasedTrackCidLocked("cid0"))
		require.False(t, p.isReleasedTrackCidLocked("sdp0"))
		require.True(t, p.isReleasedTrackCidLocked(fmt.Sprintf("sdp%d", cMaxReleasedTracks)))
		p.pendingTracksLock.Unlock()
	})

	t.Run("should not allow adding disallowed sources", func(t *testing.T) {
		p := newParticipantForTest("test")
		p.SetPermission(&livekit.ParticipantPermission{
			CanPublish: true,
			CanPublishSources: []livekit.TrackSource{
				livekit.TrackSource_CAMERA,
			},
		})
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:    "cid",
			Name:   "webcam",
			Source: livekit.TrackSource_CAMERA,
			Type:   livekit.TrackType_VIDEO,
		})
		require.Equal(t, 1, sink.WriteMessageCallCount())

		p.AddTrack(&livekit.AddTrackRequest{
			Cid:    "cid2",
			Name:   "rejected source",
			Type:   livekit.TrackType_AUDIO,
			Source: livekit.TrackSource_MICROPHONE,
		})
		// an error response for disallowed source should send a `RequestResponse`.
		require.Equal(t, 2, sink.WriteMessageCallCount())
	})
}

func TestSetPermissionDataTrackSubscriptions(t *testing.T) {
	p := newParticipantForTestWithOpts("sub", &participantOpts{
		permissions: &livekit.ParticipantPermission{
			CanSubscribe: true,
		},
	})
	defer p.Close(false, types.ParticipantCloseReasonNone, false)

	pubID := livekit.ParticipantID("PA_pub")
	dt := NewDataTrack(
		DataTrackParams{
			Logger:              logger.GetLogger(),
			ParticipantID:       func() livekit.ParticipantID { return pubID },
			ParticipantIdentity: "pub",
		},
		&livekit.DataTrackInfo{PubHandle: 1, Sid: "DTR_test", Name: "test"},
	)
	defer dt.Close()

	helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
	helper.ResolveDataTrackReturns(types.DataResolverResult{
		DataTrack:         dt,
		HasPermission:     true,
		PublisherID:       pubID,
		PublisherIdentity: "pub",
	})

	p.SubscribeToDataTrack(dt.ID())
	// the data track adds the subscriber before the subscription manager records it, and a
	// revoke only removes recorded subscriptions, so wait for both
	require.Eventually(t, func() bool {
		return dt.IsSubscriber(p.ID()) && len(p.GetSubscribedDataTracks()) == 1
	}, 5*time.Second, 10*time.Millisecond, "data track subscription should be established")

	// revoking canSubscribe should drop data track subscriptions, like media track subscriptions
	require.True(t, p.SetPermission(&livekit.ParticipantPermission{CanSubscribe: false}))
	require.False(t, dt.IsSubscriber(p.ID()))
	// the subscribe can still be finishing: it records the down track before it installs the
	// close handler that clears it, and that handler runs on the subscribe goroutine
	require.Eventually(t, func() bool {
		return len(p.GetSubscribedDataTracks()) == 0
	}, 5*time.Second, 10*time.Millisecond, "data track subscription should be cleared")

	// granting canSubscribe again should restore the subscription
	require.True(t, p.SetPermission(&livekit.ParticipantPermission{CanSubscribe: true}))
	require.Eventually(t, func() bool {
		return dt.IsSubscriber(p.ID())
	}, 5*time.Second, 10*time.Millisecond, "data track subscription should be restored")
}

func TestOutOfOrderUpdates(t *testing.T) {
	p := newParticipantForTest("test")
	p.updateState(livekit.ParticipantInfo_JOINED)
	p.SetMetadata("initial metadata")
	sink := p.GetResponseSink().(*routingfakes.FakeMessageSink)
	pi1 := p.ToProto()
	p.SetMetadata("second update")
	pi2 := p.ToProto()

	require.Greater(t, pi2.Version, pi1.Version)

	// send the second update first
	require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{pi2}))
	require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{pi1}))

	// only sent once, and it's the earlier message
	require.Equal(t, 1, sink.WriteMessageCallCount())
	sent := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
	require.Equal(t, "second update", sent.GetUpdate().Participants[0].Metadata)
}

func TestServerAttributesNotSent(t *testing.T) {
	p := newParticipantForTest("test")
	p.updateState(livekit.ParticipantInfo_JOINED)
	sink := p.GetResponseSink().(*routingfakes.FakeMessageSink)

	attrs := map[string]string{"lk.rtc.joinRequestTime": "1", "app": "a"}
	other := &livekit.ParticipantInfo{Sid: "PA_other", Identity: "other", Version: 1, Attributes: attrs}
	self := &livekit.ParticipantInfo{Sid: string(p.ID()), Identity: "test", Version: 1, Attributes: attrs}
	require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{other, self}))

	sent := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse).GetUpdate().Participants
	require.Equal(t, map[string]string{"app": "a"}, sent[0].Attributes)
	require.Equal(t, map[string]string{"app": "a"}, sent[1].Attributes)
	// the shared input is not changed
	require.Len(t, other.Attributes, 2)
}

func TestRecentlyDisconnectedKeepsUpdateOrder(t *testing.T) {
	p := newParticipantForTest("test")

	// fill the update cache (128 entries), the last update is a disconnect
	const cacheSize = 128
	for i := range cacheSize {
		state := livekit.ParticipantInfo_ACTIVE
		if i == cacheSize-1 {
			state = livekit.ParticipantInfo_DISCONNECTED
		}
		require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid:      fmt.Sprintf("PA_%d", i),
			Identity: fmt.Sprintf("p%d", i),
			Version:  1,
			State:    state,
		}}))
	}

	disconnected := p.GetRecentlyDisconnectedParticipants(0)
	require.Len(t, disconnected, 1)
	require.Equal(t, "PA_127", disconnected[0].Sid)

	// an update for a new participant evicts the least recently updated entry,
	// not the disconnect that was just reported
	require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
		Sid:      "PA_new",
		Identity: "new",
		Version:  1,
		State:    livekit.ParticipantInfo_ACTIVE,
	}}))

	disconnected = p.GetRecentlyDisconnectedParticipants(0)
	require.Len(t, disconnected, 1)
	require.Equal(t, "PA_127", disconnected[0].Sid)
}

func TestRecentlyDisconnectedSinceLastPong(t *testing.T) {
	p := newParticipantForTest("test")

	require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
		Sid:      "PA_before",
		Identity: "before",
		Version:  1,
		State:    livekit.ParticipantInfo_DISCONNECTED,
	}}))

	// the disconnect is 10 seconds old when requests buffered by the offline client
	// arrive and move last signal receive time to just before the resume
	p.updateLock.Lock()
	info, _ := p.updateCache.Peek("PA_before")
	info.updatedAt = info.updatedAt.Add(-10 * time.Second)
	p.updateCache.Add("PA_before", info)
	p.updateLock.Unlock()
	p.UpdateLastSeenSignal()

	require.Empty(t, p.GetRecentlyDisconnectedParticipants(0))

	// the client processed its last pong 500 ms after the disconnect, which is within the look back
	disconnected := p.GetRecentlyDisconnectedParticipants(info.updatedAt.Add(500 * time.Millisecond).UnixMilli())
	require.Len(t, disconnected, 1)
	require.Equal(t, "PA_before", disconnected[0].Sid)

	// a last pong time later than last signal receive time does not shorten the look back
	require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
		Sid:      "PA_now",
		Identity: "now",
		Version:  1,
		State:    livekit.ParticipantInfo_DISCONNECTED,
	}}))
	disconnected = p.GetRecentlyDisconnectedParticipants(time.Now().Add(time.Minute).UnixMilli())
	require.Len(t, disconnected, 1)
	require.Equal(t, "PA_now", disconnected[0].Sid)
}

// after disconnection, things should continue to function and not panic
func TestDisconnectTiming(t *testing.T) {
	t.Run("Negotiate doesn't panic after channel closed", func(t *testing.T) {
		p := newParticipantForTest("test")
		msg := routing.NewMessageChannel(livekit.ConnectionID("test"), routing.DefaultMessageChannelSize)
		p.params.Sink = msg
		go func() {
			for msg := range msg.ReadChan() {
				t.Log("received message from chan", msg)
			}
		}()
		track := &typesfakes.FakeMediaTrack{}
		p.UpTrackManager.AddPublishedTrack(track)
		p.handleTrackPublished(track, false, false)

		// close channel and then try to Negotiate
		msg.Close()
	})
}

// a second Close returns while the first runs the close callbacks; CloseDone waits for them
func TestCloseDone(t *testing.T) {
	p := newParticipantForTest("test")
	inCallback, release := make(chan struct{}), make(chan struct{})
	p.AddOnClose("test", func(types.LocalParticipant) {
		close(inCallback)
		<-release
	})
	go func() { _ = p.Close(false, types.ParticipantCloseReasonClientRequestLeave, false) }()
	<-inCallback

	require.NoError(t, p.Close(false, types.ParticipantCloseReasonRoomClosed, false))
	select {
	case <-p.CloseDone():
		t.Fatal("close done before its callbacks finished")
	default:
	}

	close(release)
	select {
	case <-p.CloseDone():
	case <-time.After(time.Second):
		t.Fatal("close not done after its callbacks finished")
	}
}

func TestCheckMetadataLimitsLKAttributes(t *testing.T) {
	p := newParticipantForTest("test")
	p.params.LimitConfig = config.LimitConfig{MaxAttributesSize: 5, MaxLKAttributesSize: 10}

	require.NoError(t, p.checkMetadataLimits("", "", map[string]string{"k": "vvvv", "lk.k": "vvvvvv"}))

	err := p.checkMetadataLimits("", "", map[string]string{"lk.k": "vvvvvvv"})
	require.Equal(t, errLKAttributesExceedsLimits, err)
	require.ErrorIs(t, err, rtcsignalling.ErrAttributesExceedsLimits)
}

func TestUpdateMetadataChecksMergedAttributes(t *testing.T) {
	p := newParticipantForTest("test")
	p.params.LimitConfig = config.LimitConfig{MaxAttributesSize: 5, MaxLKAttributesSize: 10}

	// each update fits the lk. limit alone, but the stored total would not
	require.NoError(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"lk.a": "vvvv"}}, true))
	err := p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"lk.b": "vvvv"}}, true)
	require.ErrorIs(t, err, rtcsignalling.ErrAttributesExceedsLimits)
	require.Equal(t, map[string]string{"lk.a": "vvvv"}, p.ClaimGrants().Attributes)

	// replacing a key counts its new value only, and an empty value deletes the key
	require.NoError(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"lk.a": "vvvvvv"}}, true))
	require.NoError(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"lk.a": "", "lk.b": "vvvvvv"}}, true))
	require.Equal(t, map[string]string{"lk.b": "vvvvvv"}, p.ClaimGrants().Attributes)

	// customer attributes accumulate against their own limit the same way
	require.NoError(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"a": "vv"}}, true))
	err = p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"b": "vv"}}, true)
	require.Equal(t, rtcsignalling.ErrAttributesExceedsLimits, err)
}

func TestCorrectJoinedAt(t *testing.T) {
	p := newParticipantForTest("test")
	info := p.ToProto()
	require.NotZero(t, info.JoinedAt)
	require.True(t, time.Now().Unix()-info.JoinedAt <= 1)
}

func TestMuteSetting(t *testing.T) {
	t.Run("can set mute when track is pending", func(t *testing.T) {
		p := newParticipantForTest("test")
		ti := &livekit.TrackInfo{Sid: "testTrack"}
		p.pendingTracks["cid"] = &pendingTrackInfo{trackInfos: []*livekit.TrackInfo{ti}}

		p.SetTrackMuted(&livekit.MuteTrackRequest{
			Sid:   ti.Sid,
			Muted: true,
		}, false)
		require.True(t, p.pendingTracks["cid"].trackInfos[0].Muted)
	})

	t.Run("can publish a muted track", func(t *testing.T) {
		p := newParticipantForTest("test")
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:   "cid",
			Type:  livekit.TrackType_AUDIO,
			Muted: true,
		})

		_, ti, _, _, _ := p.getPendingTrack("cid", livekit.TrackType_AUDIO, false)
		require.NotNil(t, ti)
		require.True(t, ti.Muted)
	})
}

func TestSubscriberAsPrimary(t *testing.T) {
	t.Run("protocol 4 uses subs as primary", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			permissions: &livekit.ParticipantPermission{
				CanSubscribe: true,
				CanPublish:   true,
			},
		})
		require.True(t, p.SubscriberAsPrimary())
	})

	t.Run("protocol 2 uses pub as primary", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			protocolVersion: 2,
			permissions: &livekit.ParticipantPermission{
				CanSubscribe: true,
				CanPublish:   true,
			},
		})
		require.False(t, p.SubscriberAsPrimary())
	})

	t.Run("publisher only uses pub as primary", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			permissions: &livekit.ParticipantPermission{
				CanSubscribe: false,
				CanPublish:   true,
			},
		})
		require.False(t, p.SubscriberAsPrimary())

		// ensure that it doesn't change after perms
		p.SetPermission(&livekit.ParticipantPermission{
			CanSubscribe: true,
			CanPublish:   true,
		})
		require.False(t, p.SubscriberAsPrimary())
	})
}

func TestDisableCodecs(t *testing.T) {
	participant := newParticipantForTestWithOpts("123", &participantOpts{
		publisher: false,
		clientConf: &livekit.ClientConfiguration{
			DisabledCodecs: &livekit.DisabledCodecs{
				Codecs: []*livekit.Codec{
					{Mime: "video/h264"},
				},
			},
		},
	})

	participant.SetMigrateState(types.MigrateStateComplete)

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	transceiver, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
	require.NoError(t, err)
	sdp, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	pc.SetLocalDescription(sdp)
	codecs := transceiver.Receiver().GetParameters().Codecs
	var found264 bool
	for _, c := range codecs {
		if mime.IsMimeTypeStringH264(c.MimeType) {
			found264 = true
		}
	}
	require.True(t, found264)
	offerId := uint32(42)

	// negotiated codec should not contain h264
	sink := &routingfakes.FakeMessageSink{}
	participant.SwapResponseSink(sink, types.SignallingCloseReasonUnknown)
	var answer webrtc.SessionDescription
	var answerId uint32
	var answerReceived atomic.Bool
	var answerIdReceived atomic.Uint32
	sink.WriteMessageCalls(func(msg proto.Message) error {
		if res, ok := msg.(*livekit.SignalResponse); ok {
			if res.GetAnswer() != nil {
				answer, answerId, _ = signalling.FromProtoSessionDescription(res.GetAnswer())
				answerReceived.Store(true)
				answerIdReceived.Store(answerId)
			}
		}
		return nil
	})
	participant.HandleOffer(&livekit.SessionDescription{
		Type: webrtc.SDPTypeOffer.String(),
		Sdp:  sdp.SDP,
		Id:   offerId,
	})

	testutils.WithTimeout(t, func() string {
		if answerReceived.Load() && answerIdReceived.Load() == offerId {
			return ""
		} else {
			return "answer not received OR answer id mismatch"
		}
	})
	require.NoError(t, pc.SetRemoteDescription(answer), answer.SDP, sdp.SDP)

	codecs = transceiver.Receiver().GetParameters().Codecs
	found264 = false
	for _, c := range codecs {
		if mime.IsMimeTypeStringH264(c.MimeType) {
			found264 = true
		}
	}
	require.False(t, found264)
}

func TestDisablePublishCodec(t *testing.T) {
	participant := newParticipantForTestWithOpts("123", &participantOpts{
		publisher: true,
		clientConf: &livekit.ClientConfiguration{
			DisabledCodecs: &livekit.DisabledCodecs{
				Publish: []*livekit.Codec{
					{Mime: "video/h264"},
				},
			},
		},
	})

	for _, codec := range participant.enabledPublishCodecs {
		require.False(t, mime.IsMimeTypeStringH264(codec.Mime))
	}

	sink := &routingfakes.FakeMessageSink{}
	participant.SwapResponseSink(sink, types.SignallingCloseReasonUnknown)
	var publishReceived atomic.Bool
	sink.WriteMessageCalls(func(msg proto.Message) error {
		if res, ok := msg.(*livekit.SignalResponse); ok {
			if published := res.GetTrackPublished(); published != nil {
				publishReceived.Store(true)
				require.NotEmpty(t, published.Track.Codecs)
				require.True(t, mime.IsMimeTypeStringVP8(published.Track.Codecs[0].MimeType))
			}
		}
		return nil
	})

	// simulcast codec response should pick an alternative
	participant.AddTrack(&livekit.AddTrackRequest{
		Cid:  "cid1",
		Type: livekit.TrackType_VIDEO,
		SimulcastCodecs: []*livekit.SimulcastCodec{{
			Codec: "h264",
			Cid:   "cid1",
		}},
	})

	require.Eventually(t, func() bool { return publishReceived.Load() }, 5*time.Second, 10*time.Millisecond)

	// publishing a supported codec should not change
	publishReceived.Store(false)
	sink.WriteMessageCalls(func(msg proto.Message) error {
		if res, ok := msg.(*livekit.SignalResponse); ok {
			if published := res.GetTrackPublished(); published != nil {
				publishReceived.Store(true)
				require.NotEmpty(t, published.Track.Codecs)
				require.True(t, mime.IsMimeTypeStringVP8(published.Track.Codecs[0].MimeType))
			}
		}
		return nil
	})
	participant.AddTrack(&livekit.AddTrackRequest{
		Cid:  "cid2",
		Type: livekit.TrackType_VIDEO,
		SimulcastCodecs: []*livekit.SimulcastCodec{{
			Codec: "vp8",
			Cid:   "cid2",
		}},
	})
	require.Eventually(t, func() bool { return publishReceived.Load() }, 5*time.Second, 10*time.Millisecond)
}

func TestAddTrackIgnoresServerOwnedLayerFields(t *testing.T) {
	participant := newParticipantForTestWithOpts("123", &participantOpts{publisher: true})
	participant.SwapResponseSink(&routingfakes.FakeMessageSink{}, types.SignallingCloseReasonUnknown)

	// client sets every server-owned layer field, on the primary and the backup codec
	forged := func() []*livekit.VideoLayer {
		return []*livekit.VideoLayer{{
			Quality:      livekit.VideoQuality_HIGH,
			Width:        1280,
			Height:       720,
			SpatialLayer: -2,
			Rid:          "x",
			Ssrc:         1234,
			RepairSsrc:   5678,
		}}
	}
	ti := participant.addPendingTrack(&livekit.AddTrackRequest{
		Cid:    "cid",
		Type:   livekit.TrackType_VIDEO,
		Layers: forged(),
		SimulcastCodecs: []*livekit.SimulcastCodec{
			{Cid: "cid", Codec: "vp8"},
			{Cid: "cid-backup", Codec: "h264", Layers: forged()},
		},
	})
	require.NotNil(t, ti)
	require.NotEmpty(t, ti.Codecs)

	requireCleared := func(layer *livekit.VideoLayer) {
		require.Equal(t, livekit.VideoQuality_HIGH, layer.Quality)
		require.Equal(t, uint32(1280), layer.Width)
		require.Zero(t, layer.SpatialLayer)
		require.Empty(t, layer.Rid)
		require.Zero(t, layer.Ssrc)
		require.Zero(t, layer.RepairSsrc)
	}
	for _, layer := range ti.Layers {
		requireCleared(layer)
	}
	for _, codec := range ti.Codecs {
		require.NotEmpty(t, codec.Layers)
		for _, layer := range codec.Layers {
			requireCleared(layer)
		}
	}
}

func TestAddTrackVideoLayerMode(t *testing.T) {
	participant := newParticipantForTestWithOpts("123", &participantOpts{publisher: true})
	participant.SwapResponseSink(&routingfakes.FakeMessageSink{}, types.SignallingCloseReasonUnknown)

	ti := participant.addPendingTrack(&livekit.AddTrackRequest{
		Cid:  "cid",
		Type: livekit.TrackType_VIDEO,
		SimulcastCodecs: []*livekit.SimulcastCodec{
			// client set mode differs from server determined mode, client mode is kept
			{Cid: "cid", Codec: "vp8", VideoLayerMode: livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM},
			// client did not set mode, server determined mode is used
			{Cid: "cid-backup", Codec: "h264"},
		},
	})
	require.NotNil(t, ti)
	require.Len(t, ti.Codecs, 2)
	require.True(t, mime.IsMimeTypeStringVP8(ti.Codecs[0].MimeType))
	require.Equal(t, livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM, ti.Codecs[0].VideoLayerMode)
	require.True(t, mime.IsMimeTypeStringH264(ti.Codecs[1].MimeType))
	require.Equal(t, livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM, ti.Codecs[1].VideoLayerMode)
}

func TestAddTrackRejectsInvalidQuality(t *testing.T) {
	assertRejected := func(t *testing.T, req *livekit.AddTrackRequest) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		p.AddTrack(req)

		require.Equal(t, 1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
		require.IsType(t, &livekit.SignalResponse_RequestResponse{}, res.Message)
		require.Equal(t, livekit.RequestResponse_INVALID_REQUEST, res.Message.(*livekit.SignalResponse_RequestResponse).RequestResponse.Reason)
		require.Empty(t, p.pendingTracks)
	}

	// a client can forge an out-of-range quality
	t.Run("negative quality on request layers", func(t *testing.T) {
		assertRejected(t, &livekit.AddTrackRequest{
			Cid:    "cid",
			Type:   livekit.TrackType_VIDEO,
			Layers: []*livekit.VideoLayer{{Quality: livekit.VideoQuality(-1)}},
		})
	})

	t.Run("negative quality on simulcast codec layers", func(t *testing.T) {
		assertRejected(t, &livekit.AddTrackRequest{
			Cid:  "cid",
			Type: livekit.TrackType_VIDEO,
			SimulcastCodecs: []*livekit.SimulcastCodec{
				{Cid: "cid", Codec: "vp8", Layers: []*livekit.VideoLayer{{Quality: livekit.VideoQuality(-1)}}},
			},
		})
	})

	// a client can forge a video layer mode outside the enum range
	t.Run("out-of-range video layer mode", func(t *testing.T) {
		assertRejected(t, &livekit.AddTrackRequest{
			Cid:  "cid",
			Type: livekit.TrackType_VIDEO,
			SimulcastCodecs: []*livekit.SimulcastCodec{
				{Cid: "cid", Codec: "vp8", VideoLayerMode: livekit.VideoLayer_Mode(99)},
			},
		})
	})

	// a repeated quality maps a fourth layer to OFF in GetQualityForDimension
	repeatedQualityLayers := []*livekit.VideoLayer{
		{Quality: livekit.VideoQuality_LOW, Width: 320, Height: 180},
		{Quality: livekit.VideoQuality_LOW, Width: 640, Height: 360},
		{Quality: livekit.VideoQuality_MEDIUM, Width: 1280, Height: 720},
		{Quality: livekit.VideoQuality_HIGH, Width: 1920, Height: 1080},
	}
	t.Run("repeated quality on request layers", func(t *testing.T) {
		assertRejected(t, &livekit.AddTrackRequest{
			Cid:    "cid",
			Type:   livekit.TrackType_VIDEO,
			Layers: repeatedQualityLayers,
		})
	})

	t.Run("repeated quality on simulcast codec layers", func(t *testing.T) {
		assertRejected(t, &livekit.AddTrackRequest{
			Cid:  "cid",
			Type: livekit.TrackType_VIDEO,
			SimulcastCodecs: []*livekit.SimulcastCodec{
				{Cid: "cid", Codec: "vp8", Layers: repeatedQualityLayers},
			},
		})
	})

	// qualities are unique per layer list, the same qualities on the request and a codec are expected
	t.Run("same qualities on request and simulcast codec layers", func(t *testing.T) {
		p := newParticipantForTest("test")
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)
		layers := []*livekit.VideoLayer{
			{Quality: livekit.VideoQuality_LOW, Width: 320, Height: 180},
			{Quality: livekit.VideoQuality_MEDIUM, Width: 640, Height: 360},
			{Quality: livekit.VideoQuality_HIGH, Width: 1280, Height: 720},
		}
		p.AddTrack(&livekit.AddTrackRequest{
			Cid:    "cid",
			Type:   livekit.TrackType_VIDEO,
			Layers: layers,
			SimulcastCodecs: []*livekit.SimulcastCodec{
				{Cid: "cid", Codec: "vp8", Layers: layers},
			},
		})

		for i := range sink.WriteMessageCallCount() {
			res := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse)
			require.IsType(t, &livekit.SignalResponse_TrackPublished{}, res.Message)
		}
		require.Len(t, p.pendingTracks, 1)
	})
}

func TestPreferMediaCodecForPublisher(t *testing.T) {
	testCases := []struct {
		name                       string
		mediaKind                  string
		trackBaseCid               string
		preferredCodec             string
		addTrack                   *livekit.AddTrackRequest
		mimeTypeStringChecker      func(string) bool
		mimeTypeCodecStringChecker func(string) bool
		transceiverMimeType        mime.MimeType
	}{
		{
			name:           "video",
			mediaKind:      "video",
			trackBaseCid:   "preferH264Video",
			preferredCodec: "h264",
			addTrack: &livekit.AddTrackRequest{
				Type:   livekit.TrackType_VIDEO,
				Name:   "video",
				Width:  1280,
				Height: 720,
				Source: livekit.TrackSource_CAMERA,
			},
			mimeTypeStringChecker:      mime.IsMimeTypeStringH264,
			mimeTypeCodecStringChecker: mime.IsMimeTypeCodecStringH264,
			transceiverMimeType:        mime.MimeTypeVP8,
		},
		{
			name:           "audio",
			mediaKind:      "audio",
			trackBaseCid:   "preferPCMAAudio",
			preferredCodec: "pcma",
			addTrack: &livekit.AddTrackRequest{
				Type:   livekit.TrackType_AUDIO,
				Name:   "audio",
				Source: livekit.TrackSource_MICROPHONE,
			},
			mimeTypeStringChecker:      mime.IsMimeTypeStringPCMA,
			mimeTypeCodecStringChecker: mime.IsMimeTypeCodecStringPCMA,
			transceiverMimeType:        mime.MimeTypeOpus,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			participant := newParticipantForTestWithOpts("123", &participantOpts{
				publisher: true,
			})
			participant.SetMigrateState(types.MigrateStateComplete)

			pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
			require.NoError(t, err)
			defer pc.Close()

			for i := 0; i < 2; i++ {
				// publish preferred track without client using setCodecPreferences()
				trackCid := fmt.Sprintf("%s-%d", tc.trackBaseCid, i)
				req := proto.CloneOf(tc.addTrack)
				req.SimulcastCodecs = []*livekit.SimulcastCodec{
					{
						Codec: tc.preferredCodec,
						Cid:   trackCid,
					},
				}
				participant.AddTrack(req)

				track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: tc.transceiverMimeType.String()}, trackCid, trackCid)
				require.NoError(t, err)
				transceiver, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
				require.NoError(t, err)
				codecs := transceiver.Receiver().GetParameters().Codecs

				if i > 0 {
					// the negotiated codecs order could be updated by first negotiation,
					// reorder to make tested preferred codec not preferred
					for tc.mimeTypeStringChecker(codecs[0].MimeType) {
						codecs = append(codecs[1:], codecs[0])
					}
				}
				// preferred codec should not be preferred in `offer`
				require.False(t, tc.mimeTypeStringChecker(codecs[0].MimeType), "codecs", codecs)

				sdp, err := pc.CreateOffer(nil)
				require.NoError(t, err)
				require.NoError(t, pc.SetLocalDescription(sdp))
				offerId := uint32(23)

				sink := &routingfakes.FakeMessageSink{}
				participant.SwapResponseSink(sink, types.SignallingCloseReasonUnknown)
				var answer webrtc.SessionDescription
				var answerId uint32
				var answerReceived atomic.Bool
				var answerIdReceived atomic.Uint32
				sink.WriteMessageCalls(func(msg proto.Message) error {
					if res, ok := msg.(*livekit.SignalResponse); ok {
						if res.GetAnswer() != nil {
							answer, answerId, _ = signalling.FromProtoSessionDescription(res.GetAnswer())
							pc.SetRemoteDescription(answer)
							answerReceived.Store(true)
							answerIdReceived.Store(answerId)
						}
					}
					return nil
				})
				participant.HandleOffer(&livekit.SessionDescription{
					Type: webrtc.SDPTypeOffer.String(),
					Sdp:  sdp.SDP,
					Id:   offerId,
				})

				require.Eventually(t, func() bool { return answerReceived.Load() && answerIdReceived.Load() == offerId }, 5*time.Second, 10*time.Millisecond)

				var havePreferred bool
				parsed, err := answer.Unmarshal()
				require.NoError(t, err)
				var mediaSectionIndex int
				for _, m := range parsed.MediaDescriptions {
					if m.MediaName.Media == tc.mediaKind {
						if mediaSectionIndex == i {
							codecs, err := lksdp.CodecsFromMediaDescription(m)
							require.NoError(t, err)
							if tc.mimeTypeCodecStringChecker(codecs[0].Name) {
								havePreferred = true
								break
							}
						}
						mediaSectionIndex++
					}
				}

				require.Truef(t, havePreferred, "%s should be preferred for %s section %d, answer sdp: \n%s", tc.preferredCodec, tc.mediaKind, i, answer.SDP)
			}
		})
	}
}

func TestOneShotSimulcastOfferAppliesRids(t *testing.T) {
	participant := newParticipantForTestWithOpts("whip", &participantOpts{
		publisher: true,
		oneShot:   true,
	})
	participant.SetMigrateState(types.MigrateStateComplete)

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()

	codec := webrtc.RTPCodecCapability{MimeType: mime.MimeTypeVP8.String()}
	medium, err := webrtc.NewTrackLocalStaticRTP(codec, "video", "stream", webrtc.WithRTPStreamID("h"))
	require.NoError(t, err)
	low, err := webrtc.NewTrackLocalStaticRTP(codec, "video", "stream", webrtc.WithRTPStreamID("q"))
	require.NoError(t, err)
	sender, err := pc.AddTrack(medium)
	require.NoError(t, err)
	require.NoError(t, sender.AddEncoding(low))

	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, pc.SetLocalDescription(offer))
	require.Contains(t, offer.SDP, "a=simulcast:send h;q")

	require.NoError(t, participant.HandleOffer(&livekit.SessionDescription{
		Type: webrtc.SDPTypeOffer.String(),
		Sdp:  offer.SDP,
	}))

	participant.pendingTracksLock.RLock()
	pti := participant.pendingTracks["video"]
	participant.pendingTracksLock.RUnlock()
	require.NotNil(t, pti)

	layers := pti.trackInfos[0].Codecs[0].Layers
	require.Len(t, layers, 2)
	require.Equal(t, livekit.VideoQuality_LOW, layers[0].Quality)
	require.Equal(t, "q", layers[0].Rid)
	require.EqualValues(t, 0, layers[0].SpatialLayer)
	require.Equal(t, livekit.VideoQuality_MEDIUM, layers[1].Quality)
	require.Equal(t, "h", layers[1].Rid)
	require.EqualValues(t, 1, layers[1].SpatialLayer)
}

func TestOneShotSingleLayerOfferUnchanged(t *testing.T) {
	participant := newParticipantForTestWithOpts("whip", &participantOpts{
		publisher: true,
		oneShot:   true,
	})
	participant.SetMigrateState(types.MigrateStateComplete)

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()

	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: mime.MimeTypeVP8.String()}, "video", "stream")
	require.NoError(t, err)
	_, err = pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	require.NoError(t, err)

	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, pc.SetLocalDescription(offer))
	require.NotContains(t, offer.SDP, "a=simulcast")
	require.NotContains(t, offer.SDP, "a=rid")

	require.NoError(t, participant.HandleOffer(&livekit.SessionDescription{
		Type: webrtc.SDPTypeOffer.String(),
		Sdp:  offer.SDP,
	}))

	participant.pendingTracksLock.RLock()
	pti := participant.pendingTracks["video"]
	participant.pendingTracksLock.RUnlock()
	require.NotNil(t, pti)

	layers := pti.trackInfos[0].Codecs[0].Layers
	require.Len(t, layers, 1)
	require.Equal(t, "", layers[0].Rid)
	require.EqualValues(t, 0, layers[0].SpatialLayer)
}

func TestPreferAudioCodecForRed(t *testing.T) {
	participant := newParticipantForTestWithOpts("123", &participantOpts{
		publisher: true,
	})
	participant.SetMigrateState(types.MigrateStateComplete)

	me := webrtc.MediaEngine{}
	opusCodecParameters := protoCodecs.OpusCodecParameters
	opusCodecParameters.RTPCodecCapability.RTCPFeedback = []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBNACK}}
	require.NoError(t, me.RegisterCodec(opusCodecParameters, webrtc.RTPCodecTypeAudio))
	redCodecParameters := protoCodecs.RedCodecParameters
	redCodecParameters.RTPCodecCapability.RTCPFeedback = []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBNACK}}
	require.NoError(t, me.RegisterCodec(redCodecParameters, webrtc.RTPCodecTypeAudio))

	// no host candidates: the test checks only SDP, and a stalled UDP write in an ICE check blocks every agent call
	se := webrtc.SettingEngine{}
	se.SetInterfaceFilter(func(string) bool { return false })
	api := webrtc.NewAPI(webrtc.WithMediaEngine(&me), webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()

	for idx, disableRed := range []bool{false, true, false, true} {
		t.Run(fmt.Sprintf("disableRed=%v", disableRed), func(t *testing.T) {
			trackCid := fmt.Sprintf("audiotrack%d", idx)
			req := &livekit.AddTrackRequest{
				Type: livekit.TrackType_AUDIO,
				Cid:  trackCid,
			}
			if idx < 2 {
				req.DisableRed = disableRed
			} else {
				codec := "red"
				if disableRed {
					codec = "opus"
				}
				req.SimulcastCodecs = []*livekit.SimulcastCodec{
					{
						Codec: codec,
						Cid:   trackCid,
					},
				}
			}
			participant.AddTrack(req)

			track, err := webrtc.NewTrackLocalStaticRTP(
				webrtc.RTPCodecCapability{MimeType: "audio/opus"},
				trackCid,
				trackCid,
			)
			require.NoError(t, err)

			transceiver, err := pc.AddTransceiverFromTrack(
				track,
				webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv},
			)
			require.NoError(t, err)
			codecs := transceiver.Sender().GetParameters().Codecs
			for i, c := range codecs {
				if c.MimeType == "audio/opus" {
					if i != 0 {
						codecs[0], codecs[i] = codecs[i], codecs[0]
					}
					break
				}
			}
			transceiver.SetCodecPreferences(codecs)
			sdp, err := pc.CreateOffer(nil)
			require.NoError(t, err)
			pc.SetLocalDescription(sdp)
			// opus should be preferred
			require.Equal(t, codecs[0].MimeType, "audio/opus", sdp)
			offerId := uint32(0xffffff)

			sink := &routingfakes.FakeMessageSink{}
			participant.SwapResponseSink(sink, types.SignallingCloseReasonUnknown)
			var answer webrtc.SessionDescription
			var answerId uint32
			var answerReceived atomic.Bool
			var answerIdReceived atomic.Uint32
			sink.WriteMessageCalls(func(msg proto.Message) error {
				if res, ok := msg.(*livekit.SignalResponse); ok {
					if res.GetAnswer() != nil {
						answer, answerId, _ = signalling.FromProtoSessionDescription(res.GetAnswer())
						pc.SetRemoteDescription(answer)
						answerReceived.Store(true)
						answerIdReceived.Store(answerId)
					}
				}
				return nil
			})
			participant.HandleOffer(&livekit.SessionDescription{
				Type: webrtc.SDPTypeOffer.String(),
				Sdp:  sdp.SDP,
				Id:   offerId,
			})
			require.Eventually(
				t,
				func() bool {
					return answerReceived.Load() && answerIdReceived.Load() == offerId
				},
				5*time.Second,
				10*time.Millisecond,
			)

			var redPreferred bool
			parsed, err := answer.Unmarshal()
			require.NoError(t, err)
			var audioSectionIndex int
			for _, m := range parsed.MediaDescriptions {
				if m.MediaName.Media == "audio" {
					if audioSectionIndex == idx {
						codecs, err := lksdp.CodecsFromMediaDescription(m)
						require.NoError(t, err)
						// nack is always enabled. if red is preferred, server will not generate nack request
						var nackEnabled bool
						for _, c := range codecs {
							if c.Name == "opus" {
								for _, fb := range c.RTCPFeedback {
									if strings.Contains(fb, "nack") {
										nackEnabled = true
										break
									}
								}
							}
						}
						require.True(t, nackEnabled, "nack should be enabled for opus")

						if mime.IsMimeTypeCodecStringRED(codecs[0].Name) {
							redPreferred = true
							break
						}
					}
					audioSectionIndex++
				}
			}
			require.Equalf(t, !disableRed, redPreferred, "offer : \n%s\nanswer sdp: \n%s", sdp, answer.SDP)
		})
	}
}

type participantOpts struct {
	permissions     *livekit.ParticipantPermission
	protocolVersion types.ProtocolVersion
	publisher       bool
	clientConf      *livekit.ClientConfiguration
	clientInfo      *livekit.ClientInfo
	migration       bool
	oneShot         bool
}

func newParticipantForTestWithOpts(identity livekit.ParticipantIdentity, opts *participantOpts) *ParticipantImpl {
	if opts == nil {
		opts = &participantOpts{}
	}
	if opts.protocolVersion == 0 {
		opts.protocolVersion = 6
	}
	conf, _ := config.NewConfig("", true, nil, nil)
	// disable mux, it doesn't play too well with unit test
	conf.RTC.TCPPort = 0
	rtcConf, err := NewWebRTCConfig(conf)
	if err != nil {
		panic(err)
	}
	ff := buffer.NewFactoryOfBufferFactory(500, 200)
	rtcConf.SetBufferFactory(ff.CreateBufferFactory())
	grants := &auth.ClaimGrants{
		Video: &auth.VideoGrant{},
	}
	if opts.permissions != nil {
		grants.Video.SetCanPublish(opts.permissions.CanPublish)
		grants.Video.SetCanPublishData(opts.permissions.CanPublishData)
		grants.Video.SetCanSubscribe(opts.permissions.CanSubscribe)
	}

	enabledCodecs := make([]*livekit.Codec, 0, len(conf.Room.EnabledCodecs))
	for _, c := range conf.Room.EnabledCodecs {
		enabledCodecs = append(enabledCodecs, &livekit.Codec{
			Mime:     c.Mime,
			FmtpLine: c.FmtpLine,
		})
	}
	sid := livekit.ParticipantID(guid.New(utils.ParticipantPrefix))
	p, _ := NewParticipant(ParticipantParams{
		SID:                      sid,
		Identity:                 identity,
		Config:                   rtcConf,
		Sink:                     &routingfakes.FakeMessageSink{},
		ProtocolVersion:          opts.protocolVersion,
		SessionStartTime:         time.Now(),
		PLIThrottleConfig:        conf.RTC.PLIThrottle,
		Grants:                   grants,
		PublishEnabledCodecs:     enabledCodecs,
		SubscribeEnabledCodecs:   enabledCodecs,
		ClientConf:               opts.clientConf,
		ClientInfo:               ClientInfo{ClientInfo: opts.clientInfo},
		Logger:                   LoggerWithParticipant(logger.GetLogger(), identity, sid, false),
		Reporter:                 roomobs.NewNoopParticipantSessionReporter(),
		TelemetryListener:        &typesfakes.FakeParticipantTelemetryListener{},
		VersionGenerator:         utils.NewDefaultTimedVersionGenerator(),
		ParticipantListener:      &typesfakes.FakeLocalParticipantListener{},
		ParticipantHelper:        &typesfakes.FakeLocalParticipantHelper{},
		Migration:                opts.migration,
		UseOneShotSignallingMode: opts.oneShot,
	})
	p.isPublisher.Store(opts.publisher)
	p.updateState(livekit.ParticipantInfo_ACTIVE)

	return p
}

func newParticipantForTest(identity livekit.ParticipantIdentity) *ParticipantImpl {
	return newParticipantForTestWithOpts(identity, nil)
}

func TestReliableDataBufferedWhileJoining(t *testing.T) {
	// reliable data arriving before the reliable data channel is writable should be held and
	// replayed, not dropped, whether or not the room's data message cache still has it
	t.Run("buffers and replays unsequenced", func(t *testing.T) {
		p := newParticipantForTest("test")
		require.False(t, p.reliableDataInfo.canWriteReliable)

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("one"), "", 0))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("two"), "", 0))

		require.Equal(t, []joiningReliableMessage{{data: []byte("one")}, {data: []byte("two")}}, p.reliableDataInfo.joiningMessages)
		require.Equal(t, 6, p.reliableDataInfo.joiningUnsequencedBytes)
		require.Zero(t, p.reliableDataInfo.joiningBytes)

		p.replayJoiningReliableMessages()

		require.True(t, p.reliableDataInfo.canWriteReliable)
		require.Empty(t, p.reliableDataInfo.joiningMessages)
		require.Zero(t, p.reliableDataInfo.joiningUnsequencedBytes)
	})

	t.Run("buffers sequenced in arrival order", func(t *testing.T) {
		p := newParticipantForTest("test")

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("b7"), "PA_b", 7))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a2"), "PA_a", 2))

		require.Equal(t, []joiningReliableMessage{
			{data: []byte("a1"), sender: "PA_a", seq: 1},
			{data: []byte("u")},
			{data: []byte("b7"), sender: "PA_b", seq: 7},
			{data: []byte("a2"), sender: "PA_a", seq: 2},
		}, p.reliableDataInfo.joiningMessages)

		// the room's cache has aged these out
		p.replayJoiningReliableMessages()

		require.Empty(t, p.reliableDataInfo.joiningMessages)
		require.Equal(t, map[livekit.ParticipantID]uint32{"PA_a": 2, "PA_b": 7}, p.reliableDataInfo.joiningMessageLastWrittenSeqs)
		// already written by the replay, so not written again
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a2"), "PA_a", 2))
	})

	t.Run("cache fills in only ahead of the first held message", func(t *testing.T) {
		p := newParticipantForTest("test")
		helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 3, Data: []byte("a3")},
			{SenderID: "PA_a", Seq: 4, Data: []byte("a4")},
			{SenderID: "PA_a", Seq: 5, Data: []byte("a5")},
		})
		// a migration's backlog starts at 3
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = 3

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a5"), "PA_a", 5))
		p.replayJoiningReliableMessages()

		require.Equal(t, 1, helper.GetCachedReliableDataMessageCallCount())
		require.Equal(t, map[livekit.ParticipantID]uint32{"PA_a": 3}, helper.GetCachedReliableDataMessageArgsForCall(0))
		require.Equal(t, uint32(5), p.reliableDataInfo.joiningMessageLastWrittenSeqs["PA_a"])
	})

	t.Run("does not buffer once writable", func(t *testing.T) {
		p := newParticipantForTest("test")
		p.replayJoiningReliableMessages()

		// no data channel in test, so the write through fails rather than getting buffered
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("one"), "", 0))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("two"), "PA_a", 1))
		require.Empty(t, p.reliableDataInfo.joiningMessages)
	})

	t.Run("bounded buffers", func(t *testing.T) {
		p := newParticipantForTest("test")
		budget := newJoiningDataBudget(cMaxJoiningReliableNodeBytes)
		p.reliableDataInfo.joiningBudget = budget
		p.reliableDataInfo.joiningUnsequencedBudget = newJoiningDataBudget(cMaxJoiningReliableNodeBytes)

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes), "PA_b", 1))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("overflow"), "PA_a", 1))
		// unsequenced data has its own allowance, apart from the sequenced overflow
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningUnsequencedReliableBytes), "", 0))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("overflow"), "", 0))

		require.Len(t, p.reliableDataInfo.joiningMessages, 2)
		// lost, nothing else has it
		require.Equal(t, 1, budget.droppedCount(joiningDropReasonParticipantLimit))
		// what the bound dropped can still come from the cache
		require.Equal(t, uint32(1), p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"])
		require.Equal(t, joiningRefusedSeqs{joiningSeqRange{first: 1, last: 1, count: 1}, []uint32{1}}, *p.reliableDataInfo.joiningRefusedSeqs["PA_a"])
	})

	t.Run("lossy is not buffered", func(t *testing.T) {
		p := newParticipantForTest("test")

		require.Error(t, p.SendDataMessage(livekit.DataPacket_LOSSY, []byte("one"), "", 0))
		require.Empty(t, p.reliableDataInfo.joiningMessages)
	})

	t.Run("replay writes each message once in order", func(t *testing.T) {
		p := newParticipantForTest("test")
		helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		// a3 and a4 are a migration's backlog, a6 reached the cache while the replay ran
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 3, Data: []byte("a3")},
			{SenderID: "PA_a", Seq: 4, Data: []byte("a4")},
			{SenderID: "PA_b", Seq: 1, Data: []byte("b1")},
			{SenderID: "PA_a", Seq: 5, Data: []byte("a5")},
			{SenderID: "PA_b", Seq: 2, Data: []byte("b2")},
			{SenderID: "PA_a", Seq: 6, Data: []byte("a6")},
		})
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = 3

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("b1"), "PA_b", 1))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a5"), "PA_a", 5))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("b2"), "PA_b", 2))

		require.Equal(t, []string{"a3", "a4", "b1", "u", "a5", "b2", "a6"}, joiningReplayForTest(p))
		require.Equal(t, map[livekit.ParticipantID]uint32{"PA_a": 6, "PA_b": 2}, p.reliableDataInfo.joiningMessageLastWrittenSeqs)
	})

	t.Run("migration state after messages were held", func(t *testing.T) {
		p := newParticipantForTest("test")
		helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 3, Data: []byte("a3")},
		})

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a2"), "PA_a", 2))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))
		// as SetMigrateInfo sets it for a client that has received up to 2
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = 3

		require.Equal(t, []string{"a3", "u"}, joiningReplayForTest(p))
	})

	t.Run("overflow refuses everything after it and the cache fills it in", func(t *testing.T) {
		p := newParticipantForTest("test")
		helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		filler := make([]byte, cMaxJoiningReliableBytes-50)
		large := make([]byte, 100)
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 1, Data: []byte("a1")},
			{SenderID: "PA_b", Seq: 1, Data: filler},
			{SenderID: "PA_a", Seq: 2, Data: large},
			{SenderID: "PA_a", Seq: 3, Data: []byte("a3")},
		})

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, filler, "PA_b", 1))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, large, "PA_a", 2))
		// would fit, but is refused so that the cache can fill in a2 and a3 in order
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a3"), "PA_a", 3))
		// unsequenced data has its own allowance, the overflow doesn't refuse it
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))

		replayed := joiningReplayForTest(p)
		require.Equal(t, []string{"a1", fmt.Sprintf("%d bytes", len(filler)), "u", "100 bytes", "a3"}, replayed)
	})
}

func TestReliableDataHeldAgainstNodeBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sender livekit.ParticipantID
		seq    uint32
	}{
		{"sequenced broadcast", "PA_s", 1},
		{"unsequenced broadcast", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dp := &livekit.DataPacket{
				ParticipantSid: string(tc.sender),
				Sequence:       tc.seq,
				Value:          &livekit.DataPacket_User{User: &livekit.UserPacket{Payload: []byte("sample")}},
			}
			marshalled, err := proto.Marshal(dp)
			require.NoError(t, err)

			// Room for one shared payload and exactly two recipients.
			budget := newJoiningDataBudget(len(marshalled) + 2*joiningReliableMessageBytes)
			newJoiner := func(identity livekit.ParticipantIdentity) *ParticipantImpl {
				p := newParticipantForTest(identity)
				t.Cleanup(func() { p.Close(false, types.ParticipantCloseReasonNone, false) })
				if tc.sender == "" {
					p.reliableDataInfo.joiningUnsequencedBudget = budget
				} else {
					p.reliableDataInfo.joiningBudget = budget
				}
				return p
			}
			joiners := []types.LocalParticipant{newJoiner("one"), newJoiner("two"), newJoiner("three")}
			room := &typesfakes.FakeRoom{}
			room.GetLocalParticipantsReturns(joiners)
			BroadcastDataPacketForRoom(room, nil, livekit.DataPacket_RELIABLE, dp, logger.GetLogger())

			var held []*ParticipantImpl
			for _, op := range joiners {
				p := op.(*ParticipantImpl)
				if len(p.reliableDataInfo.joiningMessages) != 0 {
					require.Len(t, p.reliableDataInfo.joiningMessages, 1)
					held = append(held, p)
				}
			}
			require.Len(t, held, 2)
			data := held[0].reliableDataInfo.joiningMessages[0].data
			require.Equal(t, marshalled, data)
			require.Same(t, &data[0], &held[1].reliableDataInfo.joiningMessages[0].data[0])
			require.Equal(t, budget.maxBytes, budget.heldBytes())
			require.Equal(t, 2, budget.refs[joiningKey(data)])

			waitForJoiningReplay(t, startJoiningReplay(held[0], func(string) error { return nil }))
			require.Equal(t, len(data)+joiningReliableMessageBytes, budget.heldBytes())
			require.Equal(t, 1, budget.refs[joiningKey(data)])

			// Reuse the freed entry while the other recipient still holds the payload.
			next := newJoiner("next")
			require.NoError(t, next.SendDataMessage(livekit.DataPacket_RELIABLE, data, tc.sender, tc.seq))
			require.Equal(t, budget.maxBytes, budget.heldBytes())
			require.NoError(t, held[1].Close(false, types.ParticipantCloseReasonJoinTimeout, false))
			require.Equal(t, len(data)+joiningReliableMessageBytes, budget.heldBytes())
			require.NoError(t, next.Close(false, types.ParticipantCloseReasonJoinTimeout, false))
			require.Zero(t, budget.heldBytes())
			require.Empty(t, budget.refs)
		})
	}

	t.Run("past the budget the cache alone fills in", func(t *testing.T) {
		budget := newJoiningDataBudget(100 + 2*joiningReliableMessageBytes)
		p1 := newParticipantForTest("joiner1")
		p1.reliableDataInfo.joiningBudget = budget
		p2 := newParticipantForTest("joiner2")
		p2.reliableDataInfo.joiningBudget = budget
		helper := p2.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_b", Seq: 1, Data: []byte("b1")},
			{SenderID: "PA_b", Seq: 2, Data: []byte("b2")},
		})

		require.NoError(t, p1.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, 60), "PA_a", 1))
		require.Error(t, p2.SendDataMessage(livekit.DataPacket_RELIABLE, []byte(strings.Repeat("b", 60)), "PA_b", 1))
		// would fit, refused to keep the stream in order
		require.Error(t, p2.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("b2"), "PA_b", 2))
		require.Empty(t, p2.reliableDataInfo.joiningMessages)
		require.Equal(t, 60+joiningReliableMessageBytes, budget.heldBytes())

		// unsequenced data has a node budget of its own
		require.NoError(t, p2.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))

		require.Equal(t, []string{"u", "b1", "b2"}, joiningReplayForTest(p2))

		p1.replayJoiningReliableMessages()
		require.Zero(t, budget.heldBytes())
	})

	t.Run("unsequenced data has a node budget of its own", func(t *testing.T) {
		budget := newJoiningDataBudget(cMaxJoiningReliableNodeBytes)
		unsequencedBudget := newJoiningDataBudget(100 + 2*joiningReliableMessageBytes)
		p1 := newParticipantForTest("joiner1")
		p1.reliableDataInfo.joiningUnsequencedBudget = unsequencedBudget
		p2 := newParticipantForTest("joiner2")
		p2.reliableDataInfo.joiningBudget = budget
		p2.reliableDataInfo.joiningUnsequencedBudget = unsequencedBudget

		require.NoError(t, p1.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, 60), "", 0))
		require.Error(t, p2.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, 60), "", 0))
		require.Equal(t, 1, budget.droppedCount(joiningDropReasonNodeLimit))
		// each server send stands alone, a refusal doesn't hold back the next
		require.NoError(t, p2.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))
		require.Equal(t, 61+2*joiningReliableMessageBytes, unsequencedBudget.heldBytes())

		p1.replayJoiningReliableMessages()
		p2.replayJoiningReliableMessages()
		require.Zero(t, unsequencedBudget.heldBytes())
	})

	t.Run("close frees what is held and holds nothing more", func(t *testing.T) {
		budget := newJoiningDataBudget(2 + joiningReliableMessageBytes)
		p := newParticipantForTest("joiner")
		p.reliableDataInfo.joiningBudget = budget

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.Equal(t, budget.maxBytes, budget.heldBytes())

		require.NoError(t, p.Close(false, types.ParticipantCloseReasonJoinTimeout, false))
		require.Zero(t, budget.heldBytes())

		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a2"), "PA_a", 2))
		require.Zero(t, budget.heldBytes())
	})

	t.Run("unlabeled data is not buffered once writable", func(t *testing.T) {
		p := newParticipantForTest("test")
		defer p.Close(false, types.ParticipantCloseReasonNone, false)
		p.replayJoiningReliableMessages()

		// No data channel in this test: delivery is attempted and fails.
		require.Error(t, p.SendDataMessageUnlabeled([]byte("one"), false, "alice"))
		require.Empty(t, p.reliableDataInfo.joiningMessages)
	})
}

type denySequence uint32

func (s denySequence) CanReceiveDataPacket(_ *auth.ClaimGrants, dp *livekit.DataPacket) bool {
	return dp.Sequence != uint32(s)
}

type requireMetricsGrant struct{}

func (requireMetricsGrant) CanReceiveDataPacket(grants *auth.ClaimGrants, _ *livekit.DataPacket) bool {
	return grants.Video.GetCanSubscribeMetrics()
}

func TestReceiveFilterSeesPermissionUpdates(t *testing.T) {
	p := newParticipantForTest("receiver")
	p.params.ReceiveFilter = requireMetricsGrant{}
	granted := p.ClaimGrants().Video.ToPermission()
	granted.CanSubscribeMetrics = true
	revoked := p.ClaimGrants().Video.ToPermission()
	revoked.CanSubscribeMetrics = false

	require.True(t, p.SetPermission(granted))
	require.True(t, p.CanReceiveDataPacket(&livekit.DataPacket{}))
	require.True(t, p.SetPermission(revoked))
	require.False(t, p.CanReceiveDataPacket(&livekit.DataPacket{}))
}

func TestJoiningReplaySkipsPacketsTheReceiveFilterDenies(t *testing.T) {
	const sender = livekit.ParticipantID("PA_sender")
	var cached []*types.DataMessageCache
	for seq := uint32(1); seq <= 2; seq++ {
		data, err := proto.Marshal(&livekit.DataPacket{Sequence: seq})
		require.NoError(t, err)
		cached = append(cached, &types.DataMessageCache{SenderID: sender, Seq: seq, Data: data})
	}
	p := newParticipantForTest("joiner")
	p.params.ReceiveFilter = denySequence(2)
	p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper).GetCachedReliableDataMessageReturns(cached)

	p.replayJoiningReliableMessages()

	require.Equal(t, uint32(1), p.reliableDataInfo.joiningMessageLastWrittenSeqs[sender])
}

func TestReliableDataDroppedWhileJoiningIsCounted(t *testing.T) {
	newJoiner := func() (*ParticipantImpl, *joiningDataBudget, *typesfakes.FakeLocalParticipantHelper) {
		p := newParticipantForTest("joiner")
		budget := newJoiningDataBudget(cMaxJoiningReliableNodeBytes)
		p.reliableDataInfo.joiningBudget = budget
		return p, budget, p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
	}

	t.Run("refused and aged out of the cache", func(t *testing.T) {
		p, budget, helper := newJoiner()
		// a2 and a3 were refused, a2 has aged out since
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 3, Data: []byte("a3")},
		})

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes), "PA_a", 2))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a3"), "PA_a", 3))

		p.replayJoiningReliableMessages()
		require.Equal(t, 1, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	t.Run("migration backlog aged out of the cache", func(t *testing.T) {
		p, budget, helper := newJoiner()
		// asked for from 3, the cache starts at 5
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 5, Data: []byte("a5")},
		})
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = 3

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a6"), "PA_a", 6))

		require.Equal(t, []string{"a5", "a6"}, joiningReplayForTest(p))
		p.replayJoiningReliableMessages()
		require.Equal(t, 2, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	t.Run("refused below the migration state is not counted", func(t *testing.T) {
		p, budget, helper := newJoiner()
		// a2 and a3 aged out, a4 is still cached
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: 4, Data: []byte("a4")},
		})

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes), "PA_a", 2))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a3"), "PA_a", 3))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a4"), "PA_a", 4))
		// as SetMigrateInfo sets it for a client that has received up to 3
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = 4

		require.Equal(t, []string{"a4"}, joiningReplayForTest(p))
		p.replayJoiningReliableMessages()
		require.Zero(t, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	t.Run("refused with gaps below the migration state is not counted", func(t *testing.T) {
		p, budget, _ := newJoiner()
		// the cache has aged everything out

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes), "PA_a", 2))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a3"), "PA_a", 3))
		// a4 to a9 went to other participants
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a10"), "PA_a", 10))
		// as SetMigrateInfo sets it for a client that has received up to 3
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = 4

		p.replayJoiningReliableMessages()
		// a10 alone is lost
		require.Equal(t, 1, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	t.Run("refused past the kept sequence numbers", func(t *testing.T) {
		p, budget, helper := newJoiner()
		n := cMaxJoiningRefusedSeqs + 10
		// every other one went to other participants, the cache still has the last refused one
		last := uint32(2 + 2*(n-1))
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: last, Data: []byte("last")},
		})

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes), "PA_a", 1))
		for i := 0; i < n; i++ {
			require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a"), "PA_a", uint32(2+2*i)))
		}
		require.Len(t, p.reliableDataInfo.joiningRefusedSeqs["PA_a"].seqs, cMaxJoiningRefusedSeqs)

		p.replayJoiningReliableMessages()
		require.Equal(t, n-1, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	// refuses a1 to fill the bound, then kept refused seqs 2, 4, .. up to the participant's
	// cap, then 10 more contiguous past them
	refusePastKept := func(t *testing.T, p *ParticipantImpl) (lastKept uint32) {
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes+1), "PA_a", 1))
		seq := uint32(1)
		for i := 1; i < cMaxJoiningRefusedSeqs; i++ {
			seq += 2
			require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a"), "PA_a", seq))
		}
		lastKept = seq
		for i := 0; i < 10; i++ {
			seq++
			require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a"), "PA_a", seq))
		}
		require.Len(t, p.reliableDataInfo.joiningRefusedSeqs["PA_a"].seqs, cMaxJoiningRefusedSeqs)
		return lastKept
	}

	t.Run("migration state among the refused past the kept sequence numbers", func(t *testing.T) {
		p, budget, helper := newJoiner()
		lastKept := refusePastKept(t, p)
		// the client has received up to lastKept+4, the cache still has the last one
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: lastKept + 10, Data: []byte("last")},
		})
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_a"] = lastKept + 5

		p.replayJoiningReliableMessages()
		// lastKept+5 to lastKept+9, the span is exact for contiguous ones
		require.Equal(t, 5, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	t.Run("cache has a kept sequence number and some past them", func(t *testing.T) {
		p, budget, helper := newJoiner()
		lastKept := refusePastKept(t, p)
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_a", Seq: lastKept, Data: []byte("kept")},
			{SenderID: "PA_a", Seq: lastKept + 1, Data: []byte("past")},
		})

		p.replayJoiningReliableMessages()
		require.Equal(t, cMaxJoiningRefusedSeqs+10-2, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})

	t.Run("kept sequence numbers are bounded across senders", func(t *testing.T) {
		p, budget, helper := newJoiner()
		refusePastKept(t, p)
		// PA_b's refused ones come after the participant's cap, none are kept
		for seq := uint32(1); seq <= 20; seq++ {
			require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("b"), "PA_b", seq))
		}
		require.Empty(t, p.reliableDataInfo.joiningRefusedSeqs["PA_b"].seqs)
		helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
			{SenderID: "PA_b", Seq: 20, Data: []byte("b20")},
		})
		p.reliableDataInfo.joiningMessageFirstSeqs["PA_b"] = 11

		p.replayJoiningReliableMessages()
		// all of PA_a's, and PA_b's 11 to 19
		require.Equal(t, cMaxJoiningRefusedSeqs+10+9, budget.droppedCount(joiningDropReasonCacheAgedOut))
		require.Zero(t, p.reliableDataInfo.joiningRefusedKept)
	})

	t.Run("replay write fails", func(t *testing.T) {
		p, budget, _ := newJoiner()

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))

		// no data channel in test, so the writes fail
		p.replayJoiningReliableMessages()
		require.Equal(t, 2, budget.droppedCount(joiningDropReasonReplayWriteFailed))
	})

	t.Run("never connected", func(t *testing.T) {
		p, budget, _ := newJoiner()

		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a1"), "PA_a", 1))
		require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))
		require.Error(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningReliableBytes), "PA_a", 2))

		require.NoError(t, p.Close(false, types.ParticipantCloseReasonJoinTimeout, false))
		require.Equal(t, 3, budget.droppedCount(joiningDropReasonNeverConnected))
	})

	t.Run("logs are rate limited", func(t *testing.T) {
		budget := newJoiningDataBudget(cMaxJoiningReliableNodeBytes)

		shouldLog, suppressed := budget.recordDrop(joiningDropReasonCacheAgedOut, 1)
		require.True(t, shouldLog)
		require.Zero(t, suppressed)
		shouldLog, _ = budget.recordDrop(joiningDropReasonCacheAgedOut, 1)
		require.False(t, shouldLog)
		// each reason is limited on its own
		shouldLog, _ = budget.recordDrop(joiningDropReasonNeverConnected, 1)
		require.True(t, shouldLog)

		budget.lastLoggedAt[joiningDropReasonCacheAgedOut] = time.Now().Add(-joiningDropLogInterval)
		shouldLog, suppressed = budget.recordDrop(joiningDropReasonCacheAgedOut, 1)
		require.True(t, shouldLog)
		require.Equal(t, 1, suppressed)
		require.Equal(t, 3, budget.droppedCount(joiningDropReasonCacheAgedOut))
	})
}

// joiningReplayForTest returns what replayJoiningReliableMessages would write, in order, messages
// over 16 bytes by their size
func joiningReplayForTest(p *ParticipantImpl) []string {
	p.reliableDataInfo.joiningMessageLock.Lock()
	defer p.reliableDataInfo.joiningMessageLock.Unlock()

	var out []string
	msgs, _ := p.joiningReplayLocked()
	for _, data := range msgs {
		// large ones by size, to keep a failure readable
		if len(data) > 16 {
			out = append(out, fmt.Sprintf("%d bytes", len(data)))
		} else {
			out = append(out, string(data))
		}
	}
	return out
}

func TestMigratingInParticipantWaitsForReconnectResponse(t *testing.T) {
	// a migrating in participant resumes on a ReconnectResponse, the client takes it only
	// as the first message on the resumed signal connection, so everything else waits
	newMigratingParticipant := func() (*ParticipantImpl, *routingfakes.FakeMessageSink) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			migration:       true,
			protocolVersion: 17,
			clientInfo:      &livekit.ClientInfo{Sdk: livekit.ClientInfo_JS, Version: "2.15.2"},
		})
		return p, p.params.Sink.(*routingfakes.FakeMessageSink)
	}

	t.Run("not ready until the response is sent", func(t *testing.T) {
		p, sink := newMigratingParticipant()
		require.False(t, p.IsReady())

		require.NoError(t, p.HandleReconnectAndSendResponse(
			&livekit.ReconnectResponse{LastMessageSeq: 21},
			nil,
			0,
		))
		require.True(t, p.IsReady())

		require.Equal(t, 1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
		require.NotNil(t, res.GetReconnect())
		require.EqualValues(t, 21, res.GetReconnect().LastMessageSeq)
	})

	t.Run("the response goes out first", func(t *testing.T) {
		p, sink := newMigratingParticipant()

		// a room update while waiting is dropped, it is re-sent after the migration
		require.NoError(t, p.SendRoomUpdate(&livekit.Room{Name: "test"}))
		// participant updates while waiting are queued
		require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid:      "PA_other",
			Identity: "other",
			Version:  1,
		}}))
		require.Zero(t, sink.WriteMessageCallCount())

		require.NoError(t, p.HandleReconnectAndSendResponse(
			&livekit.ReconnectResponse{},
			nil,
			0,
		))

		require.Equal(t, 2, sink.WriteMessageCallCount())
		first := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
		require.NotNil(t, first.GetReconnect())
		second := sink.WriteMessageArgsForCall(1).(*livekit.SignalResponse)
		require.NotNil(t, second.GetUpdate())
		require.Len(t, second.GetUpdate().Participants, 1)
		require.EqualValues(t, "PA_other", second.GetUpdate().Participants[0].Sid)
	})

	t.Run("a client that cannot handle the response is ready right away", func(t *testing.T) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			migration:       true,
			protocolVersion: 17,
			clientInfo:      &livekit.ClientInfo{Sdk: livekit.ClientInfo_JS, Version: "1.6.2"},
		})
		sink := p.params.Sink.(*routingfakes.FakeMessageSink)

		require.NoError(t, p.HandleReconnectAndSendResponse(
			&livekit.ReconnectResponse{},
			nil,
			0,
		))
		require.True(t, p.IsReady())
		require.Zero(t, sink.WriteMessageCallCount())

		require.NoError(t, p.SendRoomUpdate(&livekit.Room{Name: "test"}))
		require.Equal(t, 1, sink.WriteMessageCallCount())
	})
}

func TestResumedParticipantWaitsForReconnectResponse(t *testing.T) {
	// a resumed connection has to open with the ReconnectResponse too, and the
	// participant is ready throughout, so the signaller holds messages back
	newResumedParticipant := func(version string) (*ParticipantImpl, *routingfakes.FakeMessageSink) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			protocolVersion: 17,
			clientInfo:      &livekit.ClientInfo{Sdk: livekit.ClientInfo_JS, Version: version},
		})
		require.True(t, p.IsReady())

		sink := &routingfakes.FakeMessageSink{}
		p.SwapResponseSink(sink, types.SignallingCloseReasonResume)
		return p, sink
	}

	t.Run("the response goes out first", func(t *testing.T) {
		p, sink := newResumedParticipant("2.15.2")

		// a room update in this window is dropped, the resume path re-sends room state
		require.NoError(t, p.SendRoomUpdate(&livekit.Room{Name: "test"}))
		// participant updates are queued
		require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid:      "PA_other",
			Identity: "other",
			Version:  1,
		}}))
		require.Zero(t, sink.WriteMessageCallCount())

		require.NoError(t, p.HandleReconnectAndSendResponse(
			&livekit.ReconnectResponse{LastMessageSeq: 7},
			nil,
			0,
		))

		require.Equal(t, 2, sink.WriteMessageCallCount())
		first := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
		require.NotNil(t, first.GetReconnect())
		require.EqualValues(t, 7, first.GetReconnect().LastMessageSeq)
		second := sink.WriteMessageArgsForCall(1).(*livekit.SignalResponse)
		require.NotNil(t, second.GetUpdate())
		require.EqualValues(t, "PA_other", second.GetUpdate().Participants[0].Sid)
	})

	t.Run("a connection that opens without a response still delivers the queue", func(t *testing.T) {
		p, sink := newResumedParticipant("2.15.2")

		require.NoError(t, p.SendParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid:      "PA_other",
			Identity: "other",
			Version:  1,
		}}))
		require.Zero(t, sink.WriteMessageCallCount())

		// no ReconnectResponse written, this is what the handshake window does on expiry
		p.signaller.OpenHandshake()

		require.Equal(t, 1, sink.WriteMessageCallCount())
		res := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
		require.NotNil(t, res.GetUpdate())
		require.EqualValues(t, "PA_other", res.GetUpdate().Participants[0].Sid)
	})

	t.Run("a client that cannot handle the response is not held back", func(t *testing.T) {
		p, sink := newResumedParticipant("1.6.2")

		require.NoError(t, p.HandleReconnectAndSendResponse(
			&livekit.ReconnectResponse{},
			nil,
			0,
		))
		require.Zero(t, sink.WriteMessageCallCount())

		require.NoError(t, p.SendRoomUpdate(&livekit.Room{Name: "test"}))
		require.Equal(t, 1, sink.WriteMessageCallCount())
	})
}

func TestLeaveJoinSession(t *testing.T) {
	p := newParticipantForTest("leave-join-session")
	p.params.LoggerResolver = zaputil.NoOpDeferrer{}
	_, p.params.ReporterResolver = roomobs.DeferredParticipantReporter(roomobs.NewNoopProjectReporter())
	tl := p.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)

	track := &typesfakes.FakeLocalMediaTrack{}
	track.IDReturns("TR_test")
	track.PublishedReturns(true)
	p.UpTrackManager.AddPublishedTrack(track)

	// leaving reports the track unpublished, then runs the leave under the left session's
	// guard, and the next session gets a fresh one
	prevGuard := p.TelemetryGuard()
	require.NotNil(t, prevGuard)
	left := false
	p.LeaveSession(func() {
		left = true
		require.Same(t, prevGuard, p.TelemetryGuard())
		require.Equal(t, 1, tl.OnTrackUnpublishedCallCount())
	})
	require.True(t, left)
	require.NotSame(t, prevGuard, p.TelemetryGuard())
	require.Equal(t, 1, tl.OnTrackUnpublishedCallCount())
	_, _, _, wasPublished, shouldSend := tl.OnTrackUnpublishedArgsForCall(0)
	require.True(t, wasPublished)
	require.True(t, shouldSend)

	// joining runs the join first, then reports the track published again
	joined := false
	p.JoinSession(func() {
		joined = true
		require.Zero(t, tl.OnTrackPublishedCallCount())
	})
	require.True(t, joined)
	require.Equal(t, 1, tl.OnTrackPublishedCallCount())
	_, _, _, shouldSend = tl.OnTrackPublishedArgsForCall(0)
	require.True(t, shouldSend)
	// each re-report pairs with a publish request that sends no event
	require.Equal(t, 1, tl.OnTrackPublishRequestedCallCount())
	_, _, _, shouldSend = tl.OnTrackPublishRequestedArgsForCall(0)
	require.False(t, shouldSend)

	// nil callbacks are fine
	p.LeaveSession(nil)
	p.JoinSession(nil)
	require.Equal(t, 2, tl.OnTrackUnpublishedCallCount())
	require.Equal(t, 2, tl.OnTrackPublishedCallCount())
	require.Equal(t, 2, tl.OnTrackPublishRequestedCallCount())
}

func TestReleasePendingTrackOnUnknownCodec(t *testing.T) {
	p := newParticipantForTestWithOpts("test", &participantOpts{protocolVersion: 7})
	sink := p.params.Sink.(*routingfakes.FakeMessageSink)

	camera := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "camera", Name: "camera", Type: livekit.TrackType_VIDEO})
	require.NotNil(t, camera)
	p.pendingTracks["camera"].trackInfos[0].Codecs = []*livekit.SimulcastCodecInfo{
		{MimeType: mime.MimeTypeH264.String(), Cid: "camera"},
		{MimeType: mime.MimeTypeVP8.String(), Cid: "camera-backup"},
	}

	// the webrtc track id differs from the signal cid, the camera is the only pending video track to match by type
	p.pendingTracksLock.Lock()
	_, ti, _, _, _ := p.getPendingTrack("webrtc-camera", livekit.TrackType_VIDEO, true)
	p.pendingTracksLock.Unlock()
	require.NotNil(t, ti)
	require.Equal(t, camera.Sid, ti.Sid)

	screen := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "screen", Name: "screen", Type: livekit.TrackType_VIDEO})
	require.NotNil(t, screen)

	p.pendingTracksLock.Lock()
	// a codec the track lists keeps it pending
	require.False(t, p.releasePendingTrackOnUnknownCodecLocked("camera", ti, "webrtc-camera", mime.MimeTypeVP8.String()))
	require.NotNil(t, p.pendingTracks["camera"])

	// a codec the track does not list releases it, counts a failed publish and tells the client
	failures := promSum(t, "livekit_track_publish_counter", map[string]string{"kind": "VIDEO", "state": "failure"})
	failureSamples := promSum(t, "livekit_pubsub_outcome_ms", map[string]string{"direction": "publish", "type": "VIDEO", "outcome": "failure"})
	written := sink.WriteMessageCallCount()
	require.True(t, p.releasePendingTrackOnUnknownCodecLocked("camera", ti, "webrtc-camera", mime.MimeTypeH265.String()))
	require.Equal(t, failures+1, promSum(t, "livekit_track_publish_counter", map[string]string{"kind": "VIDEO", "state": "failure"}))
	require.Equal(t, failureSamples+1, promSum(t, "livekit_pubsub_outcome_ms", map[string]string{"direction": "publish", "type": "VIDEO", "outcome": "failure"}))
	require.Nil(t, p.pendingTracks["camera"])
	require.Equal(t, written+1, sink.WriteMessageCallCount())
	res := sink.WriteMessageArgsForCall(written).(*livekit.SignalResponse)
	require.Equal(t, camera.Sid, res.GetTrackUnpublished().GetTrackSid())

	// a later layer of the same webrtc track does not claim the screen share
	_, ti, _, _, _ = p.getPendingTrack("webrtc-camera", livekit.TrackType_VIDEO, true)
	require.Nil(t, ti)
	require.NotNil(t, p.pendingTracks["screen"])
	p.pendingTracksLock.Unlock()

	// a corrected publish of the camera clears the webrtc track id too, so its media on the reused transceiver matches it
	republished := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "camera", Name: "camera", Type: livekit.TrackType_VIDEO})
	require.NotNil(t, republished)
	p.pendingTracksLock.Lock()
	_, ti, _, _, _ = p.getPendingTrack("webrtc-camera", livekit.TrackType_VIDEO, true)
	p.pendingTracksLock.Unlock()
	// a released id returns nil before any matching, so a match shows the id was cleared
	require.NotNil(t, ti)
}

func TestKeepPendingTrackWithQueuedReplacementOnUnknownCodec(t *testing.T) {
	p := newParticipantForTestWithOpts("test", &participantOpts{protocolVersion: 7})

	camera := p.addPendingTrack(&livekit.AddTrackRequest{Cid: "camera", Name: "camera", Type: livekit.TrackType_VIDEO})
	require.NotNil(t, camera)
	p.pendingTracks["camera"].trackInfos[0].Codecs = []*livekit.SimulcastCodecInfo{
		{MimeType: mime.MimeTypeH264.String(), Cid: "camera"},
	}
	// a second request for the same cid is queued behind the pending one
	require.Nil(t, p.addPendingTrack(&livekit.AddTrackRequest{Cid: "camera", Name: "camera", Type: livekit.TrackType_VIDEO}))
	require.Len(t, p.pendingTracks["camera"].trackInfos, 2)

	p.pendingTracksLock.Lock()
	defer p.pendingTracksLock.Unlock()
	ti := p.pendingTracks["camera"].trackInfos[0]
	require.False(t, p.releasePendingTrackOnUnknownCodecLocked("camera", ti, "webrtc-camera", mime.MimeTypeH265.String()))
	require.Len(t, p.pendingTracks["camera"].trackInfos, 2)
	require.False(t, p.isReleasedTrackCidLocked("webrtc-camera"))
}

const (
	pendingTrackCid = "C"
	parkDeadline    = 5 * time.Second
)

func newParticipantWithPendingTrack(t *testing.T, kind livekit.TrackType) (*ParticipantImpl, string) {
	p := newParticipantForTest("test")
	p.AddTrack(&livekit.AddTrackRequest{Cid: pendingTrackCid, Name: "track", Type: kind, Width: 640, Height: 360})
	pti := p.pendingTracks[pendingTrackCid]
	require.NotNil(t, pti)
	return p, pti.trackInfos[0].Sid
}

// the same move mediaTrackReceived performs, with pendingTracksLock held
func publishPendingTrackLocked(p *ParticipantImpl, kind livekit.TrackType) *MediaTrack {
	signalCid, ti, _, _, _ := p.getPendingTrack(pendingTrackCid, kind, true)
	return p.addMediaTrack(signalCid, ti)
}

func publishPendingTrack(p *ParticipantImpl, kind livekit.TrackType) *MediaTrack {
	p.pendingTracksLock.Lock()
	defer p.pendingTracksLock.Unlock()
	return publishPendingTrackLocked(p, kind)
}

// CI rewrites sync mutexes under ./pkg, string literals included, so this matches frames
// of pendingTracksLock, a protocol utils.RWMutex the rewrite leaves alone
func waitForPendingTracksLockWaiter(t *testing.T, method string, returned <-chan struct{}) {
	waiter := regexp.MustCompile(`protocol/utils\.\(\*RWMutex\)\.R?Lock\(.*\n.*\n.*\.\(\*ParticipantImpl\)\.` + method + `\(`)
	deadline := time.Now().Add(parkDeadline)
	buf := make([]byte, 1<<20)
	for {
		select {
		case <-returned:
			require.FailNow(t, method+" returned without waiting on pendingTracksLock")
		default:
		}
		if waiter.Match(buf[:runtime.Stack(buf, true)]) {
			return
		}
		require.Less(t, time.Now(), deadline, "%s never waited on pendingTracksLock", method)
		runtime.Gosched()
	}
}

// publishes while request waits on pendingTracksLock, so a request that looks up
// published tracks before taking the lock misses the track in both places
func requestDuringPublish(t *testing.T, p *ParticipantImpl, kind livekit.TrackType, method string, request func()) *MediaTrack {
	returned := make(chan struct{})
	mt := func() *MediaTrack {
		p.pendingTracksLock.Lock()
		defer p.pendingTracksLock.Unlock()
		go func() {
			defer close(returned)
			request()
		}()
		waitForPendingTracksLockWaiter(t, method, returned)
		return publishPendingTrackLocked(p, kind)
	}()
	<-returned
	return mt
}

func TestSetTrackMutedWhileTrackMovesToPublished(t *testing.T) {
	p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_AUDIO)
	var info *livekit.TrackInfo
	mt := requestDuringPublish(t, p, livekit.TrackType_AUDIO, "setTrackMuted", func() {
		info = p.SetTrackMuted(&livekit.MuteTrackRequest{Sid: sid, Muted: true}, false)
	})
	require.NotNil(t, info, "mute answered NOT_FOUND")
	require.True(t, mt.IsMuted())
}

func TestUpdateAudioTrackWhileTrackMovesToPublished(t *testing.T) {
	p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_AUDIO)
	var err error
	mt := requestDuringPublish(t, p, livekit.TrackType_AUDIO, "UpdateAudioTrack", func() {
		err = p.UpdateAudioTrack(&livekit.UpdateLocalAudioTrack{
			TrackSid: sid,
			Features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
		})
	})
	require.NoError(t, err)
	require.Contains(t, mt.ToProto().AudioFeatures, livekit.AudioTrackFeature_TF_STEREO)
}

func TestUpdateVideoTrackWhileTrackMovesToPublished(t *testing.T) {
	p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_VIDEO)
	var err error
	mt := requestDuringPublish(t, p, livekit.TrackType_VIDEO, "UpdateVideoTrack", func() {
		err = p.UpdateVideoTrack(&livekit.UpdateLocalVideoTrack{TrackSid: sid, Width: 1280, Height: 720})
	})
	require.NoError(t, err)
	require.EqualValues(t, 1280, mt.ToProto().Width)
}

// readers are never ordered with each other, so writes made under RLock from
// two goroutines are a race report even without overlapping in time
func raceOnPendingTrack(request func()) {
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(request)
	}
	wg.Wait()
}

func TestSetTrackMutedWritesPendingUnderWriteLock(t *testing.T) {
	p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_AUDIO)
	raceOnPendingTrack(func() {
		p.SetTrackMuted(&livekit.MuteTrackRequest{Sid: sid, Muted: true}, false)
	})
}

func TestUpdateAudioTrackWritesPendingUnderWriteLock(t *testing.T) {
	p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_AUDIO)
	raceOnPendingTrack(func() {
		p.UpdateAudioTrack(&livekit.UpdateLocalAudioTrack{
			TrackSid: sid,
			Features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
		})
	})
}

func TestUpdateVideoTrackWritesPendingUnderWriteLock(t *testing.T) {
	p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_VIDEO)
	raceOnPendingTrack(func() {
		p.UpdateVideoTrack(&livekit.UpdateLocalVideoTrack{TrackSid: sid, Width: 1280, Height: 720})
	})
}

func TestUpdateTrackOfOtherKindLeavesPendingTrackUnchanged(t *testing.T) {
	pendingInfo := func(p *ParticipantImpl) *livekit.TrackInfo {
		return p.pendingTracks[pendingTrackCid].trackInfos[0]
	}

	t.Run("video update on an audio track", func(t *testing.T) {
		p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_AUDIO)
		before := proto.CloneOf(pendingInfo(p))
		require.Error(t, p.UpdateVideoTrack(&livekit.UpdateLocalVideoTrack{TrackSid: sid, Width: 1920, Height: 1080}))
		require.True(t, proto.Equal(before, pendingInfo(p)), "pending audio track changed: %v", pendingInfo(p))
	})

	t.Run("audio update on a video track", func(t *testing.T) {
		p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_VIDEO)
		before := proto.CloneOf(pendingInfo(p))
		require.Error(t, p.UpdateAudioTrack(&livekit.UpdateLocalAudioTrack{
			TrackSid: sid,
			Features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO, livekit.AudioTrackFeature_TF_NO_DTX},
		}))
		require.True(t, proto.Equal(before, pendingInfo(p)), "pending video track changed: %v", pendingInfo(p))
	})

	t.Run("update of the same kind still applies", func(t *testing.T) {
		p, sid := newParticipantWithPendingTrack(t, livekit.TrackType_VIDEO)
		require.NoError(t, p.UpdateVideoTrack(&livekit.UpdateLocalVideoTrack{TrackSid: sid, Width: 1920, Height: 1080}))
		require.Equal(t, uint32(1920), pendingInfo(p).Width)
		require.Equal(t, uint32(1080), pendingInfo(p).Height)

		p, sid = newParticipantWithPendingTrack(t, livekit.TrackType_AUDIO)
		require.NoError(t, p.UpdateAudioTrack(&livekit.UpdateLocalAudioTrack{
			TrackSid: sid,
			Features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
		}))
		require.True(t, pendingInfo(p).Stereo)
	})
}

// the publisher's renegotiation offer for the pending track, as pion parses it
const pendingVideoOffer = "v=0\r\n" +
	"o=- 1 1 IN IP4 127.0.0.1\r\n" +
	"s=-\r\n" +
	"t=0 0\r\n" +
	"m=video 9 UDP/TLS/RTP/SAVPF 96\r\n" +
	"c=IN IP4 0.0.0.0\r\n" +
	"a=mid:0\r\n" +
	"a=sendonly\r\n" +
	"a=msid:stream " + pendingTrackCid + "\r\n" +
	"a=rtpmap:96 VP8/90000\r\n" +
	"a=rid:q send\r\n" +
	"a=rid:h send\r\n" +
	"a=rid:f send\r\n" +
	"a=simulcast:send q;h;f\r\n"

// MutePublishedTrack and the TrackMuted telemetry event marshal the returned
// TrackInfo outside the lock, while the publisher offer writes the pending one's layers
func TestSetTrackMutedReturnIsUnsharedWithPublisherOffer(t *testing.T) {
	p := newParticipantForTest("test")
	p.AddTrack(&livekit.AddTrackRequest{
		Cid: pendingTrackCid, Name: "track", Type: livekit.TrackType_VIDEO, Width: 1280, Height: 720,
		Layers: []*livekit.VideoLayer{
			{Quality: livekit.VideoQuality_LOW, Width: 320, Height: 180},
			{Quality: livekit.VideoQuality_MEDIUM, Width: 640, Height: 360},
			{Quality: livekit.VideoQuality_HIGH, Width: 1280, Height: 720},
		},
	})
	info := p.SetTrackMuted(&livekit.MuteTrackRequest{Sid: p.pendingTracks[pendingTrackCid].trackInfos[0].Sid, Muted: true}, true)
	require.NotNil(t, info)

	var offer sdp.SessionDescription
	require.NoError(t, offer.Unmarshal([]byte(pendingVideoOffer)))
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = proto.Marshal(info) })
	wg.Go(func() { p.updateRidsFromSDP(&offer, offer.MediaDescriptions) })
	wg.Wait()
}

// the signal sink marshals the TrackPublished response on its own goroutine,
// so a later update must not write the TrackInfo it carries
func updateWhileTrackPublishedMarshals(t *testing.T, kind livekit.TrackType, update func(p *ParticipantImpl, sid string) error) {
	p := newParticipantForTest("test")
	marshaled := make(chan struct{})
	p.params.Sink.(*routingfakes.FakeMessageSink).WriteMessageStub = func(msg proto.Message) error {
		go func() {
			defer close(marshaled)
			_, _ = proto.Marshal(msg)
		}()
		return nil
	}
	p.AddTrack(&livekit.AddTrackRequest{Cid: pendingTrackCid, Name: "track", Type: kind})
	require.NoError(t, update(p, p.pendingTracks[pendingTrackCid].trackInfos[0].Sid))
	<-marshaled
}

func TestUpdateAudioTrackLeavesSentTrackInfoUnshared(t *testing.T) {
	updateWhileTrackPublishedMarshals(t, livekit.TrackType_AUDIO, func(p *ParticipantImpl, sid string) error {
		return p.UpdateAudioTrack(&livekit.UpdateLocalAudioTrack{
			TrackSid: sid,
			Features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
		})
	})
}

func TestUpdateVideoTrackLeavesSentTrackInfoUnshared(t *testing.T) {
	updateWhileTrackPublishedMarshals(t, livekit.TrackType_VIDEO, func(p *ParticipantImpl, sid string) error {
		return p.UpdateVideoTrack(&livekit.UpdateLocalVideoTrack{TrackSid: sid, Width: 1280, Height: 720})
	})
}

// a second AddTrack for a pending cid queues a replacement that reuses the SID,
// so it is still pending once the first one publishes
func newParticipantWithQueuedReplacement(t *testing.T, kind livekit.TrackType) (*ParticipantImpl, string) {
	p, sid := newParticipantWithPendingTrack(t, kind)
	p.AddTrack(&livekit.AddTrackRequest{Cid: pendingTrackCid, Name: "track", Type: kind, Width: 640, Height: 360})
	require.NotNil(t, publishPendingTrack(p, kind))
	require.Equal(t, sid, p.pendingTracks[pendingTrackCid].trackInfos[0].Sid)
	return p, sid
}

func TestSetTrackMutedReachesQueuedReplacement(t *testing.T) {
	p, sid := newParticipantWithQueuedReplacement(t, livekit.TrackType_AUDIO)
	require.NotNil(t, p.SetTrackMuted(&livekit.MuteTrackRequest{Sid: sid, Muted: true}, false))
	require.True(t, p.pendingTracks[pendingTrackCid].trackInfos[0].Muted)
}

func TestUpdateAudioTrackReachesQueuedReplacement(t *testing.T) {
	p, sid := newParticipantWithQueuedReplacement(t, livekit.TrackType_AUDIO)
	require.NoError(t, p.UpdateAudioTrack(&livekit.UpdateLocalAudioTrack{
		TrackSid: sid,
		Features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
	}))
	require.True(t, p.pendingTracks[pendingTrackCid].trackInfos[0].Stereo)
}

func TestUpdateVideoTrackReachesQueuedReplacement(t *testing.T) {
	p, sid := newParticipantWithQueuedReplacement(t, livekit.TrackType_VIDEO)
	require.NoError(t, p.UpdateVideoTrack(&livekit.UpdateLocalVideoTrack{TrackSid: sid, Width: 1280, Height: 720}))
	require.EqualValues(t, 1280, p.pendingTracks[pendingTrackCid].trackInfos[0].Width)
}

// the response timeout forwarded to the callee is the caller's less the round trip, and must not
// wrap around when the round trip is not below the timeout.
func TestPerformRpcForwardedResponseTimeout(t *testing.T) {
	cases := []struct {
		name     string
		timeout  uint32
		rtt      uint32
		expected uint32
	}{
		{"no rtt", 15000, 0, 15000},
		{"rtt taken off", 15000, 150, 14850},
		{"rtt just under the timeout", 1000, 999, 1},
		{"rtt equal to the timeout", 1000, 1000, 1000},
		{"rtt above the timeout", 1000, 1500, 1000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newParticipantForTest("test")
			p.lock.Lock()
			p.lastRTT = c.rtt
			p.lock.Unlock()

			errorCh := make(chan error, 2)
			p.PerformRpc(&livekit.PerformRpcRequest{
				DestinationIdentity: "test",
				Method:              "method",
				ResponseTimeoutMs:   c.timeout,
			}, make(chan string, 1), errorCh)

			// the reliable channel is not writable yet, so the request is held for when it opens
			var held []joiningReliableMessage
			require.Eventually(t, func() bool {
				p.reliableDataInfo.joiningMessageLock.Lock()
				defer p.reliableDataInfo.joiningMessageLock.Unlock()
				held = slices.Clone(p.reliableDataInfo.joiningMessages)
				return len(held) == 1
			}, time.Second, time.Millisecond)

			dp := &livekit.DataPacket{}
			require.NoError(t, proto.Unmarshal(held[0].data, dp))
			require.Equal(t, c.expected, dp.GetRpcRequest().GetResponseTimeoutMs())
		})
	}
}

func TestICEConfigChangedReportsOnlyLearned(t *testing.T) {
	p := newParticipantForTest("test")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)

	var reported []*livekit.ICEConfig
	p.OnICEConfigChanged(func(_ types.LocalParticipant, iceConfig *livekit.ICEConfig) {
		reported = append(reported, iceConfig)
	})

	tls := &livekit.ICEConfig{PreferenceSubscriber: livekit.ICECandidateType_ICT_TLS, PreferencePublisher: livekit.ICECandidateType_ICT_TLS}
	p.SetICEConfig(tls)
	require.Empty(t, reported, "explicit config must not be reported as learned")
	require.Equal(t, livekit.ClientConfigSetting_ENABLED, p.GetClientConfiguration().GetForceRelay())

	tcp := &livekit.ICEConfig{PreferenceSubscriber: livekit.ICECandidateType_ICT_TCP, PreferencePublisher: livekit.ICECandidateType_ICT_TCP}
	p.TransportManager.configureICE(tcp, false)
	require.Len(t, reported, 1)
	require.True(t, proto.Equal(tcp, reported[0]))
	require.Equal(t, livekit.ClientConfigSetting_UNSET, p.GetClientConfiguration().GetForceRelay())

	// a simulated transport that the node does not offer is not kept for the rejoin
	p.SimulateICEFallback(tls)
	require.True(t, proto.Equal(tls, p.GetICEConfig()))
	p.SimulateICEFallback(tcp)
	require.True(t, proto.Equal(tcp, p.GetICEConfig()))
	require.Len(t, reported, 1)

	// the client rejoins after the simulate, so its config is kept like a learned fallback
	p.params.TURNSEnabled = true
	p.SimulateICEFallback(tls)
	require.Len(t, reported, 2)
	require.True(t, proto.Equal(tls, reported[1]))
	require.Equal(t, livekit.ClientConfigSetting_ENABLED, p.GetClientConfiguration().GetForceRelay())

	p.params.Config.TCPMuxListener = &net.TCPListener{}
	p.SimulateICEFallback(tcp)
	require.Len(t, reported, 3)
	require.True(t, proto.Equal(tcp, reported[2]))

	// a config equal to the current one is reported too, the cache can be empty
	p.SimulateICEFallback(tcp)
	require.Len(t, reported, 4)

	// no preference and an unknown value do not replace a cached fallback
	p.SimulateICEFallback(&livekit.ICEConfig{})
	p.SimulateICEFallback(&livekit.ICEConfig{PreferenceSubscriber: 99, PreferencePublisher: 99})
	require.Len(t, reported, 4)
}

func TestJoiningReliablePacketsRespectDestinationSIDs(t *testing.T) {
	p := newParticipantForTest("joiner")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
	helper.GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
		{SenderID: "private", Seq: 1, DestSIDs: []livekit.ParticipantID{"someone-else"}},
		{SenderID: "broadcast", Seq: 2},
		{SenderID: "sid-match", Seq: 3, DestSIDs: []livekit.ParticipantID{p.ID()}},
		{SenderID: "identity-match", Seq: 4, DestSIDs: []livekit.ParticipantID{"someone-else"}, DestIdentities: []livekit.ParticipantIdentity{p.Identity()}},
	})
	p.replayJoiningReliableMessages()
	require.NotContains(t, p.reliableDataInfo.joiningMessageLastWrittenSeqs, livekit.ParticipantID("private"))
	require.EqualValues(t, 2, p.reliableDataInfo.joiningMessageLastWrittenSeqs["broadcast"])
	require.EqualValues(t, 3, p.reliableDataInfo.joiningMessageLastWrittenSeqs["sid-match"])
	require.EqualValues(t, 4, p.reliableDataInfo.joiningMessageLastWrittenSeqs["identity-match"])
}

func TestParticipantUnsequencedMessagesDoNotFillServerJoinQueue(t *testing.T) {
	p := newParticipantForTest("joining")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningUnsequencedReliableBytes), "publisher", 0))
	require.Empty(t, p.reliableDataInfo.joiningMessages)
	require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("server"), "", 0))
	require.Len(t, p.reliableDataInfo.joiningMessages, 1)
}

func TestUnlabeledParticipantMessagesDoNotFillServerJoinQueue(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sourceID livekit.ParticipantID
		identity livekit.ParticipantIdentity
	}{
		{name: "local", sourceID: "publisher", identity: "alice"},
		{name: "relayed", identity: "alice"},
		{name: "relayed without identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newParticipantForTest("joining")
			defer p.Close(false, types.ParticipantCloseReasonNone, false)
			p.reliableDataInfo.joiningBudget = newJoiningDataBudget(cMaxJoiningReliableBytes)
			room := &typesfakes.FakeRoom{}
			room.GetLocalParticipantsReturns([]types.LocalParticipant{p})
			BroadcastDataMessageForRoomFrom(room, tc.sourceID, tc.identity, make([]byte, 60000), logger.GetLogger())

			require.Empty(t, p.reliableDataInfo.joiningMessages)
			require.Zero(t, p.reliableDataInfo.joiningUnsequencedBytes)
			require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, make([]byte, cMaxJoiningUnsequencedReliableBytes), "", 0))
			require.Len(t, p.reliableDataInfo.joiningMessages, 1)
			require.Zero(t, p.reliableDataInfo.joiningBudget.droppedCount(joiningDropReasonParticipantLimit))
			require.Zero(t, p.reliableDataInfo.joiningBudget.droppedCount(joiningDropReasonNodeLimit))
		})
	}
}

func TestUpdateMetadataLimitErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		update *livekit.UpdateParticipantMetadata
	}{
		{name: "name", update: &livekit.UpdateParticipantMetadata{Name: "too long a name"}},
		{name: "metadata", update: &livekit.UpdateParticipantMetadata{Metadata: "too much metadata"}},
		{name: "attributes", update: &livekit.UpdateParticipantMetadata{Attributes: map[string]string{"a": "too much data"}}},
		{name: "merged attributes", update: &livekit.UpdateParticipantMetadata{Attributes: map[string]string{"b": "12345"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newParticipantForTest("metadata-limits")
			defer p.Close(false, types.ParticipantCloseReasonNone, false)
			p.params.LimitConfig.MaxParticipantNameLength = 10
			p.params.LimitConfig.MaxMetadataSize = 10
			p.params.LimitConfig.MaxAttributesSize = 10
			p.SetAttributes(map[string]string{"a": "12345"})
			sink := p.params.Sink.(*routingfakes.FakeMessageSink)
			before := sink.WriteMessageCallCount()

			err := p.UpdateMetadata(tt.update, true)
			var rpcErr psrpc.Error
			require.ErrorAs(t, err, &rpcErr)
			require.Equal(t, psrpc.InvalidArgument, rpcErr.Code())
			require.Equal(t, before+1, sink.WriteMessageCallCount())
			rr := sink.WriteMessageArgsForCall(before).(*livekit.SignalResponse).GetRequestResponse()
			require.NotNil(t, rr)
			require.Equal(t, livekit.RequestResponse_LIMIT_EXCEEDED, rr.Reason)
			require.Equal(t, map[string]string{"a": "12345"}, p.ClaimGrants().Attributes)
		})
	}
}

func TestAttributesLimitAfterMerge(t *testing.T) {
	p := newParticipantForTest("attributes")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	p.params.LimitConfig.MaxAttributesSize = 10
	require.NoError(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"a": "12345"}}, true))
	require.Error(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"b": "12345"}}, true))
	require.Equal(t, map[string]string{"a": "12345"}, p.ClaimGrants().Attributes)
	require.NoError(t, p.UpdateMetadata(&livekit.UpdateParticipantMetadata{Attributes: map[string]string{"a": "", "b": "12345"}}, true))
	require.Equal(t, map[string]string{"b": "12345"}, p.ClaimGrants().Attributes)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() { _ = p.setAttributes(map[string]string{fmt.Sprint(i): "12"}) })
	}
	wg.Wait()
	require.True(t, p.params.LimitConfig.CheckAttributesSize(p.ClaimGrants().Attributes))
}

func TestClientSpeakerDataPacketIsNotForwarded(t *testing.T) {
	p := newParticipantForTest("publisher")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	listener := p.params.ParticipantListener.(*typesfakes.FakeLocalParticipantListener)

	p.handleReceivedDataMessage(livekit.DataPacket_RELIABLE, &livekit.DataPacket{
		Value: &livekit.DataPacket_Speaker{Speaker: &livekit.ActiveSpeakerUpdate{}},
	})
	require.Zero(t, listener.OnDataMessageCallCount())

	// payloads unknown to this server are still forwarded
	p.handleReceivedDataMessage(livekit.DataPacket_RELIABLE, &livekit.DataPacket{})
	require.Equal(t, 1, listener.OnDataMessageCallCount())
}

func TestAddTrackDescriptionLimits(t *testing.T) {
	good := &livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_VIDEO, Source: livekit.TrackSource_CAMERA, Name: strings.Repeat("a", limits.MaxIdentifierLength), Stream: "camera", Layers: []*livekit.VideoLayer{{Quality: livekit.VideoQuality_HIGH}}}
	require.True(t, validAddTrackRequest(good))
	bad := proto.CloneOf(good)
	bad.Name += "x"
	require.False(t, validAddTrackRequest(bad))
	bad = proto.CloneOf(good)
	bad.Layers = make([]*livekit.VideoLayer, 4)
	require.False(t, validAddTrackRequest(bad))
	bad = proto.CloneOf(good)
	bad.Layers[0].ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 17*1024)))
	require.False(t, validAddTrackRequest(bad), "unknown retained fields count toward the description cap")
}

func TestMediaTrackRequiresNegotiatedCodecAndKind(t *testing.T) {
	opus := webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: "audio/opus", ClockRate: 48000}, PayloadType: 111}
	params := webrtc.RTPParameters{Codecs: []webrtc.RTPCodecParameters{opus}}
	require.True(t, validMediaTrackCodec(webrtc.RTPCodecTypeAudio, params, opus))
	require.False(t, validMediaTrackCodec(webrtc.RTPCodecTypeVideo, params, opus))
	require.False(t, validMediaTrackCodec(webrtc.RTPCodecType(0), params, opus))
	require.False(t, validMediaTrackCodec(webrtc.RTPCodecTypeAudio, webrtc.RTPParameters{}, opus))
	bad := opus
	bad.PayloadType = 112
	require.False(t, validMediaTrackCodec(webrtc.RTPCodecTypeAudio, params, bad))
	bad = opus
	bad.ClockRate = 0
	require.False(t, validMediaTrackCodec(webrtc.RTPCodecTypeAudio, params, bad))
}

func TestTrackSourceKindAndPendingMatch(t *testing.T) {
	for _, tc := range []struct {
		source livekit.TrackSource
		kind   livekit.TrackType
		valid  bool
	}{
		{livekit.TrackSource_MICROPHONE, livekit.TrackType_VIDEO, false},
		{livekit.TrackSource_CAMERA, livekit.TrackType_AUDIO, false},
		{livekit.TrackSource_SCREEN_SHARE_AUDIO, livekit.TrackType_AUDIO, true},
		{livekit.TrackSource_SCREEN_SHARE, livekit.TrackType_VIDEO, true},
	} {
		require.Equal(t, tc.valid, validTrackSourceKind(tc.source, tc.kind))
	}

	mismatched := newParticipantForTest("mismatched")
	defer mismatched.Close(false, types.ParticipantCloseReasonNone, false)
	sink := mismatched.params.Sink.(*routingfakes.FakeMessageSink)
	mismatched.AddTrack(&livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_VIDEO, Source: livekit.TrackSource_MICROPHONE})
	require.Equal(t, 1, sink.WriteMessageCallCount())
	res := sink.WriteMessageArgsForCall(0).(*livekit.SignalResponse)
	require.IsType(t, &livekit.SignalResponse_RequestResponse{}, res.Message)
	require.Equal(t, livekit.RequestResponse_INVALID_REQUEST, res.Message.(*livekit.SignalResponse_RequestResponse).RequestResponse.Reason)
	require.Empty(t, mismatched.pendingTracks)

	p := newParticipantForTest("publisher")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	p.AddTrack(&livekit.AddTrackRequest{Cid: "cid", Type: livekit.TrackType_AUDIO, Source: livekit.TrackSource_MICROPHONE})
	_, ti, _, _, _ := p.getPendingTrack("cid", livekit.TrackType_VIDEO, false)
	require.Nil(t, ti, "a matching cid must not override media kind")
	_, ti, _, _, _ = p.getPendingTrack("cid", livekit.TrackType_AUDIO, false)
	require.NotNil(t, ti)
}

func TestCloseCallbackRegistrationDuringClose(t *testing.T) {
	p := &ParticipantImpl{onClose: make(map[string]func(types.LocalParticipant))}
	p.lock.Lock()
	callback := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.AddOnClose("callback", func(types.LocalParticipant) { callback <- struct{}{} })
	}()
	require.Eventually(t, func() bool {
		b := make([]byte, 64*1024)
		for {
			n := runtime.Stack(b, true)
			if n < len(b) {
				return strings.Contains(string(b[:n]), "ParticipantImpl).AddOnClose(")
			}
			b = make([]byte, 2*len(b))
		}
	}, time.Second, time.Millisecond)
	p.isClosed.Store(true)
	p.lock.Unlock()
	<-done
	select {
	case <-callback:
	case <-time.After(time.Second):
		t.Fatal("callback registered during close was lost")
	}
	require.Empty(t, p.onClose)
}

func TestSignalDispatchDiagnosticsAreBounded(t *testing.T) {
	capture := &capturedClientLogs{Logger: logger.GetLogger()}
	p := &typesfakes.FakeLocalParticipant{}
	p.UpdateAudioTrackReturns(errors.New("missing track"))
	handler := rtcsignalling.NewSignalHandler(rtcsignalling.SignalHandlerParams{Logger: capture, Participant: p})
	require.NoError(t, handler.HandleMessage(&livekit.SignalRequest{Message: &livekit.SignalRequest_UpdateAudioTrack{UpdateAudioTrack: &livekit.UpdateLocalAudioTrack{TrackSid: strings.Repeat("\x01", 200000)}}}))
	require.Equal(t, 1, capture.warnings)
	require.Less(t, capture.bytes, 16*1024)
}

func TestDisconnectTimerWaitsForMigrationOut(t *testing.T) {
	const cleanupDuration = 20 * time.Millisecond

	setup := func(t *testing.T) (*ParticipantImpl, *typesfakes.FakeLocalParticipantHelper) {
		p := newParticipantForTest("test")
		t.Cleanup(func() { _ = p.Close(false, types.ParticipantCloseReasonNone, false) })
		helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		helper.IsMigratingOutReturns(true)
		return p, helper
	}
	// the wait spans more than one timer period
	requireWaiting := func(t *testing.T, p *ParticipantImpl, helper *typesfakes.FakeLocalParticipantHelper) {
		require.Eventually(t, func() bool { return helper.IsMigratingOutCallCount() >= 3 }, time.Second, 5*time.Millisecond)
		require.False(t, p.IsClosed())
	}
	requireDisconnected := func(t *testing.T, p *ParticipantImpl) {
		require.Eventually(t, func() bool {
			return p.CloseReason() == types.ParticipantCloseReasonPeerConnectionDisconnected
		}, time.Second, 5*time.Millisecond)
	}

	t.Run("no migration out closes after the cleanup duration", func(t *testing.T) {
		p, helper := setup(t)
		helper.IsMigratingOutReturns(false)

		p.setupDisconnectTimer(cleanupDuration, time.Minute, disconnectExpiry(p))
		requireDisconnected(t, p)
	})

	t.Run("closes when the migration out ends without a close", func(t *testing.T) {
		p, helper := setup(t)

		p.setupDisconnectTimer(cleanupDuration, time.Minute, disconnectExpiry(p))
		requireWaiting(t, p, helper)

		helper.IsMigratingOutReturns(false)
		requireDisconnected(t, p)
	})

	t.Run("closes when the migration out outlasts the longest wait", func(t *testing.T) {
		p, helper := setup(t)

		p.setupDisconnectTimer(cleanupDuration, 5*cleanupDuration, disconnectExpiry(p))
		requireDisconnected(t, p)
		require.GreaterOrEqual(t, helper.IsMigratingOutCallCount(), 2)
	})

	t.Run("a cleared timer stays cleared", func(t *testing.T) {
		p, helper := setup(t)

		p.setupDisconnectTimer(cleanupDuration, time.Minute, disconnectExpiry(p))
		requireWaiting(t, p, helper)

		p.clearDisconnectTimer()
		helper.IsMigratingOutReturns(false)
		time.Sleep(5 * cleanupDuration)
		require.False(t, p.IsClosed())
	})

	t.Run("a timer cleared during the migration check stays cleared", func(t *testing.T) {
		p, helper := setup(t)
		checking := make(chan struct{})
		cleared := make(chan struct{})
		helper.IsMigratingOutCalls(func(types.LocalParticipant) bool {
			close(checking)
			<-cleared
			return false
		})

		p.setupDisconnectTimer(cleanupDuration, time.Minute, disconnectExpiry(p))
		<-checking
		p.clearDisconnectTimer()
		close(cleared)

		time.Sleep(5 * cleanupDuration)
		require.False(t, p.IsClosed())
	})

	t.Run("a running timer keeps its longest wait and expiry", func(t *testing.T) {
		p, _ := setup(t)

		p.setupDisconnectTimer(cleanupDuration, 5*cleanupDuration, disconnectExpiry(p))
		p.setupDisconnectTimer(cleanupDuration, time.Minute, func() {
			_ = p.Close(true, types.ParticipantCloseReasonNegotiateFailed, false)
		})
		requireDisconnected(t, p)
	})
}

func TestNegotiationFailedWhileMigratingOut(t *testing.T) {
	setup := func(t *testing.T, migratingOut bool) (*ParticipantImpl, *typesfakes.FakeLocalParticipantHelper) {
		p := newParticipantForTestWithOpts("test", &participantOpts{
			protocolVersion: types.CurrentProtocol,
			clientInfo:      &livekit.ClientInfo{},
		})
		t.Cleanup(func() { _ = p.Close(false, types.ParticipantCloseReasonNone, false) })
		helper := p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper)
		helper.IsMigratingOutReturns(migratingOut)
		return p, helper
	}
	disconnectTimer := func(p *ParticipantImpl) *time.Timer {
		p.lock.RLock()
		defer p.lock.RUnlock()
		return p.disconnectTimer
	}
	requireReconnectLeave := func(t *testing.T, sink *routingfakes.FakeMessageSink) {
		var leave *livekit.LeaveRequest
		for i := range sink.WriteMessageCallCount() {
			if res, ok := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse); ok && res.GetLeave() != nil {
				leave = res.GetLeave()
			}
		}
		require.NotNil(t, leave)
		require.Equal(t, livekit.LeaveRequest_RECONNECT, leave.Action)
	}

	t.Run("no migration out issues a full reconnect", func(t *testing.T) {
		p, _ := setup(t, false)

		p.onAnyTransportNegotiationFailed()
		require.Equal(t, types.ParticipantCloseReasonNegotiateFailed, p.CloseReason())
		requireReconnectLeave(t, p.params.Sink.(*routingfakes.FakeMessageSink))
	})

	t.Run("a migration out that ends without a close issues a full reconnect", func(t *testing.T) {
		p, helper := setup(t, true)
		// the migration out detaches the signal connection
		p.CloseSignalConnection(types.SignallingCloseReasonMigration)

		p.onAnyTransportNegotiationFailed()
		require.False(t, p.IsClosed())
		require.NotNil(t, disconnectTimer(p))

		// the client signals this node again and the migration out ends
		sink := &routingfakes.FakeMessageSink{}
		p.SwapResponseSink(sink, types.SignallingCloseReasonUnknown)
		helper.IsMigratingOutReturns(false)
		require.Eventually(t, func() bool {
			return p.CloseReason() == types.ParticipantCloseReasonNegotiateFailed
		}, 2*disconnectCleanupDuration, 50*time.Millisecond)
		requireReconnectLeave(t, sink)
	})

	t.Run("a migration out keeps a running disconnect timer", func(t *testing.T) {
		p, helper := setup(t, true)
		p.setupDisconnectTimer(20*time.Millisecond, time.Minute, disconnectExpiry(p))
		timer := disconnectTimer(p)

		p.onAnyTransportNegotiationFailed()
		require.False(t, p.IsClosed())
		require.Same(t, timer, disconnectTimer(p))

		helper.IsMigratingOutReturns(false)
		require.Eventually(t, func() bool {
			return p.CloseReason() == types.ParticipantCloseReasonPeerConnectionDisconnected
		}, time.Second, 5*time.Millisecond)
	})
}

func disconnectExpiry(p *ParticipantImpl) func() {
	return func() {
		_ = p.Close(true, types.ParticipantCloseReasonPeerConnectionDisconnected, false)
	}
}

func TestMigrationTimerShutsDownPublisherICE(t *testing.T) {
	p := newParticipantForTestWithOpts("test", &participantOpts{publisher: true})
	defer p.Close(false, types.ParticipantCloseReasonClientRequestLeave, false)

	p.NotifyMigration()

	publisher, subscriber := p.TransportManager.publisher, p.TransportManager.subscriber
	require.False(t, publisher.iceShutdown.Load())
	require.Eventually(t, func() bool {
		return publisher.iceShutdown.Load() && subscriber.closed.IsBroken()
	}, migrationWaitDuration+2*time.Second, 50*time.Millisecond)
	require.False(t, publisher.closed.IsBroken())
}

func TestCloseRecordsUnfinishedPublishesAndSessionStart(t *testing.T) {
	p := newParticipantForTest("close-unfinished")
	failureLabels := map[string]string{"kind": "VIDEO", "state": "failure"}
	sampleLabels := map[string]string{"direction": "publish", "type": "VIDEO", "outcome": "failure"}
	failures := promSum(t, "livekit_track_publish_counter", failureLabels)
	failureSamples := promSum(t, "livekit_pubsub_outcome_ms", sampleLabels)
	startSamples := promSum(t, "livekit_session_start_time_ms", nil)
	legacyLabels := map[string]string{"direction": "publish", "type": "VIDEO"}
	legacySamples := promSum(t, "livekit_pubsubtime_ms", legacyLabels)

	// a pending camera with a queued request behind it, and a migrated track that never published again
	require.NotNil(t, p.addPendingTrack(&livekit.AddTrackRequest{Cid: "camera", Name: "camera", Type: livekit.TrackType_VIDEO}))
	require.Nil(t, p.addPendingTrack(&livekit.AddTrackRequest{Cid: "camera", Name: "camera", Type: livekit.TrackType_VIDEO}))
	p.pendingTracksLock.Lock()
	p.pendingTracks["migrated"] = &pendingTrackInfo{
		trackInfos: []*livekit.TrackInfo{{Sid: "TR_migrated", Type: livekit.TrackType_VIDEO}},
		migrated:   true,
		createdAt:  time.Now(),
	}
	p.pendingTracksLock.Unlock()

	// a close that is not a cancel, before the connection came up
	require.NoError(t, p.Close(false, types.ParticipantCloseReasonJoinTimeout, false))

	// each pending request is one failure and one sample, and the session start is recorded once
	require.Equal(t, failures+3, promSum(t, "livekit_track_publish_counter", failureLabels))
	require.Equal(t, failureSamples+3, promSum(t, "livekit_pubsub_outcome_ms", sampleLabels))
	require.Equal(t, startSamples+1, promSum(t, "livekit_session_start_time_ms", nil))
	require.Equal(t, legacySamples+3, promSum(t, "livekit_pubsubtime_ms", legacyLabels))
}

// promSum adds the values of the counters, or the sample counts of the histograms, named name
// whose labels include labels.
func promSum(t *testing.T, name string, labels map[string]string) float64 {
	mfs, err := promclient.DefaultGatherer.Gather()
	require.NoError(t, err)
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := 0
			for _, l := range m.GetLabel() {
				if v, ok := labels[l.GetName()]; ok && v == l.GetValue() {
					matched++
				}
			}
			if matched != len(labels) {
				continue
			}
			if h := m.GetHistogram(); h != nil {
				sum += float64(h.GetSampleCount())
			} else {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

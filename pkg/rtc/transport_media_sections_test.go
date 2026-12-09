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

package rtc

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/rtc/transport/transportfakes"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	lksdp "github.com/livekit/protocol/sdp"
)

type mediaSectionsHarness struct {
	t       *testing.T
	server  *PCTransport
	handler *transportfakes.FakeHandler
	client  *webrtc.PeerConnection

	mu              sync.Mutex
	answer          *webrtc.SessionDescription
	answers         int
	requirements    int
	requestedAudios uint32
	requestedVideos uint32
	pendingAudios   uint32
	pendingVideos   uint32
	offerID         uint32
}

func newMediaSectionsHarness(t *testing.T) *mediaSectionsHarness {
	codecs := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
	}
	var clientME webrtc.MediaEngine
	require.NoError(t, registerCodecs(&clientME, codecs, RTCPFeedbackConfig{}, false))
	return newMediaSectionsHarnessWithClient(t, codecs, &clientME)
}

func newMediaSectionsHarnessWithClient(t *testing.T, codecs []*livekit.Codec, clientME *webrtc.MediaEngine) *mediaSectionsHarness {
	h := &mediaSectionsHarness{t: t, handler: &transportfakes.FakeHandler{}}

	server, err := NewPCTransport(TransportParams{
		Config:                 &WebRTCConfig{},
		EnabledPublishCodecs:   codecs,
		EnabledSubscribeCodecs: codecs,
		IsSendSide:             true,
		Handler:                h.handler,
	})
	require.NoError(t, err)
	h.server = server

	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(clientME)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	h.client = client

	h.handler.OnAnswerCalls(func(sd webrtc.SessionDescription, _ uint32, _ map[string]string) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.answer = &sd
		h.answers++
		return nil
	})
	h.handler.OnUnmatchedMediaCalls(func(numAudios uint32, numVideos uint32) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.requirements++
		h.requestedAudios += numAudios
		h.requestedVideos += numVideos
		h.pendingAudios += numAudios
		h.pendingVideos += numVideos
		return nil
	})

	t.Cleanup(func() {
		server.Close()
		client.Close()
	})
	return h
}

func (h *mediaSectionsHarness) negotiate(options *webrtc.OfferOptions) {
	h.mu.Lock()
	for i := uint32(0); i < h.pendingAudios; i++ {
		_, err := h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		})
		require.NoError(h.t, err)
	}
	for i := uint32(0); i < h.pendingVideos; i++ {
		_, err := h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		})
		require.NoError(h.t, err)
	}
	h.pendingAudios, h.pendingVideos = 0, 0
	answersBefore := h.answers
	h.offerID++
	offerID := h.offerID
	h.mu.Unlock()

	offer, err := h.client.CreateOffer(options)
	require.NoError(h.t, err)
	require.NoError(h.t, h.client.SetLocalDescription(offer))
	require.NoError(h.t, h.server.HandleRemoteDescription(*h.client.LocalDescription(), offerID))

	require.Eventually(h.t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.answers > answersBefore
	}, 5*time.Second, 10*time.Millisecond, "server did not produce answer")

	h.mu.Lock()
	answer := *h.answer
	h.mu.Unlock()
	require.NoError(h.t, h.client.SetRemoteDescription(answer))
}

func (h *mediaSectionsHarness) addVideoTrack(id string) (*webrtc.RTPSender, *webrtc.RTPTransceiver) {
	track, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{MimeType: mime.MimeTypeVP8.String(), ClockRate: 90000},
		id, id,
	)
	require.NoError(h.t, err)

	sender, transceiver, err := h.server.AddTrack(
		track,
		types.AddTrackParams{},
		[]*livekit.Codec{{Mime: mime.MimeTypeVP8.String()}},
		RTCPFeedbackConfig{},
	)
	require.NoError(h.t, err)
	return sender, transceiver
}

func (h *mediaSectionsHarness) requested() (int, uint32, uint32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requirements, h.requestedAudios, h.requestedVideos
}

func (h *mediaSectionsHarness) clientVideoTransceivers() int {
	n := 0
	for _, tr := range h.client.GetTransceivers() {
		if tr.Kind() == webrtc.RTPCodecTypeVideo {
			n++
		}
	}
	return n
}

func TestMediaSectionsRequirementNotRepeatedForUnmatchableTransceiver(t *testing.T) {
	h := newMediaSectionsHarness(t)
	_, err := h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)
	h.negotiate(nil)
	sender, transceiver := h.addVideoTrack("v1")
	require.Empty(t, transceiver.Mid())
	require.NoError(t, h.server.RemoveTrack(sender))

	const rounds = 5
	for i := 0; i < rounds; i++ {
		h.negotiate(nil)
	}
	h.negotiate(nil)

	_, _, requestedVideos := h.requested()
	require.LessOrEqual(t, requestedVideos, uint32(1),
		"unmatchable transceiver re-requested on every answer: %d video sections requested over %d rounds", requestedVideos, rounds)
	require.LessOrEqual(t, h.clientVideoTransceivers(), 1)
}

func TestMediaSectionsRequirementAfterTransceiverReuse(t *testing.T) {
	h := newMediaSectionsHarness(t)

	_, err := h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)
	h.negotiate(nil)

	sender, released := h.addVideoTrack("v1")
	require.NoError(t, h.server.RemoveTrack(sender))
	h.negotiate(nil)
	h.negotiate(nil)
	require.Empty(t, released.Mid())

	_, transceiver := h.addVideoTrack("v2")
	require.Same(t, released, transceiver, "released transceiver should be reused")
	require.Empty(t, transceiver.Mid())
	h.negotiate(nil)
	h.server.Negotiate(true)
	h.negotiate(nil)
	h.negotiate(nil)

	require.NotEmpty(t, transceiver.Mid(), "subscribed track never got a media section")
}

func TestMediaSectionsRequirementReissuedWhenLost(t *testing.T) {
	h := newMediaSectionsHarness(t)

	_, err := h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)
	h.negotiate(nil)

	_, transceiver := h.addVideoTrack("v1")
	h.negotiate(nil)
	h.mu.Lock()
	h.pendingVideos = 0
	h.mu.Unlock()

	h.negotiate(&webrtc.OfferOptions{ICERestart: true})
	h.negotiate(nil)
	h.negotiate(nil)

	require.NotEmpty(t, transceiver.Mid(), "lost requirement was never re-issued")
}

// firefoxMediaEngine registers the payload types Firefox offers.
func firefoxMediaEngine(t *testing.T) *webrtc.MediaEngine {
	me := &webrtc.MediaEngine{}
	require.NoError(t, me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: mime.MimeTypeOpus.String(), ClockRate: 48000, Channels: 2,
			SDPFmtpLine: "maxplaybackrate=48000;stereo=1;useinbandfec=1",
		},
		PayloadType: 109,
	}, webrtc.RTPCodecTypeAudio))
	video := func(pt uint8, mimeType, fmtp string) {
		require.NoError(t, me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: mimeType, ClockRate: 90000, SDPFmtpLine: fmtp},
			PayloadType:        webrtc.PayloadType(pt),
		}, webrtc.RTPCodecTypeVideo))
	}
	video(120, mime.MimeTypeVP8.String(), "max-fs=12288;max-fr=60")
	video(124, mime.MimeTypeRTX.String(), "apt=120")
	video(121, mime.MimeTypeVP9.String(), "max-fs=12288;max-fr=60")
	video(125, mime.MimeTypeRTX.String(), "apt=121")
	video(126, mime.MimeTypeH264.String(), "profile-level-id=42e01f;level-asymmetry-allowed=1;packetization-mode=1")
	video(127, mime.MimeTypeRTX.String(), "apt=126")
	video(97, mime.MimeTypeH264.String(), "profile-level-id=42e01f;level-asymmetry-allowed=1")
	video(98, mime.MimeTypeRTX.String(), "apt=97")
	video(99, mime.MimeTypeAV1.String(), "profile=0;level-idx=9;tier=0")
	video(100, mime.MimeTypeRTX.String(), "apt=99")
	return me
}

// videoRtpmaps returns payload type -> "codec/clockrate" of the first video section.
func videoRtpmaps(t *testing.T, sdpText string) map[uint8]string {
	var parsed sdp.SessionDescription
	require.NoError(t, parsed.Unmarshal([]byte(sdpText)))
	rtpmaps := map[uint8]string{}
	for _, md := range parsed.MediaDescriptions {
		if md.MediaName.Media != "video" {
			continue
		}
		for _, attr := range md.Attributes {
			if attr.Key != "rtpmap" {
				continue
			}
			var pt uint8
			var codec string
			_, err := fmt.Sscanf(attr.Value, "%d %s", &pt, &codec)
			require.NoError(t, err)
			rtpmaps[pt] = codec
		}
		break
	}
	return rtpmaps
}

// Single peer connection mode: the answer must echo the offered video payload
// types. Firefox receives on the payload types it offered, so a server-chosen
// payload type is never decoded (livekit/livekit#5030).
func TestMediaSectionsAnswerEchoesOfferedVideoPayloadTypes(t *testing.T) {
	codecs := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
		{Mime: mime.MimeTypeVP9.String()},
		{Mime: mime.MimeTypeH264.String()},
	}
	h := newMediaSectionsHarnessWithClient(t, codecs, firefoxMediaEngine(t))

	_, err := h.client.CreateDataChannel("d", nil)
	require.NoError(t, err)
	_, err = h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)
	h.negotiate(nil)

	h.addVideoTrack("v1")
	// an unrelated offer/answer round while the video sender has no media section
	h.negotiate(nil)
	require.Eventually(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.pendingVideos > 0
	}, 5*time.Second, 10*time.Millisecond, "media section for video was never requested")
	h.negotiate(nil)

	offered := videoRtpmaps(t, h.client.LocalDescription().SDP)
	require.NotEmpty(t, offered)
	h.mu.Lock()
	answered := videoRtpmaps(t, h.answer.SDP)
	h.mu.Unlock()
	require.NotEmpty(t, answered)
	for pt, codec := range answered {
		require.Equal(t, codec, offered[pt], "answer payload type %d (%s) is not what the client offered", pt, codec)
	}
}

// multiCodecTrack exposes several upstream codecs, like a DownTrack before Bind.
type multiCodecTrack struct {
	*webrtc.TrackLocalStaticRTP
	codecs []webrtc.RTPCodecParameters
}

func (m *multiCodecTrack) BindableCodecs() []webrtc.RTPCodecParameters { return m.codecs }

// A subscribed track is kept out of the answer only when the client offers none of
// its upstream codecs. A later upstream codec that the client offers keeps it.
func TestSuppressCodecMismatchedSender(t *testing.T) {
	serverCodecs := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeRED.String()},
		{Mime: mime.MimeTypeVP8.String()},
		{Mime: mime.MimeTypeH264.String()},
	}
	clientCodecs := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
	}
	codec := func(m mime.MimeType, clockRate uint32) webrtc.RTPCodecParameters {
		return webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: m.String(), ClockRate: clockRate}}
	}
	opus, red := codec(mime.MimeTypeOpus, 48000), codec(mime.MimeTypeRED, 48000)
	vp8, h264 := codec(mime.MimeTypeVP8, 90000), codec(mime.MimeTypeH264, 90000)

	cases := []struct {
		name       string
		bindCodec  webrtc.RTPCodecParameters
		upstream   []webrtc.RTPCodecParameters
		suppressed bool
	}{
		{name: "no offered codec", bindCodec: h264, upstream: []webrtc.RTPCodecParameters{h264}, suppressed: true},
		{name: "RED first, Opus offered", bindCodec: opus, upstream: []webrtc.RTPCodecParameters{red, opus}},
		{name: "H264 first, VP8 offered", bindCodec: vp8, upstream: []webrtc.RTPCodecParameters{h264, vp8}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var clientME webrtc.MediaEngine
			require.NoError(t, registerCodecs(&clientME, clientCodecs, RTCPFeedbackConfig{}, false))
			h := newMediaSectionsHarnessWithClient(t, serverCodecs, &clientME)

			_, err := h.client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
				Direction: webrtc.RTPTransceiverDirectionSendonly,
			})
			require.NoError(t, err)
			h.negotiate(nil)

			static, err := webrtc.NewTrackLocalStaticRTP(c.bindCodec.RTPCodecCapability, "subtrack", "subtrack")
			require.NoError(t, err)
			enabled := make([]*livekit.Codec, 0, len(c.upstream))
			for _, u := range c.upstream {
				enabled = append(enabled, &livekit.Codec{Mime: u.MimeType})
			}
			sender, _, err := h.server.AddTrack(
				&multiCodecTrack{TrackLocalStaticRTP: static, codecs: c.upstream},
				types.AddTrackParams{},
				enabled,
				RTCPFeedbackConfig{},
			)
			require.NoError(t, err)

			h.negotiate(nil)
			h.negotiate(nil)
			h.negotiate(nil)

			h.mu.Lock()
			answerSDP := h.answer.SDP
			h.mu.Unlock()
			if c.suppressed {
				require.Nil(t, sender.Track(), "codec mismatched sender was not parked")
				require.NotContains(t, answerSDP, "subtrack", "answer advertises a track the subscriber cannot receive")
				require.Positive(t, h.handler.OnSubscribedTrackCodecUnmatchedCallCount())
				require.Equal(t, livekit.TrackID("subtrack"), h.handler.OnSubscribedTrackCodecUnmatchedArgsForCall(0))
			} else {
				require.NotNil(t, sender.Track(), "decodable sender was parked")
				require.Contains(t, answerSDP, "subtrack", "answer drops a track the subscriber can receive")
				require.Zero(t, h.handler.OnSubscribedTrackCodecUnmatchedCallCount())
			}
		})
	}
}

func TestRemoteDescriptionResourceLimits(t *testing.T) {
	media := func() *sdp.MediaDescription {
		return &sdp.MediaDescription{MediaName: sdp.MediaName{Formats: []string{"96"}}}
	}
	description := &sdp.SessionDescription{MediaDescriptions: []*sdp.MediaDescription{media()}}
	require.NoError(t, validateRemoteSDP(description))
	description.MediaDescriptions[0].MediaName.Formats = make([]string, limits.MaxSDPFormats+1)
	require.ErrorIs(t, validateRemoteSDP(description), ErrRemoteDescriptionLimit)
	description.MediaDescriptions[0] = media()
	description.MediaDescriptions[0].Attributes = make([]sdp.Attribute, limits.MaxSDPAttributesPerSection+1)
	require.ErrorIs(t, validateRemoteSDP(description), ErrRemoteDescriptionLimit)
	description.MediaDescriptions = make([]*sdp.MediaDescription, 1028)
	for i := range description.MediaDescriptions {
		description.MediaDescriptions[i] = media()
	}
	require.NoError(t, validateRemoteSDP(description))
	description.MediaDescriptions = make([]*sdp.MediaDescription, limits.MaxSDPMediaSections+1)
	require.ErrorIs(t, validateRemoteSDP(description), ErrRemoteDescriptionLimit)
	description.MediaDescriptions = []*sdp.MediaDescription{media()}
	for range limits.MaxICECandidates + 1 {
		description.MediaDescriptions[0].Attributes = append(description.MediaDescriptions[0].Attributes, sdp.Attribute{Key: "candidate", Value: "1 1 udp 1 192.0.2.1 5000 typ host"})
	}
	require.ErrorIs(t, validateRemoteSDP(description), ErrRemoteDescriptionLimit)
}

func newOneShotMediaSectionsOffer(t *testing.T, numMediaSections int) (*PCTransport, webrtc.SessionDescription) {
	t.Helper()
	codecs := []*livekit.Codec{{Mime: mime.MimeTypeVP8.String()}}
	tr, err := NewPCTransport(TransportParams{
		Config:               &WebRTCConfig{BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()},
		EnabledPublishCodecs: codecs, UseOneShotSignallingMode: true, Handler: &transportfakes.FakeHandler{},
	})
	require.NoError(t, err)
	t.Cleanup(tr.Close)
	var engine webrtc.MediaEngine
	require.NoError(t, registerCodecs(&engine, codecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&engine)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	for range numMediaSections {
		_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
		require.NoError(t, err)
	}
	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, client.SetLocalDescription(offer))
	return tr, offer
}

func TestICERestartRejectsFragmentExpansionBeforePatching(t *testing.T) {
	tr, offer := newOneShotMediaSectionsOffer(t, 32)
	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	_, _, err := tr.GetAnswer()
	require.NoError(t, err)
	before := tr.pc.CurrentRemoteDescription().SDP
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + tr.pc.GetTransceivers()[0].Mid() + "\r\na=ice-ufrag:restartUfrag\r\na=ice-pwd:restartPwd0123456789abcdef\r\n"
	address := strings.Repeat(strings.Repeat("a", 50)+".", 4) + "local"
	for i := range limits.MaxICECandidates {
		fragment += fmt.Sprintf("a=candidate:%d 1 udp 2122260223 %s 61764 typ host generation 0\r\n", i, address)
	}
	// Each input independently fits its limits; only their repeated expansion
	// exceeds the budget. It must be rejected before mutating the current offer.
	require.Less(t, len(fragment), limits.MaxRemoteSDPSize)
	parsed := &lksdp.SDPFragment{}
	require.NoError(t, parsed.Unmarshal(fragment))
	require.NoError(t, validateICEFragment(parsed))
	_, err = tr.HandleICERestartSDPFragment(fragment)
	require.ErrorIs(t, err, ErrRemoteDescriptionLimit)
	require.Equal(t, before, tr.pc.CurrentRemoteDescription().SDP)
}

func TestICERestartRepeatedCandidateExpansion(t *testing.T) {
	tr, offer := newOneShotMediaSectionsOffer(t, 32)
	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	_, _, err := tr.GetAnswer()
	require.NoError(t, err)
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + tr.pc.GetTransceivers()[0].Mid() + "\r\na=ice-ufrag:restartUfrag\r\na=ice-pwd:restartPwd0123456789abcdef\r\n"
	const numCandidates = 9
	for i := range numCandidates {
		fragment += fmt.Sprintf("a=candidate:%d 1 udp 2122260223 192.0.2.1 %d typ host\r\n", i, 5000+i)
	}
	_, err = tr.HandleICERestartSDPFragment(fragment)
	require.NoError(t, err)
	// Nine input candidates become 288 attributes across the 32 media sections.
	// Those internal copies must not prevent another valid restart.
	_, err = tr.HandleICERestartSDPFragment(strings.ReplaceAll(fragment, "restartUfrag", "secondUfrag"))
	require.NoError(t, err)

	// Input limits still apply after accepting expanded descriptions.
	before := tr.pc.CurrentRemoteDescription().SDP
	oversizedFragment := fragment + strings.Repeat("a=candidate:1 1 udp 1 192.0.2.1 6000 typ host\r\n", limits.MaxICECandidates-numCandidates+1)
	_, err = tr.HandleICERestartSDPFragment(oversizedFragment)
	require.ErrorIs(t, err, ErrInvalidSDPFragment)
	require.Equal(t, before, tr.pc.CurrentRemoteDescription().SDP)
}

func TestICERestartRejectsDuplicateCredentialExpansion(t *testing.T) {
	tr, offer := newOneShotMediaSectionsOffer(t, 1)
	parsedOffer, err := offer.Unmarshal()
	require.NoError(t, err)
	_, pwd, err := lksdp.ExtractICECredential(parsedOffer)
	require.NoError(t, err)
	for range 600 {
		parsedOffer.MediaDescriptions[0].Attributes = append(parsedOffer.MediaDescriptions[0].Attributes, sdp.Attribute{Key: "ice-pwd", Value: pwd})
	}
	encoded, err := parsedOffer.Marshal()
	require.NoError(t, err)
	offer.SDP = string(encoded)
	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	_, _, err = tr.GetAnswer()
	require.NoError(t, err)
	before := tr.pc.CurrentRemoteDescription().SDP
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + tr.pc.GetTransceivers()[0].Mid() + "\r\na=ice-ufrag:restartUfrag\r\na=ice-pwd:" + strings.Repeat("x", 4096) + "\r\n"
	// The coarse estimate fits, but replacing every duplicate password would
	// make the serialized description exceed the limit.
	require.Less(t, len(before)+len(fragment), limits.MaxRemoteSDPSize)
	_, err = tr.HandleICERestartSDPFragment(fragment)
	require.ErrorIs(t, err, ErrRemoteDescriptionLimit)
	require.Equal(t, before, tr.pc.CurrentRemoteDescription().SDP)
}

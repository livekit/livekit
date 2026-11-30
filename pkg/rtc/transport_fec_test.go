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
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/rtc/transport/transportfakes"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	protoCodecs "github.com/livekit/protocol/codecs"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

func TestFECPairsFromSDP(t *testing.T) {
	offer := `v=0
o=- 8541913762120318441 2 IN IP4 127.0.0.1
s=-
t=0 0
m=video 9 UDP/TLS/RTP/SAVPF 96 97 115
c=IN IP4 0.0.0.0
a=mid:0
a=sendonly
a=rtpmap:96 VP8/90000
a=rtpmap:97 rtx/90000
a=fmtp:97 apt=96
a=rtpmap:115 flexfec-03/90000
a=fmtp:115 repair-window=10000000
a=ssrc-group:FID 1111 2222
a=ssrc-group:FEC-FR 1111 3333
a=ssrc:1111 cname:test
a=ssrc:2222 cname:test
a=ssrc:3333 cname:test
`
	parsed := &sdp.SessionDescription{}
	require.NoError(t, parsed.Unmarshal([]byte(offer)))

	fecPairs := fecPairsFromSDP(parsed, logger.GetLogger())
	require.Len(t, fecPairs, 1)
	assert.Equal(t, uint32(1111), fecPairs[uint32(3333)])

	// FID pairs are not picked up as FEC
	rtxPairs := nonSimulcastRTXRepairsFromSDP(parsed, logger.GetLogger())
	require.Len(t, rtxPairs, 1)
	assert.Equal(t, uint32(1111), rtxPairs[uint32(2222)])
}

func TestFECPairsFromSDPNoGroups(t *testing.T) {
	offer := `v=0
o=- 8541913762120318441 2 IN IP4 127.0.0.1
s=-
t=0 0
m=video 9 UDP/TLS/RTP/SAVPF 96
c=IN IP4 0.0.0.0
a=mid:0
a=sendonly
a=rtpmap:96 VP8/90000
a=ssrc:1111 cname:test
`
	parsed := &sdp.SessionDescription{}
	require.NoError(t, parsed.Unmarshal([]byte(offer)))
	assert.Empty(t, fecPairsFromSDP(parsed, logger.GetLogger()))
}

func TestFECPairsFromSDPIgnoresMalformedGroups(t *testing.T) {
	description := &sdp.SessionDescription{
		MediaDescriptions: []*sdp.MediaDescription{{
			Attributes: []sdp.Attribute{
				{Key: sdp.AttrKeySSRCGroup},
				{Key: sdp.AttrKeySSRCGroup, Value: "FEC-FR 1111"},
				{Key: sdp.AttrKeySSRCGroup, Value: "FEC-FR invalid 3333"},
				{Key: sdp.AttrKeySSRCGroup, Value: "FEC-FR 1111 invalid"},
				{Key: sdp.AttrKeySSRCGroup, Value: "FEC-FR 1111 3333 4444"},
			},
		}},
	}

	require.NotPanics(t, func() {
		assert.Empty(t, fecPairsFromSDP(description, logger.GetLogger()))
	})
}

func TestFECPairsFromSDPHandlesWhitespace(t *testing.T) {
	description := &sdp.SessionDescription{
		MediaDescriptions: []*sdp.MediaDescription{{
			Attributes: []sdp.Attribute{{
				Key:   sdp.AttrKeySSRCGroup,
				Value: "  FEC-FR   1111\t3333  ",
			}},
		}},
	}

	assert.Equal(t, map[uint32]uint32{3333: 1111}, fecPairsFromSDP(description, logger.GetLogger()))
}

func TestFlexFECPayloadTypeDoesNotCollide(t *testing.T) {
	flexFECPayloadType := protoCodecs.FlexFEC03CodecParameters.PayloadType
	assert.LessOrEqual(t, flexFECPayloadType, webrtc.PayloadType(127))
	for _, codec := range protoCodecs.VideoCodecsParameters {
		assert.NotEqual(t, codec.PayloadType, flexFECPayloadType, codec.MimeType)
		assert.NotEqual(t, codec.PayloadType+1, flexFECPayloadType, codec.MimeType+" RTX")
	}
	for _, codec := range []webrtc.RTPCodecParameters{
		protoCodecs.OpusCodecParameters,
		protoCodecs.RedCodecParameters,
		protoCodecs.PCMUCodecParameters,
		protoCodecs.PCMACodecParameters,
	} {
		assert.NotEqual(t, codec.PayloadType, flexFECPayloadType, codec.MimeType)
	}
}

func TestMediaEngineRegistersFlexFEC(t *testing.T) {
	enabledCodecs := []*livekit.Codec{
		{Mime: "video/VP8"},
		{Mime: "video/rtx"},
	}

	for _, test := range []struct {
		name    string
		enabled bool
	}{
		{name: "disabled", enabled: false},
		{name: "enabled", enabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			me, err := createMediaEngine(enabledCodecs, DirectionConfig{
				FlexFEC: FlexFECDirectionConfig{
					Enabled: test.enabled,
				},
				RTCPFeedback: RTCPFeedbackConfig{
					Video: []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBTransportCC}},
				},
			}, false)
			require.NoError(t, err)

			pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(me)).NewPeerConnection(webrtc.Configuration{})
			require.NoError(t, err)
			defer pc.Close()
			_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo)
			require.NoError(t, err)
			offer, err := pc.CreateOffer(nil)
			require.NoError(t, err)

			flexFECParams := protoCodecs.FlexFEC03CodecParameters
			assert.Equal(t, "repair-window=10000000", flexFECParams.SDPFmtpLine)
			filtered := filterCodecs(
				[]webrtc.RTPCodecParameters{flexFECParams},
				enabledCodecs,
				RTCPFeedbackConfig{},
				false,
				test.enabled,
			)
			if test.enabled {
				require.Len(t, filtered, 1)
				assert.Equal(t, webrtc.MimeTypeFlexFEC03, filtered[0].MimeType)
				assert.Contains(t, offer.SDP, "a=rtpmap:115 flexfec-03/90000")
				assert.Contains(t, offer.SDP, "a=fmtp:115 repair-window=10000000")
			} else {
				assert.Empty(t, filtered)
				assert.NotContains(t, offer.SDP, "flexfec-03")
			}
		})
	}
}

func TestWebRTCConfigFlexFEC(t *testing.T) {
	newConfig := func(t *testing.T) *config.Config {
		t.Helper()
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.RTC.TCPPort = 0
		return conf
	}

	t.Run("defaults and publisher updates", func(t *testing.T) {
		conf := newConfig(t)
		conf.RTC.FlexFEC = config.FlexFECConfig{UpstreamEnabled: true}

		webRTCConfig, err := NewWebRTCConfig(conf)
		require.NoError(t, err)
		assert.Equal(t, FlexFECDirectionConfig{
			Enabled: true,
		}, webRTCConfig.Publisher.FlexFEC)
		assert.False(t, webRTCConfig.Subscriber.FlexFEC.Enabled)

		webRTCConfig.UpdatePublisherConfig(true)
		assert.True(t, webRTCConfig.Publisher.FlexFEC.Enabled)
	})
}

func TestWebRTCConfigSetFlexFEC(t *testing.T) {
	newConfig := func(t *testing.T, node config.FlexFECConfig) *WebRTCConfig {
		conf, err := config.NewConfig("", true, nil, nil)
		require.NoError(t, err)
		conf.RTC.TCPPort = 0
		conf.RTC.FlexFEC = node
		c, err := NewWebRTCConfig(conf)
		require.NoError(t, err)
		return c
	}

	session := config.FlexFECConfig{UpstreamEnabled: true, DownstreamEnabled: false}

	t.Run("before updates", func(t *testing.T) {
		c := newConfig(t, config.FlexFECConfig{UpstreamEnabled: false, DownstreamEnabled: true})
		c.SetFlexFEC(session)
		c.UpdatePublisherConfig(true)
		c.UpdateSubscriberConfig(config.CongestionControlConfig{UseSendSideBWE: true})

		require.Equal(t, session, c.FlexFEC())
		require.True(t, c.Publisher.FlexFEC.Enabled)
		require.False(t, c.Subscriber.FlexFEC.Enabled)
	})

	t.Run("after updates", func(t *testing.T) {
		c := newConfig(t, config.FlexFECConfig{UpstreamEnabled: false, DownstreamEnabled: true})
		c.UpdatePublisherConfig(false)
		c.UpdateSubscriberConfig(config.CongestionControlConfig{})
		c.SetFlexFEC(session)

		require.True(t, c.Publisher.FlexFEC.Enabled)
		require.False(t, c.Subscriber.FlexFEC.Enabled)
	})

	// the publisher's buffers use upstream repairs only if the session enables
	// upstream, whatever the node config and whichever call comes first
	for _, tc := range []struct {
		name    string
		node    bool
		session bool
		first   string
	}{
		{"session enables, factory first", false, true, "factory"},
		{"session enables, FlexFEC first", false, true, "flexfec"},
		{"session disables, factory first", true, false, "factory"},
		{"session disables, FlexFEC first", true, false, "flexfec"},
	} {
		t.Run("buffer factory: "+tc.name, func(t *testing.T) {
			c := newConfig(t, config.FlexFECConfig{UpstreamEnabled: tc.node})
			factory := buffer.NewFactoryOfBufferFactory(500, 200).WithFlexFEC(tc.node).CreateBufferFactory()
			session := config.FlexFECConfig{UpstreamEnabled: tc.session}
			if tc.first == "factory" {
				c.SetBufferFactory(factory)
				c.SetFlexFEC(session)
			} else {
				c.SetFlexFEC(session)
				c.SetBufferFactory(factory)
			}
			require.Equal(t, tc.session, factory.IsFlexFECEnabled())
			require.Equal(t, tc.session, c.Publisher.FlexFEC.Enabled)
		})
	}

	t.Run("buffer factory follows node config without a session override", func(t *testing.T) {
		c := newConfig(t, config.FlexFECConfig{UpstreamEnabled: true})
		factory := buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()
		c.SetBufferFactory(factory)
		require.True(t, factory.IsFlexFECEnabled())
	})

	t.Run("copy keeps node settings", func(t *testing.T) {
		node := config.FlexFECConfig{UpstreamEnabled: false, DownstreamEnabled: true}
		c := newConfig(t, node)
		sessionConf := *c
		sessionConf.SetFlexFEC(session)
		sessionConf.UpdatePublisherConfig(true)

		require.Equal(t, node, c.FlexFEC())
		require.False(t, c.Publisher.FlexFEC.Enabled)
		require.True(t, c.Subscriber.FlexFEC.Enabled)
	})
}

func TestWebRTCConfigDownstreamFlexFEC(t *testing.T) {
	for _, upstream := range []bool{false, true} {
		for _, downstream := range []bool{false, true} {
			conf, err := config.NewConfig("", true, nil, nil)
			require.NoError(t, err)
			conf.RTC.TCPPort = 0
			conf.RTC.FlexFEC = config.FlexFECConfig{UpstreamEnabled: upstream, DownstreamEnabled: downstream}
			c, err := NewWebRTCConfig(conf)
			require.NoError(t, err)
			for _, twcc := range []bool{false, true} {
				c.UpdateSubscriberConfig(config.CongestionControlConfig{UseSendSideBWE: twcc})
				c.UpdatePublisherConfig(true)
				require.Equal(t, upstream, c.Publisher.FlexFEC.Enabled)
				require.Equal(t, downstream, c.Subscriber.FlexFEC.Enabled)
			}
		}
	}
}

func TestSinglePCDownstreamFlexFEC(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: "video/VP8"}, {Mime: "video/rtx"}}
	for _, direction := range []webrtc.RTPTransceiverDirection{webrtc.RTPTransceiverDirectionSendonly, webrtc.RTPTransceiverDirectionSendrecv, webrtc.RTPTransceiverDirectionRecvonly} {
		t.Run(direction.String(), func(t *testing.T) {
			conf := &WebRTCConfig{Subscriber: DirectionConfig{FlexFEC: FlexFECDirectionConfig{Enabled: true}}}
			server, err := NewPCTransport(TransportParams{
				Config: conf, IsSendSide: true, Handler: &transportfakes.FakeHandler{},
				EnabledPublishCodecs: codecs, EnabledSubscribeCodecs: codecs,
			})
			require.NoError(t, err)
			defer server.Close()
			tr, err := server.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: direction})
			require.NoError(t, err)
			if direction != webrtc.RTPTransceiverDirectionRecvonly {
				server.queueOrConfigureSender(tr, codecs, RTCPFeedbackConfig{}, false, true)
				require.Len(t, server.sendersPendingConfig, 1)
				require.True(t, server.sendersPendingConfig[0].enableFlexFEC)
				configureSender(server.sendersPendingConfig[0], nil)
			}
			if direction == webrtc.RTPTransceiverDirectionRecvonly {
				// receiver codecs are only restricted once negotiation assigned a mid
				require.NoError(t, tr.SetMid("0"))
			}
			server.restrictReceiverCodecsToPublishList()
			offer, err := server.pc.CreateOffer(nil)
			require.NoError(t, err)
			if direction == webrtc.RTPTransceiverDirectionRecvonly {
				require.NotContains(t, offer.SDP, "flexfec-03")
			} else {
				require.Contains(t, offer.SDP, "flexfec-03/90000")
				require.Contains(t, offer.SDP, "ssrc-group:FEC-FR")
			}
		})
	}
}

func TestSinglePCUpstreamFlexFECWithSubscription(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: "video/VP8"}, {Mime: "video/rtx"}}
	conf := &WebRTCConfig{Publisher: DirectionConfig{FlexFEC: FlexFECDirectionConfig{Enabled: true}}}
	server, err := NewPCTransport(TransportParams{
		Config: conf, DirectionConfig: conf.Publisher, IsSendSide: true,
		Handler:              &transportfakes.FakeHandler{},
		EnabledPublishCodecs: codecs, EnabledSubscribeCodecs: codecs,
	})
	require.NoError(t, err)
	defer server.Close()
	tr, err := server.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
	require.NoError(t, err)
	server.queueOrConfigureSender(tr, codecs, RTCPFeedbackConfig{}, false, true)
	require.Len(t, server.sendersPendingConfig, 1)
	configureSender(server.sendersPendingConfig[0], nil)
	server.restrictReceiverCodecsToPublishList()
	offer, err := server.pc.CreateOffer(nil)
	require.NoError(t, err)
	require.Contains(t, offer.SDP, "flexfec-03/90000", "subscribing on a shared m-section must retain upstream FEC when downstream FEC is disabled")
}

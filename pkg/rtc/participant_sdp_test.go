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
	"runtime"
	"strings"
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
)

func newParticipantWithOpusOffer(t *testing.T, cid string, features ...livekit.AudioTrackFeature) *ParticipantImpl {
	p := newParticipantForTest("test")
	p.AddTrack(&livekit.AddTrackRequest{Cid: cid, Name: "mic", Type: livekit.TrackType_AUDIO, AudioFeatures: features})
	offer := &sdp.SessionDescription{}
	require.NoError(t, offer.UnmarshalString(strings.Join([]string{
		"v=0",
		"o=- 0 0 IN IP4 127.0.0.1",
		"s=-",
		"t=0 0",
		"m=audio 9 UDP/TLS/RTP/SAVPF 111",
		"c=IN IP4 0.0.0.0",
		"a=mid:0",
		"a=msid:- " + cid,
		"a=sendonly",
		"a=rtpmap:111 opus/48000/2",
		"a=fmtp:111 minptime=10;stereo=1;useinbandfec=1",
		"",
	}, "\r\n")))
	p.TransportManager.publisher.setRemoteOfferParsed(webrtc.SDPTypeOffer, offer)
	return p
}

// the opus fmtp of the configured answer as pion parses it, payload type included, or "" when the line was dropped
func publisherAnswerFmtp(t *testing.T, p *ParticipantImpl, answerFmtp string) string {
	answer := p.configurePublisherAnswer(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP: strings.Join([]string{
			"v=0",
			"o=- 0 0 IN IP4 127.0.0.1",
			"s=-",
			"t=0 0",
			"m=audio 9 UDP/TLS/RTP/SAVPF 111",
			"c=IN IP4 0.0.0.0",
			"a=mid:0",
			"a=recvonly",
			"a=rtpmap:111 opus/48000/2",
			"a=fmtp:111 " + answerFmtp,
			"",
		}, "\r\n"),
	})
	parsed, err := answer.Unmarshal()
	require.NoError(t, err)
	fmtp, _ := parsed.MediaDescriptions[0].Attribute("fmtp")
	return fmtp
}

// opus at 11 prefixes RED's 111, and RED's fmtp must not go through the opus rewrite
func TestConfigurePublisherAnswerMatchesOpusPayloadTypeExactly(t *testing.T) {
	p := newParticipantWithOpusOffer(t, "C")
	answer := p.configurePublisherAnswer(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP: strings.Join([]string{
			"v=0",
			"o=- 0 0 IN IP4 127.0.0.1",
			"s=-",
			"t=0 0",
			"m=audio 9 UDP/TLS/RTP/SAVPF 11 111",
			"c=IN IP4 0.0.0.0",
			"a=mid:0",
			"a=recvonly",
			"a=rtpmap:11 opus/48000/2",
			"a=fmtp:11 useinbandfec=1",
			"a=rtpmap:111 red/48000/2",
			"a=fmtp:111 11/11",
			"",
		}, "\r\n"),
	})
	parsed, err := answer.Unmarshal()
	require.NoError(t, err)
	var attrs []string
	for _, attr := range parsed.MediaDescriptions[0].Attributes {
		attrs = append(attrs, attr.String())
	}
	require.Equal(t, []string{
		"mid:0",
		"recvonly",
		"rtpmap:11 opus/48000/2",
		"fmtp:11 useinbandfec=1;usedtx=1",
		"rtpmap:111 red/48000/2",
		"fmtp:111 11/11",
	}, attrs)
}

func TestConfigurePublisherAnswerWhileTrackMovesToPublished(t *testing.T) {
	const cid = "C"
	p := newParticipantWithOpusOffer(t, cid)

	done := make(chan struct{})
	started := false
	decoy := &typesfakes.FakeLocalMediaTrack{}
	decoy.IsOpenReturns(true)
	decoy.HasSdpCidCalls(func(string) bool {
		if started {
			return false
		}
		started = true
		go func() {
			defer close(done)
			p.pendingTracksLock.RWMutex.Lock()
			defer p.pendingTracksLock.RWMutex.Unlock()
			signalCid, ti, _, _, _ := p.getPendingTrack(cid, livekit.TrackType_AUDIO, true)
			p.addMediaTrack(signalCid, ti)
		}()
		// a failed TryRLock means the mover holds the lock or is queued, and a queued writer blocks later readers
		for {
			select {
			case <-done:
				return false
			default:
			}
			if !p.pendingTracksLock.RWMutex.TryRLock() {
				return false
			}
			p.pendingTracksLock.RWMutex.RUnlock()
			runtime.Gosched()
		}
	})
	p.UpTrackManager.AddPublishedTrack(decoy)

	fmtp := publisherAnswerFmtp(t, p, "minptime=10;stereo=1;useinbandfec=1")
	<-done
	require.NotContains(t, fmtp, "stereo=1")
	require.Contains(t, fmtp, "usedtx=1")
}

func TestConfigurePublisherAnswerRewritesOpusFmtpByKey(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []livekit.AudioTrackFeature
		fmtp     string
		want     string
	}{
		{
			name: "leading stereo is dropped",
			fmtp: "stereo=1;useinbandfec=1",
			want: "111 useinbandfec=1;usedtx=1",
		},
		{
			name:     "params keep their order",
			features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
			fmtp:     "minptime=10;useinbandfec=1",
			want:     "111 minptime=10;useinbandfec=1;usedtx=1;stereo=1;maxaveragebitrate=510000",
		},
		{
			name:     "upper-case stereo and an existing maxaveragebitrate are replaced",
			features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO},
			fmtp:     "STEREO=1;maxaveragebitrate=64000;useinbandfec=1",
			want:     "111 useinbandfec=1;usedtx=1;stereo=1;maxaveragebitrate=510000",
		},
		{
			name:     "no params kept drops the fmtp line",
			features: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_NO_DTX},
			fmtp:     "stereo=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newParticipantWithOpusOffer(t, "C", tc.features...)
			require.Equal(t, tc.want, publisherAnswerFmtp(t, p, tc.fmtp))
		})
	}
}

func TestConfigurePublisherAnswerSimulcastOfSVCTrack(t *testing.T) {
	const svc = livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM
	const simulcast = livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM
	testCases := []struct {
		name           string
		browser        string
		browserVersion string
		vp9Mode        livekit.VideoLayer_Mode
		vp9Simulcast   bool
	}{
		{"webkit that offers svc as simulcast", "Safari", "27.2", svc, false},
		{"webkit on ios", "Mobile Safari", "27.2.1", svc, false},
		{"older webkit", "Safari", "27.1", svc, true},
		{"other browser", "Chrome", "150.0", svc, true},
		{"vp9 published as simulcast", "Safari", "27.2", simulcast, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			p := newParticipantForTest("test")
			p.params.ClientInfo = ClientInfo{ClientInfo: &livekit.ClientInfo{
				Sdk: livekit.ClientInfo_JS, Browser: tc.browser, BrowserVersion: tc.browserVersion,
			}}
			p.AddTrack(&livekit.AddTrackRequest{
				Cid:  "primary",
				Type: livekit.TrackType_VIDEO,
				SimulcastCodecs: []*livekit.SimulcastCodec{
					{Codec: "vp9", Cid: "primary", VideoLayerMode: tc.vp9Mode},
					{Codec: "vp8", Cid: "backup"},
				},
			})
			section := func(mid, cid, direction string) []string {
				lines := []string{"m=video 9 UDP/TLS/RTP/SAVPF 96", "c=IN IP4 0.0.0.0", "a=mid:" + mid}
				if cid != "" {
					lines = append(lines, "a=msid:- "+cid)
				}
				return append(lines, "a=rtpmap:96 VP9/90000",
					"a=rid:f "+direction, "a=rid:h "+direction, "a=rid:q "+direction, "a=simulcast:"+direction+" f;h;q")
			}
			description := func(sections ...[]string) string {
				lines := []string{"v=0", "o=- 0 0 IN IP4 127.0.0.1", "s=-", "t=0 0"}
				for _, s := range sections {
					lines = append(lines, s...)
				}
				return strings.Join(append(lines, ""), "\r\n")
			}
			offer := &sdp.SessionDescription{}
			require.NoError(t, offer.UnmarshalString(description(section("0", "primary", "send"), section("1", "backup", "send"))))
			p.TransportManager.publisher.setRemoteOfferParsed(webrtc.SDPTypeOffer, offer)

			answer := p.configurePublisherAnswer(webrtc.SessionDescription{
				Type: webrtc.SDPTypeAnswer,
				SDP:  description(section("0", "", "recv"), section("1", "", "recv")),
			})
			parsed, err := answer.Unmarshal()
			require.NoError(t, err)
			for i, want := range []bool{tc.vp9Simulcast, true} {
				for _, key := range []string{"simulcast", "rid"} {
					_, ok := parsed.MediaDescriptions[i].Attribute(key)
					require.Equal(t, want, ok, "section %d %s", i, key)
				}
			}
		})
	}
}

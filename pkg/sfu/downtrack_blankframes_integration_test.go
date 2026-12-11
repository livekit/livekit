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

package sfu_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	"github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/livekit/protocol/logger"

	. "github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/pacer"
	"github.com/livekit/livekit-server/pkg/sfu/sfufakes"
	"github.com/livekit/livekit-server/pkg/sfu/testutils"
	"github.com/livekit/livekit-server/pkg/testutils/vnettest"
)

// TestDownTrackBlankVideoFramesOnClose closes a video DownTrack with flush and
// checks on the wire whether the subscriber receives blank key frames.
func TestDownTrackBlankVideoFramesOnClose(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{"sent by default", false},
		{"not sent when disabled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := vnettest.NewHosts(t)
			factory := buffer.NewFactoryOfBufferFactory(500, 500).CreateBufferFactory()
			p := pacer.NewPassThrough(logger.GetLogger(), newNullBWE())
			t.Cleanup(p.Stop)

			meCfg := vnettest.MediaEngineConfig{Video: true}
			sender := vnettest.NewPeerConnection(t, vnettest.PCConfig{Net: h.OfferNet, MediaEngine: meCfg, BufferFactory: factory.GetOrNew})
			sub := vnettest.NewPeerConnection(t, vnettest.PCConfig{Net: h.AnswerNet, MediaEngine: meCfg, BufferFactory: factory.GetOrNew})
			capture := captureTrack(sub)

			dt, err := NewDownTrack(DownTrackParams{
				Codecs:                  []webrtc.RTPCodecParameters{vp8CodecParams},
				Receiver:                newFakeTrackReceiver(vp8CodecParams),
				BufferFactory:           factory,
				Pacer:                   p,
				Logger:                  logger.GetLogger(),
				Listener:                &sfufakes.FakeDownTrackListener{},
				StreamID:                "fake-stream",
				SubID:                   "fake-sub",
				MaxTrack:                500,
				DisableBlankVideoFrames: tc.disabled,
			})
			require.NoError(t, err)

			tr, err := sender.AddTransceiverFromTrack(dt, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
			require.NoError(t, err)
			dt.SetTransceiver(tr)

			vnettest.SignalPair(t, sender, sub)
			dt.SetConnected()
			require.Eventually(t, dt.IsWritableForTest, 10*time.Second, 20*time.Millisecond, "downtrack did not become writable")
			dt.ForceForwardLayerForTest(buffer.VideoLayer{Spatial: 0, Temporal: 0})

			const numFrames = 5
			for i := 0; i < numFrames; i++ {
				ep, err := testutils.GetTestExtPacketVP8(&testutils.TestExtPacketParams{
					SequenceNumber: uint16(6000 + i),
					Timestamp:      uint32(270000 + i*3000),
					SSRC:           0x44444444,
					PayloadType:    96,
					PayloadSize:    100,
					IsKeyFrame:     true,
					Marker:         true,
				}, &codec.VP8{FirstByte: 0x10, S: true, PictureID: uint16(i + 1), IsKeyFrame: true})
				require.NoError(t, err)
				require.EqualValues(t, 1, dt.WriteRTP(ep, 0), "frame %d should be forwarded", i)
			}
			require.Eventually(t, func() bool {
				return capture.count() >= numFrames
			}, 10*time.Second, 20*time.Millisecond, "expected all forwarded media packets to arrive")

			dt.CloseWithFlush(true, true)

			blankFrames := func() int {
				n := 0
				for _, pkt := range capture.all() {
					if bytes.Contains(pkt.Payload, VP8KeyFrame8x8) {
						n++
					}
				}
				return n
			}
			if tc.disabled {
				require.Never(t, func() bool {
					return blankFrames() > 0
				}, 500*time.Millisecond, 20*time.Millisecond, "subscriber received blank frames")
				require.Equal(t, numFrames, capture.count(), "only forwarded media should arrive")
			} else {
				require.Eventually(t, func() bool {
					return blankFrames() > 0
				}, 10*time.Second, 20*time.Millisecond, "subscriber did not receive blank frames")
			}
		})
	}
}

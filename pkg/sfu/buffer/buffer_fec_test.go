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

package buffer

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	pionflexfec "github.com/pion/interceptor/pkg/flexfec"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/transport/v5/packetio"
	"github.com/pion/webrtc/v4"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/sfu/testutils/rtptest"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/mediatransportutil/pkg/twcc"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/mono"
)

const (
	fecTestMediaSSRC = uint32(0x11111111)
	fecTestFECSSRC   = uint32(0x22222222)
	fecTestFECPT     = uint8(115)
)

var flexFECCodec = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType:    webrtc.MimeTypeFlexFEC03,
		ClockRate:   90000,
		SDPFmtpLine: "repair-window=10000000",
	},
	PayloadType: webrtc.PayloadType(fecTestFECPT),
}

func bindFECTestBuffer(t *testing.T, buff interface {
	Bind(webrtc.RTPParameters, webrtc.RTPCodecCapability, int) error
}) {
	t.Helper()
	require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
	require.NoError(t, buff.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{vp8Codec, flexFECCodec},
	}, vp8Codec.RTPCodecCapability, 0))
}

func fecUpstreamCounters(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := promclient.DefaultGatherer.Gather()
	require.NoError(t, err)
	counters := make(map[string]float64)
	for _, family := range families {
		if family.GetName() != "livekit_fec_total" && family.GetName() != "livekit_fec_bytes" {
			continue
		}
		for _, metric := range family.Metric {
			var direction, kind string
			for _, label := range metric.Label {
				switch label.GetName() {
				case "direction":
					direction = label.GetValue()
				case "type":
					kind = label.GetValue()
				}
			}
			if direction == "incoming" {
				counters[family.GetName()+"/"+kind] += metric.GetCounter().GetValue()
			}
		}
	}
	return counters
}

func writePacket(t *testing.T, buff *Buffer, pkt *rtp.Packet) {
	t.Helper()
	raw, err := pkt.Marshal()
	require.NoError(t, err)
	_, err = buff.Write(raw)
	require.NoError(t, err)
}

// readExtSequenceNumbers drains count ExtPackets and returns sequence number
// -> extended sequence number of everything seen.
func readExtSequenceNumbers(t *testing.T, buff *Buffer, count int) map[uint16]uint64 {
	t.Helper()
	seen := make(map[uint16]uint64, count)
	var buf [1500]byte
	for i := 0; i < count; i++ {
		extPkt, err := buff.ReadExtended(buf[:])
		require.NoError(t, err)
		require.NotNil(t, extPkt)
		seen[extPkt.Packet.SequenceNumber] = extPkt.ExtSequenceNumber
	}
	return seen
}

// requireRecoveredInBucket asserts that the dropped packet was placed into
// the buffer's bucket (where downstream NACKs are served from), matching the
// behavior of RTX repaired packets.
func requireRecoveredInBucket(t *testing.T, buff *Buffer, dropped *rtp.Packet, extSNBySN map[uint16]uint64, refSN uint16) {
	t.Helper()
	refExtSN, ok := extSNBySN[refSN]
	require.True(t, ok, "reference sequence number %d not seen", refSN)
	droppedExtSN := refExtSN + uint64(dropped.SequenceNumber-refSN)

	var buf [1500]byte
	n, err := buff.GetPacket(buf[:], droppedExtSN)
	require.NoError(t, err, "recovered packet not found in bucket")

	var pkt rtp.Packet
	require.NoError(t, pkt.Unmarshal(buf[:n]))
	require.Equal(t, dropped.SequenceNumber, pkt.SequenceNumber)
	assert.Equal(t, dropped.Timestamp, pkt.Timestamp)
	assert.Equal(t, dropped.Payload, pkt.Payload)
}

func TestBufferFECPendingPacketLimit(t *testing.T) {
	makeRepairPacket := func(sequenceNumber uint16) rtp.Packet {
		return rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    fecTestFECPT,
				SequenceNumber: sequenceNumber,
				SSRC:           fecTestFECSSRC,
			},
			Payload: make([]byte, 1200),
		}
	}
	writeRepairPackets := func(t *testing.T, buff *Buffer, count int) {
		t.Helper()
		for i := range count {
			packet := makeRepairPacket(uint16(i))
			writePacket(t, buff, &packet)
		}
	}
	assertRetainedTail := func(t *testing.T, buff *Buffer, total int) {
		t.Helper()
		require.Len(t, buff.pPackets, maxPendingFECRepairPackets)

		var first, last rtp.Packet
		require.NoError(t, first.Unmarshal(buff.pPackets[0].packet))
		require.NoError(t, last.Unmarshal(buff.pPackets[len(buff.pPackets)-1].packet))
		assert.EqualValues(t, total-maxPendingFECRepairPackets, first.SequenceNumber)
		assert.EqualValues(t, total-1, last.SequenceNumber)
	}

	const packetCount = maxPendingFECRepairPackets + 50
	t.Run("pair declared before repair stream", func(t *testing.T) {
		factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
		factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
		fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)

		writeRepairPackets(t, fecBuff, packetCount)
		assertRetainedTail(t, fecBuff, packetCount)
	})

	t.Run("pair declared after repair packets", func(t *testing.T) {
		factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
		fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
		writeRepairPackets(t, fecBuff, packetCount)
		require.Len(t, fecBuff.pPackets, packetCount)

		factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
		assertRetainedTail(t, fecBuff, packetCount)
		assert.LessOrEqual(t, cap(fecBuff.pPackets), maxPendingFECRepairPackets)
	})
}

func TestBufferFECRecoversDroppedPacket(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	bindFECTestBuffer(t, primary)
	metricsBefore := fecUpstreamCounters(t)

	media := rtptest.GenerateVP8Packets(100, 10, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	encoder := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC)
	fecPackets := encoder.EncodeFec(media, 2)
	require.NotEmpty(t, fecPackets)

	const droppedIdx = 3
	for i := range media {
		if i == droppedIdx {
			continue
		}
		writePacket(t, primary, &media[i])
	}
	for i := range fecPackets {
		writePacket(t, fecBuff, &fecPackets[i])
	}

	stats := primary.FECDecoderStats()
	assert.EqualValues(t, len(fecPackets), stats.FECPacketsReceived)
	assert.EqualValues(t, 1, stats.PacketsRecovered)
	assert.EqualValues(t, 0, stats.FECPacketsDiscarded)

	fecPayloadBytes := 0
	for i := range fecPackets {
		fecPayloadBytes += len(fecPackets[i].Payload)
	}
	rtpStats := primary.GetStats()
	require.NotNil(t, rtpStats)
	assert.EqualValues(t, len(fecPackets), rtpStats.FecPackets)
	assert.EqualValues(t, fecPayloadBytes, rtpStats.FecBytes)
	assert.EqualValues(t, 0, rtpStats.FecPacketsDiscarded)
	assert.EqualValues(t, 1, rtpStats.FecPacketsRecovered)
	metricsAfter := fecUpstreamCounters(t)
	assert.EqualValues(t, len(fecPackets), metricsAfter["livekit_fec_total/received"]-metricsBefore["livekit_fec_total/received"])
	assert.EqualValues(t, 1, metricsAfter["livekit_fec_total/recovered"]-metricsBefore["livekit_fec_total/recovered"])
	assert.EqualValues(t, fecPayloadBytes, metricsAfter["livekit_fec_bytes/received"]-metricsBefore["livekit_fec_bytes/received"])

	// the 9 received packets flow through the ext packet pipeline, the
	// recovered one fills the bucket like an RTX repair
	extSNBySN := readExtSequenceNumbers(t, primary, len(media)-1)
	requireRecoveredInBucket(t, primary, &media[droppedIdx], extSNBySN, media[0].SequenceNumber)
}

func TestBufferFECRecoversEncryptedPayload(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	bindFECTestBuffer(t, primary)

	block, err := aes.NewCipher([]byte("flexfec-e2ee-key"))
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)

	media := rtptest.GenerateVP8Packets(120, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	plaintexts := make([][]byte, len(media))
	for i := range media {
		plaintexts[i] = append([]byte("encrypted-video-frame-"), byte(i))
		nonce := make([]byte, aead.NonceSize())
		binary.BigEndian.PutUint64(nonce[len(nonce)-8:], uint64(media[i].SequenceNumber))
		// E2EE encrypts the encoded frame before RTP packetization. The VP8
		// payload descriptor remains clear while the frame bytes are opaque to
		// the SFU and authenticated end-to-end.
		media[i].Payload = append([]byte{0x10}, aead.Seal(nil, nonce, plaintexts[i], nil)...)
	}

	fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media, 1)
	require.Len(t, fecPackets, 1)

	const droppedIdx = 2
	for i := range media {
		if i != droppedIdx {
			writePacket(t, primary, &media[i])
		}
	}
	writePacket(t, fecBuff, &fecPackets[0])

	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)
	extSNBySN := readExtSequenceNumbers(t, primary, len(media)-1)
	requireRecoveredInBucket(t, primary, &media[droppedIdx], extSNBySN, media[0].SequenceNumber)

	refExtSN := extSNBySN[media[0].SequenceNumber]
	droppedExtSN := refExtSN + uint64(media[droppedIdx].SequenceNumber-media[0].SequenceNumber)
	var raw [1500]byte
	n, err := primary.GetPacket(raw[:], droppedExtSN)
	require.NoError(t, err)
	var recovered rtp.Packet
	require.NoError(t, recovered.Unmarshal(raw[:n]))

	nonce := make([]byte, aead.NonceSize())
	binary.BigEndian.PutUint64(nonce[len(nonce)-8:], uint64(recovered.SequenceNumber))
	decrypted, err := aead.Open(nil, nonce, recovered.Payload[1:], nil)
	require.NoError(t, err, "FlexFEC recovery must preserve authenticated ciphertext byte-for-byte")
	assert.Equal(t, plaintexts[droppedIdx], decrypted)
}

// libwebrtc generates FEC before it writes abs-send-time and the transport-wide
// sequence number, so FEC covers them as zeros. The buffer must give their
// negotiated IDs to the decoder. The first packet has two-byte extension
// headers, as a key frame with a large dependency descriptor has, so recovery
// without zeroing corrupts the other extension of the dropped packet.
func TestBufferFECZeroesMutableExtensions(t *testing.T) {
	const (
		absSendTimeExtID = 2
		transportCCExtID = 4
		otherExtID       = 7
		droppedIdx       = 2
	)
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
	require.NoError(t, primary.Bind(webrtc.RTPParameters{
		HeaderExtensions: []webrtc.RTPHeaderExtensionParameter{
			{URI: sdp.ABSSendTimeURI, ID: absSendTimeExtID},
			{URI: sdp.TransportCCURI, ID: transportCCExtID},
		},
		Codecs: []webrtc.RTPCodecParameters{vp8Codec, flexFECCodec},
	}, vp8Codec.RTPCodecCapability, 0))

	protected := rtptest.GenerateVP8Packets(120, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	received := rtptest.GenerateVP8Packets(120, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	for i := range protected {
		other := []byte{byte(i), 0x01, 0x02}
		if i == 0 {
			other = make([]byte, 20)
		}
		for _, p := range []*rtp.Packet{&protected[i], &received[i]} {
			if i == 0 {
				p.Extension = true
				p.ExtensionProfile = rtp.ExtensionProfileTwoByte
			}
			require.NoError(t, p.SetExtension(absSendTimeExtID, []byte{0, 0, 0}))
			require.NoError(t, p.SetExtension(transportCCExtID, []byte{0, 0}))
			require.NoError(t, p.SetExtension(otherExtID, other))
		}
		require.NoError(t, received[i].SetExtension(absSendTimeExtID, []byte{0xA0 + byte(i), 0xB0, 0xC0}))
		require.NoError(t, received[i].SetExtension(transportCCExtID, []byte{0x10, 0x80 + byte(i)}))
	}
	fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(protected, 1)
	require.Len(t, fecPackets, 1)

	for i := range received {
		if i != droppedIdx {
			writePacket(t, primary, &received[i])
		}
	}
	writePacket(t, fecBuff, &fecPackets[0])
	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)

	extSNBySN := readExtSequenceNumbers(t, primary, len(received)-1)
	droppedExtSN := extSNBySN[received[0].SequenceNumber] + droppedIdx
	var raw [1500]byte
	n, err := primary.GetPacket(raw[:], droppedExtSN)
	require.NoError(t, err)
	expectedRaw, err := protected[droppedIdx].Marshal()
	require.NoError(t, err)
	assert.Equal(t, expectedRaw, raw[:n])
}

func TestBufferBaseFECRecovery(t *testing.T) {
	for _, test := range []struct {
		name        string
		pairOnBind  bool
		lateMedia   bool
		lateRTX     bool
		parsePacket bool
	}{
		{name: "paired before bind", pairOnBind: true},
		{name: "paired after bind"},
		{name: "late media", lateMedia: true, parsePacket: true},
		{name: "late RTX", lateMedia: true, lateRTX: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := NewBufferBase(BufferBaseParams{
				SSRC:         fecTestMediaSSRC,
				MaxVideoPkts: 500,
				MaxAudioPkts: 200,

				IsFlexFECEnabled: true,
			})
			t.Cleanup(func() { base.CloseWithReason("test") })
			if test.pairOnBind {
				base.SetFECSSRC(fecTestFECSSRC)
				require.Nil(t, base.fecDecoder)
			}
			bindFECTestBuffer(t, base)
			if !test.pairOnBind {
				base.SetFECSSRC(fecTestFECSSRC)
			}
			require.NotNil(t, base.fecDecoder)

			media := rtptest.GenerateVP8Packets(150, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
			fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media, 1)
			require.Len(t, fecPackets, 1)

			ingest := func(pkt *rtp.Packet, isRTX bool) {
				raw, err := pkt.Marshal()
				require.NoError(t, err)
				parsed := pkt
				if test.parsePacket {
					parsed = nil
				}
				_, _, err = base.HandleIncomingPacket(raw, parsed, mono.UnixNano(), false, isRTX, nil, 0)
				require.NoError(t, err)
			}
			for i := range media {
				if i != 2 && (i != 3 || !test.lateMedia) {
					ingest(&media[i], false)
				}
			}
			base.HandleFECPacket(&fecPackets[0], mono.UnixNano())
			if test.lateMedia {
				require.Zero(t, base.FECDecoderStats().PacketsRecovered)
				ingest(&media[3], test.lateRTX)
			}

			stats := base.GetStats()
			require.EqualValues(t, 1, stats.FecPackets)
			require.EqualValues(t, len(fecPackets[0].Payload), stats.FecBytes)
			require.EqualValues(t, 1, stats.FecPacketsRecovered)
			require.EqualValues(t, 1, base.FECDecoderStats().PacketsRecovered)
			require.Empty(t, base.GetNACKPairs())

			var raw [1500]byte
			n, err := base.GetPacket(raw[:], uint64(media[2].SequenceNumber))
			require.NoError(t, err)
			var recovered rtp.Packet
			require.NoError(t, recovered.Unmarshal(raw[:n]))
			assert.Equal(t, media[2].Header, recovered.Header)
			assert.Equal(t, media[2].Payload, recovered.Payload)
			assert.Equal(t, len(media), base.extPackets.Len())
		})
	}
}

func TestBufferFECPairAfterPackets(t *testing.T) {
	// FEC packets arriving before the ssrc-group is known are queued as
	// pending and replayed when the pair is established. Protected media is
	// recovered from the primary packet bucket even when pairing is late.
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	bindFECTestBuffer(t, primary)

	encoder := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC)
	media := rtptest.GenerateVP8Packets(200, 10, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	fecPackets := encoder.EncodeFec(media, 2)
	require.NotEmpty(t, fecPackets)

	const firstDroppedIdx = 5
	for i := range media {
		if i == firstDroppedIdx {
			continue
		}
		writePacket(t, primary, &media[i])
	}

	// fec buffer created by first packet arrival, before the pair is declared
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	for i := range fecPackets {
		writePacket(t, fecBuff, &fecPackets[i])
	}

	stats := primary.FECDecoderStats()
	require.EqualValues(t, 0, stats.FECPacketsReceived)

	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	// Pending FEC is replayed and can use media already in the primary bucket.
	stats = primary.FECDecoderStats()
	assert.EqualValues(t, len(fecPackets), stats.FECPacketsReceived)
	assert.EqualValues(t, 1, stats.PacketsRecovered)

	// the next window recovers normally
	media2 := rtptest.GenerateVP8Packets(210, 10, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	fecPackets2 := encoder.EncodeFec(media2, 2)
	require.NotEmpty(t, fecPackets2)

	const droppedIdx = 4
	for i := range media2 {
		if i == droppedIdx {
			continue
		}
		writePacket(t, primary, &media2[i])
	}
	for i := range fecPackets2 {
		writePacket(t, fecBuff, &fecPackets2[i])
	}

	stats = primary.FECDecoderStats()
	assert.EqualValues(t, 2, stats.PacketsRecovered)

	extSNBySN := readExtSequenceNumbers(t, primary, len(media)-1+len(media2)-1)
	requireRecoveredInBucket(t, primary, &media[firstDroppedIdx], extSNBySN, media[0].SequenceNumber)
	requireRecoveredInBucket(t, primary, &media2[droppedIdx], extSNBySN, media2[0].SequenceNumber)
}

func TestBufferFECCoupledBeforeBuffersExist(t *testing.T) {
	// pair declared first (from SDP), buffers created later on first packet
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	bindFECTestBuffer(t, primary)

	media := rtptest.GenerateVP8Packets(300, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	encoder := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC)
	fecPackets := encoder.EncodeFec(media, 1)
	require.NotEmpty(t, fecPackets)

	const droppedIdx = 2
	for i := range media {
		if i == droppedIdx {
			continue
		}
		writePacket(t, primary, &media[i])
	}
	for i := range fecPackets {
		writePacket(t, fecBuff, &fecPackets[i])
	}

	stats := primary.FECDecoderStats()
	assert.EqualValues(t, 1, stats.PacketsRecovered)

	extSNBySN := readExtSequenceNumbers(t, primary, len(media)-1)
	requireRecoveredInBucket(t, primary, &media[droppedIdx], extSNBySN, media[0].SequenceNumber)
}

func TestBufferFECSequenceNumberWrap(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	bindFECTestBuffer(t, primary)

	media := rtptest.GenerateVP8Packets(65533, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	for i := range media {
		media[i].Timestamp = 90000 + 3000*uint32(i)
	}
	fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media, 1)
	require.NotEmpty(t, fecPackets)

	const droppedIdx = 3 // sequence number 0
	for i := range media {
		if i != droppedIdx {
			writePacket(t, primary, &media[i])
		}
	}
	for i := range fecPackets {
		writePacket(t, fecBuff, &fecPackets[i])
	}

	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)
	extSNBySN := readExtSequenceNumbers(t, primary, len(media)-1)
	requireRecoveredInBucket(t, primary, &media[droppedIdx], extSNBySN, media[0].SequenceNumber)
}

func TestBufferFECRecoveryAfterPaddingRemoval(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	bindFECTestBuffer(t, primary)

	media := rtptest.GenerateVP8Packets(800, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media, 1)
	require.Len(t, fecPackets, 1)

	// Insert a padding-only packet into the publisher sequence-number space.
	// The FEC packet protects the five media packets but not the padding packet.
	for i := 1; i < len(media); i++ {
		media[i].SequenceNumber++
	}
	mask := uint16(0x8000)
	for _, offset := range []uint{0, 2, 3, 4, 5} {
		mask |= 1 << (14 - offset)
	}
	binary.BigEndian.PutUint16(fecPackets[0].Payload[18:20], mask)

	padding := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Padding:        true,
			PaddingSize:    20,
			PayloadType:    uint8(vp8Codec.PayloadType),
			SequenceNumber: 801,
			Timestamp:      media[0].Timestamp,
			SSRC:           fecTestMediaSSRC,
		},
	}

	writePacket(t, primary, &media[0])
	writePacket(t, primary, &padding)
	const droppedIdx = 2
	for i := 1; i < len(media); i++ {
		if i != droppedIdx {
			writePacket(t, primary, &media[i])
		}
	}
	writePacket(t, fecBuff, &fecPackets[0])

	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)
	extSNBySN := readExtSequenceNumbers(t, primary, len(media)-1)
	baseExtSN, ok := extSNBySN[media[0].SequenceNumber]
	require.True(t, ok)

	// The removed padding packet shifts the recovered packet down by one in
	// the bucket/downstream sequence-number space.
	var raw [1500]byte
	n, err := primary.GetPacket(raw[:], baseExtSN+2)
	require.NoError(t, err)
	var recovered rtp.Packet
	require.NoError(t, recovered.Unmarshal(raw[:n]))
	assert.Equal(t, media[droppedIdx].SequenceNumber-1, recovered.SequenceNumber)
	assert.Equal(t, media[droppedIdx].Timestamp, recovered.Timestamp)
	assert.Equal(t, media[droppedIdx].PayloadType, recovered.PayloadType)
	assert.Equal(t, media[droppedIdx].SSRC, recovered.SSRC)
	assert.Equal(t, media[droppedIdx].Payload, recovered.Payload)
}

func TestBufferFECIgnoresUnexpectedPayloadType(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)

	// bound without flexfec in negotiated codecs
	primary.codecType = webrtc.RTPCodecTypeVideo
	require.NoError(t, primary.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{vp8Codec},
	}, vp8Codec.RTPCodecCapability, 0))

	media := rtptest.GenerateVP8Packets(400, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	encoder := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC)
	fecPackets := encoder.EncodeFec(media, 1)
	require.NotEmpty(t, fecPackets)

	for i := range media {
		writePacket(t, primary, &media[i])
	}
	for i := range fecPackets {
		writePacket(t, fecBuff, &fecPackets[i])
	}

	// no flexfec payload type negotiated, decoder must not be created
	stats := primary.FECDecoderStats()
	assert.EqualValues(t, 0, stats.FECPacketsReceived)
	assert.EqualValues(t, 0, stats.PacketsRecovered)
}

func TestBufferFECIgnoresShortTWCCExtension(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
	bindFECTestBuffer(t, primary)

	const twccExtID = 3
	primary.SetTWCCAndExtID(twcc.NewTransportWideCCResponder(), twccExtID)

	fecPacket := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    fecTestFECPT,
			SequenceNumber: 1,
			SSRC:           fecTestFECSSRC,
		},
		Payload: []byte{0},
	}
	require.NoError(t, fecPacket.SetExtension(twccExtID, []byte{1}))

	writePacket(t, fecBuff, &fecPacket)
	assert.EqualValues(t, 1, primary.FECDecoderStats().FECPacketsDiscarded)
}

func TestBufferFECNACKSuppression(t *testing.T) {
	// a recovered packet must clear the pending NACK for its sequence number
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
	bindFECTestBuffer(t, primary)

	media := rtptest.GenerateVP8Packets(700, 10, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	encoder := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC)
	fecPackets := encoder.EncodeFec(media, 2)
	require.NotEmpty(t, fecPackets)

	const droppedIdx = 6
	for i := range media {
		if i == droppedIdx {
			continue
		}
		writePacket(t, primary, &media[i])
	}

	// the only gap is the dropped packet, exactly one queued NACK
	require.NotNil(t, primary.nacker)
	require.Len(t, primary.nacker.Nacks(), 1, "expected queued NACK for dropped packet")

	for i := range fecPackets {
		writePacket(t, fecBuff, &fecPackets[i])
	}
	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)

	require.Empty(t, primary.nacker.Nacks(), "NACK for recovered packet not suppressed")
}

func TestBufferFECNACKNotSentForRecoveredPacket(t *testing.T) {
	// A late media arrival can complete a retained FEC window. RTCP feedback
	// must be generated after FEC recovery so the sequence number repaired by
	// FEC is not NACKed, while an unrelated unrecoverable gap is still NACKed.
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
	bindFECTestBuffer(t, primary)

	var mu sync.Mutex
	nackedSNs := make(map[uint16]bool)
	primary.OnRtcpFeedback(func(fb []rtcp.Packet) {
		mu.Lock()
		defer mu.Unlock()
		for _, pkt := range fb {
			if nack, ok := pkt.(*rtcp.TransportLayerNack); ok {
				for _, pair := range nack.Nacks {
					pair.Range(func(sn uint16) bool {
						nackedSNs[sn] = true
						return true
					})
				}
			}
		}
	})

	// single FEC packet protecting the whole window; dropping two of the
	// protected packets keeps the window unrecoverable until one arrives
	media := rtptest.GenerateVP8Packets(100, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC) // 100..104
	fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media, 1)
	require.Len(t, fecPackets, 1)

	writePacket(t, primary, &media[0]) // 100
	writePacket(t, primary, &media[1]) // 101
	writePacket(t, primary, &media[4]) // 104 -> gap 102, 103

	// an unrelated gap outside the FEC-protected window that FEC cannot recover
	extra := rtptest.GenerateVP8Packets(105, 3, uint8(vp8Codec.PayloadType), fecTestMediaSSRC) // 105..107
	writePacket(t, primary, &extra[0])                                                         // 105
	writePacket(t, primary, &extra[2])                                                         // 107 -> gap 106
	const unrecoverableSN = uint16(106)

	// FEC packet retained: two protected packets (102, 103) still missing
	writePacket(t, fecBuff, &fecPackets[0])
	require.EqualValues(t, 0, primary.FECDecoderStats().PacketsRecovered)
	require.Len(t, primary.nacker.Nacks(), 3, "expected queued NACKs for 102, 103, 106")

	// let the queued NACKs age past the minimum NACK interval so they would be
	// sent on the next RTCP generation, and ignore any feedback emitted during
	// setup
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	nackedSNs = make(map[uint16]bool)
	mu.Unlock()

	// late arrival of 102 leaves only 103 missing, recovered in the same write
	writePacket(t, primary, &media[2]) // 102
	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)

	// only the unrecoverable gap should remain queued; 102 arrived and 103 was
	// recovered, both cleared from the NACK queue
	require.Len(t, primary.nacker.Nacks(), 1)

	mu.Lock()
	defer mu.Unlock()
	assert.True(t, nackedSNs[unrecoverableSN], "expected NACK for unrecoverable gap %d", unrecoverableSN)
	assert.False(t, nackedSNs[media[2].SequenceNumber], "arrived packet %d must not be NACKed", media[2].SequenceNumber)
	assert.False(t, nackedSNs[media[3].SequenceNumber], "FEC-recovered packet %d must not be NACKed", media[3].SequenceNumber)
}

func TestBufferReportsRepairedAsLostOnlyWithFlexFEC(t *testing.T) {
	const (
		rtxSSRC = uint32(0x33333333)
		rtxPT   = uint8(97)
	)
	rtxCodec := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=96",
		},
		PayloadType: webrtc.PayloadType(rtxPT),
	}

	for _, tc := range []struct {
		name      string
		codecs    []webrtc.RTPCodecParameters
		upstream  bool
		totalLost uint32
	}{
		{"without FlexFEC", []webrtc.RTPCodecParameters{vp8Codec, rtxCodec}, true, 0},
		{"with FlexFEC", []webrtc.RTPCodecParameters{vp8Codec, rtxCodec, flexFECCodec}, true, 1},
		// negotiated on a shared transport only for downstream FEC
		{"with FlexFEC, upstream disabled", []webrtc.RTPCodecParameters{vp8Codec, rtxCodec, flexFECCodec}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(tc.upstream).CreateBufferFactory()
			primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
			rtxBuff := factory.GetOrNew(packetio.RTPBufferPacket, rtxSSRC).(*Buffer)
			factory.SetRTXPair(rtxSSRC, fecTestMediaSSRC, "")

			primary.codecType = webrtc.RTPCodecTypeVideo
			require.NoError(t, primary.Bind(webrtc.RTPParameters{Codecs: tc.codecs}, vp8Codec.RTPCodecCapability, 0))

			media := rtptest.GenerateVP8Packets(100, 10, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
			const lostIdx = 4
			for i := range media {
				if i != lostIdx {
					writePacket(t, primary, &media[i])
				}
			}

			retransmitted := media[lostIdx].Clone()
			retransmitted.SSRC = rtxSSRC
			retransmitted.PayloadType = rtxPT
			retransmitted.SequenceNumber = 500
			retransmitted.Payload = binary.BigEndian.AppendUint16(nil, media[lostIdx].SequenceNumber)
			retransmitted.Payload = append(retransmitted.Payload, media[lostIdx].Payload...)
			writePacket(t, rtxBuff, retransmitted)

			primary.Lock()
			rr := primary.GetRtcpReceptionReportLocked(0)
			primary.Unlock()
			require.NotNil(t, rr)
			require.Equal(t, tc.totalLost, rr.TotalLost)
		})
	}
}

func TestBufferFECDecoderRecreatedOnStreamRestart(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()

	primary := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	fecBuff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer)
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
	bindFECTestBuffer(t, primary)

	media := rtptest.GenerateVP8Packets(100, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	fecPackets := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media, 1)
	require.Len(t, fecPackets, 1)

	const droppedIdx = 2
	for i := range media {
		if i != droppedIdx {
			writePacket(t, primary, &media[i])
		}
	}
	writePacket(t, fecBuff, &fecPackets[0])
	require.EqualValues(t, 1, primary.FECDecoderStats().PacketsRecovered)

	decoderBefore := primary.fecDecoder
	require.NotNil(t, decoderBefore)

	// Receiver restart and detected discontinuity both land here.
	primary.RestartStream("test")

	decoderAfter := primary.fecDecoder
	require.NotNil(t, decoderAfter)
	require.NotSame(t, decoderBefore, decoderAfter)
	stats := primary.FECDecoderStats()
	assert.Zero(t, stats.FECPacketsReceived)
	assert.Zero(t, stats.PacketsRecovered)
	assert.Zero(t, stats.FECPacketsDiscarded)

	// A new encoder reuses the repair sequence number of the pre-restart FEC
	// packet. The old decoder would discard it as a duplicate.
	media2 := rtptest.GenerateVP8Packets(500, 5, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	fecPackets2 := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC).EncodeFec(media2, 1)
	require.Len(t, fecPackets2, 1)
	require.Equal(t, fecPackets[0].SequenceNumber, fecPackets2[0].SequenceNumber)

	const droppedIdx2 = 1
	for i := range media2 {
		if i != droppedIdx2 {
			writePacket(t, primary, &media2[i])
		}
	}
	writePacket(t, fecBuff, &fecPackets2[0])

	stats = primary.FECDecoderStats()
	assert.EqualValues(t, 1, stats.FECPacketsReceived)
	assert.EqualValues(t, 1, stats.PacketsRecovered)
	assert.EqualValues(t, 0, stats.FECPacketsDiscarded)

	extSNBySN := readExtSequenceNumbers(t, primary, len(media2)-1)
	requireRecoveredInBucket(t, primary, &media2[droppedIdx2], extSNBySN, media2[0].SequenceNumber)
}

// TestBufferFECIgnoresRTXRepairedPackets checks that a packet repaired from
// RTX is not used to recover other packets. Its header comes from the RTX
// packet, so header extensions such as abs-send-time differ from the media
// the publisher protected, and using it would corrupt the recovered packet.
// rtxFECTest is a media buffer with RTX and FlexFEC, and ten media packets
// that one repair packet protects.
type rtxFECTest struct {
	primary, fecBuff, rtxBuff *Buffer
	media                     []rtp.Packet
	repair                    rtp.Packet
}

func newRTXFECTest(t *testing.T) *rtxFECTest {
	t.Helper()
	rtxCodec := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeRTX,
			ClockRate:   90000,
			SDPFmtpLine: "apt=96",
		},
		PayloadType: webrtc.PayloadType(rtxFECTestPT),
	}

	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	r := &rtxFECTest{
		primary: factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer),
		fecBuff: factory.GetOrNew(packetio.RTPBufferPacket, fecTestFECSSRC).(*Buffer),
		rtxBuff: factory.GetOrNew(packetio.RTPBufferPacket, rtxFECTestSSRC).(*Buffer),
	}
	factory.SetFECPair(fecTestFECSSRC, fecTestMediaSSRC)
	factory.SetRTXPair(rtxFECTestSSRC, fecTestMediaSSRC, "")

	r.primary.codecType = webrtc.RTPCodecTypeVideo
	// BufferBase records FEC metrics while decoding
	require.NoError(t, prometheus.Init("test", livekit.NodeType_SERVER))
	require.NoError(t, r.primary.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{vp8Codec, rtxCodec, flexFECCodec},
	}, vp8Codec.RTPCodecCapability, 0))

	r.media = rtptest.GenerateVP8Packets(100, 10, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	for i := range r.media {
		require.NoError(t, r.media[i].Header.SetExtension(rtxFECTestAbsExtID, []byte{0, 0, byte(i)}))
	}
	// one repair packet covers every media packet
	encoder := pionflexfec.NewFlexEncoder03(fecTestFECPT, fecTestFECSSRC)
	fecPackets := encoder.EncodeFec(r.media, 1)
	require.Len(t, fecPackets, 1)
	r.repair = fecPackets[0]
	return r
}

// retransmit sends media packet i on RTX, with a new send time as libwebrtc does.
func (r *rtxFECTest) retransmit(t *testing.T, i int) {
	t.Helper()
	retransmitted := r.media[i].Clone()
	retransmitted.SSRC = rtxFECTestSSRC
	retransmitted.PayloadType = rtxFECTestPT
	retransmitted.SequenceNumber = 500 + uint16(i)
	require.NoError(t, retransmitted.Header.SetExtension(rtxFECTestAbsExtID, []byte{0xff, 0xff, 0xff}))
	retransmitted.Payload = binary.BigEndian.AppendUint16(nil, r.media[i].SequenceNumber)
	retransmitted.Payload = append(retransmitted.Payload, r.media[i].Payload...)
	writePacket(t, r.rtxBuff, retransmitted)
}

const (
	rtxFECTestSSRC     = uint32(0x33333333)
	rtxFECTestPT       = uint8(97)
	rtxFECTestAbsExtID = uint8(2)
)

func TestBufferFECIgnoresRTXRepairedPackets(t *testing.T) {
	r := newRTXFECTest(t)

	const lostIdx, retransmittedIdx = 3, 6
	for i := range r.media {
		if i != lostIdx && i != retransmittedIdx {
			writePacket(t, r.primary, &r.media[i])
		}
	}
	r.retransmit(t, retransmittedIdx)
	writePacket(t, r.fecBuff, &r.repair)

	// with the retransmitted packet unusable, two protected packets are
	// missing, which a single repair cannot recover
	assert.EqualValues(t, 0, r.primary.FECDecoderStats().PacketsRecovered)

	// the retransmission is still forwarded
	extSNBySN := readExtSequenceNumbers(t, r.primary, len(r.media)-1)
	_, ok := extSNBySN[r.media[retransmittedIdx].SequenceNumber]
	assert.True(t, ok, "retransmitted packet not forwarded")
}

// A retransmission of a packet that already arrived, e. g. after a NACK for a
// late packet, leaves the cached packet usable for recovery.
func TestBufferFECUsesPacketsRetransmittedAfterArrival(t *testing.T) {
	r := newRTXFECTest(t)

	const lostIdx, retransmittedIdx = 3, 6
	for i := range r.media {
		if i != lostIdx {
			writePacket(t, r.primary, &r.media[i])
		}
	}
	r.retransmit(t, retransmittedIdx)
	writePacket(t, r.fecBuff, &r.repair)

	// require: without the recovery, reading every packet below would block
	require.EqualValues(t, 1, r.primary.FECDecoderStats().PacketsRecovered)
	extSNBySN := readExtSequenceNumbers(t, r.primary, len(r.media))
	requireRecoveredInBucket(t, r.primary, &r.media[lostIdx], extSNBySN, r.media[0].SequenceNumber)
}

func TestBufferBaseRTXRepairedHistory(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	buff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	bindFECTestBuffer(t, buff)

	// packet 1 is lost
	media := rtptest.GenerateVP8Packets(100, 3, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	for i := range media {
		if i != 1 {
			writePacket(t, buff, &media[i])
		}
	}

	buff.Lock()
	defer buff.Unlock()

	lostSN, ok := buff.publisherExtSequenceNumberLocked(media[1].SequenceNumber)
	require.True(t, ok)
	cachedSN, ok := buff.publisherExtSequenceNumberLocked(media[2].SequenceNumber)
	require.True(t, ok)

	// a retransmission of a cached packet is a duplicate, the cached packet stays usable
	buff.markRTXRepairedLocked(media[2].SequenceNumber)
	require.False(t, buff.isRTXRepairedLocked(cachedSN))

	buff.markRTXRepairedLocked(media[1].SequenceNumber)
	require.True(t, buff.isRTXRepairedLocked(lostSN))
	require.False(t, buff.isRTXRepairedLocked(cachedSN))

	// the history covers at least the video packet cache
	size := uint64(len(buff.rtxRepairedSNs))
	require.GreaterOrEqual(t, size, uint64(500))
	// a later sequence number sharing the slot is not mistaken for the repair
	require.False(t, buff.isRTXRepairedLocked(lostSN+size))

	// a later repair sharing the slot hides whether the earlier packet was
	// repaired, so the earlier one stays unusable
	buff.markRTXRepairedLocked(media[1].SequenceNumber + uint16(size))
	require.True(t, buff.isRTXRepairedLocked(lostSN+size))
	require.True(t, buff.isRTXRepairedLocked(lostSN))

	// a stream restart starts a new sequence number space
	buff.restartStreamLocked("test", false)
	require.False(t, buff.isRTXRepairedLocked(lostSN))
	require.False(t, buff.isRTXRepairedLocked(lostSN+size))
}

// TestBufferBaseRTXRepairedHistoryLateOlderRepair checks that a late
// retransmission of an older packet does not clear the mark of a newer repair
// sharing its slot. The newer repair carries the RTX header and must stay
// excluded from FlexFEC recovery.
func TestBufferBaseRTXRepairedHistoryLateOlderRepair(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(true).CreateBufferFactory()
	buff := factory.GetOrNew(packetio.RTPBufferPacket, fecTestMediaSSRC).(*Buffer)
	bindFECTestBuffer(t, buff)

	// packet 1 is lost
	media := rtptest.GenerateVP8Packets(100, 3, uint8(vp8Codec.PayloadType), fecTestMediaSSRC)
	for i := range media {
		if i != 1 {
			writePacket(t, buff, &media[i])
		}
	}

	buff.Lock()
	defer buff.Unlock()

	olderSN, ok := buff.publisherExtSequenceNumberLocked(media[1].SequenceNumber)
	require.True(t, ok)

	buff.rtxRepairedSNs = make([]uint64, buff.rtxRepairedHistorySize())
	size := uint64(len(buff.rtxRepairedSNs))
	newerSN := olderSN + size

	// the newer repair is marked first, then a late retry of the older packet,
	// which is not cached, arrives for the same slot
	buff.markRTXRepairedLocked(media[1].SequenceNumber + uint16(size))
	require.True(t, buff.isRTXRepairedLocked(newerSN))
	buff.markRTXRepairedLocked(media[1].SequenceNumber)

	require.True(t, buff.isRTXRepairedLocked(newerSN), "newer repair must stay excluded")
	require.True(t, buff.isRTXRepairedLocked(olderSN))
}

// TestFactorySetFlexFECEnabled checks that a factory's upstream FlexFEC setting
// applies to the buffers it creates afterwards, and leaves earlier ones as they
// were.
func TestFactorySetFlexFECEnabled(t *testing.T) {
	factory := NewFactoryOfBufferFactory(500, 200).WithFlexFEC(false).CreateBufferFactory()
	before := factory.GetOrNew(packetio.RTPBufferPacket, 1001).(*Buffer)

	factory.SetFlexFECEnabled(true)
	require.True(t, factory.IsFlexFECEnabled())
	after := factory.GetOrNew(packetio.RTPBufferPacket, 1002).(*Buffer)

	require.False(t, before.params.IsFlexFECEnabled)
	require.True(t, after.params.IsFlexFECEnabled)
}

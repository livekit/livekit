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

package flexfec

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"

	pionflexfec "github.com/pion/interceptor/pkg/flexfec"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"
)

const (
	testFECSSRC   = uint32(1234)
	testMediaSSRC = uint32(5678)
	testFECPT     = uint8(115)
	testMediaPT   = uint8(96)
)

var errTestMediaPacketNotFound = errors.New("test media packet not found")

type testDecoder struct {
	*Decoder
	mediaPackets map[uint16][]byte
}

func newTestDecoder(fecSSRC, protectedSSRC uint32, lgr logger.Logger) *testDecoder {
	d := &testDecoder{mediaPackets: make(map[uint16][]byte)}
	d.Decoder = NewDecoder(fecSSRC, protectedSSRC, d.getMediaPacket, lgr)
	return d
}

func (d *testDecoder) getMediaPacket(sequenceNumber uint16, dst []byte) (int, error) {
	packet, ok := d.mediaPackets[sequenceNumber]
	if !ok {
		return 0, errTestMediaPacketNotFound
	}
	if len(dst) < len(packet) {
		return 0, errors.New("test media packet buffer too small")
	}

	return copy(dst, packet), nil
}

func (d *testDecoder) DecodeFEC(packet *rtp.Packet) []*rtp.Packet {
	if packet.SSRC == d.protectedSSRC {
		raw, err := packet.Marshal()
		if err != nil {
			panic(err)
		}
		d.mediaPackets[packet.SequenceNumber] = raw
	}

	recovered := d.Decoder.DecodeFEC(packet)
	for _, recoveredPacket := range recovered {
		raw, err := recoveredPacket.Marshal()
		if err != nil {
			panic(err)
		}
		d.mediaPackets[recoveredPacket.SequenceNumber] = raw
	}
	return recovered
}

func makeMediaPackets(t *testing.T, baseSN uint16, count int) []rtp.Packet {
	t.Helper()
	rng := rand.New(rand.NewSource(int64(baseSN)))
	packets := make([]rtp.Packet, 0, count)
	for i := 0; i < count; i++ {
		payload := make([]byte, 100+rng.Intn(900))
		rng.Read(payload)
		packets = append(packets, rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    testMediaPT,
				SequenceNumber: baseSN + uint16(i),
				Timestamp:      3000 * uint32(i),
				SSRC:           testMediaSSRC,
				Marker:         i == count-1,
			},
			Payload: payload,
		})
	}
	return packets
}

func encodeFEC(t *testing.T, mediaPackets []rtp.Packet, numFEC uint32) []rtp.Packet {
	t.Helper()
	encoder := pionflexfec.NewFlexEncoder03(testFECPT, testFECSSRC)
	fecPackets := encoder.EncodeFec(mediaPackets, numFEC)
	require.NotEmpty(t, fecPackets)
	return fecPackets
}

func requirePacketEqual(t *testing.T, expected *rtp.Packet, actual *rtp.Packet) {
	t.Helper()
	require.Equal(t, expected.SequenceNumber, actual.SequenceNumber)
	require.Equal(t, expected.Timestamp, actual.Timestamp)
	require.Equal(t, expected.PayloadType, actual.PayloadType)
	require.Equal(t, expected.SSRC, actual.SSRC)
	require.Equal(t, expected.Marker, actual.Marker)
	require.Equal(t, expected.Payload, actual.Payload)
}

func TestDecoderRecoversSingleLoss(t *testing.T) {
	media := makeMediaPackets(t, 100, 5)
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	// drop media[2], feed the rest
	var recovered []*rtp.Packet
	for i := range media {
		if i == 2 {
			continue
		}
		recovered = append(recovered, decoder.DecodeFEC(&media[i])...)
	}
	require.Empty(t, recovered)

	for i := range fec {
		recovered = append(recovered, decoder.DecodeFEC(&fec[i])...)
	}

	require.Len(t, recovered, 1)
	requirePacketEqual(t, &media[2], recovered[0])
	assert.Empty(t, decoder.receivedFECPackets)

	stats := decoder.Stats()
	assert.Equal(t, uint64(len(fec)), stats.FECPacketsReceived)
	assert.Equal(t, uint64(1), stats.PacketsRecovered)
	assert.Equal(t, uint64(0), stats.FECPacketsDiscarded)
}

func TestDecoderRecoversPacketWithExtendedHeader(t *testing.T) {
	media := makeMediaPackets(t, 150, 5)
	for i := range media {
		media[i].CSRC = []uint32{uint32(1000 + i)}
		require.NoError(t, media[i].SetExtension(3, []byte{byte(i), byte(i + 1)}))
	}
	fec := encodeFEC(t, media, 1)
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	for i := range media {
		if i != 2 {
			require.Empty(t, decoder.DecodeFEC(&media[i]))
		}
	}
	recovered := decoder.DecodeFEC(&fec[0])
	require.Len(t, recovered, 1)

	expectedRaw, err := media[2].Marshal()
	require.NoError(t, err)
	actualRaw, err := recovered[0].Marshal()
	require.NoError(t, err)
	assert.Equal(t, expectedRaw, actualRaw)
}

func TestDecoderRecoversWithLateMedia(t *testing.T) {
	// FEC arrives while two packets are missing; recovery happens once one of
	// them shows up late. Exercises retained FEC state and packet lookup.
	media := makeMediaPackets(t, 200, 5)
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	var recovered []*rtp.Packet
	for _, i := range []int{0, 3, 4} {
		recovered = append(recovered, decoder.DecodeFEC(&media[i])...)
	}
	for i := range fec {
		recovered = append(recovered, decoder.DecodeFEC(&fec[i])...)
	}
	// two packets missing from the protected window, nothing recoverable yet
	require.Empty(t, recovered)
	require.Len(t, decoder.receivedFECPackets, 1)

	// late arrival of media[1] leaves only media[2] missing
	recovered = decoder.DecodeFEC(&media[1])
	require.Len(t, recovered, 1)
	requirePacketEqual(t, &media[2], recovered[0])
	assert.Empty(t, decoder.receivedFECPackets)
}

func TestDecoderRecoversMultipleWindows(t *testing.T) {
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())
	encoder := pionflexfec.NewFlexEncoder03(testFECPT, testFECSSRC)

	var allRecovered []*rtp.Packet
	dropped := make(map[uint16]*rtp.Packet)
	baseSN := uint16(1000)
	for window := 0; window < 10; window++ {
		media := makeMediaPackets(t, baseSN, 10)
		fecPackets := encoder.EncodeFec(media, 1)
		require.NotEmpty(t, fecPackets)

		dropIdx := window % 10
		for i := range media {
			if i == dropIdx {
				dropped[media[i].SequenceNumber] = &media[i]
				continue
			}
			allRecovered = append(allRecovered, decoder.DecodeFEC(&media[i])...)
		}
		for i := range fecPackets {
			allRecovered = append(allRecovered, decoder.DecodeFEC(&fecPackets[i])...)
		}
		baseSN += 10
	}

	require.Len(t, allRecovered, 10)
	for _, rec := range allRecovered {
		expected, ok := dropped[rec.SequenceNumber]
		require.True(t, ok, "recovered unexpected sequence number %d", rec.SequenceNumber)
		requirePacketEqual(t, expected, rec)
	}
	assert.Equal(t, uint64(10), decoder.Stats().PacketsRecovered)
}

func TestDecoderSequenceNumberWrap(t *testing.T) {
	media := makeMediaPackets(t, 65533, 5) // spans 65533..1
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	var recovered []*rtp.Packet
	for i := range media {
		if i == 3 { // sequence number 0
			continue
		}
		recovered = append(recovered, decoder.DecodeFEC(&media[i])...)
	}
	for i := range fec {
		recovered = append(recovered, decoder.DecodeFEC(&fec[i])...)
	}

	require.Len(t, recovered, 1)
	requirePacketEqual(t, &media[3], recovered[0])
}

func TestDecoderFECWindowOrder(t *testing.T) {
	media := makeMediaPackets(t, 50, 5)
	fec := encodeFEC(t, media, 1)[0]
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	for _, i := range []int{0, 3, 4} {
		require.Empty(t, decoder.DecodeFEC(&media[i]))
	}
	for _, seq := range []uint16{102, 100, 101} {
		fec.SequenceNumber = seq
		require.Empty(t, decoder.DecodeFEC(&fec))
	}

	require.Len(t, decoder.receivedFECPackets, 3)
	for i, seq := range []uint16{100, 101, 102} {
		assert.Equal(t, seq, decoder.receivedFECPackets[i].packet.SequenceNumber)
	}
}

func TestDecoderFECSequenceNumberWrap(t *testing.T) {
	media := makeMediaPackets(t, 75, 5)
	fec := encodeFEC(t, media, 1)[0]
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	for _, i := range []int{0, 3, 4} {
		require.Empty(t, decoder.DecodeFEC(&media[i]))
	}
	for _, sequenceNumber := range []uint16{65535, 0} {
		fec.SequenceNumber = sequenceNumber
		require.Empty(t, decoder.DecodeFEC(&fec))
	}

	require.Len(t, decoder.receivedFECPackets, 2)
	assert.Equal(t, uint16(65535), decoder.receivedFECPackets[0].packet.SequenceNumber)
	assert.Equal(t, uint16(0), decoder.receivedFECPackets[1].packet.SequenceNumber)

	recovered := decoder.DecodeFEC(&media[1])
	require.Len(t, recovered, 1)
	requirePacketEqual(t, &media[2], recovered[0])
	assert.Empty(t, decoder.receivedFECPackets)
}

func TestDecoderBoundsRetainedFECState(t *testing.T) {
	media := makeMediaPackets(t, 90, 5)
	fec := encodeFEC(t, media, 1)[0]
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	for _, i := range []int{0, 3, 4} {
		require.Empty(t, decoder.DecodeFEC(&media[i]))
	}
	for sequenceNumber := range uint16(maxFECPackets + 5) {
		fec.SequenceNumber = sequenceNumber
		require.Empty(t, decoder.DecodeFEC(&fec))
	}

	require.Len(t, decoder.receivedFECPackets, maxFECPackets)
	assert.Equal(t, uint16(5), decoder.receivedFECPackets[0].packet.SequenceNumber)
	assert.Equal(t, uint16(maxFECPackets+4), decoder.receivedFECPackets[maxFECPackets-1].packet.SequenceNumber)
}

func TestDecoderDiscardsStaleFECState(t *testing.T) {
	media := makeMediaPackets(t, 95, 5)
	fec := encodeFEC(t, media, 1)[0]
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	for _, i := range []int{0, 3, 4} {
		require.Empty(t, decoder.DecodeFEC(&media[i]))
	}
	fec.SequenceNumber = 1
	require.Empty(t, decoder.DecodeFEC(&fec))
	fec.SequenceNumber = 0x4001
	require.Empty(t, decoder.DecodeFEC(&fec))

	require.Len(t, decoder.receivedFECPackets, 1)
	assert.Equal(t, uint16(0x4001), decoder.receivedFECPackets[0].packet.SequenceNumber)
}

func TestDecoderDiscardsForeignProtectedSSRC(t *testing.T) {
	media := makeMediaPackets(t, 300, 5)
	fec := encodeFEC(t, media, 1)

	// decoder bound to a different protected stream
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC+1, logger.GetLogger())
	recovered := decoder.DecodeFEC(&fec[0])
	require.Empty(t, recovered)

	stats := decoder.Stats()
	assert.Equal(t, uint64(1), stats.FECPacketsReceived)
	assert.Equal(t, uint64(1), stats.FECPacketsDiscarded)
}

func TestDecoderDiscardsMalformedFEC(t *testing.T) {
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	for _, payload := range [][]byte{
		nil,
		{0x00},
		make([]byte, 10),
		func() []byte { // R bit set
			p := make([]byte, pionflexfec.BaseFec03HeaderSize+4)
			p[0] = 0x80
			p[8] = 1
			return p
		}(),
		func() []byte { // multiple protected ssrcs
			p := make([]byte, pionflexfec.BaseFec03HeaderSize+4)
			p[8] = 2
			return p
		}(),
		func() []byte { // empty mask
			p := make([]byte, pionflexfec.BaseFec03HeaderSize+4)
			p[8] = 1
			binary.BigEndian.PutUint32(p[12:], testMediaSSRC)
			binary.BigEndian.PutUint16(p[18:], 0x8000)
			return p
		}(),
	} {
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    testFECPT,
				SequenceNumber: uint16(rand.Intn(65536)),
				SSRC:           testFECSSRC,
			},
			Payload: payload,
		}
		require.NotPanics(t, func() {
			require.Empty(t, decoder.DecodeFEC(pkt))
		})
	}

	stats := decoder.Stats()
	assert.Equal(t, uint64(6), stats.FECPacketsReceived)
	assert.Equal(t, uint64(6), stats.FECPacketsDiscarded)
}

func TestParseFlexFEC03HeaderOptionalMasks(t *testing.T) {
	makeHeader := func(size int) []byte {
		data := make([]byte, size)
		data[8] = 1
		binary.BigEndian.PutUint32(data[12:], testMediaSSRC)
		binary.BigEndian.PutUint16(data[16:], 500)
		return data
	}

	t.Run("first mask", func(t *testing.T) {
		data := makeHeader(21)
		binary.BigEndian.PutUint16(data[18:], 0x8001)
		data[20] = 0xaa

		fec, err := parseFlexFEC03Header(data)
		require.NoError(t, err)
		assert.Equal(t, uint16(1), fec.mask0)
		assert.Zero(t, fec.mask1)
		assert.Zero(t, fec.mask2)
		assert.Equal(t, []byte{0xaa}, fec.payload)
		assert.Equal(t, []uint16{514}, fec.protectedSequences(nil))
	})

	t.Run("second mask", func(t *testing.T) {
		data := makeHeader(24)
		binary.BigEndian.PutUint16(data[18:], 1)
		binary.BigEndian.PutUint32(data[20:], 0x80000001)

		fec, err := parseFlexFEC03Header(data)
		require.NoError(t, err)
		assert.Equal(t, uint16(1), fec.mask0)
		assert.Equal(t, uint32(1), fec.mask1)
		assert.Zero(t, fec.mask2)
		assert.Equal(t, []uint16{514, 545}, fec.protectedSequences(nil))
	})

	t.Run("third mask", func(t *testing.T) {
		data := makeHeader(32)
		binary.BigEndian.PutUint16(data[18:], 1)
		binary.BigEndian.PutUint32(data[20:], 1)
		binary.BigEndian.PutUint64(data[24:], 0x8000000000000001)

		fec, err := parseFlexFEC03Header(data)
		require.NoError(t, err)
		assert.Equal(t, uint16(1), fec.mask0)
		assert.Equal(t, uint32(1), fec.mask1)
		assert.Equal(t, uint64(1), fec.mask2)
		assert.Equal(t, []uint16{514, 545, 608}, fec.protectedSequences(nil))
	})
}

func TestParseFlexFEC03HeaderRejectsInvalidOptionalMasks(t *testing.T) {
	makeHeader := func(size int) []byte {
		data := make([]byte, size)
		data[8] = 1
		return data
	}

	tests := []struct {
		name string
		data []byte
		err  error
	}{
		{name: "inflexible matrix", data: func() []byte {
			data := makeHeader(20)
			data[0] = fecInflexibleBit
			return data
		}(), err: errInflexibleGeneratorMatrix},
		{name: "truncated second mask", data: makeHeader(23), err: errPacketTruncated},
		{name: "truncated third mask", data: makeHeader(31), err: errPacketTruncated},
		{name: "unterminated third mask", data: makeHeader(32), err: errLastOptionalMaskKBitSetToFalse},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseFlexFEC03Header(test.data)
			require.ErrorIs(t, err, test.err)
		})
	}
}

func TestDecoderDiscardsDuplicateFEC(t *testing.T) {
	media := makeMediaPackets(t, 400, 5)
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())
	for _, i := range []int{0, 3, 4} {
		decoder.DecodeFEC(&media[i])
	}
	require.Empty(t, decoder.DecodeFEC(&fec[0]))
	require.Empty(t, decoder.DecodeFEC(&fec[0]))

	stats := decoder.Stats()
	assert.Equal(t, uint64(2), stats.FECPacketsReceived)
	assert.Equal(t, uint64(1), stats.FECPacketsDiscarded)
}

func TestDecoderDoesNotRetainCompleteFECState(t *testing.T) {
	media := makeMediaPackets(t, 450, 5)
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())
	for i := range media {
		require.Empty(t, decoder.DecodeFEC(&media[i]))
	}

	require.Empty(t, decoder.DecodeFEC(&fec[0]))
	assert.Empty(t, decoder.receivedFECPackets)
}

func TestDecoderInputMemoryReuse(t *testing.T) {
	// the decoder must not retain references to caller-owned packet memory
	media := makeMediaPackets(t, 500, 5)
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	scratch := &rtp.Packet{}
	feed := func(src *rtp.Packet) []*rtp.Packet {
		buf, err := src.Marshal()
		require.NoError(t, err)
		require.NoError(t, scratch.Unmarshal(buf))
		out := decoder.DecodeFEC(scratch)
		// clobber the scratch memory the decoder saw
		for i := range scratch.Payload {
			scratch.Payload[i] = 0xde
		}
		return out
	}

	var recovered []*rtp.Packet
	for i := range media {
		if i == 2 {
			continue
		}
		recovered = append(recovered, feed(&media[i])...)
	}
	for i := range fec {
		recovered = append(recovered, feed(&fec[i])...)
	}

	require.Len(t, recovered, 1)
	requirePacketEqual(t, &media[2], recovered[0])
}

func TestDecoderRetainedFECMemoryReuse(t *testing.T) {
	media := makeMediaPackets(t, 550, 5)
	fec := encodeFEC(t, media, 1)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())
	scratch := &rtp.Packet{}
	feed := func(src *rtp.Packet) []*rtp.Packet {
		buf, err := src.Marshal()
		require.NoError(t, err)
		require.NoError(t, scratch.Unmarshal(buf))
		out := decoder.DecodeFEC(scratch)
		for i := range scratch.Payload {
			scratch.Payload[i] = 0xde
		}
		return out
	}

	for _, i := range []int{0, 3, 4} {
		require.Empty(t, feed(&media[i]))
	}
	require.Empty(t, feed(&fec[0]))
	require.Len(t, decoder.receivedFECPackets, 1)

	recovered := feed(&media[1])
	require.Len(t, recovered, 1)
	requirePacketEqual(t, &media[2], recovered[0])
}

func TestDecoderTwoFECPacketsTwoLosses(t *testing.T) {
	// with 2 FEC packets over 10 media packets, the coverage interleaves, so
	// two losses landing in different coverage groups are both recoverable
	media := makeMediaPackets(t, 600, 10)
	fec := encodeFEC(t, media, 2)
	require.Len(t, fec, 2)

	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	var recovered []*rtp.Packet
	for i := range media {
		if i == 2 || i == 3 {
			continue
		}
		recovered = append(recovered, decoder.DecodeFEC(&media[i])...)
	}
	for i := range fec {
		recovered = append(recovered, decoder.DecodeFEC(&fec[i])...)
	}

	recoveredSNs := make(map[uint16]bool)
	for _, r := range recovered {
		recoveredSNs[r.SequenceNumber] = true
	}
	require.Len(t, recovered, 2)
	for _, r := range recovered {
		expectedIdx := int(r.SequenceNumber - 600)
		requirePacketEqual(t, &media[expectedIdx], r)
	}
	require.True(t, recoveredSNs[602])
	require.True(t, recoveredSNs[603])
}

func TestDecoderResetsOnBigSequenceGap(t *testing.T) {
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())

	media := makeMediaPackets(t, 100, 110)
	for i := range media {
		decoder.DecodeFEC(&media[i])
	}

	// jump far ahead, decoder should reset its windows rather than misuse
	// stale state
	farMedia := makeMediaPackets(t, 30000, 5)
	fec := encodeFEC(t, farMedia, 1)
	var recovered []*rtp.Packet
	for i := range farMedia {
		if i == 1 {
			continue
		}
		recovered = append(recovered, decoder.DecodeFEC(&farMedia[i])...)
	}
	for i := range fec {
		recovered = append(recovered, decoder.DecodeFEC(&fec[i])...)
	}
	require.Len(t, recovered, 1)
	requirePacketEqual(t, &farMedia[1], recovered[0])
}

const (
	testAbsSendTimeExtID  = 2
	testTransportCCExtID  = 4
	testDependencyDescID  = 7
	extensionProfile2Byte = 0x1000 // RFC 8285 two-byte header profile
)

// makeLibwebrtcStylePackets returns the packets as libwebrtc protects them and
// as the SFU receives them. libwebrtc generates FEC before it writes
// abs-send-time and the transport-wide sequence number, so FEC covers them as
// zeros, and its FlexFEC receiver zeroes them again before recovery. The
// packet at index twoByteIdx has a dependency descriptor of more than 16 bytes,
// which makes libwebrtc use two-byte extension headers for that packet only.
// A negative twoByteIdx gives all packets the same layout.
func makeLibwebrtcStylePackets(t *testing.T, baseSN uint16, count int, twoByteIdx int) (protected []rtp.Packet, received []rtp.Packet) {
	t.Helper()
	protected = makeMediaPackets(t, baseSN, count)
	received = makeMediaPackets(t, baseSN, count)
	for i := range protected {
		dd := []byte{byte(i), 0x01, 0x02}
		if i == twoByteIdx {
			dd = make([]byte, 20)
			dd[0] = byte(i)
		}
		for _, pkts := range [][]rtp.Packet{protected, received} {
			p := &pkts[i]
			if i == twoByteIdx {
				p.Extension = true
				p.ExtensionProfile = extensionProfile2Byte
			}
			// libwebrtc reserves the mutable extensions first.
			require.NoError(t, p.SetExtension(testAbsSendTimeExtID, []byte{0, 0, 0}))
			require.NoError(t, p.SetExtension(testTransportCCExtID, []byte{0, 0}))
			require.NoError(t, p.SetExtension(testDependencyDescID, dd))
		}
		require.NoError(t, received[i].SetExtension(testAbsSendTimeExtID, []byte{0xA0 + byte(i), 0xB0 + byte(i), 0xC0 + byte(i)}))
		require.NoError(t, received[i].SetExtension(testTransportCCExtID, []byte{0x10 + byte(i), 0x80 + byte(i)}))
	}
	return protected, received
}

func requireRecoversLibwebrtcStyleLoss(t *testing.T, twoByteIdx int, lost int) {
	t.Helper()
	protected, received := makeLibwebrtcStylePackets(t, 700, 5, twoByteIdx)
	fec := encodeFEC(t, protected, 1)
	decoder := newTestDecoder(testFECSSRC, testMediaSSRC, logger.GetLogger())
	decoder.SetMutableExtensionIDs(testAbsSendTimeExtID, testTransportCCExtID)

	for i := range received {
		if i != lost {
			require.Empty(t, decoder.DecodeFEC(&received[i]))
		}
	}
	recovered := decoder.DecodeFEC(&fec[0])
	require.Len(t, recovered, 1)

	// The recovered packet is the protected one, with zeroed mutable extensions.
	expectedRaw, err := protected[lost].Marshal()
	require.NoError(t, err)
	actualRaw, err := recovered[0].Marshal()
	require.NoError(t, err)
	require.Equal(t, expectedRaw, actualRaw)
}

func TestDecoderRecoversWithMutableExtensions(t *testing.T) {
	t.Run("same layout", func(t *testing.T) { requireRecoversLibwebrtcStyleLoss(t, -1, 2) })
	// One received packet has two-byte extension headers, so its mutable
	// extension bytes are at other offsets than in the lost packet.
	t.Run("mixed layout, one-byte packet lost", func(t *testing.T) { requireRecoversLibwebrtcStyleLoss(t, 0, 2) })
	t.Run("mixed layout, two-byte packet lost", func(t *testing.T) { requireRecoversLibwebrtcStyleLoss(t, 0, 0) })
}

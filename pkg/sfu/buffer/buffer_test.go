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

package buffer

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/transport/v5/packetio"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/mediatransportutil/pkg/bucket"
	"github.com/livekit/mediatransportutil/pkg/nack"

	"github.com/livekit/livekit-server/pkg/limits"
	act "github.com/livekit/livekit-server/pkg/sfu/rtpextension/abscapturetime"
	dd "github.com/livekit/livekit-server/pkg/sfu/rtpextension/dependencydescriptor"
	"github.com/livekit/livekit-server/pkg/sfu/rtpstats"
	"github.com/livekit/livekit-server/pkg/sfu/utils"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/utils/mono"
)

var h265Codec = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType:  "video/h265",
		ClockRate: 90000,
		RTCPFeedback: []webrtc.RTCPFeedback{{
			Type: "nack",
		}},
	},
	PayloadType: 116,
}

var vp8Codec = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType:  "video/vp8",
		ClockRate: 90000,
		RTCPFeedback: []webrtc.RTCPFeedback{{
			Type: "nack",
		}},
	},
	PayloadType: 96,
}

var opusCodec = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType:  "audio/opus",
		ClockRate: 48000,
	},
	PayloadType: 111,
}

func TestNack(t *testing.T) {
	t.Run("nack normal", func(t *testing.T) {
		buff := NewBuffer(123, 1, 1)
		buff.codecType = webrtc.RTPCodecTypeVideo
		require.NotNil(t, buff)
		var wg sync.WaitGroup
		// 5 tries
		wg.Add(5)
		buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
			for _, pkt := range fb {
				switch p := pkt.(type) {
				case *rtcp.TransportLayerNack:
					if p.Nacks[0].PacketList()[0] == 1 && p.MediaSSRC == 123 {
						wg.Done()
					}
				}
			}
		})
		buff.Bind(webrtc.RTPParameters{
			HeaderExtensions: nil,
			Codecs:           []webrtc.RTPCodecParameters{vp8Codec},
		}, vp8Codec.RTPCodecCapability, 0)
		rtt := uint32(20)
		buff.nacker.SetRTT(rtt)
		for i := range 15 {
			if i == 1 {
				continue
			}
			if i < 14 {
				time.Sleep(time.Duration(float64(rtt)*math.Pow(nack.NackQueueParamsDefault.BackoffFactor, float64(i))+10) * time.Millisecond)
			} else {
				time.Sleep(500 * time.Millisecond) // even a long wait should not exceed max retries
			}
			pkt := rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					PayloadType:    96,
					SequenceNumber: uint16(i),
					Timestamp:      uint32(i),
					SSRC:           123,
				},
				Payload: []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1},
			}
			b, err := pkt.Marshal()
			require.NoError(t, err)
			_, err = buff.Write(b)
			require.NoError(t, err)
		}
		wg.Wait()

	})

	t.Run("nack with seq wrap", func(t *testing.T) {
		buff := NewBuffer(123, 1, 1)
		buff.codecType = webrtc.RTPCodecTypeVideo
		require.NotNil(t, buff)
		var wg sync.WaitGroup
		expects := map[uint16]int{
			65534: 0,
			65535: 0,
			0:     0,
			1:     0,
		}
		wg.Add(5 * len(expects)) // retry 5 times
		buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
			for _, pkt := range fb {
				switch p := pkt.(type) {
				case *rtcp.TransportLayerNack:
					if p.MediaSSRC == 123 {
						for _, v := range p.Nacks {
							v.Range(func(seq uint16) bool {
								if _, ok := expects[seq]; ok {
									wg.Done()
								} else {
									require.Fail(t, "unexpected nack seq ", seq)
								}
								return true
							})
						}
					}
				}
			}
		})
		buff.Bind(webrtc.RTPParameters{
			HeaderExtensions: nil,
			Codecs:           []webrtc.RTPCodecParameters{vp8Codec},
		}, vp8Codec.RTPCodecCapability, 0)
		rtt := uint32(30)
		buff.nacker.SetRTT(rtt)
		for i := range 15 {
			if i > 0 && i < 5 {
				continue
			}
			if i < 14 {
				time.Sleep(time.Duration(float64(rtt)*math.Pow(nack.NackQueueParamsDefault.BackoffFactor, float64(i))+10) * time.Millisecond)
			} else {
				time.Sleep(500 * time.Millisecond) // even a long wait should not exceed max retries
			}
			pkt := rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					PayloadType:    96,
					SequenceNumber: uint16(i + 65533),
					Timestamp:      uint32(i),
					SSRC:           123,
				},
				Payload: []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1},
			}
			b, err := pkt.Marshal()
			require.NoError(t, err)
			_, err = buff.Write(b)
			require.NoError(t, err)
		}
		wg.Wait()

	})
}

func TestNackOnRTX(t *testing.T) {
	buff := NewBuffer(123, 1, 1)
	buff.codecType = webrtc.RTPCodecTypeVideo
	var mu sync.Mutex
	var nacked []uint16
	buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
		mu.Lock()
		defer mu.Unlock()
		for _, pkt := range fb {
			if p, ok := pkt.(*rtcp.TransportLayerNack); ok && p.MediaSSRC == 123 {
				for _, pair := range p.Nacks {
					nacked = append(nacked, pair.PacketList()...)
				}
			}
		}
	})
	require.NoError(t, buff.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{vp8Codec},
	}, vp8Codec.RTPCodecCapability, 0))
	buff.rtxPayloadType = 97
	rtt := uint32(20)
	buff.nacker.SetRTT(rtt)

	payload := []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1}
	// sequence numbers 1 and 2 are lost
	for _, sn := range []uint16{0, 3} {
		pkt := rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: sn, Timestamp: uint32(sn), SSRC: 123},
			Payload: payload,
		}
		b, err := pkt.Marshal()
		require.NoError(t, err)
		_, err = buff.Write(b)
		require.NoError(t, err)
	}

	time.Sleep(time.Duration(2*rtt) * time.Millisecond)
	mu.Lock()
	nacked = nil
	mu.Unlock()

	// RTX repairs sequence number 2, the NACK for 1 is due and must be sent
	rtxPkt := rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 97, SequenceNumber: 500, Timestamp: 2, SSRC: 456},
		Payload: append([]byte{0x00, 0x02}, payload...),
	}
	buff.writeRTX(&rtxPkt, time.Now().UnixNano())

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []uint16{1}, nacked)
}

func TestVP9EmptyFramePayload(t *testing.T) {
	vp9Codec := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: "video/vp9", ClockRate: 90000},
		PayloadType:        98,
	}
	buff := NewBuffer(123, 1, 1)
	buff.codecType = webrtc.RTPCodecTypeVideo
	require.NoError(t, buff.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{vp9Codec},
	}, vp9Codec.RTPCodecCapability, 0))

	// B bit set and no VP9 frame bytes, which parses to an empty VP9 payload
	pkt := rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 98, SequenceNumber: 1, Timestamp: 1, SSRC: 123},
		Payload: []byte{0x08},
	}
	b, err := pkt.Marshal()
	require.NoError(t, err)
	require.NotPanics(t, func() { _, _ = buff.Write(b) })
}

func TestNewBuffer(t *testing.T) {
	tests := []struct {
		name string
	}{
		{
			name: "Must not be nil and add packets in sequence",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var TestPackets = []*rtp.Packet{
				{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    96,
						SequenceNumber: 65533,
						SSRC:           123,
					},
				},
				{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    96,
						SequenceNumber: 65534,
						SSRC:           123,
					},
					Payload: []byte{1},
				},
				{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    96,
						SequenceNumber: 2,
						SSRC:           123,
					},
				},
				{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    96,
						SequenceNumber: 65535,
						SSRC:           123,
					},
				},
			}
			buff := NewBuffer(123, 1, 1)
			buff.codecType = webrtc.RTPCodecTypeVideo
			require.NotNil(t, buff)
			buff.OnRtcpFeedback(func(_ []rtcp.Packet) {})
			buff.Bind(webrtc.RTPParameters{
				HeaderExtensions: nil,
				Codecs:           []webrtc.RTPCodecParameters{vp8Codec},
			}, vp8Codec.RTPCodecCapability, 0)

			for _, p := range TestPackets {
				buf, _ := p.Marshal()
				_, _ = buff.Write(buf)
			}
			require.Equal(t, uint16(2), buff.rtpStats.HighestSequenceNumber())
			require.Equal(t, uint64(65536+2), buff.rtpStats.ExtendedHighestSequenceNumber())
		})
	}
}

func TestFractionLostReport(t *testing.T) {
	buff := NewBuffer(123, 1, 1)
	require.NotNil(t, buff)

	var wg sync.WaitGroup

	// with loss proxying
	wg.Add(1)
	buff.SetAudioLossProxying(true)
	buff.SetLastFractionLostReport(55)
	buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
		for _, pkt := range fb {
			switch p := pkt.(type) {
			case *rtcp.ReceiverReport:
				for _, v := range p.Reports {
					require.EqualValues(t, 55, v.FractionLost)
				}
				wg.Done()
			}
		}
	})
	buff.Bind(webrtc.RTPParameters{
		HeaderExtensions: nil,
		Codecs:           []webrtc.RTPCodecParameters{opusCodec},
	}, opusCodec.RTPCodecCapability, 0)
	for i := range 15 {
		pkt := rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    111,
				SequenceNumber: uint16(i),
				Timestamp:      uint32(i),
				SSRC:           123,
			},
			Payload: []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1},
		}
		b, err := pkt.Marshal()
		require.NoError(t, err)
		if i == 1 {
			time.Sleep(1 * time.Second)
		}
		_, err = buff.Write(b)
		require.NoError(t, err)
	}
	wg.Wait()

	wg.Add(1)
	buff.SetAudioLossProxying(false)
	buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
		for _, pkt := range fb {
			switch p := pkt.(type) {
			case *rtcp.ReceiverReport:
				for _, v := range p.Reports {
					require.EqualValues(t, 0, v.FractionLost)
				}
				wg.Done()
			}
		}
	})
	buff.Bind(webrtc.RTPParameters{
		HeaderExtensions: nil,
		Codecs:           []webrtc.RTPCodecParameters{opusCodec},
	}, opusCodec.RTPCodecCapability, 0)
	for i := range 15 {
		pkt := rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    111,
				SequenceNumber: uint16(i),
				Timestamp:      uint32(i),
				SSRC:           123,
			},
			Payload: []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1},
		}
		b, err := pkt.Marshal()
		require.NoError(t, err)
		if i == 1 {
			time.Sleep(1 * time.Second)
		}
		_, err = buff.Write(b)
		require.NoError(t, err)
	}
	wg.Wait()
}

func TestCodecChange(t *testing.T) {
	// codec change before bind
	buff := NewBuffer(123, 1, 1)
	require.NotNil(t, buff)
	changedCodec := make(chan webrtc.RTPCodecParameters, 1)
	buff.OnCodecChange(func(rp webrtc.RTPCodecParameters) {
		select {
		case changedCodec <- rp:
		default:
			t.Fatalf("codec change not consumed")
		}
	})
	buff.OnStreamRestart(func(reason string) {
		require.Equal(t, "codec-change", reason)

		// read once to clear pending restart
		var buf [1500]byte
		extPkt, err := buff.ReadExtended(buf[:])
		require.NoError(t, err)
		require.Nil(t, extPkt)
	})

	h265Pkt := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    116,
			SequenceNumber: 1,
			Timestamp:      1,
			SSRC:           123,
		},
		Payload: []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1},
	}
	buf, err := h265Pkt.Marshal()
	require.NoError(t, err)
	_, err = buff.Write(buf)
	require.NoError(t, err)

	select {
	case <-changedCodec:
		t.Fatalf("unexpected codec change")
	case <-time.After(100 * time.Millisecond):
	}

	// Bind sets up VP8 as expected codec,
	// packet written to the buffer above before Bind is H.265,
	// that should trigger a codec change and a stream restart
	// when the queued packets from Write before Bind get flushed
	buff.Bind(
		webrtc.RTPParameters{
			HeaderExtensions: nil,
			Codecs:           []webrtc.RTPCodecParameters{vp8Codec, h265Codec},
		},
		vp8Codec.RTPCodecCapability,
		0,
	)

	select {
	case c := <-changedCodec:
		require.Equal(t, h265Codec, c)
	case <-time.After(1 * time.Second):
		t.Fatalf("expected codec change")
	}

	// second codec change - writing VP8 packet after Bind should trigger another codec change
	vp8Pkt := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    96,
			SequenceNumber: 3,
			Timestamp:      3,
			SSRC:           123,
		},
		Payload: []byte{0xff, 0xff, 0xff, 0xfd, 0xb4, 0x9f, 0x94, 0x1},
	}
	buf, err = vp8Pkt.Marshal()
	require.NoError(t, err)
	_, err = buff.Write(buf)
	require.NoError(t, err)

	select {
	case c := <-changedCodec:
		require.Equal(t, vp8Codec, c)
	case <-time.After(1 * time.Second):
		t.Fatalf("expected codec change")
	}
	fmt.Printf("done second codec change\n") // REMOVE

	// out of order pkts can't cause codec change
	// rewrite the VP8 packet to start the sequence after a stream restart
	_, err = buff.Write(buf)
	require.NoError(t, err)

	h265Pkt.SequenceNumber = 2
	h265Pkt.Timestamp = 2
	buf, err = h265Pkt.Marshal()
	require.NoError(t, err)
	_, err = buff.Write(buf)
	require.NoError(t, err)
	select {
	case <-changedCodec:
		t.Fatalf("unexpected codec change")
	case <-time.After(100 * time.Millisecond):
	}

	// unknown codec should not cause change even if it is in order
	h265Pkt.SequenceNumber = 4
	h265Pkt.Timestamp = 4
	h265Pkt.PayloadType = 117
	buf, err = h265Pkt.Marshal()
	require.NoError(t, err)
	_, err = buff.Write(buf)
	require.NoError(t, err)
	select {
	case <-changedCodec:
		t.Fatalf("unexpected codec change")
	case <-time.After(100 * time.Millisecond):
	}

	// an in-order packet should change codec again
	h265Pkt.SequenceNumber = 5
	h265Pkt.Timestamp = 5
	h265Pkt.PayloadType = 116
	buf, err = h265Pkt.Marshal()
	require.NoError(t, err)
	_, err = buff.Write(buf)
	require.NoError(t, err)
	select {
	case c := <-changedCodec:
		require.Equal(t, h265Codec, c)
	case <-time.After(1 * time.Second):
		t.Fatalf("expected codec change")
	}
}

// Write unmarshals into reused scratch and callers reuse the input buffer, so each ExtPacket
// must keep its own header and extensions, and Write plus ReadExtended must not allocate per packet
func TestIngestNoAlloc(t *testing.T) {
	testCases := []struct {
		name      string
		codec     webrtc.RTPCodecParameters
		payload   []byte
		maxAllocs float64
	}{
		{"opus", opusCodec, make([]byte, 100), 0},
		// VP8 boxes the parsed descriptor into ExtPacket.Payload
		{"vp8", vp8Codec, []byte{0x90, 0xe0, 0x80, 0x01, 0x05, 0x00, 0x01}, 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			buff := NewBuffer(123, 100, 100)
			require.NoError(t, buff.Bind(webrtc.RTPParameters{
				HeaderExtensions: []webrtc.RTPHeaderExtensionParameter{
					{URI: sdp.AudioLevelURI, ID: 1},
					{URI: act.AbsCaptureTimeURI, ID: 2},
				},
				Codecs: []webrtc.RTPCodecParameters{tc.codec},
			}, tc.codec.RTPCodecCapability, 0))
			defer buff.Close()

			marshal := func(sn uint16, level byte) []byte {
				p := rtp.Packet{
					Header: rtp.Header{
						Version:        2,
						PayloadType:    uint8(tc.codec.PayloadType),
						SequenceNumber: sn,
						Timestamp:      uint32(sn) * 960,
						SSRC:           123,
					},
					Payload: tc.payload,
				}
				require.NoError(t, p.SetExtension(1, []byte{level}))
				require.NoError(t, p.SetExtension(3, []byte{0, 0}))
				raw, err := p.Marshal()
				require.NoError(t, err)
				return raw
			}

			// one input buffer for all writes, like the transport read loop
			input := make([]byte, 1500)
			write := func(sn uint16, level byte) {
				n := copy(input, marshal(sn, level))
				_, err := buff.Write(input[:n])
				require.NoError(t, err)
			}

			readBuf := make([]byte, 1500)
			write(1, 10)
			write(2, 20)
			for _, want := range []struct {
				sn    uint16
				level byte
			}{{1, 10}, {2, 20}} {
				ep, err := buff.ReadExtended(readBuf)
				require.NoError(t, err)
				require.Equal(t, want.sn, ep.Packet.SequenceNumber)
				require.Equal(t, []byte{want.level}, ep.Packet.GetExtension(1))
				require.Equal(t, tc.payload, ep.Packet.Payload)
				require.Nil(t, ep.AbsCaptureTimeExt)
				ReleaseExtPacket(ep)
			}

			raw := marshal(3, 30)
			sn := uint16(3)
			ingest := func() {
				binary.BigEndian.PutUint16(raw[2:], sn)
				binary.BigEndian.PutUint32(raw[4:], uint32(sn)*960)
				sn++
				_, err := buff.Write(raw)
				require.NoError(t, err)
				ep, err := buff.ReadExtended(readBuf)
				require.NoError(t, err)
				ReleaseExtPacket(ep)
			}
			allocs := testing.AllocsPerRun(1000, ingest)
			if !utils.RaceEnabled {
				require.LessOrEqual(t, allocs, tc.maxAllocs, "allocations per Write plus ReadExtended")
			}
		})
	}
}

// a dropped padding only packet shifts later sequence numbers, ReadExtended must keep the shifted number
// in the header and in RawPacket
func TestIngestDroppedPaddingKeepsAdjustedSequenceNumber(t *testing.T) {
	buff := NewBuffer(123, 100, 100)
	require.NoError(t, buff.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{opusCodec},
	}, opusCodec.RTPCodecCapability, 0))
	defer buff.Close()

	write := func(sn uint16, paddingOnly bool) {
		p := rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    uint8(opusCodec.PayloadType),
				SequenceNumber: sn,
				Timestamp:      uint32(sn) * 960,
				SSRC:           123,
			},
		}
		if paddingOnly {
			p.Header.Padding = true
			p.Header.PaddingSize = 20
		} else {
			p.Payload = make([]byte, 100)
		}
		raw, err := p.Marshal()
		require.NoError(t, err)
		_, err = buff.Write(raw)
		require.NoError(t, err)
	}

	write(40, false)
	write(41, true)
	write(42, false)

	readBuf := make([]byte, 1500)
	for _, wantSN := range []uint16{40, 41} {
		ep, err := buff.ReadExtended(readBuf)
		require.NoError(t, err)
		require.Equal(t, wantSN, ep.Packet.SequenceNumber)
		require.Equal(t, wantSN, binary.BigEndian.Uint16(ep.RawPacket[2:]))
		ReleaseExtPacket(ep)
	}
}

func BenchmarkMemcpu(b *testing.B) {
	buf := make([]byte, 1500*1500*10)
	buf2 := make([]byte, 1500*1500*20)

	for b.Loop() {
		copy(buf2, buf)
	}
}

func BenchmarkExtPacketFactory(b *testing.B) {

	for b.Loop() {
		extPkt := ExtPacketFactory.Get().(*ExtPacket)
		*extPkt = ExtPacket{}
		ExtPacketFactory.Put(extPkt)
	}
}

func TestGetPacketConcurrentWithWrite(t *testing.T) {
	newBound := func(t *testing.T) *Buffer {
		buff := NewBuffer(123, 1, 1)
		buff.OnRtcpFeedback(func(_ []rtcp.Packet) {})
		require.NoError(t, buff.Bind(webrtc.RTPParameters{Codecs: []webrtc.RTPCodecParameters{opusCodec}}, opusCodec.RTPCodecCapability, 0))
		return buff
	}
	// the payload carries the sequence number, so a read can check it got the packet it asked for;
	// assert, not require, as this also runs off the test goroutine
	write := func(t *testing.T, buff *Buffer, sn uint16) {
		payload := make([]byte, 100)
		binary.BigEndian.PutUint16(payload, sn)
		pkt := &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: sn, Timestamp: uint32(sn) * 960, SSRC: 123},
			Payload: payload,
		}
		b, err := pkt.Marshal()
		if assert.NoError(t, err) {
			_, err = buff.Write(b)
			assert.NoError(t, err)
		}
	}

	t.Run("a read runs while another read holds the lock, a write waits", func(t *testing.T) {
		buff := newBound(t)
		for sn := uint16(1000); sn < 1010; sn++ {
			write(t, buff, sn)
		}
		esn := buff.rtpStats.ExtendedHighestSequenceNumber()

		buff.RLock() // a read in progress
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(buff.RUnlock) }
		t.Cleanup(unlock) // so a failure below does not leave the lock held

		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			n, err := buff.GetPacket(make([]byte, 1500), esn)
			assert.NoError(t, err)
			assert.Positive(t, n)
		}()
		require.Eventually(t, func() bool {
			select {
			case <-readDone:
				return true
			default:
				return false
			}
		}, time.Second, 5*time.Millisecond, "a read must not wait for another read")

		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			write(t, buff, 1010)
		}()
		select {
		case <-writeDone:
			t.Fatal("a write must wait for the read to finish")
		case <-time.After(50 * time.Millisecond):
		}

		unlock()
		select {
		case <-writeDone:
		case <-time.After(time.Second):
			t.Fatal("the write must go through once the read is done")
		}
	})

	t.Run("concurrent reads get the packet they ask for while writes continue", func(t *testing.T) {
		buff := newBound(t)
		const first, numPackets = uint16(2000), 2000
		write(t, buff, first)
		base := buff.rtpStats.ExtendedHighestSequenceNumber() - uint64(first)

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, 1500)
				var pkt rtp.Packet
				for {
					select {
					case <-stop:
						return
					default:
					}
					esn := buff.rtpStats.ExtendedHighestSequenceNumber()
					n, err := buff.GetPacket(buf, esn)
					if err != nil {
						continue // the ring may have moved on
					}
					if assert.NoError(t, pkt.Unmarshal(buf[:n])) {
						assert.Equal(t, uint16(esn-base), pkt.SequenceNumber)
						assert.Equal(t, pkt.SequenceNumber, binary.BigEndian.Uint16(pkt.Payload))
					}
				}
			}()
		}

		for sn := first + 1; sn < first+numPackets; sn++ {
			write(t, buff, sn)
		}
		close(stop)
		wg.Wait()
	})
}

func TestSendPLIThrottle(t *testing.T) {
	buff := NewBuffer(123, 1, 1)
	buff.codecType = webrtc.RTPCodecTypeVideo
	var plis atomic.Int32
	buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
		for _, pkt := range fb {
			if _, ok := pkt.(*rtcp.PictureLossIndication); ok {
				plis.Inc()
			}
		}
	})
	require.NoError(t, buff.Bind(webrtc.RTPParameters{
		Codecs: []webrtc.RTPCodecParameters{vp8Codec},
	}, vp8Codec.RTPCodecCapability, 0))
	buff.SetPLIThrottle(int64(time.Minute))

	// many subscribers asking at once send one PLI upstream
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buff.SendPLI(false)
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), plis.Load())

	// force bypasses the throttle and restarts the window
	buff.SendPLI(true)
	require.Equal(t, int32(2), plis.Load())
	buff.SendPLI(false)
	require.Equal(t, int32(2), plis.Load())

	// a restarted stream needs a key frame right away, the old window does not apply
	buff.Lock()
	buff.restartStreamLocked("test", false)
	buff.Unlock()
	buff.SendPLI(false)
	require.Equal(t, int32(3), plis.Load())
}

// ddBufferWriter writes single packet VP8 frames with a dependency descriptor into a buffer
type ddBufferWriter struct {
	t         *testing.T
	buff      *Buffer
	structure *dd.FrameDependencyStructure
	sn        uint16
	readBuf   []byte
}

const ddBufferTestExtID = 5

func newDDBufferWriter(t *testing.T) *ddBufferWriter {
	buff := NewBuffer(123, 100, 100)
	require.NoError(t, buff.Bind(webrtc.RTPParameters{
		HeaderExtensions: []webrtc.RTPHeaderExtensionParameter{{URI: dd.ExtensionURI, ID: ddBufferTestExtID}},
		Codecs:           []webrtc.RTPCodecParameters{vp8Codec},
	}, vp8Codec.RTPCodecCapability, 0))
	t.Cleanup(func() { buff.Close() })
	return &ddBufferWriter{t: t, buff: buff, readBuf: make([]byte, 1500)}
}

// write sends a key frame when attached is set, a delta frame otherwise. It returns the
// packet the buffer makes available to forwarders, nil when the buffer dropped it.
func (w *ddBufferWriter) write(frameNumber uint16, attached *dd.FrameDependencyStructure) *ExtPacket {
	w.t.Helper()
	var (
		template *dd.FrameDependencyTemplate
		payload  []byte
	)
	if attached != nil {
		w.structure = attached
		template, payload = attached.Templates[0], []byte{0x10, 0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a}
	} else {
		template, payload = w.structure.Templates[1], []byte{0x10, 0x01, 0x00, 0x00}
	}
	ddBuf, err := (&dd.DependencyDescriptorExtension{
		Descriptor: &dd.DependencyDescriptor{
			FirstPacketInFrame: true,
			LastPacketInFrame:  true,
			FrameNumber:        frameNumber,
			FrameDependencies:  template,
			AttachedStructure:  attached,
		},
		Structure: w.structure,
	}).Marshal()
	require.NoError(w.t, err)

	w.sn++
	p := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    uint8(vp8Codec.PayloadType),
			SequenceNumber: w.sn,
			Timestamp:      uint32(w.sn) * 3000,
			SSRC:           123,
			Marker:         true,
		},
		Payload: payload,
	}
	require.NoError(w.t, p.SetExtension(ddBufferTestExtID, ddBuf))
	raw, err := p.Marshal()
	require.NoError(w.t, err)
	_, _ = w.buff.Write(raw)

	w.buff.BufferBase.RLock()
	queued := w.buff.extPackets.Len()
	w.buff.BufferBase.RUnlock()
	if queued == 0 {
		return nil
	}
	ep, err := w.buff.ReadExtended(w.readBuf)
	require.NoError(w.t, err)
	return ep
}

// pause makes the next packet arrive after the parser's restart threshold
func (w *ddBufferWriter) pause() {
	w.buff.BufferBase.Lock()
	w.buff.ddParser.lastPacketAt = time.Now().Add(-time.Minute)
	w.buff.BufferBase.Unlock()
}

// A simulcast layer paused by dynacast resumes with a frame number that libwebrtc counts
// across all layers, so it can be more than half the 16 bit range away from the last one.
// The parser restarts on the gap instead of unwrapping against the stale frame number.
func TestDependencyDescriptorResumeAfterLongPause(t *testing.T) {
	w := newDDBufferWriter(t)
	var lastExtFN uint64
	write := func(frameNumber uint16, attached *dd.FrameDependencyStructure, restartGeneration int) {
		t.Helper()
		ep := w.write(frameNumber, attached)
		require.NotNil(t, ep, "frame %d dropped", frameNumber)
		require.NotNil(t, ep.DependencyDescriptor)
		require.Equal(t, restartGeneration, ep.DependencyDescriptor.RestartGeneration)
		require.Greater(t, ep.DependencyDescriptor.ExtFrameNum, lastExtFN, "frame %d", frameNumber)
		lastExtFN = ep.DependencyDescriptor.ExtFrameNum
		ReleaseExtPacket(ep)
	}
	// three simulcast layers share the frame counter
	const step = 3

	// a few minutes of the layer, less than half the 16 bit range of frame numbers
	fn := uint16(64000)
	write(fn, newL1T1Structure(0), 0)
	for range 1500 {
		fn += step
		write(fn, nil, 0)
	}

	// dynacast pauses the layer, the other layers keep advancing the frame counter
	w.pause()

	// resume more than half the range away and run past the first frame number seen
	fn = 40200
	write(fn, newL1T1Structure(1), 1)
	for range 10000 {
		fn += step
		write(fn, nil, 1)
	}
}

// A stream that resumes after a gap without a key frame cannot be parsed once the parser
// restarts, so the buffer asks the publisher for one. A stream that resumes with a key frame
// has its structure and needs no request.
func TestDependencyDescriptorRestartRequestsKeyFrame(t *testing.T) {
	w := newDDBufferWriter(t)
	var plis atomic.Int32
	w.buff.OnRtcpFeedback(func(fb []rtcp.Packet) {
		for _, pkt := range fb {
			if _, ok := pkt.(*rtcp.PictureLossIndication); ok {
				plis.Inc()
			}
		}
	})

	fn := uint16(100)
	ep := w.write(fn, newL1T1Structure(0))
	require.NotNil(t, ep)
	ReleaseExtPacket(ep)
	// the seeder started by Bind is done once the stream has a key frame, its last tick can
	// still send one PLI
	w.buff.StopKeyFrameSeeder()
	time.Sleep(1500 * time.Millisecond)
	plis.Store(0)

	// resume with a key frame, longer than a seeder tick
	w.pause()
	fn++
	ep = w.write(fn, newL1T1Structure(1))
	require.NotNil(t, ep)
	require.True(t, ep.DependencyDescriptor.Restarted)
	ReleaseExtPacket(ep)
	time.Sleep(1500 * time.Millisecond)
	require.Zero(t, plis.Load())

	// resume with delta frames
	w.pause()
	for range 3 {
		fn++
		if ep := w.write(fn, nil); ep != nil {
			ReleaseExtPacket(ep)
		}
	}
	require.Eventually(t, func() bool { return plis.Load() > 0 }, 3*time.Second, 50*time.Millisecond)
}

func TestGetPacketForStream(t *testing.T) {
	newBound := func() *Buffer {
		b := NewBuffer(123, 100, 100)
		b.OnRtcpFeedback(func([]rtcp.Packet) {})
		require.NoError(t, b.Bind(webrtc.RTPParameters{Codecs: []webrtc.RTPCodecParameters{opusCodec}}, opusCodec.RTPCodecCapability, 0))
		t.Cleanup(func() { b.Close() })
		return b
	}
	write := func(b *Buffer, tail byte) *ExtPacket {
		raw, err := (&rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 111, SSRC: 123, SequenceNumber: 6000, Timestamp: 90000},
			Payload: []byte{tail},
		}).Marshal()
		require.NoError(t, err)
		_, err = b.Write(raw)
		require.NoError(t, err)
		ep, err := b.ReadExtended(make([]byte, 1500))
		require.NoError(t, err)
		t.Cleanup(func() { ReleaseExtPacket(ep) })
		return ep
	}

	b := newBound()
	old := write(b, 0x11)
	buf := make([]byte, 1500)
	n, err := b.GetPacketForStream(buf, old.ExtSequenceNumber, old.StreamGeneration)
	require.NoError(t, err)
	require.Equal(t, old.RawPacket, buf[:n])

	// A different buffer with the same SSRC and sequence number is not the old cache.
	other := newBound()
	write(other, 0x22)
	_, err = other.GetPacketForStream(buf, old.ExtSequenceNumber, old.StreamGeneration)
	require.ErrorIs(t, err, bucket.ErrPacketMismatch)

	for _, tail := range []byte{0x22, 0x33} {
		b.RestartStream("test")
		// Resync is deferred until the next write, but old metadata is already obsolete.
		_, err = b.GetPacketForStream(buf, old.ExtSequenceNumber, old.StreamGeneration)
		require.ErrorIs(t, err, bucket.ErrPacketMismatch)
		fresh := write(b, tail)
		_, err = b.GetPacketForStream(buf, old.ExtSequenceNumber, old.StreamGeneration)
		require.ErrorIs(t, err, bucket.ErrPacketMismatch)
		n, err = b.GetPacketForStream(buf, fresh.ExtSequenceNumber, fresh.StreamGeneration)
		require.NoError(t, err)
		require.Equal(t, fresh.RawPacket, buf[:n])
		old = fresh
	}
	require.NoError(t, b.Close())
	_, err = b.GetPacketForStream(buf, old.ExtSequenceNumber, old.StreamGeneration)
	require.ErrorIs(t, err, io.EOF)
}

func TestHandleIncomingPacketStreamGeneration(t *testing.T) {
	b := NewBuffer(123, 100, 100)
	b.OnRtcpFeedback(func([]rtcp.Packet) {})
	require.NoError(t, b.Bind(webrtc.RTPParameters{Codecs: []webrtc.RTPCodecParameters{opusCodec}}, opusCodec.RTPCodecCapability, 0))
	t.Cleanup(func() { b.Close() })

	handle := func(sn uint16) (uint64, uint64, []byte) {
		raw, err := (&rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 111, SSRC: 123, SequenceNumber: sn, Timestamp: 90000},
			Payload: []byte{byte(sn)},
		}).Marshal()
		require.NoError(t, err)
		esn, generation, err := b.HandleIncomingPacket(raw, nil, time.Now().UnixNano(), false, false, nil, 0)
		require.NoError(t, err)
		return esn, generation, raw
	}

	buf := make([]byte, 1500)
	oldESN, oldGeneration, raw := handle(6000)
	require.NotZero(t, oldGeneration)
	n, err := b.GetPacketForStream(buf, oldESN, oldGeneration)
	require.NoError(t, err)
	require.Equal(t, raw, buf[:n])

	b.RestartStream("test")
	esn, generation, raw := handle(6000)
	require.NotEqual(t, oldGeneration, generation)
	_, err = b.GetPacketForStream(buf, oldESN, oldGeneration)
	require.ErrorIs(t, err, bucket.ErrPacketMismatch)
	n, err = b.GetPacketForStream(buf, esn, generation)
	require.NoError(t, err)
	require.Equal(t, raw, buf[:n])
}

func TestFirstPacketTime(t *testing.T) {
	for _, isRestarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted=%v", isRestarted), func(t *testing.T) {
			b := NewBuffer(123, 100, 100)
			b.OnRtcpFeedback(func([]rtcp.Packet) {})
			require.NoError(t, b.Bind(webrtc.RTPParameters{Codecs: []webrtc.RTPCodecParameters{opusCodec}}, opusCodec.RTPCodecCapability, 0))
			t.Cleanup(func() { b.Close() })

			handle := func(sn uint16) {
				raw, err := (&rtp.Packet{
					Header:  rtp.Header{Version: 2, PayloadType: 111, SSRC: 123, SequenceNumber: sn, Timestamp: 90000},
					Payload: []byte{1},
				}).Marshal()
				require.NoError(t, err)
				_, _, err = b.HandleIncomingPacket(raw, nil, time.Now().UnixNano(), false, false, nil, 0)
				require.NoError(t, err)
			}

			require.Zero(t, b.GetFirstPacketTime())
			before := mono.Now()
			handle(6000)
			after := mono.Now()

			// the restart comes before any read of the time
			time.Sleep(time.Millisecond)
			if isRestarted {
				b.RestartStream("test")
			}
			handle(6001)
			require.WithinRange(t, b.GetFirstPacketTime(), before, after)
		})
	}
}

func TestTemporalLayerFpsRejectsNegativeSpatial(t *testing.T) {
	b := NewBuffer(123, 1, 1)
	require.Nil(t, b.GetTemporalLayerFpsForSpatial(-1))
	require.Nil(t, b.GetTemporalLayerFpsForSpatial(DefaultMaxLayerSpatial+1))
}

func TestNACKGapOnlyPushesRetainedPackets(t *testing.T) {
	for _, gap := range []uint64{0, 1, 50, 100, 32767, 65535, 1 << 40} {
		b := NewBuffer(123, 1, 1)
		b.nacker = nack.NewNACKQueue(nack.NackQueueParamsDefault)
		end := uint64(1 << 50)
		b.updateNACKState(uint16(end), rtpstats.RTPFlowState{LossStartInclusive: end - gap, LossEndExclusive: end})
		require.Len(t, b.nacker.Nacks(), int(min(gap, uint64(nack.NackQueueParamsDefault.MaxNacks))))
	}
}

func TestVP9PacketRejectsEmptyFramePayload(t *testing.T) {
	b := NewBuffer(123, 1, 1)
	b.codecType = webrtc.RTPCodecTypeVideo
	b.mime = mime.MimeTypeVP9
	require.Error(t, b.processVideoPacket(&ExtPacket{Packet: &rtp.Packet{Payload: []byte{0x08}}}))
}

func TestVideoPacketRejectsUnsupportedLayers(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		payload    []byte
		valid      bool
	}{
		{"supported temporal", "video/vp9", []byte{0x28, 3 << 5, 0, 1}, true},
		{"unsupported temporal", "video/vp9", []byte{0x28, 7 << 5, 0, 1}, false},
		{"unsupported spatial", "video/vp9", []byte{0x28, 3 << 1, 0, 1}, false},
		{"invalid h265 temporal", "video/h265", []byte{0, 0}, false},
		{"unsupported h265 temporal", "video/h265", []byte{0, 7}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBuffer(123, 1, 1)
			b.codecType = webrtc.RTPCodecTypeVideo
			b.mime = mime.NormalizeMimeType(tc.mime)
			ep := &ExtPacket{Packet: &rtp.Packet{Payload: tc.payload}}
			err := b.processVideoPacket(ep)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestBindRejectsEmptyNegotiatedCodecs(t *testing.T) {
	b := NewBuffer(123, 1, 1)
	require.ErrorIs(t, b.Bind(webrtc.RTPParameters{}, vp8Codec.RTPCodecCapability, 0), errInvalidCodec)
	require.Nil(t, b.rtpStats)
}

func TestFactoryBoundsRTPAndRTCPStreams(t *testing.T) {
	for _, packetType := range []packetio.BufferPacketType{packetio.RTPBufferPacket, packetio.RTCPBufferPacket} {
		t.Run(map[packetio.BufferPacketType]string{packetio.RTPBufferPacket: "RTP", packetio.RTCPBufferPacket: "RTCP"}[packetType], func(t *testing.T) {
			f := NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()
			var calls syncatomic.Int32
			notified := make(chan struct{}, 2)
			// Cleanup may re-enter the factory; callback execution must not hold its lock.
			f.OnOverflow(func() { f.GetBufferPair(0); calls.Add(1); notified <- struct{}{} })
			existing := f.GetOrNew(packetType, 0)
			for ssrc := uint32(1); ssrc < limits.MaxMediaBuffers; ssrc++ {
				f.GetOrNew(packetType, ssrc)
			}
			for ssrc := uint32(limits.MaxMediaBuffers); ssrc < limits.MaxMediaBuffers+1000; ssrc++ {
				rejected := f.GetOrNew(packetType, ssrc)
				_, err := rejected.Write([]byte{1})
				require.ErrorIs(t, err, io.ErrClosedPipe)
				_, err = rejected.Read(nil)
				require.ErrorIs(t, err, io.EOF)
				require.NoError(t, rejected.Close())
			}
			select {
			case <-notified:
			case <-time.After(time.Second):
				t.Fatal("overflow did not terminate owner")
			}
			require.Equal(t, int32(1), calls.Load())
			require.Len(t, f.rtpBuffers, map[bool]int{true: limits.MaxMediaBuffers, false: 0}[packetType == packetio.RTPBufferPacket])
			require.Equal(t, limits.MaxMediaBuffers, len(f.rtpBuffers)+len(f.rtcpReaders))
			require.Same(t, existing, f.GetOrNew(packetType, 0))
			// A transport attaching after overflow is also notified.
			f.OnOverflow(func() { notified <- struct{}{} })
			select {
			case <-notified:
			case <-time.After(time.Second):
				t.Fatal("late owner was not terminated")
			}
			for _, b := range f.rtpBuffers {
				require.NoError(t, b.Close())
			}
			for _, b := range f.rtcpReaders {
				require.NoError(t, b.Close())
			}
		})
	}
}

func TestFactoryCombinedBudgetAndTerminalOverflow(t *testing.T) {
	f := NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()
	var existing io.ReadWriteCloser
	for ssrc := uint32(0); ssrc < limits.MaxMediaBuffers/2; ssrc++ {
		f.GetOrNew(packetio.RTPBufferPacket, ssrc)
		existing = f.GetOrNew(packetio.RTCPBufferPacket, ssrc)
	}
	// Concurrent creation cannot bypass the shared budget or multiply cleanup.
	var calls syncatomic.Int32
	done := make(chan struct{})
	f.OnOverflow(func() { calls.Add(1); close(done) })
	var wg sync.WaitGroup
	for ssrc := uint32(10000); ssrc < 10100; ssrc++ {
		wg.Add(1)
		go func() { defer wg.Done(); f.GetOrNew(packetio.RTCPBufferPacket, ssrc) }()
	}
	wg.Wait()
	<-done
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, limits.MaxMediaBuffers, len(f.rtpBuffers)+len(f.rtcpReaders))
	require.NoError(t, existing.Close())
	_, err := f.GetOrNew(packetio.RTCPBufferPacket, 50000).Write(nil)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	for _, b := range f.rtpBuffers {
		require.NoError(t, b.Close())
	}
	for _, b := range f.rtcpReaders {
		require.NoError(t, b.Close())
	}
}

func TestGetTemporalLayerFpsForSpatialOutOfRange(t *testing.T) {
	base := NewBufferBase(BufferBaseParams{
		SSRC:         1234,
		MaxVideoPkts: 500,
		MaxAudioPkts: 200,
	})
	t.Cleanup(func() { base.CloseWithReason("test") })

	require.NotPanics(t, func() {
		require.Nil(t, base.GetTemporalLayerFpsForSpatial(InvalidLayerSpatial))
		require.Nil(t, base.GetTemporalLayerFpsForSpatial(DefaultMaxLayerSpatial+1))
	})
}

func TestBufferH264DependencyDescriptor(t *testing.T) {
	h264Codec := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  "video/h264",
			ClockRate: 90000,
			RTCPFeedback: []webrtc.RTCPFeedback{{
				Type: "nack",
			}},
		},
		PayloadType: 102,
	}
	const ddExtID = 5

	t.Run("parses temporal layer from dependency descriptor", func(t *testing.T) {
		buff := NewBuffer(123, 100, 100)
		require.NoError(t, buff.Bind(webrtc.RTPParameters{
			HeaderExtensions: []webrtc.RTPHeaderExtensionParameter{{URI: dd.ExtensionURI, ID: ddExtID}},
			Codecs:           []webrtc.RTPCodecParameters{h264Codec},
		}, h264Codec.RTPCodecCapability, 0))
		t.Cleanup(func() { buff.Close() })

		buff.BufferBase.RLock()
		require.NotNil(t, buff.ddParser)
		require.NotNil(t, buff.frameRateCalculator[0])
		buff.BufferBase.RUnlock()

		l1t3 := &dd.FrameDependencyStructure{
			StructureId:                  0,
			NumDecodeTargets:             3,
			NumChains:                    1,
			DecodeTargetProtectedByChain: []int{0, 0, 0},
			Templates: []*dd.FrameDependencyTemplate{
				{
					SpatialId:               0,
					TemporalId:              0,
					DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetSwitch, dd.DecodeTargetSwitch, dd.DecodeTargetSwitch},
					ChainDiffs:              []int{0},
				},
				{
					SpatialId:               0,
					TemporalId:              1,
					DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetSwitch, dd.DecodeTargetRequired},
					FrameDiffs:              []int{2},
					ChainDiffs:              []int{2},
				},
				{
					SpatialId:               0,
					TemporalId:              2,
					DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetNotPresent, dd.DecodeTargetDiscardable},
					FrameDiffs:              []int{1},
					ChainDiffs:              []int{1},
				},
			},
		}

		readBuf := make([]byte, 1500)
		send := func(sn uint16, fn uint16, tmplIdx int, attached *dd.FrameDependencyStructure, payload []byte) *ExtPacket {
			t.Helper()
			ddBuf, err := (&dd.DependencyDescriptorExtension{
				Descriptor: &dd.DependencyDescriptor{
					FirstPacketInFrame: true,
					LastPacketInFrame:  true,
					FrameNumber:        fn,
					FrameDependencies:  l1t3.Templates[tmplIdx],
					AttachedStructure:  attached,
				},
				Structure: l1t3,
			}).Marshal()
			require.NoError(t, err)
			p := rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					PayloadType:    uint8(h264Codec.PayloadType),
					SequenceNumber: sn,
					Timestamp:      uint32(sn) * 3000,
					SSRC:           123,
					Marker:         true,
				},
				Payload: payload,
			}
			require.NoError(t, p.SetExtension(ddExtID, ddBuf))
			raw, err := p.Marshal()
			require.NoError(t, err)
			_, err = buff.Write(raw)
			require.NoError(t, err)
			ep, err := buff.ReadExtended(readBuf)
			require.NoError(t, err)
			return ep
		}

		keyEp := send(1, 10, 0, l1t3, []byte{0x67, 0x42, 0x00, 0x1f})
		require.NotNil(t, keyEp.DependencyDescriptor)
		require.True(t, keyEp.IsKeyFrame)
		require.Equal(t, int32(0), keyEp.Temporal)
		require.Equal(t, InvalidLayerSpatial, keyEp.Spatial)
		ReleaseExtPacket(keyEp)

		tl2Ep := send(2, 11, 2, nil, []byte{0x01, 0x9a, 0x00, 0x00})
		require.NotNil(t, tl2Ep.DependencyDescriptor)
		require.False(t, tl2Ep.IsKeyFrame)
		require.Equal(t, int32(2), tl2Ep.Temporal)
		require.Equal(t, InvalidLayerSpatial, tl2Ep.Spatial)
		ReleaseExtPacket(tl2Ep)

		tl1Ep := send(3, 12, 1, nil, []byte{0x41, 0x9a, 0x00, 0x00})
		require.NotNil(t, tl1Ep.DependencyDescriptor)
		require.Equal(t, int32(1), tl1Ep.Temporal)
		require.Equal(t, InvalidLayerSpatial, tl1Ep.Spatial)
		ReleaseExtPacket(tl1Ep)
	})

	t.Run("disables dd parser and recalculates fps when publisher stops sending descriptor", func(t *testing.T) {
		buff := NewBuffer(123, 100, 100)
		require.NoError(t, buff.Bind(webrtc.RTPParameters{
			HeaderExtensions: []webrtc.RTPHeaderExtensionParameter{{URI: dd.ExtensionURI, ID: ddExtID}},
			Codecs:           []webrtc.RTPCodecParameters{h264Codec},
		}, h264Codec.RTPCodecCapability, 0))
		t.Cleanup(func() { buff.Close() })

		l1t1 := newL1T1Structure(0)
		readBuf := make([]byte, 1500)
		writePacket := func(sn uint16, ts uint32, ddBuf []byte, payload []byte) *ExtPacket {
			t.Helper()
			p := rtp.Packet{
				Header: rtp.Header{
					Version:        2,
					PayloadType:    uint8(h264Codec.PayloadType),
					SequenceNumber: sn,
					Timestamp:      ts,
					SSRC:           123,
					Marker:         true,
				},
				Payload: payload,
			}
			if ddBuf != nil {
				require.NoError(t, p.SetExtension(ddExtID, ddBuf))
			}
			raw, err := p.Marshal()
			require.NoError(t, err)
			_, err = buff.Write(raw)
			require.NoError(t, err)
			ep, err := buff.ReadExtended(readBuf)
			require.NoError(t, err)
			return ep
		}

		// Complete descriptor-based FPS calculation first (30 fps at 90 kHz).
		for sn := uint16(1); sn <= 12; sn++ {
			var (
				attached *dd.FrameDependencyStructure
				tmpl     = l1t1.Templates[1]
				payload  = []byte{0x41, 0x9a, 0x00, 0x00}
			)
			if sn == 1 {
				attached = l1t1
				tmpl = l1t1.Templates[0]
				payload = []byte{0x67, 0x42, 0x00, 0x1f}
			}
			ddBuf, err := (&dd.DependencyDescriptorExtension{
				Descriptor: &dd.DependencyDescriptor{
					FirstPacketInFrame: true,
					LastPacketInFrame:  true,
					FrameNumber:        sn,
					FrameDependencies:  tmpl,
					AttachedStructure:  attached,
				},
				Structure: l1t1,
			}).Marshal()
			require.NoError(t, err)
			ReleaseExtPacket(writePacket(sn, uint32(sn)*3000, ddBuf, payload))
		}

		buff.BufferBase.RLock()
		require.True(t, buff.frameRateCalculated)
		buff.BufferBase.RUnlock()
		ddFps := buff.GetTemporalLayerFpsForSpatial(0)
		require.NotEmpty(t, ddFps)
		require.Greater(t, ddFps[0], float32(25))

		// Stop sending DD and stream at 20 fps (4500 ticks/frame at 90 kHz);
		// the fallback H26x calculator must re-run and publish the new rate.
		const baseTS = uint32(12 * 3000)
		for i := uint16(1); i <= 62; i++ {
			sn := 12 + i
			ts := baseTS + uint32(i)*4500
			payload := []byte{0x41, 0x9a, 0x00, 0x00}
			if i == 1 {
				payload = []byte{0x67, 0x42, 0x00, 0x1f}
			}
			ep := writePacket(sn, ts, nil, payload)
			if i == 1 {
				require.Nil(t, ep.DependencyDescriptor)
				require.True(t, ep.IsKeyFrame)
				require.Equal(t, int32(0), ep.Temporal)
				require.Equal(t, InvalidLayerSpatial, ep.Spatial)
				buff.BufferBase.RLock()
				require.Nil(t, buff.ddParser)
				require.NotNil(t, buff.frameRateCalculator[0])
				require.Nil(t, buff.frameRateCalculator[1])
				require.False(t, buff.frameRateCalculated)
				buff.BufferBase.RUnlock()
			}
			ReleaseExtPacket(ep)
		}

		buff.BufferBase.RLock()
		require.True(t, buff.frameRateCalculated)
		buff.BufferBase.RUnlock()
		fallbackFps := buff.GetTemporalLayerFpsForSpatial(0)
		require.NotEmpty(t, fallbackFps)
		require.InDelta(t, 20.0, fallbackFps[0], 1.0)
	})
}

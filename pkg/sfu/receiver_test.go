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

package sfu

import (
	"fmt"
	"hash/fnv"
	"io"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/gammazero/workerpool"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils/mono"
)

func TestWebRTCReceiver_OnCloseHandler(t *testing.T) {
	type args struct {
		fn func()
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "Must set on close handler function",
			args: args{
				fn: func() {},
			},
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			w := &WebRTCReceiver{}
			w.OnCloseHandler(tt.args.fn)
			assert.NotNil(t, w.onCloseHandler)
		})
	}
}

type receiverCloseTestSender struct {
	TrackSender
	subscriberID                   livekit.ParticipantID
	upTrackMaxPublishedLayerChange func(int32)
}

func (s *receiverCloseTestSender) SubscriberID() livekit.ParticipantID {
	return s.subscriberID
}

func (s *receiverCloseTestSender) UpTrackMaxPublishedLayerChange(layer int32) {
	if s.upTrackMaxPublishedLayerChange != nil {
		s.upTrackMaxPublishedLayerChange(layer)
	}
}

func (s *receiverCloseTestSender) UpTrackMaxTemporalLayerSeenChange(int32) {}

func TestReceiverBaseAddDownTrackReturnsClosedWhenCloseWinsRace(t *testing.T) {
	receiver := NewReceiverBase(
		ReceiverBaseParams{
			TrackID:  "track",
			StreamID: "stream",
			Kind:     webrtc.RTPCodecTypeAudio,
			Codec: webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{
					MimeType:  webrtc.MimeTypeOpus,
					ClockRate: 48000,
					Channels:  2,
				},
				PayloadType: 111,
			},
			Logger: logger.GetLogger(),
		},
		&livekit.TrackInfo{
			Sid:    "track",
			Type:   livekit.TrackType_AUDIO,
			Source: livekit.TrackSource_MICROPHONE,
		},
		ReceiverCodecStateNormal,
	)

	enteredAdd := make(chan struct{})
	resumeAdd := make(chan struct{})
	track := &receiverCloseTestSender{
		subscriberID: "subscriber",
		upTrackMaxPublishedLayerChange: func(int32) {
			close(enteredAdd)
			<-resumeAdd
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- receiver.AddDownTrack(track)
	}()

	// AddDownTrack has passed its initial IsClosed check and is paused
	// before reaching the final TryStore.
	<-enteredAdd

	// Close terminally drains/closes the spreader before AddDownTrack resumes.
	receiver.Close("test", false)
	close(resumeAdd)

	err := <-errCh
	require.ErrorIs(t, err, ErrReceiverClosed)
	require.True(t, receiver.IsClosed())
	require.Empty(t, receiver.GetDownTracks())
}

func TestReceiverBaseSetMaxExpectedSpatialLayerClampsOutOfRange(t *testing.T) {
	receiver := NewReceiverBase(
		ReceiverBaseParams{
			TrackID:  "track",
			StreamID: "stream",
			Kind:     webrtc.RTPCodecTypeVideo,
			Codec: webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{
					MimeType:  webrtc.MimeTypeVP8,
					ClockRate: 90000,
				},
				PayloadType: 96,
			},
			Logger: logger.GetLogger(),
		},
		&livekit.TrackInfo{
			Sid:    "track",
			Type:   livekit.TrackType_VIDEO,
			Source: livekit.TrackSource_CAMERA,
		},
		ReceiverCodecStateNormal,
	)
	defer receiver.Close("test", false)

	// layers below InvalidLayerSpatial and above DefaultMaxLayerSpatial are clamped
	require.NotPanics(t, func() { receiver.SetMaxExpectedSpatialLayer(-2) })
	require.NotPanics(t, func() { receiver.SetMaxExpectedSpatialLayer(buffer.DefaultMaxLayerSpatial + 5) })
	require.NotPanics(t, func() { receiver.SetMaxExpectedSpatialLayer(buffer.InvalidLayerSpatial) })
}

// burstBuffer serves count packets from ReadExtended, then io.EOF.
type burstBuffer struct {
	buffer.BufferProvider
	count int
}

func (b *burstBuffer) ReadExtended([]byte) (*buffer.ExtPacket, error) {
	if b.count == 0 {
		return nil, io.EOF
	}
	b.count--
	return &buffer.ExtPacket{
		Arrival: mono.UnixNano(),
		Packet:  &rtp.Packet{Header: rtp.Header{PayloadType: 111}},
	}, nil
}

type writeTestSender struct {
	receiverCloseTestSender
}

func (s *writeTestSender) WriteRTP(*buffer.ExtPacket, int32) int32 {
	return 1
}

func (s *writeTestSender) Close() {}

func TestReceiverBaseRecordsProcessingPerSubscriber(t *testing.T) {
	receiver := NewReceiverBase(
		ReceiverBaseParams{
			TrackID:  "track",
			StreamID: "stream",
			Kind:     webrtc.RTPCodecTypeAudio,
			Codec: webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{
					MimeType:  webrtc.MimeTypeOpus,
					ClockRate: 48000,
					Channels:  2,
				},
				PayloadType: 111,
			},
			Logger: logger.GetLogger(),
		},
		&livekit.TrackInfo{
			Sid:    "track",
			Type:   livekit.TrackType_AUDIO,
			Source: livekit.TrackSource_MICROPHONE,
		},
		ReceiverCodecStateNormal,
	)
	defer receiver.Close("test", false)

	fs := &ForwardStats{ring: make([]forwardIntervalSummary, 1)}
	receiver.SetForwardStats(fs)
	require.NoError(t, receiver.AddDownTrack(&writeTestSender{receiverCloseTestSender{subscriberID: "subscriber"}}))

	buff := &burstBuffer{count: 6}

	var wg sync.WaitGroup
	wg.Add(1)
	receiver.forwardRTP(0, buff, receiver.forwardersGeneration.Load(), &wg)

	fs.flush()
	summ := fs.ring[0]
	require.Equal(t, int64(6), summ.transit.count)
	// every packet written to a subscriber carries its processing per subscriber
	require.Equal(t, int64(6), summ.processingPerSubscriber.count)
}

func BenchmarkWriteRTP(b *testing.B) {
	cases := []int{1, 2, 5, 10, 100, 250, 500}
	workers := runtime.NumCPU()
	wp := workerpool.New(workers)
	for _, c := range cases {
		// fills each bucket with a max of 50, i.e. []int{50, 50} for c=100
		fill := make([]int, 0)
		for i := 50; ; i += 50 {
			if i > c {
				fill = append(fill, c%50)
				break
			}

			fill = append(fill, 50)
			if i == c {
				break
			}
		}

		// splits c into numCPU buckets, i.e. []int{9, 9, 9, 9, 8, 8, 8, 8, 8, 8, 8, 8} for 12 cpus and c=100
		split := make([]int, workers)
		for i := range split {
			split[i] = c / workers
		}
		for i := 0; i < c%workers; i++ {
			split[i]++
		}

		b.Run(fmt.Sprintf("%d-Downtracks/Control", c), func(b *testing.B) {
			benchmarkNoPool(b, c)
		})
		b.Run(fmt.Sprintf("%d-Downtracks/Pool(Fill)", c), func(b *testing.B) {
			benchmarkPool(b, wp, fill)
		})
		b.Run(fmt.Sprintf("%d-Downtracks/Pool(Hash)", c), func(b *testing.B) {
			benchmarkPool(b, wp, split)
		})
		b.Run(fmt.Sprintf("%d-Downtracks/Goroutines", c), func(b *testing.B) {
			benchmarkGoroutine(b, split)
		})
		b.Run(fmt.Sprintf("%d-Downtracks/LoadBalanced", c), func(b *testing.B) {
			benchmarkLoadBalanced(b, workers, 2, c)
		})
		b.Run(fmt.Sprintf("%d-Downtracks/LBPool", c), func(b *testing.B) {
			benchmarkLoadBalancedPool(b, wp, workers, 2, c)
		})
	}
}

func benchmarkNoPool(b *testing.B, downTracks int) {
	for b.Loop() {
		for range downTracks {
			writeRTP()
		}
	}
}

func benchmarkPool(b *testing.B, wp *workerpool.WorkerPool, buckets []int) {
	for b.Loop() {
		var wg sync.WaitGroup
		for j := range buckets {
			downTracks := buckets[j]
			if downTracks == 0 {
				continue
			}
			wg.Add(1)
			wp.Submit(func() {
				defer wg.Done()
				for dt := 0; dt < downTracks; dt++ {
					writeRTP()
				}
			})
		}
		wg.Wait()
	}
}

func benchmarkGoroutine(b *testing.B, buckets []int) {
	for b.Loop() {
		var wg sync.WaitGroup
		for j := range buckets {
			downTracks := buckets[j]
			if downTracks == 0 {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for dt := 0; dt < downTracks; dt++ {
					writeRTP()
				}
			}()
		}
		wg.Wait()
	}
}

func benchmarkLoadBalanced(b *testing.B, numProcs, step, downTracks int) {
	for b.Loop() {
		start := atomic.NewUint64(0)
		step := uint64(step)
		end := uint64(downTracks)

		var wg sync.WaitGroup
		wg.Add(numProcs)
		for p := 0; p < numProcs; p++ {
			go func() {
				defer wg.Done()
				for {
					n := start.Add(step)
					if n >= end+step {
						return
					}

					for i := n - step; i < n && i < end; i++ {
						writeRTP()
					}
				}
			}()
		}
		wg.Wait()
	}
}

func benchmarkLoadBalancedPool(b *testing.B, wp *workerpool.WorkerPool, numProcs, step, downTracks int) {
	for b.Loop() {
		start := atomic.NewUint64(0)
		step := uint64(step)
		end := uint64(downTracks)

		var wg sync.WaitGroup
		wg.Add(numProcs)
		for p := 0; p < numProcs; p++ {
			wp.Submit(func() {
				defer wg.Done()
				for {
					n := start.Add(step)
					if n >= end+step {
						return
					}

					for i := n - step; i < n && i < end; i++ {
						writeRTP()
					}
				}
			})
		}
		wg.Wait()
	}
}

func writeRTP() {
	s := []byte("simulate some work")
	stop := 1900 + rand.Intn(200)
	for j := 0; j < stop; j++ {
		h := fnv.New128()
		s = h.Sum(s)
	}
}

func TestStreamTrackerManagerCloseIsTerminal(t *testing.T) {
	m := NewStreamTrackerManager(logger.GetLogger(), &livekit.TrackInfo{Type: livekit.TrackType_VIDEO}, mime.MimeTypeVP9, 90000, StreamTrackerManagerConfig{Video: DefaultStreamTrackerConfigVideo})
	require.NotNil(t, m.AddTracker(1))
	m.AddDependencyDescriptorTrackers()
	m.Close()
	for layer := range m.trackers {
		require.Nil(t, m.GetTracker(int32(layer)))
	}
	require.Nil(t, m.ddTracker)
	require.Nil(t, m.AddTracker(1))
	m.AddDependencyDescriptorTrackers()
	require.Nil(t, m.ddTracker)
}

type restartWakeBuffer struct {
	buffer.BufferProvider
	marked chan struct{}
	once   sync.Once
}

func (b *restartWakeBuffer) MarkForRestartStream(string) { b.once.Do(func() { close(b.marked) }) }

func (b *restartWakeBuffer) ReadExtended([]byte) (*buffer.ExtPacket, error) { return nil, io.EOF }

func TestDetectedReceiverRestartWakesIdleLayer(t *testing.T) {
	r := NewReceiverBase(ReceiverBaseParams{Kind: webrtc.RTPCodecTypeAudio, Logger: logger.GetLogger()}, &livekit.TrackInfo{Type: livekit.TrackType_AUDIO}, ReceiverCodecStateNormal)
	defer r.streamTrackerManager.Close()
	b := &restartWakeBuffer{marked: make(chan struct{})}
	r.buffers[1] = b
	r.forwardersWaitGroup.Add(1)
	oldWG := r.forwardersWaitGroup
	go func() { <-b.marked; oldWG.Done() }()
	done := make(chan struct{})
	go func() { r.restartInternal("detected", true); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		b.MarkForRestartStream("test cleanup")
		<-done
		t.Fatal("detected restart did not wake the idle forwarder")
	}
	r.waitForForwardersStop()
}

type resetSenderReportBuffer struct {
	*buffer.Buffer
	onReport func()
}

func (b *resetSenderReportBuffer) OnRtcpSenderReport(f func()) { b.onReport = f }

func (*resetSenderReportBuffer) GetSenderReportData() *livekit.RTCPSenderReportState { return nil }

func TestReceiverSkipsSenderReportResetByRestart(t *testing.T) {
	r := NewReceiverBase(ReceiverBaseParams{Kind: webrtc.RTPCodecTypeAudio, Logger: logger.GetLogger()}, &livekit.TrackInfo{Type: livekit.TrackType_AUDIO}, ReceiverCodecStateNormal)
	defer r.streamTrackerManager.Close()
	b := &resetSenderReportBuffer{Buffer: buffer.NewBuffer(1, 500, 200)}
	defer b.Close()
	r.setupBuffer(b, 0, 0, false)
	// a down track that does not implement HandleRTCPSenderReportData, any broadcast panics
	require.NoError(t, r.AddDownTrack(&receiverCloseTestSender{subscriberID: "subscriber"}))
	// The callback fires after RTP stats have been replaced and the report disappeared.
	require.NotNil(t, b.onReport)
	require.NotPanics(t, b.onReport)
}

type testRidTrack struct{ TrackRemote }

func (*testRidTrack) RID() string { return "custom" }

func TestReceiverRejectsOutOfRangeSpatialLayer(t *testing.T) {
	for _, layer := range []int32{-5, 3, 100} {
		r := NewReceiverBase(ReceiverBaseParams{Kind: webrtc.RTPCodecTypeVideo, Codec: webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}}, Logger: logger.GetLogger()}, &livekit.TrackInfo{Type: livekit.TrackType_VIDEO, Layers: []*livekit.VideoLayer{{Rid: "custom", SpatialLayer: layer}}}, ReceiverCodecStateNormal)
		w := &WebRTCReceiver{ReceiverBase: r}
		require.ErrorIs(t, w.AddUpTrack(&testRidTrack{}, nil), ErrInvalidLayer)
		r.streamTrackerManager.Close()
	}
}

type firstPacketBuffer struct {
	buffer.BufferProvider
	at time.Time
}

func (b *firstPacketBuffer) GetFirstPacketTime() time.Time { return b.at }

func TestReceiverStartTimesUseEarliestLayer(t *testing.T) {
	r := NewReceiverBase(ReceiverBaseParams{Kind: webrtc.RTPCodecTypeVideo, Logger: logger.GetLogger()}, &livekit.TrackInfo{Type: livekit.TrackType_VIDEO}, ReceiverCodecStateNormal)
	defer r.streamTrackerManager.Close()

	readyAt, firstPacketAt := r.GetStartTimes()
	require.NotZero(t, readyAt)
	require.Zero(t, firstPacketAt)

	first := readyAt.Add(time.Second)
	for layer, at := range []time.Time{first.Add(time.Second), {}, first} {
		r.buffers[layer] = &firstPacketBuffer{at: at}
	}
	_, firstPacketAt = r.GetStartTimes()
	require.Equal(t, first, firstPacketAt)
}

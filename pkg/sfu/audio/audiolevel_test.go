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

package audio

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	samplesPerBatch    = 25
	defaultActiveLevel = 30
	// requires two noisy samples to count
	defaultPercentile      = 10
	defaultObserveDuration = 500 // ms
)

func TestAudioLevel(t *testing.T) {
	t.Run("initially to return not noisy, within a few samples", func(t *testing.T) {
		clock := time.Now()
		a := createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration)

		_, noisy := a.GetLevel(clock.UnixNano())
		require.False(t, noisy)

		observeSamples(a, 28, 5, clock)
		clock = clock.Add(5 * 20 * time.Millisecond)

		_, noisy = a.GetLevel(clock.UnixNano())
		require.False(t, noisy)
	})

	t.Run("not noisy when all samples are below threshold", func(t *testing.T) {
		clock := time.Now()
		a := createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration)

		observeSamples(a, 35, 100, clock)
		clock = clock.Add(100 * 20 * time.Millisecond)

		_, noisy := a.GetLevel(clock.UnixNano())
		require.False(t, noisy)
	})

	t.Run("not noisy when less than percentile samples are above threshold", func(t *testing.T) {
		clock := time.Now()
		a := createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration)

		observeSamples(a, 35, samplesPerBatch-2, clock)
		clock = clock.Add((samplesPerBatch - 2) * 20 * time.Millisecond)
		observeSamples(a, 25, 1, clock)
		clock = clock.Add(20 * time.Millisecond)
		observeSamples(a, 35, 1, clock)
		clock = clock.Add(20 * time.Millisecond)

		_, noisy := a.GetLevel(clock.UnixNano())
		require.False(t, noisy)
	})

	t.Run("noisy when higher than percentile samples are above threshold", func(t *testing.T) {
		clock := time.Now()
		a := createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration)

		observeSamples(a, 35, samplesPerBatch-16, clock)
		clock = clock.Add((samplesPerBatch - 16) * 20 * time.Millisecond)
		observeSamples(a, 25, 8, clock)
		clock = clock.Add(8 * 20 * time.Millisecond)
		observeSamples(a, 29, 8, clock)
		clock = clock.Add(8 * 20 * time.Millisecond)

		level, noisy := a.GetLevel(clock.UnixNano())
		require.True(t, noisy)
		require.Greater(t, level, ConvertAudioLevel(float64(defaultActiveLevel)))
		require.Less(t, level, ConvertAudioLevel(float64(25)))
	})

	t.Run("not noisy when samples are stale", func(t *testing.T) {
		clock := time.Now()
		a := createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration)

		observeSamples(a, 25, 100, clock)
		clock = clock.Add(100 * 20 * time.Millisecond)
		level, noisy := a.GetLevel(clock.UnixNano())
		require.True(t, noisy)
		require.Greater(t, level, ConvertAudioLevel(float64(defaultActiveLevel)))
		require.Less(t, level, ConvertAudioLevel(float64(20)))

		// let enough time pass to make the samples stale
		clock = clock.Add(1500 * time.Millisecond)
		level, noisy = a.GetLevel(clock.UnixNano())
		require.Equal(t, float64(0.0), level)
		require.False(t, noisy)
	})

	t.Run("not noisy when samples are stale - with RTP timestamp", func(t *testing.T) {
		clock := time.Now()
		a := createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration)

		observeSamplesWithRTPTimestamp(a, 25, 100, clock)
		clock = clock.Add(100 * 20 * time.Millisecond)
		level, noisy := a.GetLevel(clock.UnixNano())
		require.True(t, noisy)
		require.Greater(t, level, ConvertAudioLevel(float64(defaultActiveLevel)))
		require.Less(t, level, ConvertAudioLevel(float64(20)))

		// let enough time pass to make the samples stale
		clock = clock.Add(1500 * time.Millisecond)
		level, noisy = a.GetLevel(clock.UnixNano())
		require.Equal(t, float64(0.0), level)
		require.False(t, noisy)
	})
}

// rtpAudio feeds 20 ms packets with RTP timestamps at 48 kHz.
type rtpAudio struct {
	a     *AudioLevel
	ts    uint32
	clock time.Time
}

func newRTPAudio() *rtpAudio {
	return &rtpAudio{
		a:     createAudioLevel(defaultActiveLevel, defaultPercentile, defaultObserveDuration),
		ts:    uint32(rand.Intn(1 << 20)),
		clock: time.Now(),
	}
}

// send sends count packets at level and returns the highest level seen and whether any was active.
func (r *rtpAudio) send(level uint8, count int) (float64, bool) {
	maxLevel, anyActive := 0.0, false
	for range count {
		r.ts += 960
		r.clock = r.clock.Add(20 * time.Millisecond)
		r.a.ObserveWithRTPTimestamp(level, r.ts, r.clock.UnixNano())
		l, active := r.a.GetLevel(r.clock.UnixNano())
		maxLevel = max(maxLevel, l)
		anyActive = anyActive || active
	}
	return maxLevel, anyActive
}

// pause stops sending for d while the RTP timestamp keeps advancing, as while a track is muted.
func (r *rtpAudio) pause(d time.Duration) {
	r.ts += uint32(d.Milliseconds() * 48)
	r.clock = r.clock.Add(d)
}

func TestAudioLevelAfterRTPTimestampGap(t *testing.T) {
	// A publisher that stops sending while muted keeps advancing its RTP timestamps, so the first
	// packet after unmuting follows a large timestamp gap. 100 s also overflows a 32-bit
	// millisecond computation at 48 kHz. Gaps here are longer than the stale threshold
	// (2 * update interval), and 12 packets leave the window before the gap partly filled.
	for _, gap := range []time.Duration{2 * time.Second, 30 * time.Second, 100 * time.Second} {
		for _, prefill := range []int{0, 12} {
			r := newRTPAudio()
			steadyLevel, _ := r.send(25, 100)
			require.Greater(t, steadyLevel, 0.0)
			r.send(25, prefill)

			r.pause(gap)
			level, active := r.send(25, 1)
			require.Zero(t, level, "gap %s, prefill %d: first packet after the gap", gap, prefill)
			require.False(t, active, "gap %s, prefill %d: first packet after the gap", gap, prefill)

			levelAfterGap, _ := r.send(25, 100)
			require.InDelta(t, steadyLevel, levelAfterGap, 1e-9, "gap %s, prefill %d", gap, prefill)
		}
	}
}

func TestAudioLevelLoudPacketAfterRTPTimestampGap(t *testing.T) {
	// one loud packet after a pause must not be credited with the pause
	r := newRTPAudio()
	r.send(127, 50)
	r.pause(30 * time.Second)
	_, active := r.send(0, 1)
	require.False(t, active)
	_, active = r.send(127, 50)
	require.False(t, active)
}

func TestAudioLevelAfterShortRTPTimestampGap(t *testing.T) {
	// A gap shorter than the reset limit is credited with at most one update interval (and at
	// most one Opus DTX interval), so the first window can hold at most twice the activity of a
	// full window (+6 dB), as the first speech packet after Opus DTX silence can.
	r := newRTPAudio()
	steadyLevel, _ := r.send(25, 100)
	r.pause(700 * time.Millisecond)
	levelAfterGap, _ := r.send(25, 100)
	require.LessOrEqual(t, levelAfterGap, 1.0)
	require.Less(t, levelAfterGap, steadyLevel*2)
}

func TestAudioLevelLoudPacketAfterGapWithLongUpdateInterval(t *testing.T) {
	// With a long update interval, a pause shorter than the reset limit is still credited with
	// at most one Opus DTX interval, not with a whole window.
	config := DefaultAudioLevelConfig
	config.UpdateInterval = 2000
	a := NewAudioLevel(AudioLevelParams{ClockRate: 48000})
	a.SetConfig(config)
	ts := uint32(rand.Intn(1 << 20))
	clock := time.Now()
	send := func(level uint8, durationMs int) bool {
		ts += uint32(durationMs * 48)
		clock = clock.Add(time.Duration(durationMs) * time.Millisecond)
		a.ObserveWithRTPTimestamp(level, ts, clock.UnixNano())
		_, active := a.GetLevel(clock.UnixNano())
		return active
	}

	for range 100 {
		send(127, 20)
	}
	require.False(t, send(0, 3000), "loud packet after the pause")
	for range 100 {
		require.False(t, send(127, 20))
	}
}

func TestAudioLevelWithOpusDTX(t *testing.T) {
	// With DTX, Opus sends one packet per 400 ms of silence. Each of those must still complete
	// an update window, so that speech is detected and released as quickly as without DTX,
	// including with update intervals shorter than half the DTX interval.
	for _, updateInterval := range []uint32{100, 180, 400} {
		t.Run(fmt.Sprintf("update interval %d ms", updateInterval), func(t *testing.T) {
			config := DefaultAudioLevelConfig
			config.UpdateInterval = updateInterval
			a := NewAudioLevel(AudioLevelParams{ClockRate: 48000})
			a.SetConfig(config)
			ts := uint32(rand.Intn(1 << 20))
			clock := time.Now()
			send := func(level uint8, durationMs int) bool {
				ts += uint32(durationMs * 48)
				clock = clock.Add(time.Duration(durationMs) * time.Millisecond)
				a.ObserveWithRTPTimestamp(level, ts, clock.UnixNano())
				_, active := a.GetLevel(clock.UnixNano())
				return active
			}

			for range 3 {
				// speech
				active := false
				for range 100 {
					active = send(25, 20)
				}
				require.True(t, active)

				// silence: 200 ms of hangover frames, then DTX packets
				for range 10 {
					send(127, 20)
				}
				releasedAfter := -1
				for i := range 5 {
					if !send(127, 400) {
						releasedAfter = i + 1
						break
					}
				}
				require.Equal(t, 1, releasedAfter, "DTX packets to release the speaker")

				// speech resumes after a DTX gap
				require.True(t, send(25, 400), "first speech packet after DTX")
			}
		})
	}
}

func createAudioLevel(activeLevel uint8, minPercentile uint8, observeDuration uint32) *AudioLevel {
	al := NewAudioLevel(AudioLevelParams{
		ClockRate: 48000,
	})
	al.SetConfig(AudioLevelConfig{
		ActiveLevel:    activeLevel,
		MinPercentile:  minPercentile,
		UpdateInterval: observeDuration,
	})
	return al
}

func observeSamples(a *AudioLevel, level uint8, count int, baseTime time.Time) {
	for i := range count {
		a.Observe(level, 20, baseTime.Add(time.Duration(i*20)*time.Millisecond).UnixNano())
	}
}

func observeSamplesWithRTPTimestamp(a *AudioLevel, level uint8, count int, baseTime time.Time) {
	sampleTS := uint32(rand.Intn(1 << 20))
	sampleTime := baseTime
	for i := range count {
		if (i % 5) == 0 {
			// out-of-order sample
			a.ObserveWithRTPTimestamp(level, sampleTS-1920, sampleTime.UnixNano())
		}
		a.ObserveWithRTPTimestamp(level, sampleTS, sampleTime.UnixNano())
		sampleTS += 960 // 20 ms at 48 kHz
		sampleTime = sampleTime.Add(20 * time.Millisecond)
	}
}

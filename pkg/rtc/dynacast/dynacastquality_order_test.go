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

package dynacast

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

// gatedQualityListener records the last value it was told. When armed, the next call
// parks until another call has completed or a timeout passes, which lets a test hold
// one notification between its computation and its delivery.
type gatedQualityListener struct {
	lock         sync.Mutex
	lastQuality  livekit.VideoQuality
	lastEnabled  bool
	armed        bool
	parked       chan struct{}
	otherArrived chan struct{}
}

func newGatedQualityListener() *gatedQualityListener {
	return &gatedQualityListener{
		parked:       make(chan struct{}),
		otherArrived: make(chan struct{}),
	}
}

func (g *gatedQualityListener) arm() {
	g.lock.Lock()
	g.armed = true
	g.lock.Unlock()
}

// gate parks the armed call; any other call releases it after recording its value.
func (g *gatedQualityListener) gate(record func()) {
	g.lock.Lock()
	if g.armed {
		g.armed = false
		g.lock.Unlock()
		close(g.parked)
		select {
		case <-g.otherArrived:
		case <-time.After(200 * time.Millisecond):
		}
		g.lock.Lock()
		record()
		g.lock.Unlock()
		return
	}
	record()
	select {
	case <-g.parked:
		select {
		case <-g.otherArrived:
		default:
			close(g.otherArrived)
		}
	default:
	}
	g.lock.Unlock()
}

func (g *gatedQualityListener) OnUpdateMaxQualityForMime(_ mime.MimeType, maxQuality livekit.VideoQuality) {
	g.gate(func() { g.lastQuality = maxQuality })
}

func (g *gatedQualityListener) OnUpdateAudioCodecForMime(_ mime.MimeType, enabled bool) {
	g.gate(func() { g.lastEnabled = enabled })
}

func (g *gatedQualityListener) quality() livekit.VideoQuality {
	g.lock.Lock()
	defer g.lock.Unlock()
	return g.lastQuality
}

func (g *gatedQualityListener) enabled() bool {
	g.lock.Lock()
	defer g.lock.Unlock()
	return g.lastEnabled
}

func TestDynacastQualityVideoConcurrentNotifyOrder(t *testing.T) {
	listener := newGatedQualityListener()
	dq := newDynacastQualityVideo(dynacastQualityVideoParams{
		MimeType: mime.MimeTypeVP8,
		Listener: listener,
		Logger:   logger.GetLogger(),
	})
	dq.Start()
	defer dq.Stop()

	dq.NotifySubscriberMaxQuality("s1", livekit.VideoQuality_HIGH)
	require.Equal(t, livekit.VideoQuality_HIGH, listener.quality())

	// s1 drops to LOW: the max is computed as LOW, and its delivery is held
	listener.arm()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dq.NotifySubscriberMaxQuality("s1", livekit.VideoQuality_LOW)
	}()
	<-listener.parked

	// meanwhile s2 subscribes at HIGH, so the max is HIGH again
	dq.NotifySubscriberMaxQuality("s2", livekit.VideoQuality_HIGH)
	<-done

	// a later change that leaves the max unchanged must not leave the listener stale
	dq.NotifySubscriberMaxQuality("s3", livekit.VideoQuality_LOW)

	require.Equal(t, livekit.VideoQuality_HIGH, listener.quality(), "listener must end at the current max subscribed quality")
}

func TestDynacastQualityAudioConcurrentNotifyOrder(t *testing.T) {
	listener := newGatedQualityListener()
	dq := newDynacastQualityAudio(dynacastQualityAudioParams{
		MimeType: mime.MimeTypeOpus,
		Listener: listener,
		Logger:   logger.GetLogger(),
	})
	dq.Start()
	defer dq.Stop()

	dq.NotifySubscription("s1", true)
	require.True(t, listener.enabled())

	// the only subscriber unsubscribes: enabled is computed as false, and its delivery is held
	listener.arm()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dq.NotifySubscription("s1", false)
	}()
	<-listener.parked

	// meanwhile another subscriber subscribes
	dq.NotifySubscription("s2", true)
	<-done

	require.True(t, listener.enabled(), "listener must end enabled while a subscriber is subscribed")
}

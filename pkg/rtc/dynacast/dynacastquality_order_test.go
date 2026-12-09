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

// how long a test waits for the second subscriber's notification to reach the listener
// while the first one is held. It only starts once the second subscriber's update has
// begun, so the update needs no more than this to compute and deliver its value; with
// the fix it is blocked behind the held notification, and the wait runs out.
const secondNotifyWait = time.Second

// gatedQualityListener records the last value it was told. When armed, the next call
// parks until the test releases it, which lets a test hold one notification between its
// computation and its delivery.
type gatedQualityListener struct {
	lock         sync.Mutex
	lastQuality  livekit.VideoQuality
	lastEnabled  bool
	armed        bool
	parked       chan struct{}
	release      chan struct{}
	otherArrived chan struct{}
}

func newGatedQualityListener() *gatedQualityListener {
	return &gatedQualityListener{
		parked:       make(chan struct{}),
		release:      make(chan struct{}),
		otherArrived: make(chan struct{}),
	}
}

func (g *gatedQualityListener) arm() {
	g.lock.Lock()
	g.armed = true
	g.lock.Unlock()
}

// gate parks the armed call until release is closed; a call made while one is parked
// records its value and signals otherArrived.
func (g *gatedQualityListener) gate(record func()) {
	g.lock.Lock()
	if g.armed {
		g.armed = false
		g.lock.Unlock()
		close(g.parked)
		<-g.release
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

// releaseAfterOther releases the parked call once another call has reached the listener,
// or once secondNotifyWait has passed. Call it only after the other update has started.
func (g *gatedQualityListener) releaseAfterOther() {
	select {
	case <-g.otherArrived:
	case <-time.After(secondNotifyWait):
	}
	close(g.release)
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
	}).(*dynacastQualityVideo)
	dq.Start()
	defer dq.Stop()

	dq.NotifySubscriberMaxQuality("s1", livekit.VideoQuality_HIGH)
	require.Equal(t, livekit.VideoQuality_HIGH, listener.quality())

	// s1 drops to LOW: the max is computed as LOW, and its delivery is held
	listener.arm()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		dq.NotifySubscriberMaxQuality("s1", livekit.VideoQuality_LOW)
	}()
	<-listener.parked

	// meanwhile s2 subscribes at HIGH, so the max is HIGH again
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		dq.NotifySubscriberMaxQuality("s2", livekit.VideoQuality_HIGH)
	}()
	require.Eventually(t, func() bool {
		dq.lock.RLock()
		defer dq.lock.RUnlock()
		_, ok := dq.maxSubscriberQuality["s2"]
		return ok
	}, 5*time.Second, time.Millisecond)
	listener.releaseAfterOther()
	<-firstDone
	<-secondDone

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
	}).(*dynacastQualityAudio)
	dq.Start()
	defer dq.Stop()

	dq.NotifySubscription("s1", true)
	require.True(t, listener.enabled())

	// the only subscriber unsubscribes: enabled is computed as false, and its delivery is held
	listener.arm()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		dq.NotifySubscription("s1", false)
	}()
	<-listener.parked

	// meanwhile another subscriber subscribes
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		dq.NotifySubscription("s2", true)
	}()
	require.Eventually(t, func() bool {
		dq.lock.RLock()
		defer dq.lock.RUnlock()
		return dq.subscriberEnables["s2"]
	}, 5*time.Second, time.Millisecond)
	listener.releaseAfterOther()
	<-firstDone
	<-secondDone

	require.True(t, listener.enabled(), "listener must end enabled while a subscriber is subscribed")
}

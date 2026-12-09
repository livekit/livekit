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

// how long a test waits, once the second subscriber's update has started, for its
// notification to reach the listener while the first is held. Computing and delivering
// it takes far less than this; when notifications are serialized it stays blocked behind
// the held one until the wait runs out.
const secondNotifyWait = time.Second

// how long a test waits for any other step, so a stuck step fails with a message naming
// it instead of hanging until the test binary times out
const stepTimeout = 5 * time.Second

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
	releaseOnce  sync.Once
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
	g.releaseNow()
}

// releaseNow releases the parked call, if any. It is safe to call more than once, so a
// test can also register it as a cleanup for when it stops early.
func (g *gatedQualityListener) releaseNow() {
	g.releaseOnce.Do(func() { close(g.release) })
}

// waitFor fails the test if ch is not closed within stepTimeout.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(stepTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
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
	// a cleanup, not a defer: cleanups run last registered first, so the held notification
	// is released before Stop, which takes dq.lock
	t.Cleanup(dq.Stop)
	// the initial forced update is another notifier: keep it from firing into the held sequence
	dq.stopMaxQualityTimer()

	dq.NotifySubscriberMaxQuality("s1", livekit.VideoQuality_HIGH)
	require.Equal(t, livekit.VideoQuality_HIGH, listener.quality())

	// s1 drops to LOW: the max is computed as LOW, and its delivery is held
	listener.arm()
	// if the test stops before releasing it, let the held notification go, so it does not
	// stay parked holding the notify lock and block the updates queued behind it
	t.Cleanup(listener.releaseNow)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		dq.NotifySubscriberMaxQuality("s1", livekit.VideoQuality_LOW)
	}()
	waitFor(t, listener.parked, "the first notification to be held")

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
	}, stepTimeout, time.Millisecond, "the second subscriber's update did not start")
	listener.releaseAfterOther()
	waitFor(t, firstDone, "the first notification to be delivered")
	waitFor(t, secondDone, "the second notification to be delivered")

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
	// a cleanup, not a defer: cleanups run last registered first, so the held notification
	// is released before Stop
	t.Cleanup(dq.Stop)

	dq.NotifySubscription("s1", true)
	require.True(t, listener.enabled())

	// the only subscriber unsubscribes: enabled is computed as false, and its delivery is held
	listener.arm()
	// if the test stops before releasing it, let the held notification go, so it does not
	// stay parked holding the notify lock and block the updates queued behind it
	t.Cleanup(listener.releaseNow)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		dq.NotifySubscription("s1", false)
	}()
	waitFor(t, listener.parked, "the first notification to be held")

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
	}, stepTimeout, time.Millisecond, "the second subscriber's update did not start")
	listener.releaseAfterOther()
	waitFor(t, firstDone, "the first notification to be delivered")
	waitFor(t, secondDone, "the second notification to be delivered")

	require.True(t, listener.enabled(), "listener must end enabled while a subscriber is subscribed")
}

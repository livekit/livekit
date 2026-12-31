/*
 * Copyright 2023 LiveKit, Inc
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package rtc

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/sfufakes"
	"github.com/livekit/livekit-server/pkg/utils"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

func init() {
	reconcileInterval = 50 * time.Millisecond
	notFoundTimeout = 200 * time.Millisecond
	subscriptionTimeout = 200 * time.Millisecond
}

const (
	subSettleTimeout = 600 * time.Millisecond
	subCheckInterval = 10 * time.Millisecond
)

func TestSubscribe(t *testing.T) {
	t.Run("track already bound", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestResolver(true, true, "pub", "pubID")
		resolver.bound = true
		sm.params.TrackResolver = resolver.Resolve
		tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)

		sm.SubscribeToTrack("track", false)
		s := sm.subscriptions["track"]
		require.Eventually(t, func() bool {
			return s.getSubscribedTrack() != nil
		}, subSettleTimeout, subCheckInterval, "track was not subscribed")
		require.Eventually(t, func() bool {
			return tl.OnTrackSubscribedCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "success was not recorded")
		require.False(t, s.needsBind())
	})

	t.Run("happy path subscribe", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestResolver(true, true, "pub", "pubID")
		sm.params.TrackResolver = resolver.Resolve
		subCount := atomic.Int32{}
		failed := atomic.Bool{}
		sm.params.OnTrackSubscribed = func(subTrack types.SubscribedTrack) {
			subCount.Add(1)
		}
		sm.params.OnSubscriptionError = func(trackID livekit.TrackID, fatal bool, err error) {
			failed.Store(true)
		}
		numParticipantSubscribed := atomic.Int32{}
		numParticipantUnsubscribed := atomic.Int32{}
		sm.OnSubscribeStatusChanged(func(pubID livekit.ParticipantID, subscribed bool) {
			if subscribed {
				numParticipantSubscribed.Add(1)
			} else {
				numParticipantUnsubscribed.Add(1)
			}
		})

		sm.SubscribeToTrack("track", false)
		s := sm.subscriptions["track"]
		require.True(t, s.isDesired())
		require.Eventually(t, func() bool {
			return subCount.Load() == 1
		}, subSettleTimeout, subCheckInterval, "track was not subscribed")

		require.NotNil(t, s.getSubscribedTrack())
		require.Len(t, sm.GetSubscribedTracks(), 1)

		require.Eventually(t, func() bool {
			return len(sm.GetSubscribedParticipants()) == 1
		}, subSettleTimeout, subCheckInterval, "GetSubscribedParticipants should have returned one item")
		require.Equal(t, "pubID", string(sm.GetSubscribedParticipants()[0]))

		// ensure telemetry events are sent
		tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
		require.Equal(t, 1, tl.OnTrackSubscribeRequestedCallCount())

		// ensure bound
		setTestSubscribedTrackBound(t, s.getSubscribedTrack())
		require.Eventually(t, func() bool {
			return !s.needsBind()
		}, subSettleTimeout, subCheckInterval, "track was not bound")

		// telemetry event should have been sent
		require.Equal(t, 1, tl.OnTrackSubscribedCallCount())

		time.Sleep(notFoundTimeout)
		require.False(t, failed.Load())

		resolver.SetPause(true)
		// ensure its resilience after being closed
		setTestSubscribedTrackClosed(t, s.getSubscribedTrack(), false)
		require.Eventually(t, func() bool {
			return s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "needs subscribe did not persist across track close")
		resolver.SetPause(false)

		require.Eventually(t, func() bool {
			return s.isDesired() && !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "track was not resubscribed")

		// was subscribed twice, unsubscribed once (due to close)
		require.Eventually(t, func() bool {
			return numParticipantSubscribed.Load() == 2
		}, subSettleTimeout, subCheckInterval, "participant subscribe status was not updated twice")
		require.Eventually(t, func() bool {
			return numParticipantUnsubscribed.Load() == 1
		}, subSettleTimeout, subCheckInterval, "participant unsubscribe status was not updated")
	})

	t.Run("no track permission", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestResolver(false, true, "pub", "pubID")
		sm.params.TrackResolver = resolver.Resolve
		failed := atomic.Bool{}
		sm.params.OnSubscriptionError = func(trackID livekit.TrackID, fatal bool, err error) {
			failed.Store(true)
		}

		sm.SubscribeToTrack("track", false)
		s := sm.subscriptions["track"]
		require.Eventually(t, func() bool {
			return !s.getHasPermission()
		}, subSettleTimeout, subCheckInterval, "should not have permission to subscribe")

		time.Sleep(subscriptionTimeout)

		// should not have called failed callbacks, isDesired remains unchanged
		require.True(t, s.isDesired())
		require.False(t, failed.Load())
		require.True(t, s.needsSubscribe())
		require.Len(t, sm.GetSubscribedTracks(), 0)

		// trackSubscribed telemetry not sent
		tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
		require.Equal(t, 1, tl.OnTrackSubscribeRequestedCallCount())
		require.Equal(t, 0, tl.OnTrackSubscribedCallCount())

		// give permissions now
		resolver.lock.Lock()
		resolver.hasPermission = true
		resolver.lock.Unlock()

		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "should be subscribed")

		require.Len(t, sm.GetSubscribedTracks(), 1)
	})

	t.Run("publisher left", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestResolver(true, true, "pub", "pubID")
		sm.params.TrackResolver = resolver.Resolve
		failed := atomic.Bool{}
		sm.params.OnSubscriptionError = func(trackID livekit.TrackID, fatal bool, err error) {
			failed.Store(true)
		}

		sm.SubscribeToTrack("track", false)
		s := sm.subscriptions["track"]
		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "should be subscribed")

		resolver.lock.Lock()
		resolver.hasTrack = false
		resolver.lock.Unlock()

		// publisher triggers close
		setTestSubscribedTrackClosed(t, s.getSubscribedTrack(), false)

		require.Eventually(t, func() bool {
			return !s.isDesired()
		}, subSettleTimeout, subCheckInterval, "isDesired not set to false")
	})
}

func TestUnsubscribe(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	unsubCount := atomic.Int32{}
	sm.params.OnTrackUnsubscribed = func(subTrack types.SubscribedTrack) {
		unsubCount.Add(1)
	}

	resolver := newTestResolver(true, true, "pub", "pubID")

	s := &mediaTrackSubscription{
		trackSubscription: trackSubscription{
			trackID:           "track",
			desired:           true,
			subscriberID:      sm.params.Participant.ID(),
			publisherID:       "pubID",
			publisherIdentity: "pub",
			logger:            logger.GetLogger(),
			hasPermission:     true,
		},
		bound: true,
	}
	s.outcomeRecorded.Store(true)
	// a bunch of unfortunate manual wiring
	res := resolver.Resolve(nil, s.trackID)
	res.TrackChangedNotifier.AddObserver(string(sm.params.Participant.ID()), func() {})
	s.changedNotifier = res.TrackChangedNotifier
	st, err := res.Track.AddSubscriber(sm.params.Participant)
	require.NoError(t, err)
	s.subscribedTrack = st
	st.OnClose(func(isExpectedToResume bool) {
		sm.handleSubscribedTrackClose(s, isExpectedToResume)
	})
	res.Track.(*typesfakes.FakeMediaTrack).RemoveSubscriberCalls(func(pID livekit.ParticipantID, isExpectedToResume bool) {
		setTestSubscribedTrackClosed(t, st, isExpectedToResume)
	})

	sm.lock.Lock()
	sm.subscriptions["track"] = s
	sm.lock.Unlock()

	require.False(t, s.needsSubscribe())
	require.False(t, s.needsUnsubscribe())

	// unsubscribe
	sm.UnsubscribeFromTrack("track")
	require.False(t, s.isDesired())

	require.Eventually(t, func() bool {
		if s.needsUnsubscribe() {
			return false
		}
		if sm.pendingUnsubscribes.Load() != 0 {
			return false
		}
		sm.lock.RLock()
		subLen := len(sm.subscriptions)
		sm.lock.RUnlock()
		return subLen == 0
	}, subSettleTimeout, subCheckInterval, "Track was not unsubscribed")

	// no traces should be left
	require.Len(t, sm.GetSubscribedTracks(), 0)
	// the observer is dropped on a goroutine of its own
	require.Eventually(t, func() bool {
		return !res.TrackChangedNotifier.HasObservers()
	}, subSettleTimeout, subCheckInterval, "observer was not removed")

	tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Equal(t, 1, tl.OnTrackUnsubscribedCallCount())
}

func TestSubscribedTrackCloseDuringInstall(t *testing.T) {
	for _, closeAt := range []string{"add", "recheck", "recheck rejects"} {
		t.Run(closeAt, func(t *testing.T) {
			sm := newTestSubscriptionManager()
			defer sm.Close(false)
			resolver := newTestResolver(true, true, "pub", "pubID")

			var once sync.Once
			var installing atomic.Pointer[SubscribedTrack]
			closeAndRevoke := func(st *SubscribedTrack) {
				once.Do(func() {
					resolver.SetHasPermission(false)
					st.Close(false)
				})
			}
			sm.params.TrackResolver = func(sub types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
				res := resolver.Resolve(sub, trackID)
				if mt, ok := res.Track.(*typesfakes.FakeMediaTrack); ok {
					mt.IDReturns(trackID)
					mt.KindReturns(livekit.TrackType_AUDIO)
					mt.AddSubscriberCalls(func(types.LocalParticipant) (types.SubscribedTrack, error) {
						dt, err := sfu.NewDownTrack(sfu.DownTrackParams{
							Codecs: []webrtc.RTPCodecParameters{{
								RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000},
								PayloadType:        111,
							}},
							Receiver: &sfufakes.FakeTrackReceiver{},
							Logger:   logger.GetLogger(),
							Listener: &sfufakes.FakeDownTrackListener{},
						})
						if err != nil {
							return nil, err
						}
						t.Cleanup(dt.Close)
						st := &SubscribedTrack{params: SubscribedTrackParams{MediaTrack: mt}, logger: logger.GetLogger(), downTrack: dt}
						if closeAt == "add" {
							closeAndRevoke(st)
						}
						installing.Store(st)
						return st, nil
					})
					// the real track closes the subscribed track it removes
					mt.RemoveSubscriberCalls(func(livekit.ParticipantID, bool) {
						if st := installing.Load(); st != nil {
							st.Close(false)
						}
					})
				}
				return res
			}
			p := sm.params.Participant.(*typesfakes.FakeLocalParticipant)
			// the recheck after the subscribed track is stored is the first CanSubscribe call that sees it
			p.CanSubscribeCalls(func() bool {
				st := installing.Load()
				if st == nil {
					return true
				}
				switch closeAt {
				case "recheck":
					closeAndRevoke(st)
				case "recheck rejects":
					// the rejected install removes the subscriber, which closes the track
					reject := false
					once.Do(func() {
						reject = true
						resolver.SetHasPermission(false)
					})
					return !reject
				}
				return true
			})

			sm.SubscribeToTrack("track", false)

			// a denied permission update comes from the next attempt, after the closed one finished
			deniedUpdateSent := func() bool {
				for i := 0; i < p.SendSubscriptionPermissionUpdateCallCount(); i++ {
					if _, _, allowed := p.SendSubscriptionPermissionUpdateArgsForCall(i); !allowed {
						return true
					}
				}
				return false
			}
			require.Eventually(t, func() bool {
				return deniedUpdateSent() && len(sm.GetSubscribedTracks()) == 0 && !sm.IsSubscribedTo("pubID")
			}, subSettleTimeout, subCheckInterval, "closed subscribed track must be cleared and must not mark the publisher")
		})
	}
}

func TestSubscriptionCleanupRemovesObservers(t *testing.T) {
	for _, kind := range []string{"media", "data"} {
		t.Run(kind, func(t *testing.T) {
			sm := newManualSubscriptionManager(t)
			changed, removed := utils.NewChangeNotifier(), utils.NewChangeNotifier()
			const trackID livekit.TrackID = "unavailable"
			var reconcile func()
			// Unsubscribe while the resolver is in flight. Its returned notifiers
			// will still be registered before the worker gets to reconcile again.
			if kind == "media" {
				sm.params.TrackResolver = func(types.LocalParticipant, livekit.TrackID) types.MediaResolverResult {
					sm.UnsubscribeFromTrack(trackID)
					sm.UpdateSubscribedTrackSettings(trackID, &livekit.UpdateTrackSettings{Disabled: true})
					return types.MediaResolverResult{TrackChangedNotifier: changed, TrackRemovedNotifier: removed}
				}
				reconcile = sm.reconcileSubscriptions
				sm.SubscribeToTrack(trackID, false)
			} else {
				sm.params.DataTrackResolver = func(types.LocalParticipant, livekit.TrackID) types.DataResolverResult {
					sm.UnsubscribeFromDataTrack(trackID)
					sm.UpdateDataTrackSubscriptionOptions(trackID, &livekit.DataTrackSubscriptionOptions{})
					return types.DataResolverResult{TrackChangedNotifier: changed, TrackRemovedNotifier: removed}
				}
				reconcile = sm.reconcileDataTrackSubscriptions
				sm.SubscribeToDataTrack(trackID)
			}
			reconcile()
			require.True(t, changed.HasObservers())
			require.True(t, removed.HasObservers())

			// The full pass (also used after queue overflow) must drop interest
			// without discarding the settings for a possible resubscribe.
			reconcile()
			require.False(t, changed.HasObservers(), "held entry retained change observer")
			require.False(t, removed.HasObservers(), "held entry retained removal observer")
			sm.lock.RLock()
			defer sm.lock.RUnlock()
			if kind == "media" {
				require.NotNil(t, sm.subscriptions[trackID])
			} else {
				require.NotNil(t, sm.dataTrackSubscriptions[trackID])
			}
		})
	}
}

func TestDataTrackResubscribeDuringClose(t *testing.T) {
	sm := newManualSubscriptionManager(t)
	p := NewMockParticipant("sub", types.CurrentProtocol, false, false, nil)
	sm.params.Participant = p
	track := NewDataTrack(DataTrackParams{
		Logger: logger.GetLogger(), ParticipantIdentity: "pub",
		ParticipantID: func() livekit.ParticipantID { return "pubID" },
	}, &livekit.DataTrackInfo{Sid: "track"})
	t.Cleanup(func() { track.Close(false) })
	changed, removed := utils.NewChangeNotifier(), utils.NewChangeNotifier()
	sm.params.DataTrackResolver = func(types.LocalParticipant, livekit.TrackID) types.DataResolverResult {
		return types.DataResolverResult{
			DataTrack: track, PublisherIdentity: track.PublisherIdentity(), PublisherID: track.PublisherID(),
			HasPermission: true, TrackChangedNotifier: changed, TrackRemovedNotifier: removed,
		}
	}
	sm.SubscribeToDataTrack(track.ID())
	sm.reconcileDataTrackSubscriptions()
	tracks := sm.GetSubscribedDataTracks()
	require.Len(t, tracks, 1)
	old := tracks[0].(*DataDownTrack)

	// The publisher has removed its slot when Close calls back. Drive the
	// client unsubscribe and resubscribe before the manager handles that close.
	old.lock.Lock()
	onClose := old.onClose
	old.lock.Unlock()
	var attachedBeforeClose bool
	old.OnClose(func() {
		sm.UnsubscribeFromDataTrack(track.ID())
		sm.reconcileDataTrackSubscriptions()
		sm.SubscribeToDataTrack(track.ID())
		sm.reconcileDataTrackSubscriptions()
		attachedBeforeClose = track.IsSubscriber(p.ID())
		onClose()
	})
	track.RevokeDisallowedSubscribers(nil)
	sm.reconcileDataTrackSubscriptions()
	tracks = sm.GetSubscribedDataTracks()
	require.Len(t, tracks, 1)
	require.NotSame(t, old, tracks[0])
	hasChanged, hasRemoved := changed.HasObservers(), removed.HasObservers()
	require.True(t, hasChanged && hasRemoved, "replacement observers: changed=%t, removed=%t", hasChanged, hasRemoved)
	require.False(t, attachedBeforeClose, "replacement attached before the old observers retired")
}

func TestDataTrackUnsubscribeKeepsOptions(t *testing.T) {
	sm := newManualSubscriptionManager(t)
	resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
	fps := uint32(5)
	options := &livekit.DataTrackSubscriptionOptions{TargetFps: &fps}
	var once sync.Once
	sm.params.DataTrackResolver = func(p types.LocalParticipant, id livekit.TrackID) types.DataResolverResult {
		once.Do(func() {
			sm.UnsubscribeFromDataTrack(id)
			sm.UpdateDataTrackSubscriptionOptions(id, options)
		})
		return resolver.Resolve(p, id)
	}
	resolver.dataTrack.RemoveSubscriberCalls(func(livekit.ParticipantID) {
		setTestDataDownTrackClosed(t, sm.GetSubscribedDataTracks()[0])
	})
	sm.SubscribeToDataTrack("track")
	sm.reconcileDataTrackSubscriptions()
	require.Len(t, sm.GetSubscribedDataTracks(), 1, "in-flight subscribe should finish installing its track")
	sm.reconcileDataTrackSubscriptions()
	require.Empty(t, sm.GetSubscribedDataTracks())

	sm.SubscribeToDataTrack("track")
	sm.reconcileDataTrackSubscriptions()
	tracks := sm.GetSubscribedDataTracks()
	require.Len(t, tracks, 1)
	replacement := tracks[0].(*typesfakes.FakeDataDownTrack)
	require.NotZero(t, replacement.UpdateSubscriptionOptionsCallCount())
	require.Equal(t, fps, replacement.UpdateSubscriptionOptionsArgsForCall(0).GetTargetFps(), "target FPS lost during unsubscribe")
}

func TestSubscribeStatusChanged(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	resolver := newTestResolver(true, true, "pub", "pubID")
	sm.params.TrackResolver = resolver.Resolve
	numParticipantSubscribed := atomic.Int32{}
	numParticipantUnsubscribed := atomic.Int32{}
	sm.OnSubscribeStatusChanged(func(pubID livekit.ParticipantID, subscribed bool) {
		if subscribed {
			numParticipantSubscribed.Add(1)
		} else {
			numParticipantUnsubscribed.Add(1)
		}
	})

	sm.SubscribeToTrack("track1", false)
	sm.SubscribeToTrack("track2", false)
	s1 := sm.subscriptions["track1"]
	s2 := sm.subscriptions["track2"]
	require.Eventually(t, func() bool {
		return !s1.needsSubscribe() && !s2.needsSubscribe()
	}, subSettleTimeout, subCheckInterval, "track1 and track2 should be subscribed")
	st1 := s1.getSubscribedTrack()
	st1.OnClose(func(isExpectedToResume bool) {
		sm.handleSubscribedTrackClose(s1, isExpectedToResume)
	})
	st2 := s2.getSubscribedTrack()
	st2.OnClose(func(isExpectedToResume bool) {
		sm.handleSubscribedTrackClose(s2, isExpectedToResume)
	})
	st1.MediaTrack().(*typesfakes.FakeMediaTrack).RemoveSubscriberCalls(func(pID livekit.ParticipantID, isExpectedToResume bool) {
		setTestSubscribedTrackClosed(t, st1, isExpectedToResume)
	})
	st2.MediaTrack().(*typesfakes.FakeMediaTrack).RemoveSubscriberCalls(func(pID livekit.ParticipantID, isExpectedToResume bool) {
		setTestSubscribedTrackClosed(t, st2, isExpectedToResume)
	})

	require.Eventually(t, func() bool {
		return numParticipantSubscribed.Load() == 1
	}, subSettleTimeout, subCheckInterval, "should be subscribed to publisher")
	require.Equal(t, int32(0), numParticipantUnsubscribed.Load())
	require.True(t, sm.IsSubscribedTo("pubID"))

	// now unsubscribe track2, no event should be fired
	sm.UnsubscribeFromTrack("track2")
	require.Eventually(t, func() bool {
		return !s2.needsUnsubscribe()
	}, subSettleTimeout, subCheckInterval, "track2 should be unsubscribed")
	require.Equal(t, int32(0), numParticipantUnsubscribed.Load())

	// unsubscribe track1, expect event
	sm.UnsubscribeFromTrack("track1")
	require.Eventually(t, func() bool {
		return !s1.needsUnsubscribe()
	}, subSettleTimeout, subCheckInterval, "track1 should be unsubscribed")
	require.Eventually(t, func() bool {
		return numParticipantUnsubscribed.Load() == 1
	}, subSettleTimeout, subCheckInterval, "should be subscribed to publisher")
	require.False(t, sm.IsSubscribedTo("pubID"))
}

// clients may send update subscribed settings prior to subscription events coming through
// settings should be persisted and used when the subscription does take place.
func TestUpdateSettingsBeforeSubscription(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	resolver := newTestResolver(true, true, "pub", "pubID")
	sm.params.TrackResolver = resolver.Resolve

	settings := &livekit.UpdateTrackSettings{
		Disabled: true,
		Width:    100,
		Height:   100,
	}
	sm.UpdateSubscribedTrackSettings("track", settings)

	sm.SubscribeToTrack("track", false)

	s := sm.subscriptions["track"]
	require.Eventually(t, func() bool {
		return !s.needsSubscribe()
	}, subSettleTimeout, subCheckInterval, "Track should be subscribed")

	st := s.getSubscribedTrack().(*typesfakes.FakeSubscribedTrack)
	require.Eventually(t, func() bool {
		return st.UpdateSubscriberSettingsCallCount() == 1
	}, subSettleTimeout, subCheckInterval, "UpdateSubscriberSettings should be called once")

	applied, _ := st.UpdateSubscriberSettingsArgsForCall(0)
	require.Equal(t, settings.Disabled, applied.Disabled)
	require.Equal(t, settings.Width, applied.Width)
	require.Equal(t, settings.Height, applied.Height)
}

func TestConcurrentFirstSubscribe(t *testing.T) {
	settings := &livekit.UpdateTrackSettings{Width: 100, Height: 100}
	for range 200 {
		sm := newTestSubscriptionManager()

		var lock sync.Mutex
		var subscribed bool
		mt := &typesfakes.FakeMediaTrack{}
		mt.IDReturns("track")
		mt.AddSubscriberCalls(func(types.LocalParticipant) (types.SubscribedTrack, error) {
			lock.Lock()
			defer lock.Unlock()
			if subscribed {
				return nil, errAlreadySubscribed
			}
			subscribed = true
			st := &typesfakes.FakeSubscribedTrack{}
			st.IDReturns("track")
			st.MediaTrackReturns(mt)
			return st, nil
		})
		sm.params.TrackResolver = func(types.LocalParticipant, livekit.TrackID) types.MediaResolverResult {
			return types.MediaResolverResult{
				Track:                mt,
				HasPermission:        true,
				PublisherID:          "pubID",
				PublisherIdentity:    "pub",
				TrackChangedNotifier: utils.NewChangeNotifier(),
				TrackRemovedNotifier: utils.NewChangeNotifier(),
			}
		}

		// two first subscribes and a settings update race to create the subscription
		var start, done sync.WaitGroup
		start.Add(1)
		for _, f := range []func(){
			func() { sm.SubscribeToTrack("track", false) },
			func() { sm.SubscribeToTrack("track", false) },
			func() { sm.UpdateSubscribedTrackSettings("track", settings) },
		} {
			done.Add(1)
			go func() {
				defer done.Done()
				start.Wait()
				f()
			}()
		}
		start.Done()
		done.Wait()

		sm.lock.RLock()
		s := sm.subscriptions["track"]
		sm.lock.RUnlock()
		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "the subscription that is kept should own the down track")
		st := s.getSubscribedTrack().(*typesfakes.FakeSubscribedTrack)
		require.Eventually(t, func() bool {
			n := st.UpdateSubscriberSettingsCallCount()
			if n == 0 {
				return false
			}
			applied, _ := st.UpdateSubscriberSettingsArgsForCall(n - 1)
			// Settings are copied so client routing/unknown fields cannot remain pinned.
			return applied != settings && proto.Equal(applied, settings)
		}, subSettleTimeout, subCheckInterval, "the down track should get the settings")

		sm.Close(false)
	}
}

func TestSettingsKeptForSubscribe(t *testing.T) {
	t.Run("media", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestResolver(true, true, "pub", "pubID")
		sm.params.TrackResolver = resolver.Resolve

		settings := &livekit.UpdateTrackSettings{Disabled: true}
		sm.UpdateSubscribedTrackSettings("track", settings)
		// a cleanup pass between the settings and the subscribe must not drop the settings
		sm.reconcileSubscriptions()
		sm.SubscribeToTrack("track", false)

		sm.lock.RLock()
		s := sm.subscriptions["track"]
		sm.lock.RUnlock()
		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "track should be subscribed")
		st := s.getSubscribedTrack().(*typesfakes.FakeSubscribedTrack)
		require.Eventually(t, func() bool {
			n := st.UpdateSubscriberSettingsCallCount()
			if n == 0 {
				return false
			}
			applied, _ := st.UpdateSubscriberSettingsArgsForCall(n - 1)
			// Settings are copied so client routing/unknown fields cannot remain pinned.
			return applied != settings && proto.Equal(applied, settings)
		}, subSettleTimeout, subCheckInterval, "the down track should get the settings")

		// settings for a track that is never subscribed are cleaned up after notFoundTimeout
		sm.UpdateSubscribedTrackSettings("other", settings)
		require.Eventually(t, func() bool {
			sm.lock.RLock()
			defer sm.lock.RUnlock()
			_, ok := sm.subscriptions["other"]
			return !ok
		}, subSettleTimeout, subCheckInterval, "unused settings should be cleaned up")
	})

	t.Run("data", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		fps := uint32(5)
		options := &livekit.DataTrackSubscriptionOptions{TargetFps: &fps}
		sm.UpdateDataTrackSubscriptionOptions("track", options)
		// a cleanup pass between the options and the subscribe must not drop the options
		sm.reconcileDataTrackSubscriptions()
		sm.SubscribeToDataTrack("track")

		sm.lock.RLock()
		s := sm.dataTrackSubscriptions["track"]
		sm.lock.RUnlock()
		require.Eventually(t, func() bool {
			return s.getDataDownTrack() != nil
		}, subSettleTimeout, subCheckInterval, "data track should be subscribed")
		ddt := s.getDataDownTrack().(*typesfakes.FakeDataDownTrack)
		// options are applied after the down track is published, so wait for them
		require.Eventually(t, func() bool {
			return ddt.UpdateSubscriptionOptionsCallCount() > 0
		}, subSettleTimeout, subCheckInterval, "the data down track should get the options")
		applied := ddt.UpdateSubscriptionOptionsArgsForCall(ddt.UpdateSubscriptionOptionsCallCount() - 1)
		require.NotSame(t, options, applied, "subscriber must own a copy of the settings")
		require.True(t, proto.Equal(options, applied), "all subscription options must be retained")
	})
}

func TestSubscribeBurstOverflowsQueue(t *testing.T) {
	// a dropped reconcile must not wait for the ticker
	saved := reconcileInterval
	reconcileInterval = time.Hour
	defer func() { reconcileInterval = saved }()

	t.Run("media", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)

		// the first subscribe holds the worker until all are queued, so the queue overflows
		release := make(chan struct{})
		var holdOnce sync.Once
		sm.params.TrackResolver = func(_ types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
			mt := &typesfakes.FakeMediaTrack{}
			mt.IDReturns(trackID)
			mt.AddSubscriberCalls(func(types.LocalParticipant) (types.SubscribedTrack, error) {
				holdOnce.Do(func() { <-release })
				st := &typesfakes.FakeSubscribedTrack{}
				st.IDReturns(trackID)
				st.MediaTrackReturns(mt)
				return st, nil
			})
			return types.MediaResolverResult{
				Track:                mt,
				HasPermission:        true,
				PublisherID:          "pubID",
				PublisherIdentity:    "pub",
				TrackChangedNotifier: utils.NewChangeNotifier(),
				TrackRemovedNotifier: utils.NewChangeNotifier(),
			}
		}

		numTracks := cap(sm.reconcileCh) + 10
		for i := range numTracks {
			sm.SubscribeToTrack(livekit.TrackID(fmt.Sprintf("TR_%d", i)), false)
		}
		close(release)

		require.Eventually(t, func() bool {
			sm.lock.RLock()
			defer sm.lock.RUnlock()
			for _, s := range sm.subscriptions {
				if s.needsSubscribe() {
					return false
				}
			}
			return len(sm.subscriptions) == numTracks
		}, subSettleTimeout, subCheckInterval, "every track should be subscribed")
	})

	t.Run("data", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		release := make(chan struct{})
		var holdOnce sync.Once
		resolver.dataTrack.AddSubscriberCalls(func(types.LocalParticipant) (types.DataDownTrack, error) {
			holdOnce.Do(func() { <-release })
			ddt := &typesfakes.FakeDataDownTrack{}
			ddt.PublishDataTrackReturns(resolver.dataTrack)
			return ddt, nil
		})

		numTracks := cap(sm.reconcileDataTrackCh) + 10
		for i := range numTracks {
			sm.SubscribeToDataTrack(livekit.TrackID(fmt.Sprintf("DTR_%d", i)))
		}
		close(release)

		require.Eventually(t, func() bool {
			sm.lock.RLock()
			defer sm.lock.RUnlock()
			for _, s := range sm.dataTrackSubscriptions {
				if s.needsSubscribe() {
					return false
				}
			}
			return len(sm.dataTrackSubscriptions) == numTracks
		}, subSettleTimeout, subCheckInterval, "every data track should be subscribed")
	})
}

func TestSubscriptionLimits(t *testing.T) {
	sm := newTestSubscriptionManagerWithParams(testSubscriptionParams{
		SubscriptionLimitAudio: 1,
		SubscriptionLimitVideo: 1,
	})
	defer sm.Close(false)
	resolver := newTestResolver(true, true, "pub", "pubID")
	sm.params.TrackResolver = resolver.Resolve
	subCount := atomic.Int32{}
	failed := atomic.Bool{}
	sm.params.OnTrackSubscribed = func(subTrack types.SubscribedTrack) {
		subCount.Add(1)
	}
	sm.params.OnSubscriptionError = func(trackID livekit.TrackID, fatal bool, err error) {
		failed.Store(true)
	}
	numParticipantSubscribed := atomic.Int32{}
	numParticipantUnsubscribed := atomic.Int32{}
	sm.OnSubscribeStatusChanged(func(pubID livekit.ParticipantID, subscribed bool) {
		if subscribed {
			numParticipantSubscribed.Add(1)
		} else {
			numParticipantUnsubscribed.Add(1)
		}
	})

	sm.SubscribeToTrack("track", false)
	s := sm.subscriptions["track"]
	require.True(t, s.isDesired())
	require.Eventually(t, func() bool {
		return subCount.Load() == 1
	}, subSettleTimeout, subCheckInterval, "track was not subscribed")

	require.NotNil(t, s.getSubscribedTrack())
	require.Len(t, sm.GetSubscribedTracks(), 1)

	require.Eventually(t, func() bool {
		return len(sm.GetSubscribedParticipants()) == 1
	}, subSettleTimeout, subCheckInterval, "GetSubscribedParticipants should have returned one item")
	require.Equal(t, "pubID", string(sm.GetSubscribedParticipants()[0]))

	// ensure telemetry events are sent
	tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Equal(t, 1, tl.OnTrackSubscribeRequestedCallCount())

	// ensure bound
	setTestSubscribedTrackBound(t, s.getSubscribedTrack())
	require.Eventually(t, func() bool {
		return !s.needsBind()
	}, subSettleTimeout, subCheckInterval, "track was not bound")

	// telemetry event should have been sent
	require.Equal(t, 1, tl.OnTrackSubscribedCallCount())

	// reach subscription limit, subscribe pending
	sm.SubscribeToTrack("track2", false)
	s2 := sm.subscriptions["track2"]
	time.Sleep(subscriptionTimeout * 2)
	require.True(t, s2.needsSubscribe())
	require.Equal(t, 2, tl.OnTrackSubscribeRequestedCallCount())
	require.Equal(t, 1, tl.OnTrackSubscribeFailedCallCount())
	require.Len(t, sm.GetSubscribedTracks(), 1)

	// unsubscribe track1, then track2 should be subscribed
	sm.UnsubscribeFromTrack("track")
	require.False(t, s.isDesired())
	require.True(t, s.needsUnsubscribe())
	// wait for unsubscribe to take effect
	time.Sleep(reconcileInterval)
	setTestSubscribedTrackClosed(t, s.getSubscribedTrack(), false)
	require.Nil(t, s.getSubscribedTrack())

	time.Sleep(reconcileInterval)
	require.True(t, s2.isDesired())
	require.False(t, s2.needsSubscribe())
	require.EqualValues(t, 2, subCount.Load())
	require.NotNil(t, s2.getSubscribedTrack())
	// the subscribe after the limit wait is a new attempt
	require.Equal(t, 3, tl.OnTrackSubscribeRequestedCallCount())
	require.Len(t, sm.GetSubscribedTracks(), 1)

	// ensure bound
	setTestSubscribedTrackBound(t, s2.getSubscribedTrack())
	require.Eventually(t, func() bool {
		return !s2.needsBind()
	}, subSettleTimeout, subCheckInterval, "track was not bound")

	// subscribe to track1 again, which should pending
	sm.SubscribeToTrack("track", false)
	s = sm.subscriptions["track"]
	require.True(t, s.isDesired())
	time.Sleep(subscriptionTimeout * 2)
	require.True(t, s.needsSubscribe())
	require.Equal(t, 4, tl.OnTrackSubscribeRequestedCallCount())
	require.Equal(t, 2, tl.OnTrackSubscribeFailedCallCount())
	require.Len(t, sm.GetSubscribedTracks(), 1)
}

func TestFailTrackBind(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	resolver := newTestResolver(true, true, "pub", "pubID")
	sm.params.TrackResolver = resolver.Resolve
	var subErr atomic.Error
	sm.params.OnSubscriptionError = func(trackID livekit.TrackID, fatal bool, err error) {
		subErr.Store(err)
	}

	sm.SubscribeToTrack("track", false)
	s := sm.subscriptions["track"]
	require.Eventually(t, func() bool {
		return s.getSubscribedTrack() != nil
	}, subSettleTimeout, subCheckInterval, "track was not subscribed")

	sm.FailTrackBind("track", webrtc.ErrUnsupportedCodec)

	tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Equal(t, 1, tl.OnTrackSubscribeFailedCallCount())
	_, trackID, err, isUserError, isResubscribe := tl.OnTrackSubscribeFailedArgsForCall(0)
	require.Equal(t, livekit.TrackID("track"), trackID)
	require.ErrorIs(t, err, webrtc.ErrUnsupportedCodec)
	require.True(t, isUserError)
	require.False(t, isResubscribe)
	require.ErrorIs(t, subErr.Load(), webrtc.ErrUnsupportedCodec)
	require.False(t, s.isDesired())

	// an unknown track is ignored
	sm.FailTrackBind("unknown", webrtc.ErrUnsupportedCodec)
	require.Equal(t, 1, tl.OnTrackSubscribeFailedCallCount())
}

func TestSubscribeFailureAfterResubscribe(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	sm.params.Participant.(*typesfakes.FakeLocalParticipant).ActiveAtReturns(time.Now())
	resolver := newTestResolver(true, true, "pub", "pubID")
	sm.params.TrackResolver = resolver.Resolve

	sm.SubscribeToTrack("track", false)
	s := sm.subscriptions["track"]
	require.Eventually(t, func() bool {
		return s.getSubscribedTrack() != nil
	}, subSettleTimeout, subCheckInterval, "track was not subscribed")
	setTestSubscribedTrackBound(t, s.getSubscribedTrack())
	require.Eventually(t, func() bool {
		return !s.needsBind()
	}, subSettleTimeout, subCheckInterval, "track was not bound")

	// the subscription works for longer than the timeout, then its track closes
	time.Sleep(subscriptionTimeout * 2)
	first := s.getSubscribedTrack()
	setTestSubscribedTrackClosed(t, first, false)
	require.Eventually(t, func() bool {
		st := s.getSubscribedTrack()
		return st != nil && st != first
	}, subSettleTimeout, subCheckInterval, "track was not subscribed again")

	// the new attempt is counted and gets its own timeout
	tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)
	require.Equal(t, 2, tl.OnTrackSubscribeRequestedCallCount())
	time.Sleep(subscriptionTimeout / 2)
	require.Zero(t, tl.OnTrackSubscribeFailedCallCount())

	// the new track never binds, so the second attempt fails
	require.Eventually(t, func() bool {
		return tl.OnTrackSubscribeFailedCallCount() == 1
	}, subSettleTimeout, subCheckInterval, "failure of the second attempt was not recorded")
	_, trackID, err, isUserError, isResubscribe := tl.OnTrackSubscribeFailedArgsForCall(0)
	require.Equal(t, livekit.TrackID("track"), trackID)
	require.ErrorIs(t, err, ErrTrackNotBound)
	require.False(t, isUserError)
	require.True(t, isResubscribe)
}

func TestSubscribeRequestsHaveOneOutcome(t *testing.T) {
	setup := func(t *testing.T, hasTrack bool) (*SubscriptionManager, *typesfakes.FakeParticipantTelemetryListener, func() types.SubscribedTrack) {
		sm := newTestSubscriptionManager()
		t.Cleanup(func() { sm.Close(false) })
		sm.params.TrackResolver = newTestResolver(true, hasTrack, "pub", "pubID").Resolve
		var last types.SubscribedTrack
		waitForTrack := func() types.SubscribedTrack {
			require.Eventually(t, func() bool {
				sm.lock.RLock()
				s := sm.subscriptions["track"]
				sm.lock.RUnlock()
				if s == nil {
					return false
				}
				st := s.getSubscribedTrack()
				if st == nil || st == last {
					return false
				}
				last = st
				return true
			}, subSettleTimeout, subCheckInterval, "track was not subscribed")
			return last
		}
		return sm, sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener), waitForTrack
	}

	t.Run("client unsubscribes before the bind and subscribes again", func(t *testing.T) {
		sm, tl, waitForTrack := setup(t, true)
		cancelLabels := map[string]string{"state": "cancel"}
		cancels := promSum(t, "livekit_track_subscribe_counter", cancelLabels)

		// the track is not there for the first tries
		resolver := newTestResolver(true, true, "pub", "pubID")
		resolver.SetPause(true)
		sm.params.TrackResolver = resolver.Resolve
		sm.SubscribeToTrack("track", false)
		require.Eventually(t, func() bool {
			return sm.subscriptions["track"].getNumAttempts() > 0
		}, subSettleTimeout, subCheckInterval, "subscribe was not tried")
		foundAt := time.Now()
		resolver.SetPause(false)
		first := waitForTrack()
		sm.UnsubscribeFromTrack("track")
		require.Equal(t, 1, tl.OnTrackSubscribeCanceledCallCount())
		_, canceled := tl.OnTrackSubscribeCanceledArgsForCall(0)
		require.Equal(t, "UNSUBSCRIBED", canceled.Reason)
		require.Equal(t, "pubID", canceled.Publisher.Sid)
		require.True(t, canceled.StartedAt.Before(foundAt), "the wait for the track is part of the request")
		require.True(t, canceled.WaitingForAnswer)
		require.Positive(t, canceled.FailedTries)
		require.ErrorIs(t, canceled.LastError, ErrTrackNotFound)
		require.False(t, canceled.IsResubscribe)
		require.Equal(t, cancels+1, promSum(t, "livekit_track_subscribe_counter", cancelLabels))

		// the first track is still there when the client asks again, so the second request uses it
		sm.SubscribeToTrack("track", false)
		require.Eventually(t, func() bool {
			return tl.OnTrackSubscribeRequestedCallCount() == 2
		}, subSettleTimeout, subCheckInterval, "second request was not recorded")
		setTestSubscribedTrackBound(t, first)
		_, _, isResubscribe := tl.OnTrackSubscribeRequestedArgsForCall(1)
		require.False(t, isResubscribe)
		require.Equal(t, 1, tl.OnTrackSubscribedCallCount())
		_, _, _, shouldSendEvent, isResubscribe := tl.OnTrackSubscribedArgsForCall(0)
		require.True(t, shouldSendEvent)
		require.False(t, isResubscribe)
	})

	t.Run("server subscribes again", func(t *testing.T) {
		sm, tl, waitForTrack := setup(t, true)

		// a track that closes before it is bound does not add a request
		sm.SubscribeToTrack("track", false)
		setTestSubscribedTrackClosed(t, waitForTrack(), false)
		setTestSubscribedTrackBound(t, waitForTrack())
		require.Equal(t, 1, tl.OnTrackSubscribeRequestedCallCount())

		// a bound one does, and its success is sent too
		setTestSubscribedTrackClosed(t, sm.subscriptions["track"].getSubscribedTrack(), false)
		setTestSubscribedTrackBound(t, waitForTrack())
		require.Equal(t, 2, tl.OnTrackSubscribeRequestedCallCount())
		require.Equal(t, 2, tl.OnTrackSubscribedCallCount())
		for i, resubscribe := range []bool{false, true} {
			_, _, isResubscribe := tl.OnTrackSubscribeRequestedArgsForCall(i)
			require.Equal(t, resubscribe, isResubscribe)
			_, _, _, shouldSendEvent, isResubscribe := tl.OnTrackSubscribedArgsForCall(i)
			require.True(t, shouldSendEvent)
			require.Equal(t, resubscribe, isResubscribe)
		}
		require.Zero(t, tl.OnTrackSubscribeCanceledCallCount())
	})

	t.Run("client unsubscribes while at the subscription limit", func(t *testing.T) {
		sm, tl, _ := setup(t, true)
		sm.params.SubscriptionLimitAudio, sm.params.SubscriptionLimitVideo = 1, 1
		sm.subscribedAudioCount.Store(1)
		sm.subscribedVideoCount.Store(1)

		sm.SubscribeToTrack("track", false)
		s := sm.subscriptions["track"]
		require.Eventually(t, func() bool {
			return s.lastError.Load() != nil
		}, subSettleTimeout, subCheckInterval, "subscribe was not tried")
		sm.UnsubscribeFromTrack("track")

		require.Equal(t, 1, tl.OnTrackSubscribeCanceledCallCount())
		_, canceled := tl.OnTrackSubscribeCanceledArgsForCall(0)
		require.ErrorIs(t, canceled.LastError, ErrSubscriptionLimitExceeded)
		require.NotNil(t, canceled.Publisher)
		require.Equal(t, "pubID", canceled.Publisher.Sid)
	})

	t.Run("participant closes before the track is found", func(t *testing.T) {
		sm, tl, _ := setup(t, false)
		sm.params.Participant.(*typesfakes.FakeLocalParticipant).CloseReasonReturns(types.ParticipantCloseReasonClientRequestLeave)

		// neither an entry that only holds settings nor one without a recorded request is canceled
		sm.pendingUnsubscribes.Inc()
		sm.SubscribeToTrack("waiting", false)
		sm.UnsubscribeFromTrack("waiting")
		sm.pendingUnsubscribes.Dec()
		sm.UpdateSubscribedTrackSettings("settings", &livekit.UpdateTrackSettings{Disabled: true})

		sm.SubscribeToTrack("track", false)
		require.Eventually(t, func() bool {
			sm.lock.RLock()
			defer sm.lock.RUnlock()
			return sm.subscriptions["track"].getNumAttempts() > 0
		}, subSettleTimeout, subCheckInterval, "subscribe was not tried")
		sm.Close(false)

		require.Equal(t, 1, tl.OnTrackSubscribeCanceledCallCount())
		_, canceled := tl.OnTrackSubscribeCanceledArgsForCall(0)
		require.Equal(t, "track", canceled.Track.Sid)
		require.Equal(t, types.ParticipantCloseReasonClientRequestLeave.String(), canceled.Reason)
		require.ErrorIs(t, canceled.LastError, ErrTrackNotFound)
		require.Positive(t, canceled.FailedTries)
		require.False(t, canceled.WaitingForAnswer)
	})
}

func TestSubscribeAfterUserErrorStartsNewAttempt(t *testing.T) {
	successLabels := map[string]string{"direction": "subscribe", "outcome": "success"}

	for _, bindDuringSubscribe := range []bool{false, true} {
		t.Run(fmt.Sprintf("bindDuringSubscribe=%v", bindDuringSubscribe), func(t *testing.T) {
			sm := newTestSubscriptionManagerWithParams(testSubscriptionParams{
				SubscriptionLimitAudio: 1,
				SubscriptionLimitVideo: 1,
			})
			defer sm.Close(false)
			p := sm.params.Participant.(*typesfakes.FakeLocalParticipant)
			p.ActiveAtReturns(time.Now())
			resolver := newTestResolver(true, true, "pub", "pubID")
			sm.params.TrackResolver = resolver.Resolve
			tl := sm.params.Participant.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)

			sm.SubscribeToTrack("track", false)
			s := sm.subscriptions["track"]
			require.Eventually(t, func() bool {
				return s.getSubscribedTrack() != nil
			}, subSettleTimeout, subCheckInterval, "track was not subscribed")
			require.Eventually(t, func() bool {
				setTestSubscribedTrackBound(t, s.getSubscribedTrack())
				return !s.needsBind()
			}, subSettleTimeout, subCheckInterval, "track was not bound")

			// the second track waits on the limit and records a user error
			sm.SubscribeToTrack("track2", false)
			s2 := sm.subscriptions["track2"]
			require.Eventually(t, func() bool {
				return tl.OnTrackSubscribeFailedCallCount() == 1
			}, subSettleTimeout, subCheckInterval, "limit failure was not recorded")
			_, _, err, isUserError, _ := tl.OnTrackSubscribeFailedArgsForCall(0)
			require.ErrorIs(t, err, ErrSubscriptionLimitExceeded)
			require.True(t, isUserError)
			require.Equal(t, 2, tl.OnTrackSubscribeRequestedCallCount())

			if bindDuringSubscribe {
				// the permission check runs after the track is set and before subscribe returns
				var bound atomic.Bool
				p.CanSubscribeCalls(func() bool {
					if st := s2.getSubscribedTrack(); st != nil && !bound.Swap(true) {
						setTestSubscribedTrackBound(t, st)
					}
					return true
				})
			}
			successes := promSum(t, "livekit_pubsub_outcome_ms", successLabels)

			// a slot opens: the subscribe that follows is a new attempt
			sm.UnsubscribeFromTrack("track")
			time.Sleep(reconcileInterval)
			setTestSubscribedTrackClosed(t, s.getSubscribedTrack(), false)
			if bindDuringSubscribe {
				// the new attempt records its success, after it counts the request
				require.Eventually(t, func() bool {
					return promSum(t, "livekit_pubsub_outcome_ms", successLabels) == successes+1
				}, subSettleTimeout, subCheckInterval, "success of the new attempt was not recorded")
				require.Equal(t, 3, tl.OnTrackSubscribeRequestedCallCount())
				require.Equal(t, 1, tl.OnTrackSubscribeFailedCallCount())
				return
			}
			require.Eventually(t, func() bool {
				return tl.OnTrackSubscribeRequestedCallCount() == 3
			}, subSettleTimeout, subCheckInterval, "new attempt was not counted")

			// the new attempt never binds, so it records its own failure
			require.Eventually(t, func() bool {
				return tl.OnTrackSubscribeFailedCallCount() == 2
			}, subSettleTimeout, subCheckInterval, "bind failure of the new attempt was not recorded")
			_, _, err, isUserError, _ = tl.OnTrackSubscribeFailedArgsForCall(1)
			require.ErrorIs(t, err, ErrTrackNotBound)
			require.False(t, isUserError)
		})
	}
}

func TestSubscribeDataTrack(t *testing.T) {
	t.Run("no track permission", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestDataTrackResolver(false, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		sm.SubscribeToDataTrack("track")
		sm.lock.RLock()
		s := sm.dataTrackSubscriptions["track"]
		sm.lock.RUnlock()
		require.Eventually(t, func() bool {
			return !s.getHasPermission()
		}, subSettleTimeout, subCheckInterval, "should not have permission to subscribe")

		time.Sleep(subscriptionTimeout)

		// isDesired remains unchanged, no subscriber added to the data track
		require.True(t, s.isDesired())
		require.True(t, s.needsSubscribe())
		require.Equal(t, 0, resolver.dataTrack.AddSubscriberCallCount())

		// subscriber should have been notified that permission was denied
		p := sm.params.Participant.(*typesfakes.FakeLocalParticipant)
		require.Equal(t, 1, p.SendSubscriptionPermissionUpdateCallCount())
		_, _, allowed := p.SendSubscriptionPermissionUpdateArgsForCall(0)
		require.False(t, allowed)

		// give permissions now
		resolver.SetHasPermission(true)

		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "should be subscribed")
		require.NotNil(t, s.getDataDownTrack())
		require.Equal(t, 1, resolver.dataTrack.AddSubscriberCallCount())
	})

	t.Run("permission revoked while subscribed", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		sm.SubscribeToDataTrack("track")
		sm.lock.RLock()
		s := sm.dataTrackSubscriptions["track"]
		sm.lock.RUnlock()
		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "should be subscribed")

		// revoke permission and close the down track like the publisher would
		// (DataTrack.RevokeDisallowedSubscribers -> RemoveSubscriber -> DataDownTrack.Close)
		resolver.SetHasPermission(false)
		ddt := s.getDataDownTrack()
		require.NotNil(t, ddt)
		setTestDataDownTrackClosed(t, ddt)

		// subscription stays desired but is denied on resubscribe attempts
		require.Nil(t, s.getDataDownTrack())
		require.True(t, s.isDesired())
		require.Eventually(t, func() bool {
			return !s.getHasPermission()
		}, subSettleTimeout, subCheckInterval, "should not have permission to resubscribe")
		require.True(t, s.needsSubscribe())
		require.Equal(t, 1, resolver.dataTrack.AddSubscriberCallCount())

		// give permission back, should resubscribe
		resolver.SetHasPermission(true)

		require.Eventually(t, func() bool {
			return !s.needsSubscribe() && s.getDataDownTrack() != nil
		}, subSettleTimeout, subCheckInterval, "should be resubscribed")
		require.Equal(t, 2, resolver.dataTrack.AddSubscriberCallCount())
	})

	t.Run("subscribe again during unsubscribe", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		sm.SubscribeToDataTrack("track")
		sm.lock.RLock()
		s := sm.dataTrackSubscriptions["track"]
		sm.lock.RUnlock()
		require.Eventually(t, func() bool {
			return !s.needsSubscribe()
		}, subSettleTimeout, subCheckInterval, "should be subscribed")

		// the client subscribes again while the removal runs,
		// then the down track closes, as DataTrack.RemoveSubscriber does
		ddt := s.getDataDownTrack().(*typesfakes.FakeDataDownTrack)
		resolver.dataTrack.RemoveSubscriberCalls(func(livekit.ParticipantID) {
			sm.SubscribeToDataTrack("track")
			ddt.OnCloseArgsForCall(0)()
		})
		sm.UnsubscribeFromDataTrack("track")

		require.Eventually(t, func() bool {
			return resolver.dataTrack.AddSubscriberCallCount() == 2 && s.getDataDownTrack() != nil
		}, subSettleTimeout, subCheckInterval, "should be subscribed again")
		sm.lock.RLock()
		require.Same(t, s, sm.dataTrackSubscriptions["track"])
		sm.lock.RUnlock()
	})

	t.Run("unsubscribe before data track resolves", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		// no track available, subscribe attempts fail with ErrTrackNotFound
		resolver := newTestDataTrackResolver(true, false, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		sm.SubscribeToDataTrack("track")
		sm.lock.RLock()
		s := sm.dataTrackSubscriptions["track"]
		sm.lock.RUnlock()
		require.NotNil(t, s)

		// let the worker attempt (and fail) the subscribe
		require.Eventually(t, func() bool {
			return s.getNumAttempts() > 0
		}, subSettleTimeout, subCheckInterval, "no subscribe attempt was made")

		sm.UnsubscribeFromDataTrack("track")
		require.Eventually(t, func() bool {
			sm.lock.RLock()
			_, ok := sm.dataTrackSubscriptions["track"]
			sm.lock.RUnlock()
			return !ok
		}, subSettleTimeout, subCheckInterval, "data track subscription was not cleaned up")
	})
}

func TestSubscribePacerTakesVideoTokensOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kind        livekit.TrackType
		isSync      bool
		setupFails  bool
		tokenIsUsed bool
	}{
		{"video", livekit.TrackType_VIDEO, false, false, true},
		{"audio", livekit.TrackType_AUDIO, false, false, false},
		{"video one-shot", livekit.TrackType_VIDEO, true, false, false},
		// a failed setup spends its token, like a real pacer that gates before setup
		{"video setup fails", livekit.TrackType_VIDEO, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// a rate this low holds one token and takes 1000 s to refill it, so after one
			// take the next subscribe waits however slow the test runs
			pacer := NewSubscribePacer([]float64{0.001})
			sm := newTestSubscriptionManager()
			defer sm.Close(false)
			sm.params.SubscribePacer = pacer
			attempted := atomic.Bool{}
			resolver := newTestResolver(true, true, "pub", "pubID")
			sm.params.TrackResolver = func(sub types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
				res := resolver.Resolve(sub, trackID)
				mt := res.Track.(*typesfakes.FakeMediaTrack)
				mt.KindReturns(tc.kind)
				if tc.setupFails {
					mt.AddSubscriberCalls(func(types.LocalParticipant) (types.SubscribedTrack, error) {
						attempted.Store(true)
						return nil, ErrNoReceiver
					})
				}
				return res
			}
			sm.params.OnTrackSubscribed = func(subTrack types.SubscribedTrack) {
				attempted.Store(true)
			}

			sm.SubscribeToTrack("track", tc.isSync)
			require.Eventually(t, attempted.Load, subSettleTimeout, subCheckInterval, "subscribe was not attempted")

			require.Equal(t, tc.tokenIsUsed, pacer.Delays(time.Now())["0.001"] > 0)
		})
	}
}

// A canSubscribe revoke that lands while a subscribe is in flight cannot see the subscription
// yet. The participant here allows the subscribe at its start and is revoked by the time the
// subscription is recorded, so the subscribe must undo itself.
func TestSubscribeRevokedInFlight(t *testing.T) {
	revokeAfterFirstCheck := func(sm *SubscriptionManager) {
		p := sm.params.Participant.(*typesfakes.FakeLocalParticipant)
		p.CanSubscribeReturnsOnCall(0, true)
		p.CanSubscribeReturns(false)
	}

	t.Run("media", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		revokeAfterFirstCheck(sm)

		resolver := newTestResolver(true, true, "pub", "pubID")
		var lock sync.Mutex
		var tracks []*typesfakes.FakeMediaTrack
		sm.params.TrackResolver = func(sub types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
			res := resolver.Resolve(sub, trackID)
			lock.Lock()
			tracks = append(tracks, res.Track.(*typesfakes.FakeMediaTrack))
			lock.Unlock()
			return res
		}
		subscribed := atomic.Bool{}
		sm.params.OnTrackSubscribed = func(subTrack types.SubscribedTrack) {
			subscribed.Store(true)
		}

		sm.SubscribeToTrack("track", false)
		require.Eventually(t, func() bool {
			lock.Lock()
			defer lock.Unlock()
			return len(tracks) != 0 && tracks[0].RemoveSubscriberCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "the subscriber should be removed")

		lock.Lock()
		subID, isExpectedToResume := tracks[0].RemoveSubscriberArgsForCall(0)
		lock.Unlock()
		require.Equal(t, sm.params.Participant.ID(), subID)
		require.False(t, isExpectedToResume)
		require.Empty(t, sm.GetSubscribedParticipants())
		require.False(t, subscribed.Load())
	})

	t.Run("data", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)
		revokeAfterFirstCheck(sm)

		resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve

		sm.SubscribeToDataTrack("track")
		require.Eventually(t, func() bool {
			return resolver.dataTrack.RemoveSubscriberCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "the subscriber should be removed")

		require.Equal(t, sm.params.Participant.ID(), resolver.dataTrack.RemoveSubscriberArgsForCall(0))
		require.Empty(t, sm.GetSubscribedParticipants())
	})

	// the publisher revoking this track's permission has the same blind spot
	t.Run("media track permission", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)

		resolver := newTestResolver(true, true, "pub", "pubID")
		var lock sync.Mutex
		var track *typesfakes.FakeMediaTrack
		sm.params.TrackResolver = func(sub types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
			res := resolver.Resolve(sub, trackID)
			lock.Lock()
			defer lock.Unlock()
			if track == nil {
				// revoked once the subscribe is past its permission check
				track = res.Track.(*typesfakes.FakeMediaTrack)
				track.IDReturns(trackID)
				addSubscriber := track.AddSubscriberStub
				track.AddSubscriberCalls(func(sub types.LocalParticipant) (types.SubscribedTrack, error) {
					resolver.lock.Lock()
					resolver.hasPermission = false
					resolver.lock.Unlock()
					return addSubscriber(sub)
				})
			}
			// the room resolves the same published track every time
			res.Track = track
			return res
		}
		subscribed := atomic.Bool{}
		sm.params.OnTrackSubscribed = func(subTrack types.SubscribedTrack) {
			subscribed.Store(true)
		}

		sm.SubscribeToTrack("track", false)
		require.Eventually(t, func() bool {
			lock.Lock()
			defer lock.Unlock()
			return track != nil && track.RemoveSubscriberCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "the subscriber should be removed")

		subID, isExpectedToResume := track.RemoveSubscriberArgsForCall(0)
		require.Equal(t, sm.params.Participant.ID(), subID)
		require.False(t, isExpectedToResume)
		require.Empty(t, sm.GetSubscribedParticipants())
		require.False(t, subscribed.Load())

		// the real RemoveSubscriber closes the subscribed track; the reconcile that follows
		// records the denial, tells the client and keeps waiting without adding it again
		sm.lock.RLock()
		s := sm.subscriptions["track"]
		sm.lock.RUnlock()
		// the close callback is installed when addSubscriber returns
		require.Eventually(t, func() bool {
			st, ok := s.getSubscribedTrack().(*typesfakes.FakeSubscribedTrack)
			return ok && st.OnCloseCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "the close callback should be installed")
		setTestSubscribedTrackClosed(t, s.getSubscribedTrack(), false)
		// granted by the first subscribe, denied by this one
		p := sm.params.Participant.(*typesfakes.FakeLocalParticipant)
		require.Eventually(t, func() bool {
			return p.SendSubscriptionPermissionUpdateCallCount() == 2
		}, subSettleTimeout, subCheckInterval, "the client should be told about the denial")
		_, _, allowed := p.SendSubscriptionPermissionUpdateArgsForCall(1)
		require.False(t, allowed)
		require.False(t, s.getHasPermission())
		require.True(t, s.isDesired())
		require.True(t, s.needsSubscribe())
		require.Equal(t, 1, track.AddSubscriberCallCount())
	})

	// the publisher revoking the data track's permission only removes subscribers already
	// recorded on the track, the same blind spot as a canSubscribe revoke
	t.Run("data track permission", func(t *testing.T) {
		sm := newTestSubscriptionManager()
		defer sm.Close(false)

		resolver := newTestDataTrackResolver(true, true, "pub", "pubID")
		sm.params.DataTrackResolver = resolver.Resolve
		addSubscriber := resolver.dataTrack.AddSubscriberStub
		var ddtLock sync.Mutex
		var ddt *typesfakes.FakeDataDownTrack
		resolver.dataTrack.AddSubscriberCalls(func(sub types.LocalParticipant) (types.DataDownTrack, error) {
			// revoked once the subscribe is past its permission check
			resolver.SetHasPermission(false)
			dt, err := addSubscriber(sub)
			ddtLock.Lock()
			ddt = dt.(*typesfakes.FakeDataDownTrack)
			ddtLock.Unlock()
			return dt, err
		})

		sm.SubscribeToDataTrack("track")
		require.Eventually(t, func() bool {
			return resolver.dataTrack.RemoveSubscriberCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "the subscriber should be removed")

		require.Equal(t, sm.params.Participant.ID(), resolver.dataTrack.RemoveSubscriberArgsForCall(0))
		require.Empty(t, sm.GetSubscribedParticipants())

		// OnClose is installed after RemoveSubscriber returns
		require.Eventually(t, func() bool {
			ddtLock.Lock()
			defer ddtLock.Unlock()
			return ddt != nil && ddt.OnCloseCallCount() == 1
		}, subSettleTimeout, subCheckInterval, "the close callback should be installed")

		// the real RemoveSubscriber closes the data down track; the reconcile that follows
		// records the denial, tells the client and keeps waiting without adding it again
		ddtLock.Lock()
		onClose := ddt.OnCloseArgsForCall(0)
		ddtLock.Unlock()
		onClose()
		// granted by the first subscribe, denied by this one
		p := sm.params.Participant.(*typesfakes.FakeLocalParticipant)
		require.Eventually(t, func() bool {
			return p.SendSubscriptionPermissionUpdateCallCount() == 2
		}, subSettleTimeout, subCheckInterval, "the client should be told about the denial")
		_, _, allowed := p.SendSubscriptionPermissionUpdateArgsForCall(1)
		require.False(t, allowed)

		sm.lock.RLock()
		s := sm.dataTrackSubscriptions["track"]
		sm.lock.RUnlock()
		require.False(t, s.getHasPermission())
		require.True(t, s.isDesired())
		require.True(t, s.needsSubscribe())
		require.Equal(t, 1, resolver.dataTrack.AddSubscriberCallCount())
	})
}

type testSubscriptionParams struct {
	SubscriptionLimitAudio int32
	SubscriptionLimitVideo int32
}

func newTestSubscriptionManager() *SubscriptionManager {
	return newTestSubscriptionManagerWithParams(testSubscriptionParams{})
}

func newTestSubscriptionManagerWithParams(params testSubscriptionParams) *SubscriptionManager {
	p := &typesfakes.FakeLocalParticipant{}
	p.CanSubscribeReturns(true)
	p.IDReturns("subID")
	p.IdentityReturns("sub")
	p.KindReturns(livekit.ParticipantInfo_STANDARD)

	tl := &typesfakes.FakeParticipantTelemetryListener{}
	p.GetTelemetryListenerReturns(tl)

	return NewSubscriptionManager(SubscriptionManagerParams{
		Participant:         p,
		Logger:              logger.GetLogger(),
		OnTrackSubscribed:   func(subTrack types.SubscribedTrack) {},
		OnTrackUnsubscribed: func(subTrack types.SubscribedTrack) {},
		OnSubscriptionError: func(trackID livekit.TrackID, fatal bool, err error) {},
		TrackResolver: func(sub types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
			return types.MediaResolverResult{}
		},
		SubscriptionLimitAudio: params.SubscriptionLimitAudio,
		SubscriptionLimitVideo: params.SubscriptionLimitVideo,
	})
}

type testResolver struct {
	lock          sync.Mutex
	hasPermission bool
	hasTrack      bool
	pubIdentity   livekit.ParticipantIdentity
	pubID         livekit.ParticipantID

	paused bool
	// the subscribed track is already bound, so AddOnBind runs the callback at once
	bound bool
}

func newTestResolver(hasPermission bool, hasTrack bool, pubIdentity livekit.ParticipantIdentity, pubID livekit.ParticipantID) *testResolver {
	return &testResolver{
		hasPermission: hasPermission,
		hasTrack:      hasTrack,
		pubIdentity:   pubIdentity,
		pubID:         pubID,
	}
}

func (t *testResolver) SetHasPermission(hasPermission bool) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.hasPermission = hasPermission
}

func (t *testResolver) SetPause(paused bool) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.paused = paused
}

func (t *testResolver) Resolve(_subscriber types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
	t.lock.Lock()
	defer t.lock.Unlock()
	res := types.MediaResolverResult{
		TrackChangedNotifier: utils.NewChangeNotifier(),
		TrackRemovedNotifier: utils.NewChangeNotifier(),
		HasPermission:        t.hasPermission,
		PublisherID:          t.pubID,
		PublisherIdentity:    t.pubIdentity,
	}
	if t.hasTrack && !t.paused {
		mt := &typesfakes.FakeMediaTrack{}
		st := &typesfakes.FakeSubscribedTrack{}
		st.IDReturns(trackID)
		if t.bound {
			st.AddOnBindCalls(func(f func(error)) { f(nil) })
		}
		st.PublisherIDReturns(t.pubID)
		st.PublisherIdentityReturns(t.pubIdentity)
		mt.AddSubscriberCalls(func(sub types.LocalParticipant) (types.SubscribedTrack, error) {
			st.SubscriberReturns(sub)
			return st, nil
		})
		st.MediaTrackReturns(mt)
		res.Track = mt
	}
	return res
}

type testDataTrackResolver struct {
	lock          sync.Mutex
	hasPermission bool
	hasTrack      bool
	pubIdentity   livekit.ParticipantIdentity
	pubID         livekit.ParticipantID

	dataTrack *typesfakes.FakeDataTrack
}

func newTestDataTrackResolver(hasPermission bool, hasTrack bool, pubIdentity livekit.ParticipantIdentity, pubID livekit.ParticipantID) *testDataTrackResolver {
	r := &testDataTrackResolver{
		hasPermission: hasPermission,
		hasTrack:      hasTrack,
		pubIdentity:   pubIdentity,
		pubID:         pubID,
		dataTrack:     &typesfakes.FakeDataTrack{},
	}
	r.dataTrack.PublisherIDReturns(pubID)
	r.dataTrack.PublisherIdentityReturns(pubIdentity)
	r.dataTrack.AddSubscriberCalls(func(sub types.LocalParticipant) (types.DataDownTrack, error) {
		ddt := &typesfakes.FakeDataDownTrack{}
		ddt.PublishDataTrackReturns(r.dataTrack)
		return ddt, nil
	})
	return r
}

func (t *testDataTrackResolver) SetHasPermission(hasPermission bool) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.hasPermission = hasPermission
}

func (t *testDataTrackResolver) Resolve(_subscriber types.LocalParticipant, trackID livekit.TrackID) types.DataResolverResult {
	t.lock.Lock()
	defer t.lock.Unlock()
	res := types.DataResolverResult{
		TrackChangedNotifier: utils.NewChangeNotifier(),
		TrackRemovedNotifier: utils.NewChangeNotifier(),
		HasPermission:        t.hasPermission,
		PublisherID:          t.pubID,
		PublisherIdentity:    t.pubIdentity,
	}
	if t.hasTrack {
		t.dataTrack.IDReturns(trackID)
		res.DataTrack = t.dataTrack
	}
	return res
}

func setTestSubscribedTrackBound(t *testing.T, st types.SubscribedTrack) {
	fst, ok := st.(*typesfakes.FakeSubscribedTrack)
	require.True(t, ok)

	for i := 0; i < fst.AddOnBindCallCount(); i++ {
		fst.AddOnBindArgsForCall(i)(nil)
	}
}

func setTestSubscribedTrackClosed(t *testing.T, st types.SubscribedTrack, isExpectedToResume bool) {
	fst, ok := st.(*typesfakes.FakeSubscribedTrack)
	require.True(t, ok)

	// the subscription manager registers the close callback when the install returns
	require.Eventually(t, func() bool {
		return fst.OnCloseCallCount() > 0
	}, subSettleTimeout, subCheckInterval, "close callback not registered")
	fst.OnCloseArgsForCall(0)(isExpectedToResume)
}

func setTestDataDownTrackClosed(t *testing.T, ddt types.DataDownTrack) {
	fddt, ok := ddt.(*typesfakes.FakeDataDownTrack)
	require.True(t, ok)

	// the subscription manager registers the close callback when the install returns
	require.Eventually(t, func() bool {
		return fddt.OnCloseCallCount() > 0
	}, subSettleTimeout, subCheckInterval, "close callback not registered")
	fddt.OnCloseArgsForCall(0)()
}

func TestSubscribedTrackClearedCloseCallback(t *testing.T) {
	tr := &SubscribedTrack{}
	require.NotPanics(t, func() { tr.Close(false) })
	calls := 0
	// registration delivers the earlier close, the next close is the second call
	tr.OnClose(func(bool) { calls++ })
	tr.Close(false)
	tr.OnClose(nil)
	require.NotPanics(t, func() { tr.Close(false) })
	require.Equal(t, 2, calls)
}

func TestSubscriptionInputBudgets(t *testing.T) {
	// Test admission without the reconciliation worker expiring settings while
	// the budget is being filled. Expiry is covered by TestSettingsKeptForSubscribe.
	sm := &SubscriptionManager{
		params: SubscriptionManagerParams{
			Participant: &typesfakes.FakeLocalParticipant{},
			Logger:      logger.GetLogger(),
		},
		subscriptions:          make(map[livekit.TrackID]*mediaTrackSubscription),
		dataTrackSubscriptions: make(map[livekit.TrackID]*dataTrackSubscription),
		closeCh:                make(chan struct{}),
	}
	oversized := livekit.TrackID(strings.Repeat("x", limits.MaxIdentifierLength+1))
	sm.SubscribeToTrack(oversized, false)
	sm.SubscribeToDataTrack(oversized)
	sm.UpdateSubscribedTrackSettings(oversized, &livekit.UpdateTrackSettings{})
	sm.UpdateDataTrackSubscriptionOptions(oversized, &livekit.DataTrackSubscriptionOptions{})
	sm.lock.RLock()
	count := len(sm.subscriptions) + len(sm.dataTrackSubscriptions)
	sm.lock.RUnlock()
	require.Zero(t, count)
	// Settings can precede subscribe, and media/data must share the same budget.
	for i := 0; i < limits.MaxSubscriptionEntries+10; i++ {
		id := livekit.TrackID(fmt.Sprintf("track-%d", i))
		if i%2 == 0 {
			sm.UpdateSubscribedTrackSettings(id, &livekit.UpdateTrackSettings{})
		} else {
			sm.UpdateDataTrackSubscriptionOptions(id, &livekit.DataTrackSubscriptionOptions{})
		}
	}
	sm.lock.RLock()
	count = len(sm.subscriptions) + len(sm.dataTrackSubscriptions)
	sm.lock.RUnlock()
	require.Equal(t, limits.MaxSubscriptionEntries, count)
}

func TestSubscriptionSettingsRetainOnlyOwnedFields(t *testing.T) {
	// the settings-only entries read below must not be reconciled away on a slow run
	saved := notFoundTimeout
	notFoundTimeout = time.Minute
	defer func() { notFoundTimeout = saved }()

	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	settings := &livekit.UpdateTrackSettings{TrackSids: []string{strings.Repeat("x", 1<<20)}, Quality: livekit.VideoQuality_HIGH, Fps: 30}
	settings.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
	sm.UpdateSubscribedTrackSettings("track", settings)
	settings.Fps = 99
	retained := sm.subscriptions["track"].settings
	require.Empty(t, retained.TrackSids)
	require.Empty(t, retained.ProtoReflect().GetUnknown())
	require.EqualValues(t, 30, retained.Fps)
	fps := uint32(10)
	options := &livekit.DataTrackSubscriptionOptions{TargetFps: &fps}
	options.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
	sm.UpdateDataTrackSubscriptionOptions("data", options)
	fps = 99
	require.EqualValues(t, 10, sm.dataTrackSubscriptions["data"].subscriptionOptions.GetTargetFps())
	require.Empty(t, sm.dataTrackSubscriptions["data"].subscriptionOptions.ProtoReflect().GetUnknown())
}

func TestSynchronousSubscriptionInputBudgets(t *testing.T) {
	// the entries filled in below are eligible for cleanup at once; keep the
	// reconcile ticker from freeing capacity before the limit is checked
	saved := reconcileInterval
	reconcileInterval = time.Hour
	defer func() { reconcileInterval = saved }()

	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	resolved := 0
	track := &typesfakes.FakeMediaTrack{}
	track.IDReturns("track")
	sm.params.TrackResolver = func(types.LocalParticipant, livekit.TrackID) types.MediaResolverResult {
		resolved++
		return types.MediaResolverResult{Track: track, HasPermission: true}
	}
	require.ErrorIs(t, sm.subscribeSynchronous(livekit.TrackID(strings.Repeat("x", limits.MaxIdentifierLength+1))), ErrTrackNotFound)
	require.Zero(t, resolved, "invalid IDs must not reach resolver or logging")
	sm.lock.Lock()
	for i := 0; i < limits.MaxSubscriptionEntries; i++ {
		id := livekit.TrackID(fmt.Sprint(i))
		sm.subscriptions[id] = newMediaTrackSubscription("subscriber", id, sm.params.Logger)
	}
	sm.lock.Unlock()
	require.ErrorIs(t, sm.subscribeSynchronous("track"), ErrSubscriptionLimitExceeded)
	require.Zero(t, track.AddSubscriberCallCount())
}

func TestSynchronousSubscriptionPermissionAndCapacity(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	track := &typesfakes.FakeMediaTrack{}
	track.IDReturns("track")
	track.KindReturns(livekit.TrackType_AUDIO)
	allowed := atomic.NewBool(false)
	sm.params.TrackResolver = func(types.LocalParticipant, livekit.TrackID) types.MediaResolverResult {
		return types.MediaResolverResult{Track: track, HasPermission: allowed.Load()}
	}
	require.ErrorIs(t, sm.subscribeSynchronous("track"), ErrNoTrackPermission)
	require.Zero(t, track.AddSubscriberCallCount())
	allowed.Store(true)
	sm.params.SubscriptionLimitAudio = 1
	sm.subscribedAudioCount.Store(1)
	require.ErrorIs(t, sm.subscribeSynchronous("track"), ErrSubscriptionLimitExceeded)
	require.Zero(t, track.AddSubscriberCallCount())
}

func TestObserverRemovalCompletesBeforeReplacement(t *testing.T) {
	sub := newMediaTrackSubscription("sub", "track", logger.GetLogger())
	notifier := utils.NewChangeNotifier()
	notifier.AddObserver("sub", func() {})
	sub.setChangedNotifier(notifier)
	sub.setChangedNotifier(nil)
	require.False(t, notifier.HasObservers())
	notifier.AddObserver("sub", func() {})
	require.True(t, notifier.HasObservers())
}

// The removed-notifier observer unsubscribes, which removes that same observer
// from the notifier that is notifying. ChangeNotifier must not hold its lock
// while it runs observers, or this deadlocks.
func TestSourceRemovalObserverDoesNotDeadlock(t *testing.T) {
	// not deferred: Close needs the subscription lock, which a deadlocked observer holds
	sm := newTestSubscriptionManager()
	changed, removed := utils.NewChangeNotifier(), utils.NewChangeNotifier()
	var published atomic.Bool
	published.Store(true)
	resolver := newTestResolver(true, true, "pub", "pubID")
	sm.params.TrackResolver = func(sub types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
		res := resolver.Resolve(sub, trackID)
		res.TrackChangedNotifier, res.TrackRemovedNotifier = changed, removed
		if !published.Load() {
			res.Track = nil
		}
		return res
	}

	sm.SubscribeToTrack("track", false)
	require.Eventually(t, func() bool { return removed.HasObservers() }, subSettleTimeout, subCheckInterval)
	sm.lock.RLock()
	s := sm.subscriptions["track"]
	sm.lock.RUnlock()

	published.Store(false)
	notified := make(chan struct{})
	go func() {
		removed.NotifyChanged()
		close(notified)
	}()
	select {
	case <-notified:
	case <-time.After(subSettleTimeout):
		t.Fatal("NotifyChanged blocked on an observer that removes itself")
	}

	unsubscribed := make(chan struct{})
	go func() {
		for s.isDesired() || removed.HasObservers() || changed.HasObservers() {
			time.Sleep(subCheckInterval)
		}
		close(unsubscribed)
	}()
	select {
	case <-unsubscribed:
	case <-time.After(subSettleTimeout):
		t.Fatal("source removal did not unsubscribe and remove observers")
	}
	sm.Close(false)
}

func TestPublisherPermissionRevokedDuringSubscription(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	track := &typesfakes.FakeMediaTrack{}
	track.IDReturns("track")
	subscribed := &typesfakes.FakeSubscribedTrack{}
	subscribed.IDReturns("track")
	subscribed.MediaTrackReturns(track)
	allowed := atomic.NewBool(true)
	track.AddSubscriberCalls(func(types.LocalParticipant) (types.SubscribedTrack, error) {
		allowed.Store(false)
		return subscribed, nil
	})
	sm.params.TrackResolver = func(types.LocalParticipant, livekit.TrackID) types.MediaResolverResult {
		return types.MediaResolverResult{Track: track, HasPermission: allowed.Load()}
	}
	require.ErrorIs(t, sm.subscribeSynchronous("track"), ErrNoTrackPermission)
	require.Equal(t, 1, track.RemoveSubscriberCallCount())
}

func TestDataPublisherPermissionRevokedDuringSubscription(t *testing.T) {
	sm := newTestSubscriptionManager()
	defer sm.Close(false)
	track := &typesfakes.FakeDataTrack{}
	down := &typesfakes.FakeDataDownTrack{}
	allowed := atomic.NewBool(true)
	track.AddSubscriberCalls(func(types.LocalParticipant) (types.DataDownTrack, error) { allowed.Store(false); return down, nil })
	sm.params.DataTrackResolver = func(types.LocalParticipant, livekit.TrackID) types.DataResolverResult {
		return types.DataResolverResult{DataTrack: track, HasPermission: allowed.Load()}
	}
	sub := newDataTrackSubscription("sub", "data", logger.GetLogger())
	require.ErrorIs(t, sm.subscribeDataTrack(sub), ErrNoTrackPermission)
	require.Equal(t, 1, track.RemoveSubscriberCallCount())
}

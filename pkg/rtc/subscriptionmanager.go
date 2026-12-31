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
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/pion/webrtc/v4/pkg/rtcerr"
	"go.uber.org/atomic"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils"
)

// using var instead of const to override in tests
var (
	reconcileInterval = 3 * time.Second
	// amount of time to give up if a track or publisher isn't found
	// ensuring this is longer than iceFailedTimeout so we are certain the participant won't return
	notFoundTimeout = time.Minute
	// amount of time to try otherwise before flagging subscription as failed
	subscriptionTimeout = iceFailedTimeoutTotal
	maxUnsubscribeWait  = time.Second
)

const (
	trackIDForReconcileSubscriptions = livekit.TrackID("subscriptions_reconcile")
)

type SubscriptionManagerParams struct {
	Logger              logger.Logger
	Participant         types.LocalParticipant
	TrackResolver       types.MediaTrackResolver
	OnTrackSubscribed   func(subTrack types.SubscribedTrack)
	OnTrackUnsubscribed func(subTrack types.SubscribedTrack)
	OnSubscriptionError func(trackID livekit.TrackID, fatal bool, err error)

	SubscriptionLimitVideo, SubscriptionLimitAudio int32

	SubscribePacer *SubscribePacer

	DataTrackResolver types.DataTrackResolver

	UseOneShotSignallingMode bool
}

// SubscriptionManager manages a participant's subscriptions
type SubscriptionManager struct {
	params              SubscriptionManagerParams
	lock                sync.RWMutex
	subscriptions       map[livekit.TrackID]*mediaTrackSubscription
	pendingUnsubscribes atomic.Int32

	subscribedVideoCount, subscribedAudioCount atomic.Int32

	subscribedTo         map[livekit.ParticipantID]map[livekit.TrackID]struct{}
	reconcileCh          chan livekit.TrackID
	reconcileDataTrackCh chan livekit.TrackID
	closeCh              chan struct{}
	doneCh               chan struct{}

	// set when a queued reconcile is dropped, the worker then reconciles everything
	reconcileOverflow          atomic.Bool
	reconcileDataTrackOverflow atomic.Bool

	onSubscribeStatusChanged func(publisherID livekit.ParticipantID, subscribed bool)

	dataTrackSubscriptions map[livekit.TrackID]*dataTrackSubscription
}

func NewSubscriptionManager(params SubscriptionManagerParams) *SubscriptionManager {
	m := &SubscriptionManager{
		params:                 params,
		subscriptions:          make(map[livekit.TrackID]*mediaTrackSubscription),
		subscribedTo:           make(map[livekit.ParticipantID]map[livekit.TrackID]struct{}),
		reconcileCh:            make(chan livekit.TrackID, 50),
		reconcileDataTrackCh:   make(chan livekit.TrackID, 5),
		closeCh:                make(chan struct{}),
		doneCh:                 make(chan struct{}),
		dataTrackSubscriptions: make(map[livekit.TrackID]*dataTrackSubscription),
	}

	go m.reconcileWorker()
	return m
}

func (m *SubscriptionManager) Close(isExpectedToResume bool) {
	m.lock.Lock()
	if m.isClosed() {
		m.lock.Unlock()
		return
	}
	close(m.closeCh)
	m.lock.Unlock()

	<-m.doneCh

	// Remove observer closures from track change/remove notifiers to allow
	// this participant and its transports to be garbage collected.
	m.lock.Lock()
	subs := maps.Clone(m.subscriptions)
	dataTrackSubs := maps.Clone(m.dataTrackSubscriptions)
	m.lock.Unlock()

	reason := m.params.Participant.CloseReason()
	cancelReason := reason.String()
	if reason == types.ParticipantCloseReasonNone {
		// closing only the subscriptions, the participant stays
		cancelReason = "SUBSCRIBER_CLOSED"
	}
	for _, sub := range subs {
		if sub.setDesired(false) {
			m.maybeRecordCancel(sub, cancelReason)
		}
		sub.setChangedNotifier(nil)
		sub.setRemovedNotifier(nil)
	}
	for _, dataTrackSub := range dataTrackSubs {
		dataTrackSub.setChangedNotifier(nil)
		dataTrackSub.setRemovedNotifier(nil)
	}

	subTracks := m.GetSubscribedTracks()
	downTracksToClose := make([]*sfu.DownTrack, 0, len(subTracks))
	for _, st := range subTracks {
		m.setDesired(st.ID(), false)
		dt := st.DownTrack()
		// nil check exists primarily for tests
		if dt != nil {
			downTracksToClose = append(downTracksToClose, st.DownTrack())
		}
	}

	if isExpectedToResume {
		for _, dt := range downTracksToClose {
			dt.CloseWithFlush(false, true)
		}
	} else {
		// flush blocks, so execute in parallel
		for _, dt := range downTracksToClose {
			go dt.CloseWithFlush(true, true)
		}
	}

	for trackID, sub := range dataTrackSubs {
		m.setDataTrackDesired(trackID, false)

		dataDownTrack := sub.getDataDownTrack()
		if dataDownTrack == nil {
			// already unsubscribed
			continue
		}

		dataTrack := dataDownTrack.PublishDataTrack()
		if dataTrack == nil {
			continue
		}

		dataTrack.RemoveSubscriber(sub.subscriberID)
	}
	m.notifyDataTrackSubscriberHandles()
}

func (m *SubscriptionManager) isClosed() bool {
	select {
	case <-m.closeCh:
		return true
	default:
		return false
	}
}

// Caller holds m.lock. Bound all retained media/data entries together, including
// settings received before subscribe. Track SIDs are server-generated short strings.
func (m *SubscriptionManager) canCreateSubscriptionLocked(trackID livekit.TrackID) bool {
	return !m.isClosed() && len(trackID) > 0 && len(trackID) <= limits.MaxIdentifierLength &&
		len(m.subscriptions)+len(m.dataTrackSubscriptions) < limits.MaxSubscriptionEntries
}

func (m *SubscriptionManager) SubscribeToTrack(trackID livekit.TrackID, isSync bool) {
	if m.isClosed() {
		return
	}

	if m.params.UseOneShotSignallingMode || isSync {
		m.subscribeSynchronous(trackID)
		return
	}

	// find or create and set desired under one lock, so that a concurrent subscribe,
	// settings update or cleanup cannot replace or remove the subscription in between
	m.lock.Lock()
	sub, ok := m.subscriptions[trackID]
	if !ok {
		if !m.canCreateSubscriptionLocked(trackID) {
			m.lock.Unlock()
			return
		}
		sLogger := m.params.Logger.WithValues(
			"trackID", trackID,
		)
		sub = newMediaTrackSubscription(m.params.Participant.ID(), trackID, sLogger)
		m.subscriptions[trackID] = sub
	}
	desireChanged := sub.setDesired(true)
	m.lock.Unlock()
	if desireChanged {
		sub.logger.Debugw("subscribing to track")
	}

	// always reconcile, since SubscribeToTrack could be called when the track is ready
	m.queueReconcile(trackID)
}

func (m *SubscriptionManager) UnsubscribeFromTrack(trackID livekit.TrackID) {
	if m.params.UseOneShotSignallingMode {
		m.unsubscribeSynchronous(trackID)
		return
	}

	sub, desireChanged := m.setDesired(trackID, false)
	if sub == nil || !desireChanged {
		return
	}

	m.maybeRecordCancel(sub, "UNSUBSCRIBED")

	sub.logger.Debugw("unsubscribing from track")
	m.queueReconcile(trackID)
}

func (m *SubscriptionManager) SubscribeToDataTrack(trackID livekit.TrackID) {
	if m.isClosed() {
		return
	}

	// same as SubscribeToTrack, find or create and set desired under one lock
	m.lock.Lock()
	sub, ok := m.dataTrackSubscriptions[trackID]
	if !ok {
		if !m.canCreateSubscriptionLocked(trackID) {
			m.lock.Unlock()
			return
		}
		sLogger := m.params.Logger.WithValues(
			"trackID", trackID,
		)
		sub = newDataTrackSubscription(m.params.Participant.ID(), trackID, sLogger)
		m.dataTrackSubscriptions[trackID] = sub
	}
	desireChanged := sub.setDesired(true)
	m.lock.Unlock()
	if desireChanged {
		sub.logger.Debugw("subscribing to data track")
	}

	m.queueReconcileDataTrack(trackID)
}

func (m *SubscriptionManager) UnsubscribeFromDataTrack(trackID livekit.TrackID) {
	sub, desireChanged := m.setDataTrackDesired(trackID, false)
	if sub == nil || !desireChanged {
		return
	}

	sub.logger.Debugw("unsubscribing from data track")
	m.queueReconcileDataTrack(trackID)
}

func (m *SubscriptionManager) ClearAllSubscriptions() {
	m.params.Logger.Debugw("clearing all subscriptions")

	if m.params.UseOneShotSignallingMode {
		for _, track := range m.GetSubscribedTracks() {
			m.unsubscribeSynchronous(track.ID())
		}

		// no synchronous data tracks
	}

	var cleared []*mediaTrackSubscription
	m.lock.RLock()
	for _, sub := range m.subscriptions {
		if sub.setDesired(false) {
			cleared = append(cleared, sub)
		}
	}

	for _, sub := range m.dataTrackSubscriptions {
		sub.setDesired(false)
	}
	m.lock.RUnlock()
	for _, sub := range cleared {
		m.maybeRecordCancel(sub, "SUBSCRIPTIONS_CLEARED")
	}

	m.ReconcileAll()
}

// FailTrackBind ends a subscription whose track cannot bind, the same way a bind error does
func (m *SubscriptionManager) FailTrackBind(trackID livekit.TrackID, err error) {
	m.lock.RLock()
	sub := m.subscriptions[trackID]
	m.lock.RUnlock()
	if sub != nil {
		m.handleBindFailure(sub, err)
	}
}

func (m *SubscriptionManager) recordSubscribeRequested(s *mediaTrackSubscription) {
	s.requestedAt.Store(s.subscribeAt.Load())
	s.numFailedTries.Store(0)
	s.lastError.Store(nil)
	s.numRequests.Inc()
	m.params.Participant.GetTelemetryListener().OnTrackSubscribeRequested(
		s.subscriberID,
		&livekit.TrackInfo{
			Sid: string(s.trackID),
		},
		s.isResubscribe(),
	)
	if !s.isDesired() {
		// unsubscribed just before the request was recorded, so that unsubscribe did not cancel it
		m.maybeRecordCancel(s, "UNSUBSCRIBED")
	}
}

// maybeRecordCancel ends an attempt that has no outcome yet, as nothing wants it any more.
// Synchronous subscribes record no request, so they have no cancel.
func (m *SubscriptionManager) maybeRecordCancel(s *mediaTrackSubscription, reason string) {
	if s.numRequests.Load() == 0 || s.outcomeRecorded.Swap(true) {
		return
	}
	s.restartOnSuccess.Store(true)
	prometheus.RecordTrackSubscribeCancels(1)

	canceled := telemetry.CanceledSubscribe{
		Track:         &livekit.TrackInfo{Sid: string(s.trackID)},
		Publisher:     s.getPublisherInfo(),
		Reason:        reason,
		StartedAt:     *s.requestedAt.Load(),
		EndedAt:       time.Now(),
		FailedTries:   int(s.numFailedTries.Load()),
		LastError:     s.lastError.Load(),
		IsResubscribe: s.isResubscribe(),
	}
	if kind, ok := s.getKind(); ok {
		canceled.Track.Type = kind
	}
	if subTrack := s.getSubscribedTrack(); subTrack != nil {
		canceled.WaitingForAnswer = true
		if mediaTrack := subTrack.MediaTrack(); mediaTrack != nil {
			canceled.Track = mediaTrack.ToProto()
		}
	}
	m.params.Participant.GetTelemetryListener().OnTrackSubscribeCanceled(s.subscriberID, canceled)
}

// maybeRestartAttempt starts a new attempt when the track is added although its attempt ended with
// a user error, or was canceled and then asked for again
func (m *SubscriptionManager) maybeRestartAttempt(s *mediaTrackSubscription) {
	// held to the end, so the caller that loses the race waits until the new attempt is set up
	s.attemptLock.Lock()
	defer s.attemptLock.Unlock()
	if s.isDesired() && s.restartOnSuccess.Swap(false) {
		s.outcomeRecorded.Store(false)
		s.restartAttemptTimers()
		m.recordSubscribeRequested(s)
	}
}

func (m *SubscriptionManager) handleBindFailure(sub *mediaTrackSubscription, err error) {
	sub.logger.Infow("failed to bind track", "err", err)
	sub.maybeRecordError(m.params.Participant.GetTelemetryListener(), err, true)
	m.UnsubscribeFromTrack(sub.trackID)
	m.params.OnSubscriptionError(sub.trackID, false, err)
}

func (m *SubscriptionManager) GetSubscribedTracks() []types.SubscribedTrack {
	m.lock.RLock()
	defer m.lock.RUnlock()

	tracks := make([]types.SubscribedTrack, 0, len(m.subscriptions))
	for _, t := range m.subscriptions {
		st := t.getSubscribedTrack()
		if st != nil {
			tracks = append(tracks, st)
		}
	}
	return tracks
}

func (m *SubscriptionManager) GetSubscribedDataTracks() []types.DataDownTrack {
	m.lock.RLock()
	defer m.lock.RUnlock()

	tracks := make([]types.DataDownTrack, 0, len(m.dataTrackSubscriptions))
	for _, s := range m.dataTrackSubscriptions {
		if dt := s.getDataDownTrack(); dt != nil {
			tracks = append(tracks, dt)
		}
	}
	return tracks
}

func (m *SubscriptionManager) IsTrackNameSubscribed(publisherIdentity livekit.ParticipantIdentity, trackName string) bool {
	m.lock.RLock()
	defer m.lock.RUnlock()

	for _, s := range m.subscriptions {
		st := s.getSubscribedTrack()
		if st != nil && st.PublisherIdentity() == publisherIdentity && st.MediaTrack() != nil && st.MediaTrack().Name() == trackName {
			return true
		}
	}
	return false
}

func (m *SubscriptionManager) HasSubscriptions() bool {
	m.lock.RLock()
	defer m.lock.RUnlock()
	for _, s := range m.subscriptions {
		if s.isDesired() {
			return true
		}
	}
	return false
}

func (m *SubscriptionManager) GetSubscribedParticipants() []livekit.ParticipantID {
	m.lock.RLock()
	defer m.lock.RUnlock()

	return slices.Collect(maps.Keys(m.subscribedTo))
}

func (m *SubscriptionManager) IsSubscribedTo(participantID livekit.ParticipantID) bool {
	m.lock.RLock()
	defer m.lock.RUnlock()

	_, ok := m.subscribedTo[participantID]
	return ok
}

func (m *SubscriptionManager) UpdateSubscribedTrackSettings(trackID livekit.TrackID, settings *livekit.UpdateTrackSettings) {
	m.lock.Lock()
	sub, ok := m.subscriptions[trackID]
	if !ok {
		if !m.canCreateSubscriptionLocked(trackID) {
			m.lock.Unlock()
			return
		}
		sLogger := m.params.Logger.WithValues(
			"trackID", trackID,
		)
		sub = newMediaTrackSubscription(m.params.Participant.ID(), trackID, sLogger)
		m.subscriptions[trackID] = sub
	}
	sub.keepForSubscribe()
	m.lock.Unlock()

	if settings != nil {
		// copy field by field, so the client's track list and unknown fields do not stay pinned;
		// a field added to UpdateTrackSettings or FECProtection must be added here
		var fec *livekit.FECProtection
		if settings.Fec != nil {
			fec = &livekit.FECProtection{Mode: settings.Fec.Mode, Level: settings.Fec.Level}
		}
		settings = &livekit.UpdateTrackSettings{
			Disabled: settings.Disabled,
			Quality:  settings.Quality,
			Width:    settings.Width,
			Height:   settings.Height,
			Fps:      settings.Fps,
			Priority: settings.Priority,
			Fec:      fec,
		}
	}
	sub.setSettings(settings)
}

func (m *SubscriptionManager) UpdateDataTrackSubscriptionOptions(trackID livekit.TrackID, subscriptionOptions *livekit.DataTrackSubscriptionOptions) {
	m.lock.Lock()
	sub, ok := m.dataTrackSubscriptions[trackID]
	if !ok {
		if !m.canCreateSubscriptionLocked(trackID) {
			m.lock.Unlock()
			return
		}
		sLogger := m.params.Logger.WithValues(
			"trackID", trackID,
		)
		sub = newDataTrackSubscription(m.params.Participant.ID(), trackID, sLogger)
		m.dataTrackSubscriptions[trackID] = sub
	}
	sub.keepForSubscribe()
	m.lock.Unlock()

	if subscriptionOptions != nil {
		if subscriptionOptions.TargetFps != nil {
			target := *subscriptionOptions.TargetFps
			subscriptionOptions = &livekit.DataTrackSubscriptionOptions{TargetFps: &target}
		} else {
			subscriptionOptions = &livekit.DataTrackSubscriptionOptions{}
		}
	}
	sub.setSubscriptionOptions(subscriptionOptions)
}

// OnSubscribeStatusChanged callback will be notified when a participant subscribes or unsubscribes to another participant
// it will only fire once per publisher. If current participant is subscribed to multiple tracks from another, this
// callback will only fire once.
func (m *SubscriptionManager) OnSubscribeStatusChanged(fn func(publisherID livekit.ParticipantID, subscribed bool)) {
	m.lock.Lock()
	m.onSubscribeStatusChanged = fn
	m.lock.Unlock()
}

func (m *SubscriptionManager) WaitUntilSubscribed(timeout time.Duration) error {
	expiresAt := time.Now().Add(timeout)
	for expiresAt.After(time.Now()) {
		allSubscribed := true
		m.lock.RLock()
		for _, sub := range m.subscriptions {
			if sub.needsSubscribe() {
				allSubscribed = false
				break
			}
		}
		if allSubscribed {
			for _, sub := range m.dataTrackSubscriptions {
				if sub.needsSubscribe() {
					allSubscribed = false
					break
				}
			}
		}
		m.lock.RUnlock()
		if allSubscribed {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	return context.DeadlineExceeded
}

func (m *SubscriptionManager) ReconcileAll() {
	m.queueReconcile(trackIDForReconcileSubscriptions)
	m.queueReconcileDataTrack(trackIDForReconcileSubscriptions)
}

func (m *SubscriptionManager) setDesired(trackID livekit.TrackID, desired bool) (*mediaTrackSubscription, bool) {
	m.lock.RLock()
	defer m.lock.RUnlock()

	sub, ok := m.subscriptions[trackID]
	if !ok {
		return nil, false
	}

	return sub, sub.setDesired(desired)
}

func (m *SubscriptionManager) setDataTrackDesired(trackID livekit.TrackID, desired bool) (*dataTrackSubscription, bool) {
	m.lock.RLock()
	defer m.lock.RUnlock()

	sub, ok := m.dataTrackSubscriptions[trackID]
	if !ok {
		return nil, false
	}

	return sub, sub.setDesired(desired)
}

func (m *SubscriptionManager) canReconcile() bool {
	p := m.params.Participant
	if m.isClosed() || p.IsClosed() || p.IsDisconnected() {
		return false
	}
	return true
}

func (m *SubscriptionManager) reconcileSubscriptions() {
	var needsToReconcile []*mediaTrackSubscription
	m.lock.RLock()
	for _, sub := range m.subscriptions {
		if sub.needsSubscribe() || sub.needsUnsubscribe() || sub.needsBind() || sub.needsCleanup() {
			needsToReconcile = append(needsToReconcile, sub)
		}
	}
	m.lock.RUnlock()

	for _, s := range needsToReconcile {
		m.reconcileSubscription(s)
	}
}

func (m *SubscriptionManager) reconcileSubscription(s *mediaTrackSubscription) {
	if !m.canReconcile() {
		return
	}
	if s.needsSubscribe() {
		if m.pendingUnsubscribes.Load() != 0 && s.durationSinceStart() < maxUnsubscribeWait {
			// enqueue this in a bit, after pending unsubscribes are complete
			go func() {
				time.Sleep(time.Duration(sfu.RTPBlankFramesCloseSeconds * float32(time.Second)))
				m.queueReconcile(s.trackID)
			}()
			return
		}

		numAttempts := s.getNumAttempts()
		if numAttempts == 0 {
			ended := s.outcomeRecorded.Swap(false)
			if ended {
				// a new attempt after an earlier one ended, time it from now
				s.restartAttemptTimers()
			}
			s.restartOnSuccess.Store(false)
			// a track that closed before it was bound continues its attempt, which has its request already
			if ended || s.numRequests.Load() == 0 {
				m.recordSubscribeRequested(s)
			}
		}
		if err := m.subscribe(s); err != nil {
			s.recordAttempt(false)
			s.numFailedTries.Inc()
			s.lastError.Store(err)

			switch err {
			case ErrNoTrackPermission, ErrNoSubscribePermission, ErrNoReceiver, ErrNotOpen, ErrSubscriptionLimitExceeded:
				// these are errors that are outside of our control, so we'll keep trying
				// - ErrNoTrackPermission: publisher did not grant subscriber permission, may change any moment
				// - ErrNoSubscribePermission: participant was not granted canSubscribe, may change any moment
				// - ErrNoReceiver: Track is in the process of closing (another local track published to the same instance)
				// - ErrNotOpen: Track is closing or already closed
				// - ErrSubscriptionLimitExceeded: the participant have reached the limit of subscriptions, wait for the other subscription to be unsubscribed
				// We'll still log an event to reflect this in telemetry since it's been too long
				if s.durationSinceStart() > subscriptionTimeout {
					s.maybeRecordError(m.params.Participant.GetTelemetryListener(), err, true)
				}
			case ErrTrackNotFound:
				// source track was never published or closed
				// if after timeout we'd unsubscribe from it.
				// this is the *only* case we'd change desired state
				if s.durationSinceStart() > notFoundTimeout {
					s.maybeRecordError(m.params.Participant.GetTelemetryListener(), err, true)
					s.logger.Infow("unsubscribing from track after notFoundTimeout", "error", err)
					s.setDesired(false)
					m.queueReconcile(s.trackID)
					m.params.OnSubscriptionError(s.trackID, false, err)
				}
			default:
				// all other errors
				if s.durationSinceStart() > subscriptionTimeout {
					s.logger.Warnw(
						"failed to subscribe, triggering error handler", err,
						"attempt", s.getNumAttempts(),
					)
					s.maybeRecordError(m.params.Participant.GetTelemetryListener(), err, false)
					m.params.OnSubscriptionError(s.trackID, true, err)
				} else {
					s.logger.Debugw(
						"failed to subscribe, retrying",
						"error", err,
						"attempt", s.getNumAttempts(),
					)
				}
			}
		} else {
			m.maybeRestartAttempt(s)
			s.recordAttempt(true)
		}

		return
	}

	if s.needsUnsubscribe() {
		if err := m.unsubscribe(s); err != nil {
			s.logger.Warnw("failed to unsubscribe", err)
		}
		// do not remove subscription from map. Wait for subscribed track to close
		// and the callback (handleSubscribedTrackClose) to set the subscribedTrack to nil
		// and the clean up path to handle removing subscription from the subscription map.
		// It is possible that the track is re-published before subscribed track is closed.
		// That could create a new subscription and a duplicate entry in SDP.
		// Waiting for subscribed track close would ensure that the track is removed from
		// the peer connection before re-published track is re-subscribed and added back to the SDP.
		return
	}

	if s.needsBind() {
		m.maybeRestartAttempt(s)
		// check bound status, notify error callback if it's not bound
		// if a publisher leaves or closes the source track, SubscribedTrack will be closed as well and it will go
		// back to needsSubscribe state
		if activeAt := m.params.Participant.ActiveAt(); !activeAt.IsZero() {
			wait := min(time.Since(activeAt), s.durationSinceStart())
			if wait > subscriptionTimeout {
				s.logger.Warnw("track not bound after timeout", nil)
				s.maybeRecordError(m.params.Participant.GetTelemetryListener(), ErrTrackNotBound, false)
				m.params.OnSubscriptionError(s.trackID, true, ErrTrackNotBound)
			}
		}
	}

	m.lock.Lock()
	if m.subscriptions[s.trackID] == s && s.cleanup(func() bool { return s.subscribedTrack != nil }) {
		s.logger.Debugw("cleanup removing subscription")
		delete(m.subscriptions, s.trackID)
	}
	m.lock.Unlock()
}

func (m *SubscriptionManager) reconcileDataTrackSubscriptions() {
	var needsToReconcile []*dataTrackSubscription
	m.lock.RLock()
	for _, sub := range m.dataTrackSubscriptions {
		if sub.needsSubscribe() || sub.needsUnsubscribe() || sub.needsCleanup() {
			needsToReconcile = append(needsToReconcile, sub)
		}
	}
	m.lock.RUnlock()

	for _, s := range needsToReconcile {
		m.reconcileDataTrackSubscription(s)
	}
}

func (m *SubscriptionManager) reconcileDataTrackSubscription(s *dataTrackSubscription) {
	if !m.canReconcile() {
		return
	}
	if s.needsSubscribe() {
		if err := m.subscribeDataTrack(s); err != nil {
			s.recordAttempt(false)

			switch err {
			case ErrNoTrackPermission, ErrNoSubscribePermission:
				// these are errors that are outside of our control, so we'll keep trying
				// - ErrNoTrackPermission: publisher did not grant subscriber permission, may change any moment
				// - ErrNoSubscribePermission: participant was not granted canSubscribe, may change any moment
			case ErrTrackNotFound:
				// source track was never published or closed
				// if after timeout we'd unsubscribe from it.
				// this is the *only* case we'd change desired state
				if s.durationSinceStart() > notFoundTimeout {
					s.logger.Infow("unsubscribing from data track after notFoundTimeout", "error", err)
					s.setDesired(false)
					m.queueReconcileDataTrack(s.trackID)
				}
			default:
				// all other errors
				if s.durationSinceStart() > subscriptionTimeout {
					s.logger.Warnw(
						"failed to subscribe, triggering error handler", err,
						"attempt", s.getNumAttempts(),
					)
				} else {
					s.logger.Debugw(
						"failed to subscribe, retrying",
						"error", err,
						"attempt", s.getNumAttempts(),
					)
				}
			}
		} else {
			s.recordAttempt(true)
			m.notifyDataTrackSubscriberHandles()
		}

		return
	}

	if s.needsUnsubscribe() {
		if err := m.unsubscribeDataTrack(s); err != nil {
			s.logger.Warnw("failed to unsubscribe", err)
		}
	}

	m.lock.Lock()
	cleanedUp := m.dataTrackSubscriptions[s.trackID] == s && s.cleanup(func() bool { return s.dataDownTrack != nil })
	if cleanedUp {
		s.logger.Debugw("cleanup removing data track subscription")
		delete(m.dataTrackSubscriptions, s.trackID)
	}
	m.lock.Unlock()

	if cleanedUp {
		m.notifyDataTrackSubscriberHandles()
	}
}

// trigger an immediate reconciliation, when trackID is empty, will reconcile all subscriptions
func (m *SubscriptionManager) queueReconcile(trackID livekit.TrackID) {
	select {
	case m.reconcileCh <- trackID:
	default:
		// queue is full, the worker reconciles everything after its next queued item
		m.reconcileOverflow.Store(true)
	}
}

func (m *SubscriptionManager) queueReconcileDataTrack(trackID livekit.TrackID) {
	select {
	case m.reconcileDataTrackCh <- trackID:
	default:
		m.reconcileDataTrackOverflow.Store(true)
	}
}

func (m *SubscriptionManager) reconcileWorker() {
	defer close(m.doneCh)

	reconcileTicker := time.NewTicker(reconcileInterval)
	defer reconcileTicker.Stop()

	for {
		select {
		case <-m.closeCh:
			return

		case <-reconcileTicker.C:
			m.reconcileSubscriptions()
			m.reconcileDataTrackSubscriptions()

		case trackID := <-m.reconcileCh:
			m.lock.Lock()
			s := m.subscriptions[trackID]
			m.lock.Unlock()
			if s != nil {
				m.reconcileSubscription(s)
			} else {
				m.reconcileSubscriptions()
			}
			if m.reconcileOverflow.Swap(false) {
				m.reconcileSubscriptions()
			}

		case trackID := <-m.reconcileDataTrackCh:
			m.lock.Lock()
			s := m.dataTrackSubscriptions[trackID]
			m.lock.Unlock()
			if s != nil {
				m.reconcileDataTrackSubscription(s)
			} else {
				m.reconcileDataTrackSubscriptions()
			}
			if m.reconcileDataTrackOverflow.Swap(false) {
				m.reconcileDataTrackSubscriptions()
			}
		}
	}
}

func (m *SubscriptionManager) hasCapacityForSubscription(kind livekit.TrackType) bool {
	switch kind {
	case livekit.TrackType_VIDEO:
		if m.params.SubscriptionLimitVideo > 0 && m.subscribedVideoCount.Load() >= m.params.SubscriptionLimitVideo {
			m.params.Logger.Debugw("subscription limit exceeded for video", "limit", m.params.SubscriptionLimitVideo, "subscriptions", m.subscribedVideoCount.Load())
			return false
		}

	case livekit.TrackType_AUDIO:
		if m.params.SubscriptionLimitAudio > 0 && m.subscribedAudioCount.Load() >= m.params.SubscriptionLimitAudio {
			m.params.Logger.Debugw("subscription limit exceeded for audio", "limit", m.params.SubscriptionLimitAudio, "subscriptions", m.subscribedAudioCount.Load())
			return false
		}
	}
	return true
}

func (m *SubscriptionManager) subscribe(sub *mediaTrackSubscription) error {
	sub.logger.Debugw("executing subscribe")

	if !m.params.Participant.CanSubscribe() {
		return ErrNoSubscribePermission
	}

	if kind, ok := sub.getKind(); ok && !m.hasCapacityForSubscription(kind) {
		return ErrSubscriptionLimitExceeded
	}

	trackID := sub.trackID
	res := m.params.TrackResolver(m.params.Participant, trackID)
	sub.logger.Debugw("resolved track", "result", res)

	if res.TrackChangedNotifier != nil && sub.setChangedNotifier(res.TrackChangedNotifier) {
		// set callback only when we haven't done it before
		// we set the observer before checking for existence of track, so that we may get notified
		// when the track becomes available
		res.TrackChangedNotifier.AddObserver(string(sub.subscriberID), func() {
			m.queueReconcile(trackID)
		})
	}
	if res.TrackRemovedNotifier != nil && sub.setRemovedNotifier(res.TrackRemovedNotifier) {
		res.TrackRemovedNotifier.AddObserver(string(sub.subscriberID), func() {
			// re-resolve the track in case the same track had been re-published
			res := m.params.TrackResolver(m.params.Participant, trackID)
			if res.Track != nil {
				// do not unsubscribe, track is still available
				return
			}
			m.handleSourceTrackRemoved(trackID)
		})
	}

	track := res.Track
	if track == nil {
		return ErrTrackNotFound
	}
	sub.trySetKind(track.Kind())
	sub.setPublisher(res.PublisherIdentity, res.PublisherID)
	if !m.hasCapacityForSubscription(track.Kind()) {
		return ErrSubscriptionLimitExceeded
	}

	permChanged := sub.setHasPermission(res.HasPermission)
	if permChanged {
		m.params.Participant.SendSubscriptionPermissionUpdate(sub.getPublisherID(), trackID, res.HasPermission)
	}
	if !res.HasPermission {
		return ErrNoTrackPermission
	}

	return m.addSubscriber(sub, track, false)
}

func (m *SubscriptionManager) subscribeSynchronous(trackID livekit.TrackID) error {
	if m.isClosed() || len(trackID) == 0 || len(trackID) > limits.MaxIdentifierLength {
		return ErrTrackNotFound
	}
	m.params.Logger.Debugw("executing subscribe synchronous", "trackID", trackID)

	if !m.params.Participant.CanSubscribe() {
		return ErrNoSubscribePermission
	}

	res := m.params.TrackResolver(m.params.Participant, trackID)
	m.params.Logger.Debugw("resolved track", "trackID", trackID, " result", res)

	track := res.Track
	if track == nil {
		return ErrTrackNotFound
	}
	if !res.HasPermission {
		return ErrNoTrackPermission
	}
	if !m.hasCapacityForSubscription(track.Kind()) {
		return ErrSubscriptionLimitExceeded
	}

	m.lock.Lock()
	sub, ok := m.subscriptions[trackID]
	if !ok {
		if !m.canCreateSubscriptionLocked(trackID) {
			m.lock.Unlock()
			return ErrSubscriptionLimitExceeded
		}
		sLogger := m.params.Logger.WithValues(
			"trackID", trackID,
		)
		sub = newMediaTrackSubscription(m.params.Participant.ID(), trackID, sLogger)
		m.subscriptions[trackID] = sub
	}
	m.lock.Unlock()
	sub.setPublisher(res.PublisherIdentity, res.PublisherID)
	sub.setHasPermission(true)
	sub.trySetKind(track.Kind())
	sub.setDesired(true)

	return m.addSubscriber(sub, track, true)
}

func (m *SubscriptionManager) addSubscriber(sub *mediaTrackSubscription, track types.MediaTrack, isSync bool) error {
	trackID := track.ID()
	// take the shadow token before setup, so tokens go out in arrival order
	var paceShadowDelays map[string]time.Duration
	if track.Kind() == livekit.TrackType_VIDEO && !isSync {
		paceShadowDelays = m.params.SubscribePacer.Delays(time.Now())
	}
	subTrack, err := track.AddSubscriber(m.params.Participant)
	if err != nil && !errors.Is(err, errAlreadySubscribed) {
		// ignore error(s): already subscribed
		if !utils.ErrorIsOneOf(err, ErrNoReceiver) {
			// as track resolution could take some time, not logging errors due to waiting for track resolution
			m.params.Logger.Warnw("add subscriber failed", err, "trackID", trackID)
		}
		return err
	}
	if err == errAlreadySubscribed {
		sub.logger.Debugw(
			"already subscribed to track",
			"subscribedAudioCount", m.subscribedAudioCount.Load(),
			"subscribedVideoCount", m.subscribedVideoCount.Load(),
		)
	}
	if err == nil && subTrack != nil { // subTrack could be nil if already subscribed
		if paceShadowDelays != nil {
			prometheus.RecordSubscribePaceShadow(paceShadowDelays)
		}
		subTrack.OnSubscribeStreamStarted(sub.recordStreamStartLatency)
		// Install the close callback after both the subscribed track and publisher mark.
		// OnClose also delivers an earlier close synchronously, so it must run
		// after installation even when a permission recheck returns an error.
		defer subTrack.OnClose(func(isExpectedToResume bool) {
			m.handleSubscribedTrackClose(sub, isExpectedToResume)

			if isSync {
				m.lock.Lock()
				delete(m.subscriptions, trackID)
				m.lock.Unlock()
			}
		})
		// install the track first: an already bound track runs the bind callback at once,
		// and installing after it would clear the bound state and lose the success
		sub.setSubscribedTrack(subTrack)
		subTrack.AddOnBind(func(err error) {
			if err != nil {
				m.handleBindFailure(sub, err)
				return
			}
			// a bind can land before subscribe returns, so it can be the first to see the new attempt
			m.maybeRestartAttempt(sub)
			sub.setBound()
			sub.maybeRecordSuccess(m.params.Participant.GetTelemetryListener())
		})

		switch track.Kind() {
		case livekit.TrackType_VIDEO:
			m.subscribedVideoCount.Inc()
		case livekit.TrackType_AUDIO:
			m.subscribedAudioCount.Inc()
		}

		// a canSubscribe revoke only removes recorded subscriptions, so one that landed while
		// this subscribe was in flight missed it; now that it is recorded, check again
		if m.isClosed() || !m.params.Participant.CanSubscribe() {
			track.RemoveSubscriber(m.params.Participant.ID(), false)
			return ErrNoSubscribePermission
		}

		// same for the publisher revoking this track's permission, which only removes
		// subscribers already recorded on the track
		if resolved := m.params.TrackResolver(m.params.Participant, trackID); !resolved.HasPermission || resolved.Track == nil {
			track.RemoveSubscriber(m.params.Participant.ID(), false)
			return ErrNoTrackPermission
		}

		if !isSync && subTrack.NeedsNegotiation() {
			m.params.Participant.Negotiate(false)
		}

		go m.params.OnTrackSubscribed(subTrack)

		sub.logger.Debugw(
			"subscribed to track",
			"subscribedAudioCount", m.subscribedAudioCount.Load(),
			"subscribedVideoCount", m.subscribedVideoCount.Load(),
		)
	}

	if !isSync {
		m.markSubscribedTo(sub.getPublisherID(), sub.trackID)
	}
	return nil
}

func (m *SubscriptionManager) unsubscribe(s *mediaTrackSubscription) error {
	s.logger.Debugw("executing unsubscribe")

	subTrack := s.getSubscribedTrack()
	if subTrack == nil {
		// already unsubscribed
		return nil
	}

	track := subTrack.MediaTrack()
	pID := s.subscriberID
	m.pendingUnsubscribes.Inc()
	go func() {
		defer m.pendingUnsubscribes.Dec()
		track.RemoveSubscriber(pID, false)
	}()

	return nil
}

func (m *SubscriptionManager) unsubscribeSynchronous(trackID livekit.TrackID) error {
	m.lock.Lock()
	sub := m.subscriptions[trackID]
	delete(m.subscriptions, trackID)
	m.lock.Unlock()
	if sub == nil {
		// already unsubscribed or not subscribed
		return nil
	}

	sub.logger.Debugw("executing unsubscribe synchronous")

	if sub.isDesired() {
		m.maybeRecordCancel(sub, "UNSUBSCRIBED")
	}

	subTrack := sub.getSubscribedTrack()
	if subTrack == nil {
		// already unsubscribed
		return nil
	}

	track := subTrack.MediaTrack()
	track.RemoveSubscriber(sub.subscriberID, false)
	return nil
}

func (m *SubscriptionManager) handleSourceTrackRemoved(trackID livekit.TrackID) {
	m.lock.Lock()
	sub := m.subscriptions[trackID]
	m.lock.Unlock()

	if sub != nil {
		if sub.setDesired(false) {
			m.maybeRecordCancel(sub, "TRACK_REMOVED")
		}
		sub.handleSourceTrackRemoved()
	}
}

// DownTrack closing is how the publisher signifies that the subscription is no longer fulfilled
// this could be due to a few reasons:
// - subscriber-initiated unsubscribe
// - UpTrack was closed
// - publisher revoked permissions for the participant
func (m *SubscriptionManager) handleSubscribedTrackClose(s *mediaTrackSubscription, isExpectedToResume bool) {
	s.logger.Debugw(
		"subscribed track closed",
		"isExpectedToResume", isExpectedToResume,
	)
	wasBound := s.isBound()
	subTrack := s.getSubscribedTrack()
	if subTrack == nil {
		return
	}
	s.setChangedNotifier(nil)
	s.setRemovedNotifier(nil)
	s.setSubscribedTrack(nil)

	var relieveFromLimits bool
	switch subTrack.MediaTrack().Kind() {
	case livekit.TrackType_VIDEO:
		videoCount := m.subscribedVideoCount.Dec()
		relieveFromLimits = m.params.SubscriptionLimitVideo > 0 && videoCount == m.params.SubscriptionLimitVideo-1
	case livekit.TrackType_AUDIO:
		audioCount := m.subscribedAudioCount.Dec()
		relieveFromLimits = m.params.SubscriptionLimitAudio > 0 && audioCount == m.params.SubscriptionLimitAudio-1
	}

	m.unmarkSubscribedTo(s.getPublisherID(), s.trackID)

	go m.params.OnTrackUnsubscribed(subTrack)

	// trigger to decrement unsubscribed counter as long as track has been bound
	// Only log an analytics event when
	// * the participant isn't closing
	// * it's not a migration
	if wasBound {
		m.params.Participant.GetTelemetryListener().OnTrackUnsubscribed(
			s.subscriberID,
			&livekit.TrackInfo{Sid: string(s.trackID), Type: subTrack.MediaTrack().Kind()},
			!isExpectedToResume,
		)

		dt := subTrack.DownTrack()
		if dt != nil {
			stats := dt.GetTrackStats()
			if stats != nil {
				m.params.Participant.GetTelemetryListener().OnTrackSubscribeRTPStats(
					s.subscriberID,
					s.trackID,
					dt.Mime(),
					stats,
				)
			}
		}
	}

	if !isExpectedToResume {
		sender := subTrack.RTPSender()
		if sender != nil {
			s.logger.Debugw("removing PeerConnection track",
				"kind", subTrack.MediaTrack().Kind(),
			)

			if err := m.params.Participant.RemoveTrackLocal(sender); err != nil {
				if _, ok := err.(*rtcerr.InvalidStateError); !ok {
					// most of these are safe to ignore, since the track state might have already
					// been set to Inactive
					m.params.Logger.Debugw("could not remove remoteTrack from forwarder",
						"error", err,
						"publisher", subTrack.PublisherIdentity(),
						"publisherID", subTrack.PublisherID(),
					)
				}
			}
		}

		m.params.Participant.Negotiate(false)
	} else {
		t := time.Now()
		s.subscribeAt.Store(&t)
	}
	if !m.params.UseOneShotSignallingMode {
		if relieveFromLimits {
			m.queueReconcile(trackIDForReconcileSubscriptions)
		} else {
			m.queueReconcile(s.trackID)
		}
	}
}

func (m *SubscriptionManager) subscribeDataTrack(sub *dataTrackSubscription) error {
	sub.logger.Debugw("executing subscribe")

	if !m.params.Participant.CanSubscribe() {
		return ErrNoSubscribePermission
	}

	trackID := sub.trackID
	res := m.params.DataTrackResolver(m.params.Participant, trackID)
	sub.logger.Debugw("resolved data track", "result", res)

	if res.TrackChangedNotifier != nil && sub.setChangedNotifier(res.TrackChangedNotifier) {
		// set callback only when we haven't done it before
		// we set the observer before checking for existence of track, so that we may get notified
		// when the track becomes available
		res.TrackChangedNotifier.AddObserver(string(sub.subscriberID), func() {
			m.queueReconcileDataTrack(trackID)
		})
	}
	if res.TrackRemovedNotifier != nil && sub.setRemovedNotifier(res.TrackRemovedNotifier) {
		res.TrackRemovedNotifier.AddObserver(string(sub.subscriberID), func() {
			// re-resolve the track in case the same track had been re-published
			res := m.params.DataTrackResolver(m.params.Participant, trackID)
			if res.DataTrack != nil {
				// do not unsubscribe, track is still available
				return
			}
			m.handleSourceDataTrackRemoved(trackID)
		})
	}

	dataTrack := res.DataTrack
	if dataTrack == nil {
		return ErrTrackNotFound
	}

	sub.setPublisher(res.PublisherIdentity, res.PublisherID)

	permChanged := sub.setHasPermission(res.HasPermission)
	if permChanged {
		m.params.Participant.SendSubscriptionPermissionUpdate(sub.getPublisherID(), trackID, res.HasPermission)
	}
	if !res.HasPermission {
		return ErrNoTrackPermission
	}

	dataDownTrack, err := dataTrack.AddSubscriber(m.params.Participant)
	if err != nil && !errors.Is(err, errAlreadySubscribed) {
		return err
	}
	if err == errAlreadySubscribed {
		sub.logger.Debugw("already subscribed to data track")
	}
	if err == nil && dataDownTrack != nil { // subTrack could be nil if already subscribed
		// Install the close callback after both the downtrack and publisher mark.
		// OnClose also delivers an earlier close synchronously, so it must run
		// after installation even when a permission recheck returns an error.
		defer dataDownTrack.OnClose(func() {
			m.handleDataDownTrackClose(sub)
		})
		sub.setDataDownTrack(dataDownTrack)

		// a canSubscribe revoke only removes recorded subscriptions, so one that landed while
		// this subscribe was in flight missed it; now that it is recorded, check again
		if m.isClosed() || !m.params.Participant.CanSubscribe() {
			dataTrack.RemoveSubscriber(m.params.Participant.ID())
			return ErrNoSubscribePermission
		}
		// same for the publisher revoking this track's permission, which only removes
		// subscribers already recorded on the track
		if resolved := m.params.DataTrackResolver(m.params.Participant, trackID); !resolved.HasPermission || resolved.DataTrack == nil {
			dataTrack.RemoveSubscriber(m.params.Participant.ID())
			return ErrNoTrackPermission
		}
		sub.logger.Debugw("subscribed to data track")
	}

	m.markSubscribedTo(sub.getPublisherID(), trackID)
	return nil
}

func (m *SubscriptionManager) unsubscribeDataTrack(s *dataTrackSubscription) error {
	s.logger.Debugw("executing unsubscribe")

	dataDownTrack := s.getDataDownTrack()
	if dataDownTrack == nil {
		// already unsubscribed
		return nil
	}

	dataTrack := dataDownTrack.PublishDataTrack()
	dataTrack.RemoveSubscriber(s.subscriberID)

	return nil
}

// DataDownTrack closing is how the publisher signifies that the subscription is no longer fulfilled
// this could be due to a few reasons:
// - subscriber-initiated unsubscribe
// - data track was unpublished
// - publisher revoked permissions for the participant
func (m *SubscriptionManager) handleDataDownTrackClose(s *dataTrackSubscription) {
	s.logger.Debugw("data down track closed")

	if s.getDataDownTrack() == nil {
		return
	}
	s.setChangedNotifier(nil)
	s.setRemovedNotifier(nil)
	s.setDataDownTrack(nil)

	m.unmarkSubscribedTo(s.getPublisherID(), s.trackID)
	m.notifyDataTrackSubscriberHandles()
	m.queueReconcileDataTrack(s.trackID)
}

func (m *SubscriptionManager) notifyDataTrackSubscriberHandles() {
	m.lock.Lock()
	handles := make(map[uint32]*livekit.DataTrackSubscriberHandles_PublishedDataTrack, len(m.dataTrackSubscriptions))
	for _, sub := range m.dataTrackSubscriptions {
		if !sub.isDesired() {
			continue
		}
		dataDownTrack := sub.getDataDownTrack()
		if dataDownTrack == nil {
			continue
		}
		handles[uint32(dataDownTrack.Handle())] = &livekit.DataTrackSubscriberHandles_PublishedDataTrack{
			PublisherIdentity: string(sub.publisherIdentity),
			PublisherSid:      string(sub.publisherID),
			TrackSid:          string(sub.trackID),
		}
	}
	m.lock.Unlock()

	m.params.Participant.SendDataTrackSubscriberHandles(handles)
}

func (m *SubscriptionManager) handleSourceDataTrackRemoved(trackID livekit.TrackID) {
	m.lock.Lock()
	sub := m.dataTrackSubscriptions[trackID]
	m.lock.Unlock()

	if sub != nil {
		sub.handleSourceTrackRemoved()
	}
}

func (m *SubscriptionManager) markSubscribedTo(publisherID livekit.ParticipantID, trackID livekit.TrackID) {
	// add mark the participant as someone we've subscribed to
	firstSubscribe := false
	m.lock.Lock()
	pTracks := m.subscribedTo[publisherID]
	changedCB := m.onSubscribeStatusChanged
	if pTracks == nil {
		pTracks = make(map[livekit.TrackID]struct{})
		m.subscribedTo[publisherID] = pTracks
		firstSubscribe = true
	}
	pTracks[trackID] = struct{}{}
	m.lock.Unlock()

	if changedCB != nil && firstSubscribe {
		changedCB(publisherID, true)
	}
}

func (m *SubscriptionManager) unmarkSubscribedTo(publisherID livekit.ParticipantID, trackID livekit.TrackID) {
	// remove from subscribedTo
	lastSubscription := false
	m.lock.Lock()
	changedCB := m.onSubscribeStatusChanged
	pTracks := m.subscribedTo[publisherID]
	if pTracks != nil {
		delete(pTracks, trackID)
		if len(pTracks) == 0 {
			delete(m.subscribedTo, publisherID)
			lastSubscription = true
		}
	}
	m.lock.Unlock()
	if changedCB != nil && lastSubscription {
		changedCB(publisherID, false)
	}
}

// --------------------------------------------------------------------------------------

type trackSubscription struct {
	subscriberID livekit.ParticipantID
	trackID      livekit.TrackID
	logger       logger.Logger

	lock                     sync.RWMutex
	desired                  bool
	publisherID              livekit.ParticipantID
	publisherIdentity        livekit.ParticipantIdentity
	changedNotifier          types.ChangeNotifier
	removedNotifier          types.ChangeNotifier
	hasPermissionInitialized bool
	hasPermission            bool

	numAttempts atomic.Int32
	// number of subscribe requests recorded since the client asked for the track
	numRequests atomic.Int32
	// start of the current request, subscribeAt moves when permission is granted
	requestedAt atomic.Pointer[time.Time]
	// failed tries of the current request and the last error, numAttempts restarts when a try works
	numFailedTries atomic.Int32
	lastError      atomic.Error

	// the later of when subscription was requested OR when the first failure was encountered OR when permission is granted
	// this timestamp determines when failures are reported
	subStartedAt atomic.Pointer[time.Time]

	// the timestamp when the subscription was started, will be reset when downtrack is closed with expected resume
	subscribeAt atomic.Pointer[time.Time]

	// an entry that is not desired is not cleaned up before this time,
	// so that settings sent before a subscribe are there when the subscribe comes
	keepUntil time.Time
}

// set permission and return true if it has changed
func (s *trackSubscription) setHasPermission(perm bool) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.hasPermissionInitialized && s.hasPermission == perm {
		return false
	}

	s.hasPermissionInitialized = true
	s.hasPermission = perm
	if s.hasPermission {
		// when permission is granted, reset the timer so it has sufficient time to reconcile
		t := time.Now()
		s.subStartedAt.Store(&t)
		s.subscribeAt.Store(&t)
	}
	return true
}

func (s *trackSubscription) getHasPermission() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.hasPermission
}

func (s *trackSubscription) setPublisher(publisherIdentity livekit.ParticipantIdentity, publisherID livekit.ParticipantID) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.publisherID = publisherID
	s.publisherIdentity = publisherIdentity
}

func (s *trackSubscription) getPublisherID() livekit.ParticipantID {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.publisherID
}

// getPublisherInfo returns nil when the track was not found yet
func (s *trackSubscription) getPublisherInfo() *livekit.ParticipantInfo {
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.publisherID == "" {
		return nil
	}
	return &livekit.ParticipantInfo{
		Sid:      string(s.publisherID),
		Identity: string(s.publisherIdentity),
	}
}

func (s *trackSubscription) setDesired(desired bool) bool {
	s.lock.Lock()
	defer s.lock.Unlock()

	if desired {
		// as long as user explicitly set it to desired
		// we'll reset the timer so it has sufficient time to reconcile
		t := time.Now()
		s.subStartedAt.Store(&t)
		s.subscribeAt.Store(&t)
		s.keepUntil = time.Time{}
	}

	if s.desired == desired {
		return false
	}
	s.desired = desired

	// Keep observers until teardown: an unsubscribe may be canceled before reconciliation.
	if desired {
		// reset attempts
		s.numAttempts.Store(0)
		s.numRequests.Store(0)
	}
	return true
}

func (s *trackSubscription) isDesired() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.desired
}

func (s *trackSubscription) recordAttempt(success bool) {
	if !success {
		if s.numAttempts.Load() == 0 {
			// on first failure, we'd want to start the timer
			t := time.Now()
			s.subStartedAt.Store(&t)
		}
		s.numAttempts.Add(1)
	} else {
		s.numAttempts.Store(0)
	}
}

func (s *trackSubscription) restartAttemptTimers() {
	t := time.Now()
	s.subStartedAt.Store(&t)
	s.subscribeAt.Store(&t)
}

func (s *trackSubscription) getNumAttempts() int32 {
	return s.numAttempts.Load()
}

// isResubscribe reports if the server started the current attempt after an earlier one ended
func (s *trackSubscription) isResubscribe() bool {
	return s.numRequests.Load() > 1
}

func (s *trackSubscription) keepForSubscribe() {
	s.lock.Lock()
	defer s.lock.Unlock()
	if !s.desired {
		s.keepUntil = time.Now().Add(notFoundTimeout)
	}
}

func (s *trackSubscription) isKeptLocked() bool {
	return time.Now().Before(s.keepUntil)
}

func (s *trackSubscription) durationSinceStart() time.Duration {
	t := s.subStartedAt.Load()
	if t == nil {
		return 0
	}
	return time.Since(*t)
}

func (s *trackSubscription) setChangedNotifier(notifier types.ChangeNotifier) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.setChangedNotifierLocked(notifier)
}

func (s *trackSubscription) setChangedNotifierLocked(notifier types.ChangeNotifier) bool {
	if s.changedNotifier == notifier {
		return false
	}

	existing := s.changedNotifier
	s.changedNotifier = notifier

	if existing != nil {
		existing.RemoveObserver(string(s.subscriberID))
	}
	return true
}

func (s *trackSubscription) setRemovedNotifier(notifier types.ChangeNotifier) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.setRemovedNotifierLocked(notifier)
}

func (s *trackSubscription) setRemovedNotifierLocked(notifier types.ChangeNotifier) bool {
	if s.removedNotifier == notifier {
		return false
	}

	existing := s.removedNotifier
	s.removedNotifier = notifier

	if existing != nil {
		existing.RemoveObserver(string(s.subscriberID))
	}
	return true
}

// The full scan also selects attached, undesired tracks for unsubscribe.
// Among trackless entries, skip a settings hold only if it has no observers.
func (s *trackSubscription) needsCleanup() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return !s.desired && (s.changedNotifier != nil || s.removedNotifier != nil || !s.isKeptLocked())
}

// Called with the manager lock held. A settings hold keeps the entry, not its observers.
func (s *trackSubscription) cleanup(hasTrackLocked func() bool) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.desired || hasTrackLocked() {
		return false
	}
	s.setChangedNotifierLocked(nil)
	s.setRemovedNotifierLocked(nil)
	return !s.isKeptLocked()
}

func (s *trackSubscription) handleSourceTrackRemoved() {
	s.lock.Lock()
	defer s.lock.Unlock()

	// source track removed, we would unsubscribe
	s.logger.Debugw("unsubscribing from track since source track was removed")
	s.desired = false

	s.setChangedNotifierLocked(nil)
	s.setRemovedNotifierLocked(nil)
}

// --------------------------------------------------------------------------------------

type mediaTrackSubscription struct {
	trackSubscription

	settings        *livekit.UpdateTrackSettings
	subscribedTrack types.SubscribedTrack
	// set once the current attempt records a success, a failure or a cancel, reset when a new attempt starts
	outcomeRecorded atomic.Bool
	// the recorded outcome is a user error or a cancel, so a track that is added later starts a new attempt
	restartOnSuccess atomic.Bool
	attemptLock      sync.Mutex
	bound            bool
	kind             atomic.Pointer[livekit.TrackType]

	succRecordCounter atomic.Int32
}

func newMediaTrackSubscription(subscriberID livekit.ParticipantID, trackID livekit.TrackID, l logger.Logger) *mediaTrackSubscription {
	s := &mediaTrackSubscription{
		trackSubscription: trackSubscription{
			subscriberID: subscriberID,
			trackID:      trackID,
			logger:       l,
		},
	}
	t := time.Now()
	s.subscribeAt.Store(&t)
	return s
}

func (s *mediaTrackSubscription) setSubscribedTrack(track types.SubscribedTrack) {
	s.lock.Lock()
	oldTrack := s.subscribedTrack
	s.subscribedTrack = track
	s.bound = false
	settings := s.settings
	// Keep restoration ordered with live updates, including their delivery to the track.
	if settings != nil && track != nil {
		s.logger.Debugw("restoring subscriber settings", "settings", logger.Proto(settings))
		track.UpdateSubscriberSettings(settings, true)
	}
	s.lock.Unlock()

	if oldTrack != nil {
		oldTrack.OnClose(nil)
	}
}

func (s *mediaTrackSubscription) getSubscribedTrack() types.SubscribedTrack {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.subscribedTrack
}

func (s *mediaTrackSubscription) trySetKind(kind livekit.TrackType) {
	s.kind.CompareAndSwap(nil, &kind)
}

func (s *mediaTrackSubscription) getKind() (livekit.TrackType, bool) {
	kind := s.kind.Load()
	if kind == nil {
		return livekit.TrackType_AUDIO, false
	}
	return *kind, true
}

func (s *mediaTrackSubscription) setSettings(settings *livekit.UpdateTrackSettings) {
	s.lock.Lock()
	settings = mergeSubscriberSettings(s.settings, settings)
	s.settings = settings
	subTrack := s.subscribedTrack
	s.lock.Unlock()
	if subTrack != nil {
		subTrack.UpdateSubscriberSettings(settings, false)
	}
}

// mark the subscription as bound - when we've received the client's answer
func (s *mediaTrackSubscription) setBound() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.bound = true
}

func (s *mediaTrackSubscription) isBound() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.bound
}

func (s *mediaTrackSubscription) maybeRecordError(tl types.ParticipantTelemetryListener, err error, isUserError bool) {
	if s.outcomeRecorded.Swap(true) {
		return
	}
	s.restartOnSuccess.Store(isUserError)

	tl.OnTrackSubscribeFailed(s.subscriberID, s.trackID, err, isUserError, s.isResubscribe())

	// shortcut: an attempt that binds after its not-bound failure also records a stream start success; gate it if that shows up
	if !isUserError {
		if kind, ok := s.getKind(); ok {
			prometheus.RecordPubSubOutcome("subscribe", kind, false, subscriptionTimeout)
			prometheus.RecordPubSubOutcome("subscribe-stream-start", kind, false, subscriptionTimeout)
		}
	}
}

func (s *mediaTrackSubscription) maybeRecordSuccess(tl types.ParticipantTelemetryListener) {
	subTrack := s.getSubscribedTrack()
	if subTrack == nil {
		return
	}
	mediaTrack := subTrack.MediaTrack()
	if mediaTrack == nil {
		return
	}

	d := time.Since(*s.subscribeAt.Load())
	s.logger.Debugw("track subscribed", "cost", d.Milliseconds())
	subscriber := subTrack.Subscriber()
	prometheus.RecordSubscribeTime(
		subscriber.GetCountry(),
		mediaTrack.Source(),
		mediaTrack.Kind(),
		d,
		subscriber.GetClientInfo().GetSdk(),
		subscriber.Kind(),
		int(s.succRecordCounter.Inc()),
	)
	isFirstOutcome := !s.outcomeRecorded.Swap(true)
	if isFirstOutcome {
		prometheus.RecordPubSubOutcome("subscribe", mediaTrack.Kind(), true, d)
	}

	pi := &livekit.ParticipantInfo{
		Identity: string(subTrack.PublisherIdentity()),
		Sid:      string(subTrack.PublisherID()),
	}
	tl.OnTrackSubscribed(s.subscriberID, mediaTrack.ToProto(), pi, isFirstOutcome, s.isResubscribe())
}

func (s *mediaTrackSubscription) recordStreamStartLatency(elapsed time.Duration) {
	subTrack := s.getSubscribedTrack()
	if subTrack == nil {
		return
	}
	mediaTrack := subTrack.MediaTrack()
	if mediaTrack == nil {
		return
	}

	s.logger.Debugw("track subscribe stream started", "cost", elapsed.Milliseconds())
	subscriber := subTrack.Subscriber()
	prometheus.RecordSubscribeStreamStartTime(
		subscriber.GetCountry(),
		mediaTrack.Source(),
		mediaTrack.Kind(),
		elapsed,
		subscriber.GetClientInfo().GetSdk(),
		subscriber.Kind(),
	)
	prometheus.RecordPubSubOutcome("subscribe-stream-start", mediaTrack.Kind(), true, elapsed)
}

func (s *mediaTrackSubscription) needsSubscribe() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.desired && s.subscribedTrack == nil
}

func (s *mediaTrackSubscription) needsUnsubscribe() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return !s.desired && s.subscribedTrack != nil
}

func (s *mediaTrackSubscription) needsBind() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.desired && s.subscribedTrack != nil && !s.bound
}

// -----------------------------------------------------------------

type dataTrackSubscription struct {
	trackSubscription

	subscriptionOptions *livekit.DataTrackSubscriptionOptions

	dataDownTrack types.DataDownTrack
}

func newDataTrackSubscription(subscriberID livekit.ParticipantID, trackID livekit.TrackID, l logger.Logger) *dataTrackSubscription {
	s := &dataTrackSubscription{
		trackSubscription: trackSubscription{
			subscriberID: subscriberID,
			trackID:      trackID,
			logger:       l,
		},
	}
	t := time.Now()
	s.subscribeAt.Store(&t)
	return s
}

func (s *dataTrackSubscription) needsSubscribe() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.desired && s.dataDownTrack == nil
}

func (s *dataTrackSubscription) needsUnsubscribe() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return !s.desired && s.dataDownTrack != nil
}

func (s *dataTrackSubscription) setDataDownTrack(dataDownTrack types.DataDownTrack) {
	s.lock.Lock()
	oldDataDownTrack := s.dataDownTrack
	s.dataDownTrack = dataDownTrack
	subscriptionOptions := s.subscriptionOptions
	s.lock.Unlock()

	if dataDownTrack != nil {
		s.logger.Debugw("restoring data track subscription options", "subscriptionOptions", logger.Proto(subscriptionOptions))
		dataDownTrack.UpdateSubscriptionOptions(subscriptionOptions)
	}
	if oldDataDownTrack != nil {
		oldDataDownTrack.OnClose(nil)
	}
}

func (s *dataTrackSubscription) getDataDownTrack() types.DataDownTrack {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.dataDownTrack
}

func (s *dataTrackSubscription) setSubscriptionOptions(subscriptionOptions *livekit.DataTrackSubscriptionOptions) {
	s.lock.Lock()
	s.subscriptionOptions = subscriptionOptions
	dataDownTrack := s.dataDownTrack
	s.lock.Unlock()
	if dataDownTrack != nil {
		dataDownTrack.UpdateSubscriptionOptions(subscriptionOptions)
	}
}

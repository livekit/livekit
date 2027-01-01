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

package telemetry

import (
	"context"
	"sync"
	"time"

	"github.com/livekit/livekit-server/pkg/utils"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/webhook"
)

type JoinResult string

const (
	JoinResultOK               JoinResult = "ok"
	JoinResultValidationFailed JoinResult = "validation_failed"
	JoinResultStartFailed      JoinResult = "start_failed"
	JoinResultUpgradeFailed    JoinResult = "upgrade_failed"
	JoinResultResponseFailed   JoinResult = "response_failed"
	// the participant was turned away, the first response was not a join, or was a leave on a reconnect
	JoinResultRejected JoinResult = "rejected"
	// the client went away before the join finished
	JoinResultCanceled JoinResult = "canceled"
)

// JoinAttempt describes a finished request to join a room, or to reconnect to it.
type JoinAttempt struct {
	Reconnect bool
	// given by the client, unknown when validation failed
	ReconnectReason livekit.ReconnectReason
	Result          JoinResult
	// HTTP status, set when validation or session start failed
	StatusCode int
	// number of tries to start the session, 0 when validation failed
	ConnectAttempts int
	StartedAt       time.Time
	EndedAt         time.Time
	ConnectionID    livekit.ConnectionID

	// empty when the attempt did not get far enough to know them
	RoomName      livekit.RoomName
	RoomID        livekit.RoomID
	ParticipantID livekit.ParticipantID

	Identity    livekit.ParticipantIdentity
	Kind        livekit.ParticipantInfo_Kind
	KindDetails []livekit.ParticipantInfo_KindDetail
	ClientInfo  *livekit.ClientInfo
}

// Discovery lists what a client was told about for the first time in one message.
type Discovery struct {
	// when the message was written to the client
	At           time.Time
	Participants []livekit.ParticipantID
	// audio and video only, data tracks are not included
	Tracks []livekit.TrackID
}

// DiscoveryReport holds the discoveries of a signal connection since its last report.
// A client that reconnects is told about everything again.
type DiscoveryReport struct {
	RoomID livekit.RoomID
	// the participant that was told
	ParticipantID livekit.ParticipantID
	ConnectionID  livekit.ConnectionID
	Reconnect     bool
	// server time of the last pong the client got on its previous connection, zero when not known.
	// Anything sent on that connection after this may not have reached the client
	LastPongAt  time.Time
	Discoveries []Discovery
	// the client was told about more participants than are tracked, the rest are not reported
	Truncated bool
	// counts the reports of a signal connection from 1, a gap means that a report was lost
	Number int
	// the last report of the signal connection, always sent and can be without discoveries
	Final bool
}

// UnfinishedPublish describes a request to publish a track that ended before its media was published.
type UnfinishedPublish struct {
	Track *livekit.TrackInfo
	// the participant left before the publish could be expected to finish, otherwise the publish failed
	Canceled bool
	Reason   string
	// zero for a request that is behind another pending request for the same track
	StartedAt time.Time
	EndedAt   time.Time
	// zero when the publisher never connected
	PublisherConnectedAt time.Time
	Migrated             bool
	// waiting for an earlier publish of the same track to close
	Queued bool
}

// CanceledSubscribe describes a subscribe attempt that was given up before it succeeded or failed.
type CanceledSubscribe struct {
	// has only the track ID when the track was not found
	Track *livekit.TrackInfo
	// nil when the track was not found
	Publisher *livekit.ParticipantInfo
	Reason    string
	StartedAt time.Time
	EndedAt   time.Time
	// number of failed tries in this attempt, and the error of the last one
	FailedTries int
	LastError   error
	// the track was added, and the client had not answered yet
	WaitingForAnswer bool
	// the server started this attempt after an earlier one ended, the client did not ask again
	IsResubscribe bool
}

// ConnectionInterruption describes a time without packets from the client on one of its transports.
type ConnectionInterruption struct {
	Transport livekit.SignalTarget
	// the last media, RTCP or data packet, an idle client can have sent it long before the interruption
	LastReceivedAt time.Time
	// the client asked to resume, zero when it did not. Packets can still come in after it, until ICE restarts.
	ResumedAt time.Time
	// ICE connected again, zero when the participant closed first
	ConnectedAt time.Time
	// why the participant closed, empty when ICE connected again
	CloseReason string
	// the participant continues on another node
	Migrated bool
}

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6 -generate

//counterfeiter:generate . TelemetryService
type TelemetryService interface {
	// TrackStats is called periodically for each track in both directions (published/subscribed)
	TrackStats(roomID livekit.RoomID, roomName livekit.RoomName, key StatsKey, stat *livekit.AnalyticsStat)

	// events
	RoomStarted(ctx context.Context, room *livekit.Room)
	RoomEnded(ctx context.Context, room *livekit.Room, reason livekit.RoomEndReason)

	// ParticipantJoinAttempted - a request to join a room, or to reconnect to it, has finished, successfully or not
	ParticipantJoinAttempted(ctx context.Context, attempt JoinAttempt)
	// DiscoveryListener returns the function to call with the discoveries of a signal connection, nil to not track them
	// The function should not block, as it can hold up responses to the client
	DiscoveryListener(ctx context.Context) func(DiscoveryReport)
	// ParticipantJoined - a participant establishes signal connection to a room
	ParticipantJoined(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, clientInfo *livekit.ClientInfo, clientMeta *livekit.AnalyticsClientMeta, shouldSendEvent bool, guard *ReferenceGuard)
	// ParticipantActive - a participant establishes media connection
	ParticipantActive(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, clientMeta *livekit.AnalyticsClientMeta, isMigration bool, isWarp bool, guard *ReferenceGuard)
	// ParticipantResumed - there has been an ICE restart or connection resume attempt, and we've received their signal connection
	ParticipantResumed(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, nodeID livekit.NodeID, reason livekit.ReconnectReason)
	// ConnectionInterrupted - an interruption of a participant's transport has ended, with or without a recovery
	ConnectionInterrupted(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, interruption ConnectionInterruption)
	// ParticipantLeft - the participant leaves the room, only sent if ParticipantActive has been called before
	ParticipantLeft(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, shouldSendEvent bool, guard *ReferenceGuard)
	// TrackPublishRequested - a publication attempt has been received
	TrackPublishRequested(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, track *livekit.TrackInfo, shouldSendEvent bool)
	// TrackPublished - a publication attempt has been successful
	TrackPublished(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, track *livekit.TrackInfo, shouldSendEvent bool)
	// TrackPublishUnfinished - a publication attempt has failed or was canceled
	TrackPublishUnfinished(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, publish UnfinishedPublish)
	// TrackUnpublished - a participant unpublished a track
	TrackUnpublished(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, track *livekit.TrackInfo, wasPublishedLocally bool, shouldSendEvent bool)
	// TrackSubscribeRequested - a participant requested to subscribe to a track, or the server subscribes it again
	TrackSubscribeRequested(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, isResubscribe bool)
	// TrackSubscribed - a participant subscribed to a track successfully
	TrackSubscribed(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, publisher *livekit.ParticipantInfo, shouldSendEvent bool, isResubscribe bool)
	// TrackUnsubscribed - a participant unsubscribed from a track successfully
	TrackUnsubscribed(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, shouldSendEvent bool)
	// TrackSubscribeFailed - failure to subscribe to a track
	TrackSubscribeFailed(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, trackID livekit.TrackID, err error, isUserError bool, isResubscribe bool)
	// TrackSubscribeCanceled - a subscribe attempt was given up before it succeeded or failed
	TrackSubscribeCanceled(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, subscribe CanceledSubscribe)
	// TrackMuted - the publisher has muted the Track
	TrackMuted(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo)
	// TrackUnmuted - the publisher has muted the Track
	TrackUnmuted(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo)
	// TrackPublishedUpdate - track metadata has been updated
	TrackPublishedUpdate(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo)
	// TrackMaxSubscribedVideoQuality - publisher is notified of the max quality subscribers desire
	TrackMaxSubscribedVideoQuality(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, mime mime.MimeType, maxQuality livekit.VideoQuality)
	TrackPublishRTPStats(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, trackID livekit.TrackID, mimeType mime.MimeType, layer int, stats *livekit.RTPStats)
	TrackSubscribeRTPStats(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, trackID livekit.TrackID, mimeType mime.MimeType, stats *livekit.RTPStats)

	EgressStarted(ctx context.Context, info *livekit.EgressInfo)
	EgressUpdated(ctx context.Context, info *livekit.EgressInfo)
	EgressEnded(ctx context.Context, info *livekit.EgressInfo)

	IngressCreated(ctx context.Context, info *livekit.IngressInfo)
	IngressDeleted(ctx context.Context, info *livekit.IngressInfo)
	IngressStarted(ctx context.Context, info *livekit.IngressInfo)
	IngressUpdated(ctx context.Context, info *livekit.IngressInfo)
	IngressEnded(ctx context.Context, info *livekit.IngressInfo)

	LocalRoomState(ctx context.Context, info *livekit.AnalyticsNodeRooms)

	Report(ctx context.Context, reportInfo *livekit.ReportInfo)

	APICall(ctx context.Context, apiCallInfo *livekit.APICallInfo)

	Webhook(ctx context.Context, webhookInfo *livekit.WebhookInfo)

	// helpers
	AnalyticsService
	NotifyEgressEvent(ctx context.Context, event string, info *livekit.EgressInfo)
	FlushStats()
	// Stop sends the events already queued, waiting up to stopTimeout
	Stop()
}

// -----------------------------

var _ TelemetryService = (*NullTelemetryService)(nil)

type NullTelemetryService struct {
	NullAnalyticService
}

func (n NullTelemetryService) TrackStats(roomID livekit.RoomID, roomName livekit.RoomName, key StatsKey, stat *livekit.AnalyticsStat) {
}
func (n NullTelemetryService) RoomStarted(ctx context.Context, room *livekit.Room) {}
func (n NullTelemetryService) RoomEnded(ctx context.Context, room *livekit.Room, reason livekit.RoomEndReason) {
}
func (n NullTelemetryService) ParticipantJoinAttempted(ctx context.Context, attempt JoinAttempt) {}
func (n NullTelemetryService) DiscoveryListener(ctx context.Context) func(DiscoveryReport) {
	return nil
}
func (n NullTelemetryService) ParticipantJoined(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, clientInfo *livekit.ClientInfo, clientMeta *livekit.AnalyticsClientMeta, shouldSendEvent bool, guard *ReferenceGuard) {
}
func (n NullTelemetryService) ParticipantActive(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, clientMeta *livekit.AnalyticsClientMeta, isMigration bool, isWarp bool, guard *ReferenceGuard) {
}
func (n NullTelemetryService) ParticipantResumed(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, nodeID livekit.NodeID, reason livekit.ReconnectReason) {
}
func (n NullTelemetryService) ConnectionInterrupted(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, interruption ConnectionInterruption) {
}
func (n NullTelemetryService) ParticipantLeft(ctx context.Context, room *livekit.Room, participant *livekit.ParticipantInfo, shouldSendEvent bool, guard *ReferenceGuard) {
}
func (n NullTelemetryService) TrackPublishRequested(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, track *livekit.TrackInfo, shouldSendEvent bool) {
}
func (n NullTelemetryService) TrackPublished(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, track *livekit.TrackInfo, shouldSendEvent bool) {
}
func (n NullTelemetryService) TrackPublishUnfinished(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, publish UnfinishedPublish) {
}
func (n NullTelemetryService) TrackUnpublished(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, identity livekit.ParticipantIdentity, track *livekit.TrackInfo, wasPublishedLocally bool, shouldSendEvent bool) {
}
func (n NullTelemetryService) TrackSubscribeRequested(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, isResubscribe bool) {
}
func (n NullTelemetryService) TrackSubscribed(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, publisher *livekit.ParticipantInfo, shouldSendEvent bool, isResubscribe bool) {
}
func (n NullTelemetryService) TrackUnsubscribed(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, shouldSendEvent bool) {
}
func (n NullTelemetryService) TrackSubscribeFailed(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, trackID livekit.TrackID, err error, isUserError bool, isResubscribe bool) {
}
func (n NullTelemetryService) TrackSubscribeCanceled(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, subscribe CanceledSubscribe) {
}
func (n NullTelemetryService) TrackMuted(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo) {
}
func (n NullTelemetryService) TrackUnmuted(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo) {
}
func (n NullTelemetryService) TrackPublishedUpdate(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo) {
}
func (n NullTelemetryService) TrackMaxSubscribedVideoQuality(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, track *livekit.TrackInfo, mime mime.MimeType, maxQuality livekit.VideoQuality) {
}
func (n NullTelemetryService) TrackPublishRTPStats(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, trackID livekit.TrackID, mimeType mime.MimeType, layer int, stats *livekit.RTPStats) {
}
func (n NullTelemetryService) TrackSubscribeRTPStats(ctx context.Context, room *livekit.Room, participantID livekit.ParticipantID, trackID livekit.TrackID, mimeType mime.MimeType, stats *livekit.RTPStats) {
}
func (n NullTelemetryService) EgressStarted(ctx context.Context, info *livekit.EgressInfo)          {}
func (n NullTelemetryService) EgressUpdated(ctx context.Context, info *livekit.EgressInfo)          {}
func (n NullTelemetryService) EgressEnded(ctx context.Context, info *livekit.EgressInfo)            {}
func (n NullTelemetryService) IngressCreated(ctx context.Context, info *livekit.IngressInfo)        {}
func (n NullTelemetryService) IngressDeleted(ctx context.Context, info *livekit.IngressInfo)        {}
func (n NullTelemetryService) IngressStarted(ctx context.Context, info *livekit.IngressInfo)        {}
func (n NullTelemetryService) IngressUpdated(ctx context.Context, info *livekit.IngressInfo)        {}
func (n NullTelemetryService) IngressEnded(ctx context.Context, info *livekit.IngressInfo)          {}
func (n NullTelemetryService) LocalRoomState(ctx context.Context, info *livekit.AnalyticsNodeRooms) {}
func (n NullTelemetryService) Report(ctx context.Context, reportInfo *livekit.ReportInfo)           {}
func (n NullTelemetryService) APICall(ctx context.Context, apiCallInfo *livekit.APICallInfo)        {}
func (n NullTelemetryService) Webhook(ctx context.Context, webhookInfo *livekit.WebhookInfo)        {}
func (n NullTelemetryService) NotifyEgressEvent(ctx context.Context, event string, info *livekit.EgressInfo) {
}
func (n NullTelemetryService) FlushStats() {}
func (n NullTelemetryService) Stop()       {}

// -----------------------------

const (
	workerCleanupWait = 3 * time.Minute
	jobsQueueMinSize  = 2048

	telemetryStatsUpdateInterval = time.Second * 30

	stopTimeout = 5 * time.Second
)

type statsWorkerKey struct {
	roomID        livekit.RoomID
	participantID livekit.ParticipantID
}

type telemetryService struct {
	AnalyticsService

	notifier  webhook.QueuedNotifier
	jobsQueue *utils.OpsQueue

	workersMu  sync.RWMutex
	workers    map[statsWorkerKey]*StatsWorker
	workerList *StatsWorker

	flushMu sync.Mutex
}

func NewTelemetryService(notifier webhook.QueuedNotifier, analytics AnalyticsService) TelemetryService {
	t := &telemetryService{
		AnalyticsService: analytics,
		notifier:         notifier,
		jobsQueue: utils.NewOpsQueue(utils.OpsQueueParams{
			Name:        "telemetry",
			MinSize:     jobsQueueMinSize,
			FlushOnStop: true,
			Logger:      logger.GetLogger(),
		}),
		workers: make(map[statsWorkerKey]*StatsWorker),
	}

	t.jobsQueue.Start()
	go t.run()

	return t
}

func (t *telemetryService) FlushStats() {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()

	t.workersMu.RLock()
	worker := t.workerList
	t.workersMu.RUnlock()

	now := time.Now()
	var prev, reap *StatsWorker
	for worker != nil {
		next := worker.next
		if closed := worker.Flush(now, workerCleanupWait); closed {
			if prev == nil {
				// this worker was at the head of the list
				t.workersMu.Lock()
				p := &t.workerList
				for *p != worker {
					// new workers have been added. scan until we find the one
					// immediately before this
					prev = *p
					p = &prev.next
				}
				*p = worker.next
				t.workersMu.Unlock()
			} else {
				prev.next = worker.next
			}

			worker.next = reap
			reap = worker
		} else {
			prev = worker
		}
		worker = next
	}

	if reap != nil {
		t.workersMu.Lock()
		for reap != nil {
			key := statsWorkerKey{reap.roomID, reap.participantID}
			if reap == t.workers[key] {
				delete(t.workers, key)
			}
			reap = reap.next
		}
		t.workersMu.Unlock()
	}
}

func (t *telemetryService) run() {
	for range time.Tick(telemetryStatsUpdateInterval) {
		t.FlushStats()
	}
}

func (t *telemetryService) Stop() {
	done := make(chan struct{})
	go func() {
		// run the events already queued, which queues their webhooks
		flushed := make(chan struct{})
		t.jobsQueue.Enqueue(func() { close(flushed) })
		<-flushed

		// sending those webhooks queues their analytics events through the processed hook,
		// so stop the jobs queue only after the notifier has drained
		if t.notifier != nil {
			t.notifier.Stop(false)
		}
		<-t.jobsQueue.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(stopTimeout):
		logger.Warnw("timed out sending queued events on stop", nil)
	}
}

func (t *telemetryService) enqueue(op func()) {
	t.jobsQueue.Enqueue(op)
}

func (t *telemetryService) getWorker(roomID livekit.RoomID, participantID livekit.ParticipantID) (worker *StatsWorker, ok bool) {
	t.workersMu.RLock()
	defer t.workersMu.RUnlock()

	worker, ok = t.workers[statsWorkerKey{roomID, participantID}]
	return
}

func (t *telemetryService) getOrCreateWorker(
	ctx context.Context,
	roomID livekit.RoomID,
	roomName livekit.RoomName,
	participantID livekit.ParticipantID,
	participantIdentity livekit.ParticipantIdentity,
	guard *ReferenceGuard,
) (*StatsWorker, bool) {
	t.workersMu.Lock()
	defer t.workersMu.Unlock()

	if roomID == "" {
		logger.Warnw(
			"telemetry stats worker keyed under an empty room id", nil,
			"room", roomName,
			"participant", participantIdentity,
			"participantID", participantID,
			"guard", guard,
		)
	}

	key := statsWorkerKey{roomID, participantID}
	worker, ok := t.workers[key]
	if ok && !worker.Closed(guard) {
		return worker, true
	}

	// only ParticipantLeft releases a guard, so a released guard is a call landing after
	// the participant left, e.g. ParticipantActive overtaken by the close. Do not create
	// a worker nothing can ever release. The closed worker, if not yet reaped, is returned
	// as found, otherwise nil is
	if guard != nil && guard.released {
		return worker, true
	}

	existingIsConnected := false
	if ok {
		existingIsConnected = worker.IsConnected()
	}

	// a guard references at most once, so a nil or already activated guard leaves the
	// new worker with no references and its owner's release drives it negative
	if guard == nil || guard.activated {
		logger.Infow(
			"telemetry stats worker created without a reference",
			"room", roomName,
			"roomID", roomID,
			"participant", participantIdentity,
			"participantID", participantID,
			"guard", guard,
			"replacedClosed", ok,
			"existing", worker,
		)
	}

	worker = newStatsWorker(
		ctx,
		t,
		roomID,
		roomName,
		participantID,
		participantIdentity,
		guard,
	)
	if existingIsConnected {
		worker.SetConnected()
	}

	t.workers[key] = worker

	worker.next = t.workerList
	t.workerList = worker

	return worker, false
}

func (t *telemetryService) LocalRoomState(ctx context.Context, info *livekit.AnalyticsNodeRooms) {
	t.enqueue(func() {
		t.SendNodeRoomStates(ctx, info)
	})
}

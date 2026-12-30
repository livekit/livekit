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

package rtc

import (
	"errors"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	sfuutils "github.com/livekit/livekit-server/pkg/sfu/utils"
	"github.com/livekit/livekit-server/pkg/utils"
	"github.com/livekit/protocol/datatrack"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

var (
	errReceiverClosed = errors.New("datatrack is closed")
)

var _ types.DataTrack = (*DataTrack)(nil)

type DataTrackParams struct {
	Logger              logger.Logger
	ParticipantID       func() livekit.ParticipantID
	ParticipantIdentity livekit.ParticipantIdentity
	BytesTrackStats     *BytesTrackStats
	OnDemandChanged     func(hasSubscribers bool)
	// runs OnDemandChanged, shared by the participant's data tracks
	DemandNotifyQueue  *utils.OpsQueue
	DynacastPauseDelay time.Duration
}

type subscribedDataTrack struct {
	subscriber    types.LocalParticipant
	dataDownTrack types.DataDownTrack
}

type DataTrack struct {
	params DataTrackParams

	logger logger.Logger

	lock                  sync.Mutex
	dti                   *livekit.DataTrackInfo
	subscribedTracks      map[livekit.ParticipantID]subscribedDataTrack
	subscriberNodeEnables map[livekit.NodeID]struct{}
	demandStarted         bool
	hasSubscribers        bool // last reported to the publisher
	demandOffTimer        *time.Timer

	downTrackSpreader *sfuutils.DownTrackSpreader[types.DataTrackSender]

	stats *dataTrackStats

	closed core.Fuse

	// guarded by lock
	onClose                func(isExpectedToResume bool)
	closedExpectedToResume bool
}

func NewDataTrack(params DataTrackParams, dti *livekit.DataTrackInfo) *DataTrack {
	d := &DataTrack{
		params:                params,
		dti:                   dti,
		subscribedTracks:      make(map[livekit.ParticipantID]subscribedDataTrack),
		subscriberNodeEnables: make(map[livekit.NodeID]struct{}),
	}
	d.logger = params.Logger.WithValues("name", d.Name(), "handle", dti.PubHandle)
	d.downTrackSpreader = sfuutils.NewDownTrackSpreader[types.DataTrackSender](sfuutils.DownTrackSpreaderParams{
		Threshold: 20,
		Logger:    d.logger,
	})
	d.stats = newDataTrackStats(dataTrackStatsParams{Logger: d.logger})
	d.logger.Infow("created data track", "dataTrackInfo", logger.Proto(d.dti))
	return d
}

func (d *DataTrack) Close(isExpectedToResume bool) {
	d.logger.Infow("closing data track")
	d.lock.Lock()
	d.closed.Break()
	d.closedExpectedToResume = isExpectedToResume
	d.stopDemandOffTimerLocked()
	onClose := d.onClose
	d.lock.Unlock()

	d.stats.Close()
	if d.params.BytesTrackStats != nil {
		d.params.BytesTrackStats.Stop()
	}

	if onClose != nil {
		onClose(isExpectedToResume)
	}
}

// OnClose also delivers an earlier close synchronously.
func (d *DataTrack) OnClose(f func(isExpectedToResume bool)) {
	d.lock.Lock()
	d.onClose = f
	closed, isExpectedToResume := d.closed.IsBroken(), d.closedExpectedToResume
	d.lock.Unlock()

	if closed && f != nil {
		f(isExpectedToResume)
	}
}

func (d *DataTrack) PublisherID() livekit.ParticipantID {
	return d.params.ParticipantID()
}

func (d *DataTrack) PublisherIdentity() livekit.ParticipantIdentity {
	return d.params.ParticipantIdentity
}

func (d *DataTrack) ToProto() *livekit.DataTrackInfo {
	return proto.CloneOf(d.dti)
}

func (d *DataTrack) PubHandle() uint16 {
	return uint16(d.dti.PubHandle)
}

func (d *DataTrack) ID() livekit.TrackID {
	return livekit.TrackID(d.dti.Sid)
}

func (d *DataTrack) Name() string {
	return d.dti.Name
}

func (d *DataTrack) AddSubscriber(sub types.LocalParticipant) (types.DataDownTrack, error) {
	d.lock.Lock()
	defer d.lock.Unlock()

	if _, ok := d.subscribedTracks[sub.ID()]; ok {
		return nil, errAlreadySubscribed
	}

	handle := sub.GetNextSubscribedDataTrackHandle()
	if handle == 0 {
		return nil, errors.New("data track subscriber handles exhausted")
	}
	bytesStats := NewBytesTrackStats(
		sub.GetCountry(),
		d.ID(),
		d.Name(),
		sub.ID(),
		sub.Kind(),
		sub.KindDetails(),
		sub.GetTelemetryListener,
		sub.GetReporter(),
		sub.GetStatsReporterGroup(),
	)
	dataDownTrack, err := NewDataDownTrack(DataDownTrackParams{
		Logger:           sub.GetLogger().WithValues("trackID", d.ID()),
		SubscriberID:     sub.ID(),
		PublishDataTrack: d,
		Handle:           handle,
		Transport:        sub.GetDataTrackTransport(),
		BytesTrackStats:  bytesStats,
	})
	if err != nil {
		bytesStats.Stop()
		return nil, err
	}

	d.subscribedTracks[sub.ID()] = subscribedDataTrack{
		subscriber:    sub,
		dataDownTrack: dataDownTrack,
	}
	d.updateDemandLocked()
	return dataDownTrack, nil
}

func (d *DataTrack) RemoveSubscriber(subID livekit.ParticipantID) {
	d.lock.Lock()
	subscribedTrack, ok := d.subscribedTracks[subID]
	delete(d.subscribedTracks, subID)
	d.updateDemandLocked()
	d.lock.Unlock()

	if ok {
		subscribedTrack.dataDownTrack.Close()
	}
}

func (d *DataTrack) NotifySubscriptionNode(nodeID livekit.NodeID, enabled bool) {
	d.lock.Lock()
	defer d.lock.Unlock()

	if !enabled {
		delete(d.subscriberNodeEnables, nodeID)
	} else {
		d.subscriberNodeEnables[nodeID] = struct{}{}
	}
	d.updateDemandLocked()
}

func (d *DataTrack) ClearSubscriberNodes() {
	d.lock.Lock()
	defer d.lock.Unlock()

	clear(d.subscriberNodeEnables)
	d.updateDemandLocked()
}

func (d *DataTrack) StartDemandUpdates() {
	d.lock.Lock()
	defer d.lock.Unlock()

	d.demandStarted = true
	d.reportDemandLocked(d.wantsDataLocked())
}

// StartDemandUpdatesDeferred starts deferred demand updates for a track. Used for cases like whose publisher
// migrated to this node. The nodes that subscribed to it on the previous node report their demand
// again once they see the publisher here. Until one does, or until wait passes, the publisher is
// told the track has subscribers, so it does not stop sending in between.
func (d *DataTrack) StartDemandUpdatesDeferred(wait time.Duration) {
	d.lock.Lock()
	defer d.lock.Unlock()

	d.demandStarted = true
	d.reportDemandLocked(true)
	if !d.wantsDataLocked() {
		d.startDemandOffTimerLocked(max(wait, d.params.DynacastPauseDelay))
	}
}

// ResendDemand repeats the last reported demand, which may have been dropped while the signal connection was down.
func (d *DataTrack) ResendDemand() {
	d.lock.Lock()
	defer d.lock.Unlock()

	if !d.demandStarted {
		return
	}
	d.reportDemandLocked(d.hasSubscribers)
}

func (d *DataTrack) wantsDataLocked() bool {
	return len(d.subscribedTracks) != 0 || len(d.subscriberNodeEnables) != 0
}

func (d *DataTrack) updateDemandLocked() {
	if !d.demandStarted {
		return
	}

	if d.wantsDataLocked() {
		d.stopDemandOffTimerLocked()
		if !d.hasSubscribers {
			d.reportDemandLocked(true)
		}
		return
	}

	if !d.hasSubscribers || d.demandOffTimer != nil {
		return
	}
	delay := d.params.DynacastPauseDelay
	if delay <= 0 {
		d.reportDemandLocked(false)
		return
	}
	d.startDemandOffTimerLocked(delay)
}

// startDemandOffTimerLocked tells the publisher the track has no subscribers once delay passes,
// unless it gets one before then.
func (d *DataTrack) startDemandOffTimerLocked(delay time.Duration) {
	d.stopDemandOffTimerLocked()

	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		d.lock.Lock()
		defer d.lock.Unlock()

		if d.demandOffTimer != timer {
			return
		}
		d.demandOffTimer = nil
		if !d.wantsDataLocked() && !d.closed.IsBroken() {
			d.reportDemandLocked(false)
		}
	})
	d.demandOffTimer = timer
}

func (d *DataTrack) stopDemandOffTimerLocked() {
	if d.demandOffTimer != nil {
		d.demandOffTimer.Stop()
		d.demandOffTimer = nil
	}
}

func (d *DataTrack) reportDemandLocked(hasSubscribers bool) {
	d.hasSubscribers = hasSubscribers
	d.logger.Debugw("reporting data track demand", "hasSubscribers", hasSubscribers)
	if d.params.OnDemandChanged == nil {
		return
	}
	notify := func() { d.params.OnDemandChanged(hasSubscribers) }
	if d.params.DemandNotifyQueue != nil {
		d.params.DemandNotifyQueue.Enqueue(notify)
	} else {
		notify()
	}
}

func (d *DataTrack) IsSubscriber(subID livekit.ParticipantID) bool {
	d.lock.Lock()
	defer d.lock.Unlock()

	_, ok := d.subscribedTracks[subID]
	return ok
}

func (d *DataTrack) GetAllSubscribers() []livekit.ParticipantID {
	d.lock.Lock()
	defer d.lock.Unlock()

	subs := make([]livekit.ParticipantID, 0, len(d.subscribedTracks))
	for id := range d.subscribedTracks {
		subs = append(subs, id)
	}
	return subs
}

func (d *DataTrack) RevokeDisallowedSubscribers(allowedSubscriberIdentities []livekit.ParticipantIdentity) []livekit.ParticipantIdentity {
	d.lock.Lock()
	if len(d.subscribedTracks) == 0 {
		d.lock.Unlock()
		return nil
	}

	allowedSet := buildAllowedSubscriberSet(len(d.subscribedTracks), allowedSubscriberIdentities)

	var disallowed map[livekit.ParticipantID]livekit.ParticipantIdentity
	for subID, subscribedTrack := range d.subscribedTracks {
		if IsParticipantExemptFromTrackPermissionsRestrictions(subscribedTrack.subscriber) {
			continue
		}

		subIdentity := subscribedTrack.subscriber.Identity()
		if !isSubscriberAllowed(allowedSubscriberIdentities, allowedSet, subIdentity) {
			if disallowed == nil {
				disallowed = make(map[livekit.ParticipantID]livekit.ParticipantIdentity)
			}
			disallowed[subID] = subIdentity
		}
	}
	d.lock.Unlock()

	var revokedSubscriberIdentities []livekit.ParticipantIdentity
	for subID, subIdentity := range disallowed {
		d.logger.Infow("revoking data track subscription",
			"subscriber", subIdentity,
			"subscriberID", subID,
		)
		d.RemoveSubscriber(subID)
		revokedSubscriberIdentities = append(revokedSubscriberIdentities, subIdentity)
	}

	return revokedSubscriberIdentities
}

func (d *DataTrack) AddDataDownTrack(dts types.DataTrackSender) error {
	if d.closed.IsBroken() {
		return errReceiverClosed
	}

	if d.downTrackSpreader.HasDownTrack(dts.SubscriberID()) {
		d.logger.Infow("subscriberID already exists, replacing data downtrack", "subscriberID", dts.SubscriberID())
	}

	d.downTrackSpreader.Store(dts)
	d.logger.Infow("data downtrack added", "subscriberID", dts.SubscriberID())
	return nil
}

func (d *DataTrack) DeleteDataDownTrack(subscriberID livekit.ParticipantID) {
	d.downTrackSpreader.Free(subscriberID)
	d.logger.Infow("data downtrack deleted", "subscriberID", subscriberID)
}

func (d *DataTrack) HandlePacket(data []byte, packet *datatrack.Packet, arrivalTime int64) {
	d.stats.Update(packet, arrivalTime, len(data))
	if d.params.BytesTrackStats != nil {
		d.params.BytesTrackStats.AddBytes(uint64(len(data)), false)
		if packet.IsFinalOfFrame {
			d.params.BytesTrackStats.AddFrame(false)
		}
	}

	d.downTrackSpreader.Broadcast(func(dts types.DataTrackSender) {
		dts.WritePacket(data, packet, arrivalTime)
	})
}

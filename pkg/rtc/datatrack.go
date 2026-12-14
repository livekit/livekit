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
	// DemandOffDelay is how long the track must have no subscribers before the publisher
	// is told so. A subscriber that comes back within it, or moves to another node, does
	// not stop the data. Defaults to DefaultDataTrackDemandOffDelay; negative means no delay.
	DemandOffDelay time.Duration
}

// DefaultDataTrackDemandOffDelay is the default DataTrackParams.DemandOffDelay.
const DefaultDataTrackDemandOffDelay = time.Second

type subscribedDataTrack struct {
	subscriber    types.LocalParticipant
	dataDownTrack types.DataDownTrack
}

type DataTrack struct {
	params DataTrackParams

	logger logger.Logger

	lock             sync.Mutex
	dti              *livekit.DataTrackInfo
	subscribedTracks map[livekit.ParticipantID]subscribedDataTrack
	// subscriberNodes holds, for each other node in the room, whether it has subscribers.
	// A node that has not reported yet counts as having subscribers.
	subscriberNodes map[livekit.NodeID]bool
	demandStarted   bool
	// hasSubscribers is the demand last reported to the publisher
	hasSubscribers bool
	demandOffTimer *time.Timer

	notifyOpsQueue *utils.OpsQueue

	downTrackSpreader *sfuutils.DownTrackSpreader[types.DataTrackSender]

	stats *dataTrackStats

	closed core.Fuse
}

func NewDataTrack(params DataTrackParams, dti *livekit.DataTrackInfo) *DataTrack {
	d := &DataTrack{
		params:           params,
		dti:              dti,
		subscribedTracks: make(map[livekit.ParticipantID]subscribedDataTrack),
		subscriberNodes:  make(map[livekit.NodeID]bool),
	}
	d.logger = params.Logger.WithValues("name", d.Name(), "handle", dti.PubHandle)
	d.notifyOpsQueue = utils.NewOpsQueue(utils.OpsQueueParams{
		Name:        "data-track-demand-notify",
		MinSize:     4,
		FlushOnStop: true,
		Logger:      d.logger,
	})
	d.notifyOpsQueue.Start()
	d.downTrackSpreader = sfuutils.NewDownTrackSpreader[types.DataTrackSender](sfuutils.DownTrackSpreaderParams{
		Threshold: 20,
		Logger:    d.logger,
	})
	d.stats = newDataTrackStats(dataTrackStatsParams{Logger: d.logger})
	d.logger.Infow("created data track", "dataTrackInfo", logger.Proto(d.dti))
	return d
}

func (d *DataTrack) Close() {
	d.logger.Infow("closing data track")
	d.closed.Break()
	d.lock.Lock()
	d.stopDemandOffTimerLocked()
	d.lock.Unlock()
	d.notifyOpsQueue.Stop()

	d.stats.Close()
	if d.params.BytesTrackStats != nil {
		d.params.BytesTrackStats.Stop()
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

// NotifySubscriptionNode records whether another node has subscribers to the track.
func (d *DataTrack) NotifySubscriptionNode(nodeID livekit.NodeID, enabled bool) {
	d.lock.Lock()
	defer d.lock.Unlock()

	d.subscriberNodes[nodeID] = enabled
	d.updateDemandLocked()
}

// AddSubscriberNodes adds nodes that may have subscribers, i. e. that joined the room.
// Until a node reports with NotifySubscriptionNode, it counts as having subscribers, so a
// node that never reports, e. g. one running an older version, does not stop the data.
func (d *DataTrack) AddSubscriberNodes(nodeIDs ...livekit.NodeID) {
	d.lock.Lock()
	defer d.lock.Unlock()

	for _, nodeID := range nodeIDs {
		if _, ok := d.subscriberNodes[nodeID]; !ok {
			d.subscriberNodes[nodeID] = true
		}
	}
	d.updateDemandLocked()
}

// RemoveSubscriberNode forgets a node, i. e. one that left the room.
func (d *DataTrack) RemoveSubscriberNode(nodeID livekit.NodeID) {
	d.lock.Lock()
	defer d.lock.Unlock()

	delete(d.subscriberNodes, nodeID)
	d.updateDemandLocked()
}

func (d *DataTrack) ClearSubscriberNodes() {
	d.lock.Lock()
	defer d.lock.Unlock()

	clear(d.subscriberNodes)
	d.updateDemandLocked()
}

func (d *DataTrack) StartDemandUpdates() {
	d.lock.Lock()
	defer d.lock.Unlock()

	d.demandStarted = true
	d.reportDemandLocked(d.wantsDataLocked())
}

// ResendDemand sends the publisher the demand last reported again, for a signal
// connection that may have dropped it, i. e. after a resume or a migration.
func (d *DataTrack) ResendDemand() {
	d.lock.Lock()
	defer d.lock.Unlock()

	if !d.demandStarted {
		return
	}
	d.reportDemandLocked(d.hasSubscribers)
}

func (d *DataTrack) wantsDataLocked() bool {
	if len(d.subscribedTracks) != 0 {
		return true
	}
	for _, hasSubscribers := range d.subscriberNodes {
		if hasSubscribers {
			return true
		}
	}
	return false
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
	delay := d.params.DemandOffDelay
	if delay == 0 {
		delay = DefaultDataTrackDemandOffDelay
	}
	if delay < 0 {
		d.reportDemandLocked(false)
		return
	}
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
	if d.params.OnDemandChanged != nil {
		d.notifyOpsQueue.Enqueue(func() {
			d.params.OnDemandChanged(hasSubscribers)
		})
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

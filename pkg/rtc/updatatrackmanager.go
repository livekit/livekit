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
	"maps"
	"slices"
	"sync"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/utils"
	"github.com/livekit/protocol/datatrack"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

type UpDataTrackManagerParams struct {
	Logger      logger.Logger
	Participant types.Participant
	LimitConfig config.LimitConfig
}

type UpDataTrackManager struct {
	params UpDataTrackManagerParams

	demandNotifyQueue *utils.OpsQueue

	lock       sync.RWMutex
	dataTracks map[uint16]types.DataTrack
	closed     bool
}

func NewUpDataTrackManager(params UpDataTrackManagerParams) *UpDataTrackManager {
	return &UpDataTrackManager{
		params:     params,
		dataTracks: make(map[uint16]types.DataTrack),
		demandNotifyQueue: utils.NewOpsQueue(utils.OpsQueueParams{
			Name:        "data-track-demand-notify",
			MinSize:     4,
			FlushOnStop: true,
			Logger:      params.Logger,
		}),
	}
}

func (u *UpDataTrackManager) Close(isExpectedToResume bool) {
	u.lock.Lock()
	if u.closed {
		u.lock.Unlock()
		return
	}

	u.closed = true

	dataTracks := u.dataTracks
	u.dataTracks = make(map[uint16]types.DataTrack)
	u.lock.Unlock()

	for _, t := range dataTracks {
		t.Close(isExpectedToResume)

		u.params.Participant.GetParticipantListener().OnDataTrackUnpublished(u.params.Participant, t)
	}
	u.demandNotifyQueue.Stop()
}

func (u *UpDataTrackManager) AddPublishedDataTrack(dt types.DataTrack) livekit.RequestResponse_Reason {
	u.lock.Lock()
	reason := livekit.RequestResponse_OK
	switch {
	case u.closed:
		reason = livekit.RequestResponse_NOT_ALLOWED
	case u.dataTracks[dt.PubHandle()] != nil:
		reason = livekit.RequestResponse_DUPLICATE_HANDLE
	case !u.params.LimitConfig.CanAddDataTrack(len(u.dataTracks)):
		reason = livekit.RequestResponse_LIMIT_EXCEEDED
	default:
		for _, existing := range u.dataTracks {
			if existing.Name() == dt.Name() {
				reason = livekit.RequestResponse_DUPLICATE_NAME
				break
			}
		}
	}
	if reason != livekit.RequestResponse_OK {
		u.lock.Unlock()
		dt.Close(false)
		return reason
	}
	u.dataTracks[dt.PubHandle()] = dt
	u.lock.Unlock()

	u.params.Participant.GetParticipantListener().OnDataTrackPublished(u.params.Participant, dt)

	// Close/remove can race the notification. Ensure the final notification
	// removes the track even when publication completed after its close.
	u.lock.RLock()
	removed := u.dataTracks[dt.PubHandle()] != dt
	u.lock.RUnlock()
	if removed {
		u.params.Participant.GetParticipantListener().OnDataTrackUnpublished(u.params.Participant, dt)
	}
	return livekit.RequestResponse_OK
}

func (u *UpDataTrackManager) RemovePublishedDataTrack(dt types.DataTrack, isExpectedToResume bool) {
	var found bool
	pubHandle := dt.PubHandle()
	u.lock.Lock()
	if u.dataTracks[pubHandle] == dt {
		delete(u.dataTracks, pubHandle)
		found = true
	}
	u.lock.Unlock()

	if found {
		dt.Close(isExpectedToResume)

		u.params.Participant.GetParticipantListener().OnDataTrackUnpublished(u.params.Participant, dt)
	}
}

func (u *UpDataTrackManager) GetPublishedDataTracks() []types.DataTrack {
	u.lock.RLock()
	defer u.lock.RUnlock()

	return slices.Collect(maps.Values(u.dataTracks))
}

func (u *UpDataTrackManager) GetPublishedDataTrack(handle uint16) types.DataTrack {
	u.lock.RLock()
	defer u.lock.RUnlock()

	return u.dataTracks[handle]
}

func (u *UpDataTrackManager) HandleReceivedDataTrackMessage(data []byte, packet *datatrack.Packet, arrivalTime int64) {
	u.lock.RLock()
	dt := u.dataTracks[packet.Handle]
	u.lock.RUnlock()
	if dt == nil {
		return
	}

	dt.HandlePacket(data, packet, arrivalTime)
}

func (u *UpDataTrackManager) ToProto() []*livekit.DataTrackInfo {
	u.lock.RLock()
	defer u.lock.RUnlock()

	var dataTrackInfos []*livekit.DataTrackInfo
	for _, dt := range u.dataTracks {
		dataTrackInfos = append(dataTrackInfos, dt.ToProto())
	}

	return dataTrackInfos
}

// DemandNotifyQueue is shared by the published data tracks to notify demand changes.
// It starts on first use.
func (u *UpDataTrackManager) DemandNotifyQueue() *utils.OpsQueue {
	u.demandNotifyQueue.Start()
	return u.demandNotifyQueue
}

// ResendDataTrackDemand repeats each published data track's last reported demand.
func (u *UpDataTrackManager) ResendDataTrackDemand() {
	for _, dt := range u.GetPublishedDataTracks() {
		dt.ResendDemand()
	}
}

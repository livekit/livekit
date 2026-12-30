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

package rtc

import (
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

func newUpDataTrackManagerForTest() (*UpDataTrackManager, *typesfakes.FakeParticipant, *typesfakes.FakeParticipantListener) {
	listener := &typesfakes.FakeParticipantListener{}
	participant := &typesfakes.FakeParticipant{}
	participant.GetParticipantListenerReturns(listener)

	return NewUpDataTrackManager(UpDataTrackManagerParams{
		Logger:      logger.GetLogger(),
		Participant: participant,
	}), participant, listener
}

func newFakeDataTrackForTest(handle uint16) *typesfakes.FakeDataTrack {
	dt := &typesfakes.FakeDataTrack{}
	dt.PubHandleReturns(handle)
	// the manager rejects a second track with the same name
	dt.NameReturns(strconv.Itoa(int(handle)))
	return dt
}

func unpublishedDataTracks(listener *typesfakes.FakeParticipantListener, participant types.Participant, t *testing.T) []types.DataTrack {
	var tracks []types.DataTrack
	for i := range listener.OnDataTrackUnpublishedCallCount() {
		p, dt := listener.OnDataTrackUnpublishedArgsForCall(i)
		require.Equal(t, participant, p)
		tracks = append(tracks, dt)
	}
	return tracks
}

func TestUpDataTrackManagerClose(t *testing.T) {
	t.Run("reports each track unpublished once", func(t *testing.T) {
		u, participant, listener := newUpDataTrackManagerForTest()
		dt1 := newFakeDataTrackForTest(1)
		dt2 := newFakeDataTrackForTest(2)
		u.AddPublishedDataTrack(dt1)
		u.AddPublishedDataTrack(dt2)

		u.Close(false)

		require.ElementsMatch(t, []types.DataTrack{dt1, dt2}, unpublishedDataTracks(listener, participant, t))
		require.Equal(t, 1, dt1.CloseCallCount())
		require.Equal(t, 1, dt2.CloseCallCount())
		require.Empty(t, u.GetPublishedDataTracks())
	})

	t.Run("second close reports nothing", func(t *testing.T) {
		u, _, listener := newUpDataTrackManagerForTest()
		dt := newFakeDataTrackForTest(1)
		u.AddPublishedDataTrack(dt)

		u.Close(false)
		u.Close(false)

		require.Equal(t, 1, listener.OnDataTrackUnpublishedCallCount())
		require.Equal(t, 1, dt.CloseCallCount())
	})

	t.Run("track unpublished before close is not reported again", func(t *testing.T) {
		u, participant, listener := newUpDataTrackManagerForTest()
		dt1 := newFakeDataTrackForTest(1)
		dt2 := newFakeDataTrackForTest(2)
		u.AddPublishedDataTrack(dt1)
		u.AddPublishedDataTrack(dt2)

		u.RemovePublishedDataTrack(dt1, false)
		u.Close(false)

		require.Equal(t, []types.DataTrack{dt1, dt2}, unpublishedDataTracks(listener, participant, t))
		require.Equal(t, 1, dt1.CloseCallCount())
		require.Equal(t, 1, dt2.CloseCallCount())
	})

	t.Run("no tracks reports nothing", func(t *testing.T) {
		u, _, listener := newUpDataTrackManagerForTest()

		u.Close(false)

		require.Zero(t, listener.OnDataTrackUnpublishedCallCount())
	})
}

func TestUpDataTrackManagerDemand(t *testing.T) {
	u, _, _ := newUpDataTrackManagerForTest()

	var (
		lock     sync.Mutex
		reported []string
	)
	newTrack := func(handle uint16) *DataTrack {
		name := strconv.Itoa(int(handle))
		return NewDataTrack(
			DataTrackParams{
				Logger:              logger.GetLogger(),
				ParticipantID:       func() livekit.ParticipantID { return "pubID" },
				ParticipantIdentity: "pub",
				DemandNotifyQueue:   u.DemandNotifyQueue(),
				OnDemandChanged: func(hasSubscribers bool) {
					lock.Lock()
					reported = append(reported, name+":"+strconv.FormatBool(hasSubscribers))
					lock.Unlock()
				},
			},
			&livekit.DataTrackInfo{PubHandle: uint32(handle), Sid: "DTR_" + name, Name: name},
		)
	}
	requireReported := func(expected ...string) {
		require.Eventually(t, func() bool {
			lock.Lock()
			defer lock.Unlock()
			return slices.Equal(expected, reported)
		}, time.Second, 5*time.Millisecond)
	}

	dt1, dt2 := newTrack(1), newTrack(2)
	for _, dt := range []*DataTrack{dt1, dt2} {
		require.Equal(t, livekit.RequestResponse_OK, u.AddPublishedDataTrack(dt))
	}

	dt1.StartDemandUpdates()
	dt1.NotifySubscriptionNode("nodeB", true)
	dt2.StartDemandUpdates()
	requireReported("1:false", "1:true", "2:false")

	lock.Lock()
	reported = nil
	lock.Unlock()
	u.ResendDataTrackDemand()
	// the order across tracks is not defined
	require.Eventually(t, func() bool {
		lock.Lock()
		defer lock.Unlock()
		return len(reported) == 2 && slices.Contains(reported, "1:true") && slices.Contains(reported, "2:false")
	}, time.Second, 5*time.Millisecond)

	u.Close(false)
}

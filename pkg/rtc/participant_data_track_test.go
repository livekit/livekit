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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger/zaputil"
	"github.com/livekit/protocol/observability/roomobs"
)

func TestUnpublishDataTrackRejectsInvalidHandle(t *testing.T) {
	for _, test := range []struct {
		name   string
		handle uint32
	}{
		{name: "handle wraps to published track", handle: 65537},
		{name: "zero handle", handle: 0},
		{name: "first out-of-range handle", handle: 65536},
		{name: "maximum uint32 handle", handle: ^uint32(0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newParticipantForTest("test")
			p.params.EnableDataTracks = true
			sink := p.params.Sink.(*routingfakes.FakeMessageSink)

			p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: 1, Name: "test-track"})
			require.NotNil(t, p.UpDataTrackManager.GetPublishedDataTrack(1))
			require.Len(t, signalResponsesExceptDemand(sink), 1)

			p.HandleUnpublishDataTrackRequest(&livekit.UnpublishDataTrackRequest{PubHandle: test.handle})

			responses := signalResponsesExceptDemand(sink)
			require.Len(t, responses, 2)
			response := responses[1].GetRequestResponse()
			if assert.NotNil(t, response, "expected INVALID_HANDLE request response for handle %d", test.handle) {
				assert.Equal(t, livekit.RequestResponse_INVALID_HANDLE, response.Reason)
			}
			assert.NotNil(t, p.UpDataTrackManager.GetPublishedDataTrack(1), "published track must remain after handle %d", test.handle)
		})
	}
}

func TestPublishDataTrackRejectsInvalidHandle(t *testing.T) {
	for _, handle := range []uint32{0, 65536, 65537, ^uint32(0)} {
		t.Run(fmt.Sprint(handle), func(t *testing.T) {
			p := newParticipantForTest("test")
			p.params.EnableDataTracks = true
			sink := p.params.Sink.(*routingfakes.FakeMessageSink)

			p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: handle, Name: "test-track"})

			require.Equal(t, 1, sink.WriteMessageCallCount())
			response := lastRequestResponse(t, sink, 0)
			require.Equal(t, livekit.RequestResponse_INVALID_HANDLE, response.Reason)
			require.Empty(t, p.UpDataTrackManager.GetPublishedDataTracks())
		})
	}
}

func TestDataTrackValidHandles(t *testing.T) {
	for _, handle := range []uint32{1, 32768, 65535} {
		t.Run(fmt.Sprint(handle), func(t *testing.T) {
			p := newParticipantForTest("test")
			p.params.EnableDataTracks = true
			sink := p.params.Sink.(*routingfakes.FakeMessageSink)

			p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: handle, Name: "test-track"})

			require.NotNil(t, p.UpDataTrackManager.GetPublishedDataTrack(uint16(handle)))
			responses := signalResponsesExceptDemand(sink)
			require.Len(t, responses, 1)
			require.NotNil(t, responses[0].GetPublishDataTrackResponse())

			p.HandleUnpublishDataTrackRequest(&livekit.UnpublishDataTrackRequest{PubHandle: handle})

			require.Empty(t, p.UpDataTrackManager.GetPublishedDataTracks())
			responses = signalResponsesExceptDemand(sink)
			require.Len(t, responses, 2)
			require.NotNil(t, responses[1].GetUnpublishDataTrackResponse())
		})
	}
}

func TestDataTrackRemovedFromRoomWhenPublisherCloses(t *testing.T) {
	for _, test := range []struct {
		name  string
		close func(rm *Room, p *ParticipantImpl)
	}{
		{
			name: "room removes participant",
			close: func(rm *Room, p *ParticipantImpl) {
				rm.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonServiceRequestRemoveParticipant)
			},
		},
		{
			// as on a peer connection disconnect timeout or a full reconnect, the room removes
			// the participant after it is closed
			name: "participant closes itself",
			close: func(rm *Room, p *ParticipantImpl) {
				_ = p.Close(true, types.ParticipantCloseReasonPeerConnectionDisconnected, false)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rm := newRoomWithParticipants(t, testRoomOpts{num: 0})
			p := newParticipantForTest("pub")
			p.params.EnableDataTracks = true
			p.setListener(rm.LocalParticipantListener())
			require.NoError(t, rm.Join(p, nil, &ParticipantOptions{}, iceServersForRoom))

			p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: 1, Name: "test-track"})
			dt := p.UpDataTrackManager.GetPublishedDataTrack(1)
			require.NotNil(t, dt)
			require.NotNil(t, rm.trackManager.GetDataTrackInfo(dt.ID()))

			// subscribers learn of the removal through this notifier
			var removed atomic.Bool
			rm.trackManager.GetOrCreateTrackRemoveNotifier(dt.ID()).AddObserver("sub", func() {
				removed.Store(true)
			})

			test.close(rm, p)

			require.Eventually(t, func() bool { return rm.GetParticipant("pub") == nil }, 2*time.Second, 10*time.Millisecond)
			require.Nil(t, rm.trackManager.GetDataTrackInfo(dt.ID()), "data track left in the room")
			require.Eventually(t, removed.Load, 2*time.Second, 10*time.Millisecond, "subscribers not notified of the removal")
		})
	}
}

// signalResponsesExceptDemand returns the signal responses written to sink, without the
// data track demand updates, which are written asynchronously.
func signalResponsesExceptDemand(sink *routingfakes.FakeMessageSink) []*livekit.SignalResponse {
	var responses []*livekit.SignalResponse
	for i := range sink.WriteMessageCallCount() {
		res := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse)
		if res.GetDataTrackDemandUpdate() == nil {
			responses = append(responses, res)
		}
	}
	return responses
}

func dataTrackDemandUpdates(sink *routingfakes.FakeMessageSink) []*livekit.DataTrackDemandUpdate {
	var updates []*livekit.DataTrackDemandUpdate
	for i := range sink.WriteMessageCallCount() {
		if update := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse).GetDataTrackDemandUpdate(); update != nil {
			updates = append(updates, update)
		}
	}
	return updates
}

// A demand update written while a resumed signal connection waits for its handshake is
// dropped, so the connection repeats the demand once it opens.
func TestDataTrackDemandResentOnResume(t *testing.T) {
	p := newParticipantForTest("test")
	p.params.EnableDataTracks = true
	sink := p.params.Sink.(*routingfakes.FakeMessageSink)

	p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: 1, Name: "test-track"})
	require.Eventually(t, func() bool { return len(dataTrackDemandUpdates(sink)) == 1 }, time.Second, 10*time.Millisecond)
	require.False(t, dataTrackDemandUpdates(sink)[0].HasSubscribers)

	resumed := &routingfakes.FakeMessageSink{}
	p.SwapResponseSink(resumed, types.SignallingCloseReasonResume)
	require.True(t, p.signaller.HandshakePending())

	dt := p.UpDataTrackManager.GetPublishedDataTrack(1).(*DataTrack)
	dt.NotifySubscriptionNode("nodeB", true)
	// dropped: the resumed connection has not opened
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, dataTrackDemandUpdates(resumed))

	p.signaller.OpenHandshake()
	require.Eventually(t, func() bool {
		updates := dataTrackDemandUpdates(resumed)
		return len(updates) == 1 && updates[0].PubHandle == 1 && updates[0].HasSubscribers
	}, time.Second, 10*time.Millisecond)
}

func TestDataTrackTelemetry(t *testing.T) {
	for _, isExpectedToResume := range []bool{false, true} {
		t.Run(fmt.Sprintf("isExpectedToResume=%t", isExpectedToResume), func(t *testing.T) {
			p := newParticipantForTest("test")
			p.params.EnableDataTracks = true
			p.params.LoggerResolver = zaputil.NoOpDeferrer{}
			_, p.params.ReporterResolver = roomobs.DeferredParticipantReporter(roomobs.NewNoopProjectReporter())
			tl := p.GetTelemetryListener().(*typesfakes.FakeParticipantTelemetryListener)

			p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: 1, Name: "track1"})
			p.HandlePublishDataTrackRequest(&livekit.PublishDataTrackRequest{PubHandle: 2, Name: "track2"})
			require.Equal(t, 2, tl.OnTrackPublishedCallCount())
			dt := p.GetPublishedDataTrack(1)
			_, _, ti, _ := tl.OnTrackPublishedArgsForCall(0)
			require.Equal(t, livekit.TrackType_DATA, ti.Type)
			require.Equal(t, string(dt.ID()), ti.Sid)
			require.Equal(t, "track1", ti.Name)

			p.LeaveSession(nil)
			require.Equal(t, 2, tl.OnTrackUnpublishedCallCount())
			p.JoinSession(nil)
			require.Equal(t, 4, tl.OnTrackPublishedCallCount())

			// no event is sent for a data track that resumes on another node
			p.RemovePublishedDataTrack(dt, isExpectedToResume)
			_ = p.Close(false, types.ParticipantCloseReasonMigrationComplete, isExpectedToResume)
			require.Equal(t, 4, tl.OnTrackUnpublishedCallCount())
			for i := 2; i < 4; i++ {
				_, _, _, _, shouldSendEvent := tl.OnTrackUnpublishedArgsForCall(i)
				require.Equal(t, !isExpectedToResume, shouldSendEvent)
			}
		})
	}
}

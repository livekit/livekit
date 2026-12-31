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
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/auth/authfakes"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/webhook"

	"github.com/livekit/livekit-server/version"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/audio"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
	"github.com/livekit/livekit-server/pkg/testutils"
)

const (
	numParticipants     = 3
	defaultDelay        = 10 * time.Millisecond
	audioUpdateInterval = 25
)

func init() {
	// The logger retains this config and locks it on every component level
	// resolution, so it must not be DefaultConfig: NewConfig marshals that
	// global from the goroutines these tests spin up.
	loggingConf := config.LoggingConfig{PionLevel: config.DefaultConfig.Logging.PionLevel}
	config.InitLoggerFromConfig(&loggingConf)
	// Initialize logging before metrics start their background workers.
	prometheus.Init("test", livekit.NodeType_SERVER)
	roomUpdateInterval = defaultDelay
}

var iceServersForRoom = []*livekit.ICEServer{{Urls: []string{"stun:stun.l.google.com:19302"}}}

func TestJoinedState(t *testing.T) {
	t.Run("new room should return joinedAt 0", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 0})
		require.Equal(t, int64(0), rm.FirstJoinedAt())
		require.Equal(t, int64(0), rm.LastLeftAt())
	})

	t.Run("should be current time when a participant joins", func(t *testing.T) {
		s := time.Now().Unix()
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		require.LessOrEqual(t, s, rm.FirstJoinedAt())
		require.Equal(t, int64(0), rm.LastLeftAt())
	})

	t.Run("should be set when a participant leaves", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		p0 := rm.GetParticipants()[0]
		s := time.Now().Unix()
		rm.RemoveParticipant(p0.Identity(), p0.ID(), types.ParticipantCloseReasonClientRequestLeave)
		require.LessOrEqual(t, s, rm.LastLeftAt())
	})

	t.Run("LastLeftAt should be set when there are still participants in the room", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		p0 := rm.GetParticipants()[0]
		rm.RemoveParticipant(p0.Identity(), p0.ID(), types.ParticipantCloseReasonClientRequestLeave)
		require.Greater(t, rm.LastLeftAt(), int64(0))
	})
}

func TestRoomJoin(t *testing.T) {
	t.Run("joining returns existing participant data", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: numParticipants})
		pNew := NewMockParticipant("new", types.CurrentProtocol, false, false, rm.LocalParticipantListener())

		_ = rm.Join(pNew, nil, nil, iceServersForRoom)

		// expect new participant to get a JoinReply
		res := pNew.SendJoinResponseArgsForCall(0)
		require.Equal(t, livekit.RoomID(res.Room.Sid), rm.ID())
		require.Len(t, res.OtherParticipants, numParticipants)
		require.Len(t, rm.GetParticipants(), numParticipants+1)
		require.NotEmpty(t, res.IceServers)
	})

	t.Run("subscribe to existing channels upon join", func(t *testing.T) {
		numExisting := 3
		rm := newRoomWithParticipants(t, testRoomOpts{num: numExisting})
		lpl := rm.LocalParticipantListener()
		p := NewMockParticipant("new", types.CurrentProtocol, false, false, lpl)

		err := rm.Join(p, nil, &ParticipantOptions{AutoSubscribe: true}, iceServersForRoom)
		require.NoError(t, err)

		p.StateReturns(livekit.ParticipantInfo_ACTIVE)
		lpl.OnStateChange(p)

		// it should become a subscriber when connectivity changes
		numTracks := 0
		for _, op := range rm.GetParticipants() {
			if p == op {
				continue
			}

			numTracks += len(op.GetPublishedTracks())
		}
		require.Equal(t, numTracks, p.SubscribeToTrackCallCount())
	})

	t.Run("participant state change is broadcasted to others", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: numParticipants})
		var changedParticipant types.Participant
		rm.OnParticipantChanged(func(participant types.Participant) {
			changedParticipant = participant
		})
		participants := rm.GetParticipants()
		p := participants[0].(*typesfakes.FakeLocalParticipant)
		disconnectedParticipant := participants[1].(*typesfakes.FakeLocalParticipant)
		disconnectedParticipant.StateReturns(livekit.ParticipantInfo_DISCONNECTED)

		rm.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonClientRequestLeave)
		time.Sleep(defaultDelay)

		require.Equal(t, p, changedParticipant)

		numUpdates := 0
		for _, op := range participants {
			if op == p || op == disconnectedParticipant {
				require.Zero(t, p.SendParticipantUpdateCallCount())
				continue
			}
			fakeP := op.(*typesfakes.FakeLocalParticipant)
			require.Equal(t, 1, fakeP.SendParticipantUpdateCallCount())
			numUpdates += 1
		}
		require.Equal(t, numParticipants-2, numUpdates)
	})

	t.Run("cannot exceed max participants", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		rm.lock.Lock()
		rm.protoRoom.MaxParticipants = 1
		rm.lock.Unlock()
		p := NewMockParticipant("second", types.ProtocolVersion(0), false, false, rm.LocalParticipantListener())

		err := rm.Join(p, nil, nil, iceServersForRoom)
		require.Equal(t, ErrMaxParticipantsExceeded, err)
	})

	t.Run("rolls back participant state when SendJoinResponse fails", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 0})
		p := NewMockParticipant("failing", types.CurrentProtocol, false, false, rm.LocalParticipantListener())
		p.IsRecorderReturns(true)
		p.SendJoinResponseReturns(errors.New("signal write failed"))

		err := rm.Join(p, nil, &ParticipantOptions{AutoSubscribe: true}, iceServersForRoom)
		require.Error(t, err)
		require.Nil(t, rm.GetParticipant("failing"))
		require.Empty(t, rm.GetParticipants())
		require.False(t, rm.ToProto().ActiveRecording)
		require.Zero(t, rm.FirstJoinedAt())
		require.Zero(t, p.AddOnCloseCallCount())

		// subsequent join with the same identity succeeds without ErrAlreadyJoined
		pRetry := NewMockParticipant("failing", types.CurrentProtocol, false, false, rm.LocalParticipantListener())
		require.NoError(t, rm.Join(pRetry, nil, &ParticipantOptions{AutoSubscribe: true}, iceServersForRoom))
		require.Equal(t, pRetry, rm.GetParticipant("failing"))
	})
}

// various state changes to participant and that others are receiving update
func TestParticipantUpdate(t *testing.T) {
	tests := []struct {
		name         string
		sendToSender bool // should sender receive it
		action       func(p types.LocalParticipant)
	}{
		{
			"track mutes are sent to everyone",
			true,
			func(p types.LocalParticipant) {
				p.SetTrackMuted(&livekit.MuteTrackRequest{Muted: true}, false)
			},
		},
		{
			"track metadata updates are sent to everyone",
			true,
			func(p types.LocalParticipant) {
				p.SetMetadata("")
			},
		},
		{
			"track publishes are sent to existing participants",
			true,
			func(p types.LocalParticipant) {
				p.AddTrack(&livekit.AddTrackRequest{
					Type: livekit.TrackType_VIDEO,
				})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rm := newRoomWithParticipants(t, testRoomOpts{num: 3})
			// remember how many times send has been called for each
			callCounts := make(map[livekit.ParticipantID]int)
			for _, p := range rm.GetParticipants() {
				fp := p.(*typesfakes.FakeLocalParticipant)
				callCounts[p.ID()] = fp.SendParticipantUpdateCallCount()
			}

			sender := rm.GetParticipants()[0]
			test.action(sender)

			// go through the other participants, make sure they've received update
			for _, p := range rm.GetParticipants() {
				expected := callCounts[p.ID()]
				if p != sender || test.sendToSender {
					expected += 1
				}
				fp := p.(*typesfakes.FakeLocalParticipant)
				require.Equal(t, expected, fp.SendParticipantUpdateCallCount())
			}
		})
	}
}

func TestPushAndDequeueUpdates(t *testing.T) {
	identity := "test_user"
	publisher1v1 := &livekit.ParticipantInfo{
		Identity:    identity,
		Sid:         "1",
		IsPublisher: true,
		Version:     1,
		JoinedAt:    0,
	}
	publisher1v2 := &livekit.ParticipantInfo{
		Identity:    identity,
		Sid:         "1",
		IsPublisher: true,
		Version:     2,
		JoinedAt:    1,
	}
	publisher2 := &livekit.ParticipantInfo{
		Identity:    identity,
		Sid:         "2",
		IsPublisher: true,
		Version:     1,
		JoinedAt:    2,
	}
	subscriber1v1 := &livekit.ParticipantInfo{
		Identity: identity,
		Sid:      "1",
		Version:  1,
		JoinedAt: 0,
	}
	subscriber1v2 := &livekit.ParticipantInfo{
		Identity: identity,
		Sid:      "1",
		Version:  2,
		JoinedAt: 1,
	}

	requirePIEquals := func(t *testing.T, a, b *livekit.ParticipantInfo) {
		require.Equal(t, a.Sid, b.Sid)
		require.Equal(t, a.Identity, b.Identity)
		require.Equal(t, a.Version, b.Version)
	}
	testCases := []struct {
		name        string
		pi          *livekit.ParticipantInfo
		closeReason types.ParticipantCloseReason
		immediate   bool
		existing    *ParticipantUpdate
		expected    []*ParticipantUpdate
		validate    func(t *testing.T, rm *Room, updates []*ParticipantUpdate)
	}{
		{
			name:     "publisher updates are immediate",
			pi:       publisher1v1,
			expected: []*ParticipantUpdate{{ParticipantInfo: publisher1v1}},
		},
		{
			name: "subscriber updates are queued",
			pi:   subscriber1v1,
		},
		{
			name:     "last version is enqueued",
			pi:       subscriber1v2,
			existing: &ParticipantUpdate{ParticipantInfo: proto.CloneOf(subscriber1v1)}, // clone the existing value since it can be modified when setting to disconnected
			validate: func(t *testing.T, rm *Room, _ []*ParticipantUpdate) {
				queued := rm.batchedUpdates[livekit.ParticipantIdentity(identity)]
				require.NotNil(t, queued)
				requirePIEquals(t, subscriber1v2, queued.ParticipantInfo)
			},
		},
		{
			name:      "latest version when immediate",
			pi:        subscriber1v2,
			existing:  &ParticipantUpdate{ParticipantInfo: proto.CloneOf(subscriber1v1)},
			immediate: true,
			expected:  []*ParticipantUpdate{{ParticipantInfo: subscriber1v2}},
			validate: func(t *testing.T, rm *Room, _ []*ParticipantUpdate) {
				queued := rm.batchedUpdates[livekit.ParticipantIdentity(identity)]
				require.Nil(t, queued)
			},
		},
		{
			name:     "out of order updates are rejected",
			pi:       subscriber1v1,
			existing: &ParticipantUpdate{ParticipantInfo: proto.CloneOf(subscriber1v2)},
			validate: func(t *testing.T, rm *Room, updates []*ParticipantUpdate) {
				queued := rm.batchedUpdates[livekit.ParticipantIdentity(identity)]
				requirePIEquals(t, subscriber1v2, queued.ParticipantInfo)
			},
		},
		{
			name:        "sid change is broadcasted immediately with synthsized disconnect",
			pi:          publisher2,
			closeReason: types.ParticipantCloseReasonServiceRequestRemoveParticipant, // just to test if update contain the close reason
			existing:    &ParticipantUpdate{ParticipantInfo: proto.CloneOf(subscriber1v2), CloseReason: types.ParticipantCloseReasonStale},
			expected: []*ParticipantUpdate{
				{
					ParticipantInfo: &livekit.ParticipantInfo{
						Identity: identity,
						Sid:      "1",
						Version:  2,
						State:    livekit.ParticipantInfo_DISCONNECTED,
					},
					IsSynthesizedDisconnect: true,
					CloseReason:             types.ParticipantCloseReasonStale,
				},
				{ParticipantInfo: publisher2, CloseReason: types.ParticipantCloseReasonServiceRequestRemoveParticipant},
			},
		},
		{
			name:     "when switching to publisher, queue is cleared",
			pi:       publisher1v2,
			existing: &ParticipantUpdate{ParticipantInfo: proto.CloneOf(subscriber1v1)},
			expected: []*ParticipantUpdate{{ParticipantInfo: publisher1v2}},
			validate: func(t *testing.T, rm *Room, updates []*ParticipantUpdate) {
				require.Empty(t, rm.batchedUpdates)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
			if tc.existing != nil {
				rm.batchedUpdates[livekit.ParticipantIdentity(tc.existing.ParticipantInfo.Identity)] = tc.existing
			}
			rm.batchedUpdatesMu.Lock()
			updates := PushAndDequeueUpdates(
				tc.pi,
				tc.closeReason,
				tc.immediate,
				rm.GetParticipant(livekit.ParticipantIdentity(tc.pi.Identity)),
				rm.batchedUpdates,
			)
			rm.batchedUpdatesMu.Unlock()
			require.Equal(t, len(tc.expected), len(updates))
			for i, item := range tc.expected {
				requirePIEquals(t, item.ParticipantInfo, updates[i].ParticipantInfo)
				require.Equal(t, item.IsSynthesizedDisconnect, updates[i].IsSynthesizedDisconnect)
				require.Equal(t, item.CloseReason, updates[i].CloseReason)
			}

			if tc.validate != nil {
				tc.validate(t, rm, updates)
			}
		})
	}
}

func TestRoomClosure(t *testing.T) {
	t.Run("room closes after participant leaves", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		isClosed := false
		var closeReason types.RoomCloseReason
		rm.OnClose(func(reason types.RoomCloseReason) {
			isClosed = true
			closeReason = reason
		})
		p := rm.GetParticipants()[0]
		rm.lock.Lock()
		// allows immediate close after
		rm.protoRoom.EmptyTimeout = 0
		rm.lock.Unlock()
		rm.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonClientRequestLeave)

		time.Sleep(time.Duration(rm.ToProto().DepartureTimeout)*time.Second + defaultDelay)

		rm.CloseIfEmpty()
		require.Len(t, rm.GetParticipants(), 0)
		require.True(t, isClosed)
		require.Equal(t, types.RoomCloseReasonIdleTimeout, closeReason)

		require.Equal(t, ErrRoomClosed, rm.Join(p, nil, nil, iceServersForRoom))
	})

	// the idle check runs every second and can land while the last participant
	// is still closing, when the room is empty but its departure has not been
	// recorded yet
	closeDuringRemove := func(t *testing.T, priorDeparture bool) bool {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		var isClosed atomic.Bool
		rm.OnClose(func(types.RoomCloseReason) {
			isClosed.Store(true)
		})

		rm.lock.Lock()
		rm.protoRoom.DepartureTimeout = 20
		if priorDeparture {
			// someone left earlier in the session, so a departure is recorded
			rm.protoRoom.CreationTime = time.Now().Unix()
			rm.leftAt.Store(time.Now().Add(-time.Minute).Unix())
		} else {
			// older than the empty timeout, as a room in a call for a while is
			rm.protoRoom.CreationTime = time.Now().Add(-10 * time.Minute).Unix()
		}
		rm.lock.Unlock()

		p := rm.GetParticipants()[0].(*typesfakes.FakeLocalParticipant)
		closing := make(chan struct{})
		release := make(chan struct{})
		p.CloseStub = func(bool, types.ParticipantCloseReason, bool) error {
			close(closing)
			<-release
			return nil
		}

		go rm.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonClientRequestLeave)

		<-closing
		require.Empty(t, rm.GetParticipants())
		rm.CloseIfEmpty()
		close(release)

		return isClosed.Load()
	}

	t.Run("room does not close while the last participant is closing", func(t *testing.T) {
		require.False(t, closeDuringRemove(t, false))
	})

	t.Run("room does not close while the last participant is closing, after an earlier departure", func(t *testing.T) {
		require.False(t, closeDuringRemove(t, true))
	})

	t.Run("room does not close before empty timeout", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 0})
		isClosed := false
		var closeReason types.RoomCloseReason
		rm.OnClose(func(reason types.RoomCloseReason) {
			isClosed = true
			closeReason = reason
		})
		require.NotZero(t, rm.protoRoom.EmptyTimeout)
		rm.CloseIfEmpty()
		require.False(t, isClosed)
		require.Equal(t, types.RoomCloseReasonUnknown, closeReason)
	})

	t.Run("room closes after empty timeout", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 0})
		isClosed := false
		var closeReason types.RoomCloseReason
		rm.OnClose(func(reason types.RoomCloseReason) {
			isClosed = true
			closeReason = reason
		})
		rm.lock.Lock()
		rm.protoRoom.EmptyTimeout = 1
		rm.lock.Unlock()

		time.Sleep(1010 * time.Millisecond)
		rm.CloseIfEmpty()
		require.True(t, isClosed)
		require.Equal(t, types.RoomCloseReasonIdleTimeout, closeReason)
	})
}

func TestNewTrack(t *testing.T) {
	t.Run("new track should be added to ready participants", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 3})
		lpl := rm.LocalParticipantListener()

		participants := rm.GetParticipants()
		p0 := participants[0].(*typesfakes.FakeLocalParticipant)
		p0.StateReturns(livekit.ParticipantInfo_JOINED)
		p1 := participants[1].(*typesfakes.FakeLocalParticipant)
		p1.StateReturns(livekit.ParticipantInfo_ACTIVE)

		pub := participants[2].(*typesfakes.FakeLocalParticipant)

		// pub adds track
		track := NewMockTrack(livekit.TrackType_VIDEO, "webcam")
		lpl.OnTrackPublished(pub, track)

		// only p1 should've been subscribed to
		require.Equal(t, 0, p0.SubscribeToTrackCallCount())
		require.Equal(t, 1, p1.SubscribeToTrackCallCount())
	})

	// a one-shot signalling participant (WHIP) subscribes synchronously and the track
	// resolver takes the room lock again; holding it across SubscribeToTrack deadlocks
	// the room as soon as a writer queues in between
	t.Run("subscribes without holding the room lock", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 3})
		lpl := rm.LocalParticipantListener()

		noAutoSub := NewMockParticipant("noAutoSub", types.CurrentProtocol, false, true, lpl)
		require.NoError(t, rm.Join(noAutoSub, nil, &ParticipantOptions{AutoSubscribe: false}, iceServersForRoom))
		noAutoSub.StateReturns(livekit.ParticipantInfo_ACTIVE)

		pub := rm.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
		subs := []*typesfakes.FakeLocalParticipant{
			rm.GetParticipant("p1").(*typesfakes.FakeLocalParticipant),
			rm.GetParticipant("p2").(*typesfakes.FakeLocalParticipant),
		}
		var blocked atomic.Int32
		for _, p := range rm.GetParticipants() {
			p.(*typesfakes.FakeLocalParticipant).SubscribeToTrackCalls(func(livekit.TrackID, bool) {
				// a writer has to get through while the subscribe runs
				acquired := make(chan struct{})
				go func() {
					rm.lock.Lock()
					close(acquired)
					rm.lock.Unlock()
				}()
				select {
				case <-acquired:
				case <-time.After(time.Second):
					blocked.Inc()
				}
			})
		}

		track := NewMockTrack(livekit.TrackType_VIDEO, "webcam")
		lpl.OnTrackPublished(pub, track)

		for _, sub := range subs {
			require.Equal(t, 1, sub.SubscribeToTrackCallCount())
		}
		require.Equal(t, 0, pub.SubscribeToTrackCallCount())
		require.Equal(t, 0, noAutoSub.SubscribeToTrackCallCount())
		require.Zero(t, blocked.Load(), "SubscribeToTrack called with the room lock held")
	})
}

func TestActiveSpeakers(t *testing.T) {
	t.Parallel()
	getActiveSpeakerUpdates := func(p *typesfakes.FakeLocalParticipant) [][]*livekit.SpeakerInfo {
		var updates [][]*livekit.SpeakerInfo
		numCalls := p.SendSpeakerUpdateCallCount()
		for i := range numCalls {
			infos, _ := p.SendSpeakerUpdateArgsForCall(i)
			updates = append(updates, infos)
		}
		return updates
	}

	audioUpdateDuration := (audioUpdateInterval + 10) * time.Millisecond
	t.Run("participant should not be getting audio updates (protocol 2)", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1, protocol: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)
		p := rm.GetParticipants()[0].(*typesfakes.FakeLocalParticipant)
		require.Empty(t, rm.GetActiveSpeakers())

		time.Sleep(audioUpdateDuration)

		updates := getActiveSpeakerUpdates(p)
		require.Empty(t, updates)
	})

	t.Run("speakers should be sorted by loudness", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)
		participants := rm.GetParticipants()
		p := participants[0].(*typesfakes.FakeLocalParticipant)
		p2 := participants[1].(*typesfakes.FakeLocalParticipant)
		p.GetAudioLevelReturns(20, true)
		p2.GetAudioLevelReturns(10, true)

		speakers := rm.GetActiveSpeakers()
		require.Len(t, speakers, 2)
		require.Equal(t, string(p.ID()), speakers[0].Sid)
		require.Equal(t, string(p2.ID()), speakers[1].Sid)
	})

	t.Run("participants are getting audio updates (protocol 3+)", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2, protocol: 3})
		defer rm.Close(types.RoomCloseReasonUnknown)
		participants := rm.GetParticipants()
		p := participants[0].(*typesfakes.FakeLocalParticipant)
		time.Sleep(time.Millisecond) // let the first update cycle run
		p.GetAudioLevelReturns(30, true)

		speakers := rm.GetActiveSpeakers()
		require.NotEmpty(t, speakers)
		require.Equal(t, string(p.ID()), speakers[0].Sid)

		testutils.WithTimeout(t, func() string {
			for _, op := range participants {
				op := op.(*typesfakes.FakeLocalParticipant)
				updates := getActiveSpeakerUpdates(op)
				if len(updates) == 0 {
					return fmt.Sprintf("%s did not get any audio updates", op.Identity())
				}
			}
			return ""
		})

		// no longer speaking, send update with empty items
		p.GetAudioLevelReturns(127, false)

		testutils.WithTimeout(t, func() string {
			updates := getActiveSpeakerUpdates(p)
			lastUpdate := updates[len(updates)-1]
			if len(lastUpdate) == 0 {
				return "did not get updates of speaker going quiet"
			}
			if lastUpdate[0].Active {
				return "speaker should not have been active"
			}
			return ""
		})
	})

	t.Run("audio level is smoothed", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2, protocol: 3, audioSmoothIntervals: 3})
		defer rm.Close(types.RoomCloseReasonUnknown)

		participants := rm.GetParticipants()
		p := participants[0].(*typesfakes.FakeLocalParticipant)
		op := participants[1].(*typesfakes.FakeLocalParticipant)
		p.GetAudioLevelReturns(30, true)
		convertedLevel := float32(audio.ConvertAudioLevel(30))

		testutils.WithTimeout(t, func() string {
			updates := getActiveSpeakerUpdates(op)
			if len(updates) == 0 {
				return "no speaker updates received"
			}
			lastSpeakers := updates[len(updates)-1]
			if len(lastSpeakers) == 0 {
				return "no speakers in the update"
			}
			if lastSpeakers[0].Level > convertedLevel {
				return ""
			}
			return "level mismatch"
		})

		testutils.WithTimeout(t, func() string {
			updates := getActiveSpeakerUpdates(op)
			if len(updates) == 0 {
				return "no updates received"
			}
			lastSpeakers := updates[len(updates)-1]
			if len(lastSpeakers) == 0 {
				return "no speakers found"
			}
			if lastSpeakers[0].Level > convertedLevel {
				return ""
			}
			return "did not match expected levels"
		})

		p.GetAudioLevelReturns(127, false)
		testutils.WithTimeout(t, func() string {
			updates := getActiveSpeakerUpdates(op)
			if len(updates) == 0 {
				return "no speaker updates received"
			}
			lastSpeakers := updates[len(updates)-1]
			if len(lastSpeakers) == 1 && !lastSpeakers[0].Active {
				return ""
			}
			return "speakers didn't go back to zero"
		})
	})
}

func TestDataChannel(t *testing.T) {
	t.Parallel()

	const (
		curAPI = iota
		legacySID
		legacyIdentity
	)
	modes := []int{
		curAPI, legacySID, legacyIdentity,
	}
	modeNames := []string{
		"cur", "legacy sid", "legacy identity",
	}

	setSource := func(mode int, dp *livekit.DataPacket, p types.LocalParticipant) {
		switch mode {
		case curAPI:
			dp.ParticipantIdentity = string(p.Identity())
		case legacySID:
			dp.GetUser().ParticipantSid = string(p.ID())
		case legacyIdentity:
			dp.GetUser().ParticipantIdentity = string(p.Identity())
		}
	}
	setDest := func(mode int, dp *livekit.DataPacket, p types.LocalParticipant) {
		switch mode {
		case curAPI:
			dp.DestinationIdentities = []string{string(p.Identity())}
		case legacySID:
			dp.GetUser().DestinationSids = []string{string(p.ID())}
		case legacyIdentity:
			dp.GetUser().DestinationIdentities = []string{string(p.Identity())}
		}
	}

	t.Run("participants should receive data", func(t *testing.T) {
		for _, mode := range modes {
			mode := mode
			t.Run(modeNames[mode], func(t *testing.T) {
				rm := newRoomWithParticipants(t, testRoomOpts{num: 3})
				defer rm.Close(types.RoomCloseReasonUnknown)

				lpl := rm.LocalParticipantListener()

				participants := rm.GetParticipants()
				p := participants[0].(*typesfakes.FakeLocalParticipant)

				packet := &livekit.DataPacket{
					Kind: livekit.DataPacket_RELIABLE,
					Value: &livekit.DataPacket_User{
						User: &livekit.UserPacket{
							Payload: []byte("message.."),
						},
					},
				}
				setSource(mode, packet, p)

				packetExp := proto.CloneOf(packet)
				if mode != legacySID {
					packetExp.ParticipantIdentity = string(p.Identity())
					packetExp.GetUser().ParticipantIdentity = string(p.Identity())
				}

				encoded, _ := proto.Marshal(packetExp)
				lpl.OnDataMessage(p, packet.Kind, packet)

				// ensure everyone has received the packet
				for _, op := range participants {
					fp := op.(*typesfakes.FakeLocalParticipant)
					if fp == p {
						require.Zero(t, fp.SendDataMessageCallCount())
						continue
					}
					require.Equal(t, 1, fp.SendDataMessageCallCount())
					_, got, _, _ := fp.SendDataMessageArgsForCall(0)
					require.Equal(t, encoded, got)
				}
			})
		}
	})

	t.Run("only one participant should receive the data", func(t *testing.T) {
		for _, mode := range modes {
			mode := mode
			t.Run(modeNames[mode], func(t *testing.T) {
				rm := newRoomWithParticipants(t, testRoomOpts{num: 4})
				defer rm.Close(types.RoomCloseReasonUnknown)

				lpl := rm.LocalParticipantListener()

				participants := rm.GetParticipants()
				p := participants[0].(*typesfakes.FakeLocalParticipant)
				p1 := participants[1].(*typesfakes.FakeLocalParticipant)

				packet := &livekit.DataPacket{
					Kind: livekit.DataPacket_RELIABLE,
					Value: &livekit.DataPacket_User{
						User: &livekit.UserPacket{
							Payload: []byte("message to p1.."),
						},
					},
				}
				setSource(mode, packet, p)
				setDest(mode, packet, p1)

				packetExp := proto.CloneOf(packet)
				if mode != legacySID {
					packetExp.ParticipantIdentity = string(p.Identity())
					packetExp.GetUser().ParticipantIdentity = string(p.Identity())
					packetExp.DestinationIdentities = []string{string(p1.Identity())}
					packetExp.GetUser().DestinationIdentities = []string{string(p1.Identity())}
				}

				encoded, _ := proto.Marshal(packetExp)
				lpl.OnDataMessage(p, packet.Kind, packet)

				// only p1 should receive the data
				for _, op := range participants {
					fp := op.(*typesfakes.FakeLocalParticipant)
					if fp != p1 {
						require.Zero(t, fp.SendDataMessageCallCount())
					}
				}
				require.Equal(t, 1, p1.SendDataMessageCallCount())
				_, got, _, _ := p1.SendDataMessageArgsForCall(0)
				require.Equal(t, encoded, got)
			})
		}
	})

	t.Run("unlabeled broadcast without source", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)

		BroadcastDataMessageForRoom(rm, nil, []byte("relayed"), rm.logger)

		for _, op := range rm.GetParticipants() {
			fp := op.(*typesfakes.FakeLocalParticipant)
			require.Equal(t, 1, fp.SendDataMessageUnlabeledCallCount())
			got, _, sender := fp.SendDataMessageUnlabeledArgsForCall(0)
			require.Equal(t, []byte("relayed"), got)
			require.Empty(t, sender)
		}
	})

	t.Run("unlabeled broadcast from a remote identity", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)

		BroadcastDataMessageForRoomFrom(rm, "", "remote", []byte("relayed"), rm.logger)

		for _, op := range rm.GetParticipants() {
			fp := op.(*typesfakes.FakeLocalParticipant)
			require.Equal(t, 1, fp.SendDataMessageUnlabeledCallCount())
			got, _, sender := fp.SendDataMessageUnlabeledArgsForCall(0)
			require.Equal(t, []byte("relayed"), got)
			require.Equal(t, livekit.ParticipantIdentity("remote"), sender)
		}
	})

	t.Run("unlabeled broadcast from a local id skips the source", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)

		participants := rm.GetParticipants()
		p := participants[0].(*typesfakes.FakeLocalParticipant)
		BroadcastDataMessageForRoomFrom(rm, p.ID(), p.Identity(), []byte("local"), rm.logger)

		require.Zero(t, p.SendDataMessageUnlabeledCallCount())
		for _, op := range participants[1:] {
			fp := op.(*typesfakes.FakeLocalParticipant)
			require.Equal(t, 1, fp.SendDataMessageUnlabeledCallCount())
			_, _, sender := fp.SendDataMessageUnlabeledArgsForCall(0)
			require.Equal(t, p.Identity(), sender)
		}
	})

	t.Run("publishing disallowed", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)

		participants := rm.GetParticipants()
		p := participants[0].(*typesfakes.FakeLocalParticipant)
		p.CanPublishDataReturns(false)

		packet := livekit.DataPacket{
			Kind: livekit.DataPacket_RELIABLE,
			Value: &livekit.DataPacket_User{
				User: &livekit.UserPacket{
					Payload: []byte{},
				},
			},
		}
		if p.CanPublishData() {
			lpl := rm.LocalParticipantListener()
			lpl.OnDataMessage(p, packet.Kind, &packet)
		}

		// no one should've been sent packet
		for _, op := range participants {
			fp := op.(*typesfakes.FakeLocalParticipant)
			require.Zero(t, fp.SendDataMessageCallCount())
		}
	})
}

func TestBroadcastSkipsParticipantsTheReceiveFilterDenies(t *testing.T) {
	t.Parallel()

	rm := newRoomWithParticipants(t, testRoomOpts{num: 3})
	sender := rm.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
	allowed := rm.GetParticipant("p1").(*typesfakes.FakeLocalParticipant)
	denied := rm.GetParticipant("p2").(*typesfakes.FakeLocalParticipant)
	denied.CanReceiveDataPacketReturns(false)

	BroadcastDataPacketForRoom(rm, sender, livekit.DataPacket_RELIABLE, &livekit.DataPacket{
		Value: &livekit.DataPacket_ChatMessage{ChatMessage: &livekit.ChatMessage{Message: "hi"}},
	}, rm.logger)
	BroadcastMetricsForRoom(rm, sender, &livekit.DataPacket{
		Value: &livekit.DataPacket_Metrics{Metrics: &livekit.MetricsBatch{}},
	}, rm.logger)

	require.Equal(t, 1, allowed.SendDataMessageCallCount())
	require.Equal(t, 1, allowed.HandleMetricsCallCount())
	require.Zero(t, denied.SendDataMessageCallCount())
	require.Zero(t, denied.HandleMetricsCallCount())
}

func TestJoiningReplayCachesThePacketLiveReceiversGet(t *testing.T) {
	t.Parallel()

	rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
	sender := rm.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
	rm.onDataMessage(sender, livekit.DataPacket_RELIABLE, &livekit.DataPacket{
		Sequence: 1,
		Value: &livekit.DataPacket_User{User: &livekit.UserPacket{
			ParticipantIdentity:   "p0",
			DestinationIdentities: []string{"p1"},
		}},
	})

	cached := rm.GetCachedReliableDataMessage(map[livekit.ParticipantID]uint32{sender.ID(): 0})
	require.Len(t, cached, 1)
	require.Equal(t, []livekit.ParticipantIdentity{"p1"}, cached[0].DestIdentities)
	var dp livekit.DataPacket
	require.NoError(t, proto.Unmarshal(cached[0].Data, &dp))
	require.Equal(t, livekit.DataPacket_RELIABLE, dp.Kind)
	require.Equal(t, "p0", dp.ParticipantIdentity)
	require.Equal(t, []string{"p1"}, dp.DestinationIdentities)
}

func TestHiddenParticipants(t *testing.T) {
	t.Run("other participants don't receive hidden updates", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2, numHidden: 1})
		defer rm.Close(types.RoomCloseReasonUnknown)

		pNew := NewMockParticipant("new", types.CurrentProtocol, false, false, rm.LocalParticipantListener())
		rm.Join(pNew, nil, nil, iceServersForRoom)

		// expect new participant to get a JoinReply
		res := pNew.SendJoinResponseArgsForCall(0)
		require.Equal(t, livekit.RoomID(res.Room.Sid), rm.ID())
		require.Len(t, res.OtherParticipants, 2)
		require.Len(t, rm.GetParticipants(), 4)
		require.NotEmpty(t, res.IceServers)
		require.Equal(t, "testregion", res.ServerInfo.Region)
	})

	t.Run("hidden participant subscribes to tracks", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		lpl := rm.LocalParticipantListener()
		hidden := NewMockParticipant("hidden", types.CurrentProtocol, true, false, lpl)

		err := rm.Join(hidden, nil, &ParticipantOptions{AutoSubscribe: true}, iceServersForRoom)
		require.NoError(t, err)

		hidden.StateReturns(livekit.ParticipantInfo_ACTIVE)
		lpl.OnStateChange(hidden)

		require.Eventually(t, func() bool { return hidden.SubscribeToTrackCallCount() == 2 }, 5*time.Second, 10*time.Millisecond)
	})
}

func TestRoomUpdate(t *testing.T) {
	t.Run("updates are sent when participant joined", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		defer rm.Close(types.RoomCloseReasonUnknown)

		p1 := rm.GetParticipants()[0].(*typesfakes.FakeLocalParticipant)
		require.Equal(t, 0, p1.SendRoomUpdateCallCount())

		p2 := NewMockParticipant("p2", types.CurrentProtocol, false, false, rm.LocalParticipantListener())
		require.NoError(t, rm.Join(p2, nil, nil, iceServersForRoom))

		// Wait for the asynchronous room-update callback.
		require.Eventually(t, func() bool {
			return p1.SendRoomUpdateCallCount() >= 1
		}, time.Second, time.Millisecond)
		require.EqualValues(t, 2, p1.SendRoomUpdateArgsForCall(p1.SendRoomUpdateCallCount()-1).NumParticipants)
	})

	t.Run("participants should receive metadata update", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
		defer rm.Close(types.RoomCloseReasonUnknown)

		rm.SetMetadata("test metadata...")

		// callbacks are updated from goroutine
		time.Sleep(2 * defaultDelay)

		for _, op := range rm.GetParticipants() {
			fp := op.(*typesfakes.FakeLocalParticipant)
			// room updates are now sent for both participant joining and room metadata
			require.GreaterOrEqual(t, fp.SendRoomUpdateCallCount(), 1)
		}
	})
}

type testRoomOpts struct {
	num                  int
	numHidden            int
	protocol             types.ProtocolVersion
	audioSmoothIntervals uint32
}

func newRoomWithParticipants(t *testing.T, opts testRoomOpts) *Room {
	kp := &authfakes.FakeKeyProvider{}
	kp.GetSecretReturns("testkey")

	n, err := webhook.NewDefaultNotifier(webhook.DefaultWebHookConfig, kp)
	require.NoError(t, err)

	rm := NewRoom(
		&livekit.Room{Name: "room"},
		nil,
		WebRTCConfig{},
		config.RoomConfig{
			EmptyTimeout:     5 * 60,
			DepartureTimeout: 1,
		},
		config.DefaultConfig.Limit,
		&sfu.AudioConfig{
			AudioLevelConfig: audio.AudioLevelConfig{
				UpdateInterval:  audioUpdateInterval,
				SmoothIntervals: opts.audioSmoothIntervals,
			},
		},
		&livekit.ServerInfo{
			Edition:  livekit.ServerInfo_Standard,
			Version:  version.Version,
			Protocol: types.CurrentProtocol,
			NodeId:   "testnode",
			Region:   "testregion",
		},
		telemetry.NewTelemetryService(n, &telemetryfakes.FakeAnalyticsService{}),
		nil, nil, nil,
	)
	t.Cleanup(func() { rm.Close(types.RoomCloseReasonUnknown) })
	for i := 0; i < opts.num+opts.numHidden; i++ {
		identity := livekit.ParticipantIdentity(fmt.Sprintf("p%d", i))
		participant := NewMockParticipant(identity, opts.protocol, i >= opts.num, true, rm.LocalParticipantListener())
		err := rm.Join(participant, nil, &ParticipantOptions{AutoSubscribe: true}, iceServersForRoom)
		require.NoError(t, err)
		participant.StateReturns(livekit.ParticipantInfo_ACTIVE)
		participant.IsReadyReturns(true)
		// each participant has a track
		participant.GetPublishedTracksReturns([]types.MediaTrack{
			&typesfakes.FakeMediaTrack{},
		})
	}
	return rm
}

const parkedReaderDeadline = 5 * time.Second

// a reader parked in RLock has wait reason RWMutex.RLock in its runtime.Stack header, also
// under CI's deadlock wrapper; the match omits the package so CI's rewrite cannot edit it
func waitForParkedReader(t *testing.T, frame string) {
	deadline := time.Now().Add(parkedReaderDeadline)
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		for n == len(buf) {
			buf = make([]byte, 2*len(buf))
			n = runtime.Stack(buf, true)
		}
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			header, _, _ := strings.Cut(g, "\n")
			if strings.Contains(header, "RWMutex.RLock]") && strings.Contains(g, frame) {
				return
			}
		}
		require.Less(t, time.Now(), deadline, "no goroutine parked in RLock under %s", frame)
		runtime.Gosched()
	}
}

func TestSyncStateWhileTrackMovesToPublished(t *testing.T) {
	const cid = "C"
	p := newParticipantForTest("test")
	p.AddTrack(&livekit.AddTrackRequest{Cid: cid, Name: "mic", Type: livekit.TrackType_AUDIO})
	sid := p.pendingTracks[cid].trackInfos[0].Sid

	// the mover takes pendingTracksLock, then parks in AddPublishedTrack on the lock held here
	p.UpTrackManager.lock.Lock()
	release := sync.OnceFunc(p.UpTrackManager.lock.Unlock)
	defer release()
	var wg sync.WaitGroup
	wg.Go(func() {
		p.pendingTracksLock.Lock()
		defer p.pendingTracksLock.Unlock()
		signalCid, ti, _, _, _ := p.getPendingTrack(cid, livekit.TrackType_AUDIO, true)
		p.addMediaTrack(signalCid, ti)
	})
	deadline := time.Now().Add(parkedReaderDeadline)
	for p.pendingTracksLock.RWMutex.TryRLock() {
		p.pendingTracksLock.RWMutex.RUnlock()
		require.Less(t, time.Now(), deadline, "move never took pendingTracksLock")
		runtime.Gosched()
	}

	wg.Go(func() {
		(&Room{}).onSyncState(p, &livekit.SyncState{
			PublishTracks: []*livekit.TrackPublishedResponse{{Track: &livekit.TrackInfo{Sid: sid}}},
		})
	})
	waitForParkedReader(t, "(*Room).onSyncState")
	release()
	wg.Wait()
	require.False(t, p.IsClosed(), "resume forced a full reconnect for a track that moved to published")
}

func TestParticipantEgressGuardOnRemove(t *testing.T) {
	setGuards := func(rm *Room, identity livekit.ParticipantIdentity) {
		rm.lock.Lock()
		rm.hasPublished[identity] = true
		rm.launchedParticipantEgress[identity] = true
		rm.lock.Unlock()
	}

	t.Run("duplicate identity eviction keeps the egress guard and clears the publish guard", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		p := rm.GetParticipants()[0]
		setGuards(rm, p.Identity())

		rm.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonDuplicateIdentity)

		rm.lock.RLock()
		defer rm.lock.RUnlock()
		require.True(t, rm.launchedParticipantEgress[p.Identity()])
		require.False(t, rm.hasPublished[p.Identity()])
	})

	t.Run("a normal leave clears both guards", func(t *testing.T) {
		rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
		p := rm.GetParticipants()[0]
		setGuards(rm, p.Identity())

		rm.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonClientRequestLeave)

		rm.lock.RLock()
		defer rm.lock.RUnlock()
		require.False(t, rm.launchedParticipantEgress[p.Identity()])
		require.False(t, rm.hasPublished[p.Identity()])
	})
}

func TestSimulateSwitchCandidateProtocolKeepsConfig(t *testing.T) {
	rm := newRoomWithParticipants(t, testRoomOpts{num: 1})
	p := rm.GetParticipants()[0].(*typesfakes.FakeLocalParticipant)

	require.NoError(t, rm.onSimulateScenario(p, &livekit.SimulateScenario{
		Scenario: &livekit.SimulateScenario_SwitchCandidateProtocol{SwitchCandidateProtocol: livekit.CandidateProtocol_TLS},
	}))

	// the client rejoins after the simulate, so the config must be reported for that join
	require.Equal(t, 1, p.SimulateICEFallbackCallCount())
	iceConfig := p.SimulateICEFallbackArgsForCall(0)
	require.Equal(t, livekit.ICECandidateType_ICT_TLS, iceConfig.PreferenceSubscriber)
	require.Equal(t, livekit.ICECandidateType_ICT_TLS, iceConfig.PreferencePublisher)
}

func TestResumeUsesFallbackLearnedOnReconnect(t *testing.T) {
	const (
		none = livekit.ICECandidateType_ICT_NONE
		tcp  = livekit.ICECandidateType_ICT_TCP
		tls  = livekit.ICECandidateType_ICT_TLS
	)
	cases := []struct {
		name string
		// connection type of the pair that failed right after it connected
		failed      types.ICEConnectionType
		tcpListener bool
		turns       bool
		// the server saw the failure and chose the fallback before the client resumed
		serverSawFailure bool
		expected         livekit.ICECandidateType
	}{
		{"TCP failure reported by the client", types.ICEConnectionTypeTCP, true, true, false, tls},
		{"UDP failure reported by the client", types.ICEConnectionTypeUDP, true, true, false, tcp},
		{"UDP failure reported by the client, no ICE/TCP", types.ICEConnectionTypeUDP, false, true, false, tls},
		{"UDP failure reported by the client, no ICE/TCP, no TURN/TLS", types.ICEConnectionTypeUDP, false, false, false, none},
		{"UDP failure seen by the server before the resume", types.ICEConnectionTypeUDP, true, true, true, tcp},
		{"UDP failure seen by the server before the resume, no ICE/TCP", types.ICEConnectionTypeUDP, false, true, true, tls},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			room := newRoomWithParticipants(t, testRoomOpts{})
			p := newParticipantForTestWithOpts("resumer", &participantOpts{
				protocolVersion: 17,
				clientInfo:      &livekit.ClientInfo{Sdk: livekit.ClientInfo_JS, Version: "2.15.2"},
			})
			t.Cleanup(func() { p.Close(false, types.ParticipantCloseReasonNone, false) })

			tm := p.TransportManager
			tm.params.AllowTCPFallback = true
			tm.params.TURNSEnabled = c.turns
			if c.tcpListener {
				tm.params.Config.TCPMuxListener = &net.TCPListener{}
			}
			for _, pc := range []*PCTransport{tm.publisher, tm.subscriber} {
				pc.connectionDetails.Type = c.failed
			}
			tm.subscriber.iceFirstConnectedAt = time.Now()
			p.UpdateLastSeenSignal()

			// resolves the config like the room manager: the learned fallback, else no preference
			var learned *livekit.ICEConfig
			p.OnICEConfigChanged(func(_ types.LocalParticipant, iceConfig *livekit.ICEConfig) { learned = iceConfig })
			tlsServers := []*livekit.ICEServer{{Urls: []string{"turns:turn.example.com:443?transport=tcp"}}}
			resolveICE := func() (*livekit.ICEConfig, []*livekit.ICEServer) {
				iceConfig := &livekit.ICEConfig{}
				if learned != nil {
					iceConfig = learned
				}
				p.SetICEConfig(iceConfig)
				if iceConfig.PreferenceSubscriber == tls {
					return iceConfig, tlsServers
				}
				return iceConfig, iceServersForRoom
			}

			if c.serverSawFailure {
				tm.handleConnectionFailed(true, c.failed)
				require.Equal(t, c.expected, learned.GetPreferenceSubscriber())
			}
			// the previous signal connection closed before the client resumed
			p.SetSignalSourceValid(false)

			sink := &routingfakes.FakeMessageSink{}
			require.NoError(t, room.ResumeParticipant(p, &routingfakes.FakeMessageSource{}, sink, resolveICE, livekit.ReconnectReason_RR_SUBSCRIBER_FAILED, 0))

			var res *livekit.ReconnectResponse
			for i := range sink.WriteMessageCallCount() {
				if r := sink.WriteMessageArgsForCall(i).(*livekit.SignalResponse).GetReconnect(); r != nil {
					res = r
					break
				}
			}
			require.NotNil(t, res)
			if c.expected == tls {
				require.Equal(t, livekit.ClientConfigSetting_ENABLED, res.GetClientConfiguration().GetForceRelay())
				require.Equal(t, tlsServers, res.IceServers)
			} else {
				require.Equal(t, livekit.ClientConfigSetting_UNSET, res.GetClientConfiguration().GetForceRelay())
				require.Equal(t, iceServersForRoom, res.IceServers)
			}
			require.Equal(t, c.expected, p.GetICEConfig().GetPreferenceSubscriber())

			// the publisher has the pair from before the resume, a late failure of it keeps the fallback
			tm.handleConnectionFailed(true, c.failed)
			require.Equal(t, c.expected, p.GetICEConfig().GetPreferenceSubscriber())
			require.Equal(t, c.expected, learned.GetPreferenceSubscriber())
		})
	}
}

func TestSimulatedSpeakerUpdateBound(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{num: 1})
	p := room.GetParticipants()[0]
	pending := func() int {
		room.simulationLock.Lock()
		defer room.simulationLock.Unlock()
		return len(room.simulatedSpeakerUpdates)
	}

	require.Error(t, room.onSimulateScenario(p, &livekit.SimulateScenario{Scenario: &livekit.SimulateScenario_SpeakerUpdate{SpeakerUpdate: 2147483647}}))
	for i := 0; i < 100; i++ {
		require.NoError(t, room.onSimulateScenario(p, &livekit.SimulateScenario{Scenario: &livekit.SimulateScenario_SpeakerUpdate{SpeakerUpdate: 1}}))
	}
	require.Equal(t, 1, pending())
	require.Eventually(t, func() bool { return pending() == 0 }, 3*time.Second, 50*time.Millisecond)
}

func TestClosedTrackNotRegistered(t *testing.T) {
	manager := NewRoomTrackManager(logger.GetLogger())
	track := NewMockTrack(livekit.TrackType_AUDIO, "mic")
	manager.AddTrack(track, "publisher", "pubID")
	require.Empty(t, manager.tracks)
	track.IsOpenReturnsOnCall(1, true)
	track.IsOpenReturnsOnCall(2, false)
	manager.AddTrack(track, "publisher", "pubID")
	require.Empty(t, manager.tracks)
}

func TestPublisherUpdatesThrottled(t *testing.T) {
	rm := newRoomWithParticipants(t, testRoomOpts{num: 2})
	pub := rm.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
	sub := rm.GetParticipant("p1").(*typesfakes.FakeLocalParticipant)
	time.Sleep(2 * publisherUpdateInterval)
	base := sub.SendParticipantUpdateCallCount()

	// first update is sent right away, the rest are coalesced into one
	for range 3 {
		rm.broadcastParticipantState(pub, broadcastOptions{skipSource: true})
	}
	require.Equal(t, base+1, sub.SendParticipantUpdateCallCount())
	require.Eventually(t, func() bool {
		return sub.SendParticipantUpdateCallCount() == base+2
	}, time.Second, 10*time.Millisecond)

	// disconnect is not throttled
	pi := proto.Clone(pub.ToProto()).(*livekit.ParticipantInfo)
	pi.State = livekit.ParticipantInfo_DISCONNECTED
	pub.ToProtoReturns(pi)
	rm.broadcastParticipantState(pub, broadcastOptions{skipSource: true})
	require.Equal(t, base+3, sub.SendParticipantUpdateCallCount())
}

type recordingDispatchDeletionStore struct {
	AgentStore
	deleted []*livekit.AgentDispatch
}

func (s *recordingDispatchDeletionStore) DeleteAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	s.deleted = append(s.deleted, dispatch)
	return nil
}

func TestDeletedDispatchLeavesPersistentStore(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	dispatch := &livekit.AgentDispatch{Id: "dispatch"}
	_, err := room.createAgentDispatch(dispatch)
	require.NoError(t, err)
	store := &recordingDispatchDeletionStore{}
	room.agentStore = store
	_, err = room.DeleteAgentDispatch(dispatch.Id)
	require.NoError(t, err)
	require.Equal(t, []*livekit.AgentDispatch{dispatch}, store.deleted)
}

func TestReplacedParticipantStateIsIgnored(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{num: 1})
	var changed []types.Participant
	room.OnParticipantChanged(func(p types.Participant) { changed = append(changed, p) })

	// replaced session of p0
	stale := NewMockParticipant("p0", types.CurrentProtocol, false, false, room.LocalParticipantListener())
	stale.StateReturns(livekit.ParticipantInfo_ACTIVE)
	room.onStateChange(stale)
	require.Empty(t, changed)

	// removed session still reports DISCONNECTED
	removed := NewMockParticipant("p1", types.CurrentProtocol, false, false, room.LocalParticipantListener())
	removed.StateReturns(livekit.ParticipantInfo_DISCONNECTED)
	room.onStateChange(removed)
	require.Equal(t, []types.Participant{removed}, changed)
}

func TestAgentDispatchCountBound(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	for i := 0; i < config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom; i++ {
		_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	_, err := room.createAgentDispatch(&livekit.AgentDispatch{Id: "extra"})
	require.Error(t, err)
	_, err = room.createAgentDispatch(&livekit.AgentDispatch{Id: "0"})
	require.NoError(t, err)
	require.Len(t, room.agentDispatches, config.DefaultConfig.Limit.MaxAgentDispatchesPerRoom)
}

func TestHiddenParticipantCounts(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{num: 1, numHidden: 1})
	visible := room.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
	hidden := room.GetParticipant("p1").(*typesfakes.FakeLocalParticipant)
	visible.IsPublisherReturns(true)
	hidden.IsPublisherReturns(true)
	info := room.updateProto()
	require.EqualValues(t, 1, info.NumParticipants)
	require.EqualValues(t, 1, info.NumPublishers)
}

func TestUnknownTracksDoNotCreateRoomNotifiers(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{})
	sub := NewMockParticipant("sub", types.CurrentProtocol, false, false, room.LocalParticipantListener())
	for i := 0; i < 1000; i++ {
		id := livekit.TrackID(fmt.Sprintf("unknown-%d", i))
		require.Nil(t, room.ResolveMediaTrackForSubscriber(sub, id).TrackChangedNotifier)
		require.Nil(t, room.ResolveDataTrackForSubscriber(sub, id).TrackChangedNotifier)
		require.Nil(t, room.trackManager.changedNotifier.GetNotifier(string(id)))
	}
}

func TestHiddenParticipantDataBlobLookup(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{num: 1, numHidden: 1})
	visible := room.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
	hidden := room.GetParticipant("p1").(*typesfakes.FakeLocalParticipant)
	room.onGetDataBlob(visible, &livekit.GetDataBlobRequest{ParticipantIdentity: "p1"})
	_, publisher := visible.ProcessGetDataBlobRequestArgsForCall(0)
	require.Nil(t, publisher)
	room.onGetDataBlob(hidden, &livekit.GetDataBlobRequest{ParticipantIdentity: "p1"})
	_, publisher = hidden.ProcessGetDataBlobRequestArgsForCall(0)
	require.Equal(t, hidden, publisher)
}

func TestTrackPublishedSubscribesWithoutRoomLock(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{num: 2})
	ps := room.GetParticipants()
	publisher := ps[0]
	subscriber := ps[1].(*typesfakes.FakeLocalParticipant)
	subscriber.SubscribeToTrackCalls(func(livekit.TrackID, bool) {
		room.lock.Lock()
		require.NotNil(t, room.participants)
		room.lock.Unlock()
	})
	track := NewMockTrack(livekit.TrackType_AUDIO, "mic")
	track.IsOpenReturns(true)
	done := make(chan struct{})
	go func() { room.onTrackPublished(publisher, track); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("subscription called while holding room lock")
	}
	require.Equal(t, 1, subscriber.SubscribeToTrackCallCount())
}

func TestJoinWatchdogRegistersCloseCleanup(t *testing.T) {
	room := newRoomWithParticipants(t, testRoomOpts{num: 1})
	participant := room.GetParticipant("p0").(*typesfakes.FakeLocalParticipant)
	found := false
	for i := 0; i < participant.AddOnCloseCallCount(); i++ {
		key, callback := participant.AddOnCloseArgsForCall(i)
		if key == types.ParticipantCloseKeyJoinTimer {
			found = true
			callback(participant)
		}
	}
	require.True(t, found, "join watchdog must register participant close cleanup")
}

func TestPublisherFlushRespectsEachPublisherDeadline(t *testing.T) {
	a := NewMockParticipant("a", types.CurrentProtocol, false, true, nil)
	b := NewMockParticipant("b", types.CurrentProtocol, false, true, nil)
	sub := NewMockParticipant("sub", types.CurrentProtocol, false, false, nil)
	bNext := proto.CloneOf(b.ToProto())
	bNext.Version++
	type delivery struct {
		at   time.Time
		info *livekit.ParticipantInfo
	}
	sentB := make(chan delivery, 1)
	sub.SendParticipantUpdateCalls(func(updates []*livekit.ParticipantInfo) error {
		for _, pi := range updates {
			if pi.Identity == "b" {
				sentB <- delivery{at: time.Now(), info: pi}
			}
		}
		return nil
	})
	room := &Room{
		participants: map[livekit.ParticipantIdentity]types.LocalParticipant{"a": a, "b": b, "sub": sub},
		batchedUpdates: map[livekit.ParticipantIdentity]*ParticipantUpdate{
			"a": {ParticipantInfo: a.ToProto()},
			"b": {ParticipantInfo: bNext},
		},
		publisherUpdatesSentAt: map[livekit.ParticipantIdentity]time.Time{
			"a": time.Now().Add(-2 * publisherUpdateInterval),
		},
		publisherUpdatesFlushQueued: true,
	}
	// A is due, while B must remain queued until its own deadline.
	lastSentB := time.Now()
	room.publisherUpdatesSentAt["b"] = lastSentB
	room.flushPublisherUpdates()
	select {
	case sent := <-sentB:
		require.GreaterOrEqual(t, sent.at.Sub(lastSentB), publisherUpdateInterval)
		require.Equal(t, bNext, sent.info)
	case <-time.After(2 * time.Second):
		t.Fatal("publisher B was not flushed")
	}
	room.batchedUpdatesMu.Lock()
	queued := len(room.batchedUpdates)
	room.batchedUpdatesMu.Unlock()
	require.Zero(t, queued)
}

func TestSubscriberBatchDoesNotFlushPublisherEarly(t *testing.T) {
	pub := NewMockParticipant("pub", types.CurrentProtocol, false, true, nil)
	sub := NewMockParticipant("sub", types.CurrentProtocol, false, false, nil)
	room := &Room{
		participants: map[livekit.ParticipantIdentity]types.LocalParticipant{"pub": pub, "sub": sub},
		batchedUpdates: map[livekit.ParticipantIdentity]*ParticipantUpdate{
			"pub": {ParticipantInfo: pub.ToProto()},
			"sub": {ParticipantInfo: sub.ToProto()},
		},
		closed:     make(chan struct{}),
		protoProxy: utils.NewProtoProxy(0, func() *livekit.Room { return &livekit.Room{} }),
	}
	defer room.protoProxy.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		room.changeUpdateWorker()
	}()
	defer func() {
		close(room.closed)
		<-done
	}()
	// The subscriber batch must leave all publisher entries to their timer.
	require.Eventually(t, func() bool {
		return sub.SendParticipantUpdateCallCount() != 0
	}, 2*subscriberUpdateInterval, 10*time.Millisecond)
	require.Equal(t, []*livekit.ParticipantInfo{sub.ToProto()}, sub.SendParticipantUpdateArgsForCall(0))
	room.batchedUpdatesMu.Lock()
	_, publisherQueued := room.batchedUpdates["pub"]
	_, subscriberQueued := room.batchedUpdates["sub"]
	room.batchedUpdatesMu.Unlock()
	require.True(t, publisherQueued)
	require.False(t, subscriberQueued)
}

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
	"context"
	"io"
	"testing"
	"time"

	piondc "github.com/pion/datachannel"
	"github.com/pion/sctp"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/sfu/datachannel"
)

// Only replace the detached stream so replay uses the real transport error handler.
type joiningDataStream struct {
	piondc.ReadWriteCloserDeadliner
	write func(string) error
}

func (s *joiningDataStream) SetWriteDeadline(time.Time) error { return nil }
func (s *joiningDataStream) Close() error                     { return nil }
func (s *joiningDataStream) Write(data []byte) (int, error) {
	if err := s.write(string(data)); err != nil {
		return 0, err
	}
	return len(data), nil
}

func startJoiningReplay(p *ParticipantImpl, write func(string) error) <-chan struct{} {
	tr := p.TransportManager.getTransport(true)
	tr.lock.Lock()
	tr.reliableDC = datachannel.NewDataChannelWriterReliable(&webrtc.DataChannel{}, &joiningDataStream{write: write}, 0)
	tr.lock.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.onPrimaryTransportFullyEstablished()
	}()
	return done
}

func waitForJoiningReplay(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("joining data replay did not return")
	}
}

func TestJoiningDataBudgetEmptyMessages(t *testing.T) {
	budget := newJoiningDataBudget(2 * joiningReliableMessageBytes)
	require.True(t, budget.acquire(nil))
	require.True(t, budget.acquire([]byte{}))
	require.False(t, budget.acquire(nil))
	require.Equal(t, budget.maxBytes, budget.heldBytes())

	budget.release(nil)
	require.Equal(t, joiningReliableMessageBytes, budget.heldBytes())
	budget.release([]byte{})
	require.Zero(t, budget.heldBytes())
	require.Empty(t, budget.refs)
}

func TestReliableReplayAfterRoomCacheEviction(t *testing.T) {
	p := newParticipantForTest("joining")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	require.False(t, p.reliableDataInfo.canWriteReliable)
	require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("first"), "sender", 1))
	// The room cache no longer contains the packet when the channel opens.
	p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper).GetCachedReliableDataMessageReturns(nil)
	var writes []string
	done := startJoiningReplay(p, func(data string) error {
		writes = append(writes, data)
		return nil
	})
	waitForJoiningReplay(t, done)
	require.Equal(t, []string{"first"}, writes)
}

func TestReliableDataReplayReconnect(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		reconnect bool
		wantClose bool
	}{
		{"closed pipe", io.ErrClosedPipe, true, true},
		{"closed stream", sctp.ErrStreamClosed, true, true},
		{"closed pipe disabled", io.ErrClosedPipe, false, false},
		{"closed stream disabled", sctp.ErrStreamClosed, false, false},
		{"timeout", context.DeadlineExceeded, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newParticipantForTest("joiner")
			p.params.ReconnectOnDataChannelError = tc.reconnect
			var closes atomic.Int32
			p.AddOnClose("test", func(types.LocalParticipant) { closes.Inc() })

			// Replay a migration backlog, the held messages and an overflow recovered from cache.
			budget := newJoiningDataBudget(joiningReliableMessageBytes + 2)
			unsequenced := newJoiningDataBudget(joiningReliableMessageBytes + 1)
			p.reliableDataInfo.joiningBudget = budget
			p.reliableDataInfo.joiningUnsequencedBudget = unsequenced
			p.reliableDataInfo.joiningMessageFirstSeqs["a"] = 1
			p.params.ParticipantHelper.(*typesfakes.FakeLocalParticipantHelper).GetCachedReliableDataMessageReturns([]*types.DataMessageCache{
				{SenderID: "a", Seq: 1, Data: []byte("a1")},
				{SenderID: "a", Seq: 3, Data: []byte("a3")},
			})
			require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a2"), "a", 2))
			require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("u"), "", 0))
			require.ErrorIs(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("a3"), "a", 3), ErrDataChannelUnavailable)
			require.Equal(t, budget.maxBytes, budget.heldBytes())
			require.Equal(t, unsequenced.maxBytes, unsequenced.heldBytes())

			var writes []string
			done := startJoiningReplay(p, func(data string) error {
				writes = append(writes, data)
				switch data {
				case "a1":
					// An earlier unrelated failure must not hide a closed channel.
					return context.DeadlineExceeded
				case "u":
					return nil
				default:
					return tc.err
				}
			})
			waitForJoiningReplay(t, done)

			require.Equal(t, []string{"a1", "a2", "u", "a3"}, writes)
			require.Equal(t, uint64(1), p.dataChannelStats.GetTrafficTotals().SendBytes)
			require.Zero(t, budget.heldBytes())
			require.Zero(t, unsequenced.heldBytes())
			require.Equal(t, 3, budget.droppedCount(joiningDropReasonReplayWriteFailed))
			require.Zero(t, budget.droppedCount(joiningDropReasonCacheAgedOut))
			require.Zero(t, budget.droppedCount(joiningDropReasonNeverConnected))
			require.Equal(t, tc.wantClose, p.IsClosed())
			require.Equal(t, tc.wantClose, p.IsDisconnected())
			if tc.wantClose {
				require.Equal(t, types.ParticipantCloseReasonDataChannelError, p.CloseReason())
			} else {
				require.Zero(t, closes.Load())
				require.NoError(t, p.Close(false, types.ParticipantCloseReasonJoinTimeout, false))
			}
			require.Equal(t, int32(1), closes.Load())
		})
	}
}

func TestReliableDataReplayConcurrentClose(t *testing.T) {
	p := newParticipantForTest("joiner")
	p.params.ReconnectOnDataChannelError = true
	budget := newJoiningDataBudget(joiningReliableMessageBytes + 1)
	p.reliableDataInfo.joiningBudget = budget
	var closes atomic.Int32
	p.AddOnClose("test", func(types.LocalParticipant) { closes.Inc() })
	require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, []byte("q"), "a", 1))

	entered, resume := make(chan struct{}), make(chan struct{})
	done := startJoiningReplay(p, func(string) error {
		close(entered)
		<-resume
		return io.ErrClosedPipe
	})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("replay did not reach the stream")
	}
	closed := make(chan error, 1)
	go func() { closed <- p.Close(false, types.ParticipantCloseReasonJoinTimeout, false) }()
	require.Eventually(t, p.IsClosed, time.Second, time.Millisecond)
	close(resume)
	waitForJoiningReplay(t, done)
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("close did not return after the replay write finished")
	}
	require.Equal(t, types.ParticipantCloseReasonJoinTimeout, p.CloseReason())
	require.Equal(t, int32(1), closes.Load())
	require.Zero(t, budget.heldBytes())
	require.Equal(t, 1, budget.droppedCount(joiningDropReasonReplayWriteFailed))
	require.Zero(t, budget.droppedCount(joiningDropReasonNeverConnected))
}

// A packet permitted at arrival may be disallowed when its channel opens.
func TestJoiningReplayChecksHeldPacketsAgainstCurrentGrants(t *testing.T) {
	p := newParticipantForTest("joining")
	defer p.Close(false, types.ParticipantCloseReasonNone, false)
	p.params.ReceiveFilter = requireMetricsGrant{}
	grants := p.ClaimGrants().Video.ToPermission()
	grants.CanSubscribeMetrics = true
	require.True(t, p.SetPermission(grants))
	data, err := proto.Marshal(&livekit.DataPacket{Sequence: 1})
	require.NoError(t, err)
	require.NoError(t, p.SendDataMessage(livekit.DataPacket_RELIABLE, data, "sender", 1))
	revoked := p.ClaimGrants().Video.ToPermission()
	revoked.CanSubscribeMetrics = false
	require.True(t, p.SetPermission(revoked))
	var writes []string
	done := startJoiningReplay(p, func(data string) error { writes = append(writes, data); return nil })
	waitForJoiningReplay(t, done)
	require.Empty(t, writes)
	require.NotContains(t, p.reliableDataInfo.joiningMessageLastWrittenSeqs, livekit.ParticipantID("sender"))
	require.Zero(t, p.reliableDataInfo.joiningBytes)
}

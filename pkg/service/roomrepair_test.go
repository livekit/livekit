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

package service

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
)

// A store may complete a write even after the caller has stopped waiting.
// Hold it on either side of the actual write so the test can order a leave
// and a replacement against both the write and its completion check.
type delayedParticipantStore struct {
	ObjectStore
	entered, resume chan struct{}
	holdAfter       bool
	delayMetadata   string
}

func (s *delayedParticipantStore) RepairParticipant(ctx context.Context, name livekit.RoomName, observed, p *livekit.ParticipantInfo) (bool, error) {
	if p.Metadata != s.delayMetadata {
		return s.ObjectStore.RepairParticipant(ctx, name, observed, p)
	}
	write := func() (bool, error) {
		return s.ObjectStore.RepairParticipant(context.WithoutCancel(ctx), name, observed, p)
	}
	var stored bool
	var err error
	if s.holdAfter {
		stored, err = write()
	}
	close(s.entered)
	<-s.resume
	if !s.holdAfter {
		stored, err = write()
	}
	return stored, err
}

func TestParticipantWriteDuringLeave(t *testing.T) {
	for _, scenario := range []string{"leave", "replacement before write", "replacement before reply", "replacement before delete", "missing entry before replacement"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			rm, router, store := reassertTestRoomManager(t, testConfig(t))
			gate := &delayedParticipantStore{
				ObjectStore: store, entered: make(chan struct{}), resume: make(chan struct{}),
				holdAfter: scenario == "replacement before reply", delayMetadata: "in flight",
			}
			rm.roomStore = gate
			resume := sync.OnceFunc(func() { close(gate.resume) })
			defer resume()
			const name = "leaving"
			_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
			require.NoError(t, err)
			room := rm.GetRoom(ctx, name)
			p := rtc.NewMockParticipant("alice", types.CurrentProtocol, false, false, room.LocalParticipantListener())
			require.NoError(t, room.Join(p, nil, &rtc.ParticipantOptions{}, nil))
			got, err := store.LoadParticipant(ctx, name, p.Identity())
			require.NoError(t, err)
			require.Equal(t, string(p.ID()), got.Sid)

			if scenario == "leave" || scenario == "missing entry before replacement" {
				// An update filling a missing entry can still land after leave.
				require.NoError(t, store.DeleteParticipant(ctx, name, p.Identity(), p.ID()))
			}
			p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: string(p.ID()), Metadata: "in flight"})
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.SetMetadata("in flight")
			}()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("participant update did not reach the store")
			}
			if scenario == "replacement before reply" {
				got, err := store.LoadParticipant(ctx, name, p.Identity())
				require.NoError(t, err)
				require.Equal(t, "in flight", got.Metadata)
			}
			p.IsDisconnectedReturns(true)
			room.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonClientRequestLeave)
			if scenario != "replacement before delete" {
				require.NoError(t, store.DeleteParticipant(ctx, name, p.Identity(), p.ID()))
			}
			finishWrite := func() {
				t.Helper()
				resume()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("participant update did not finish")
				}
			}
			if scenario != "leave" {
				next := rtc.NewMockParticipant(p.Identity(), types.CurrentProtocol, false, false, room.LocalParticipantListener())
				require.NoError(t, room.Join(next, nil, &rtc.ParticipantOptions{}, nil))
				check := func(metadata string) {
					t.Helper()
					got, err := store.LoadParticipant(ctx, name, p.Identity())
					require.NoError(t, err)
					require.Equal(t, string(next.ID()), got.Sid)
					require.Equal(t, metadata, got.Metadata)
				}
				check("")
				next.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: string(next.ID()), Metadata: "updated"})
				next.SetMetadata("updated")
				check("updated")
				// An old callback that first reads the store after replacement
				// must also leave the new session alone.
				p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: string(p.ID()), Metadata: "late"})
				require.NoError(t, rm.updateParticipant(ctx, name, p))
				check("updated")
				finishWrite()
				check("updated")
				return
			}

			// Check the participant before cleanup can hide a late write.
			unlock, ok := rm.nameLocks.tryLock(name)
			require.True(t, ok)
			defer unlock()
			room.Close(types.RoomCloseReasonIdleTimeout)
			finishWrite()
			require.Zero(t, router.ClearRoomStateCallCount())
			_, err = store.LoadParticipant(ctx, name, p.Identity())
			require.ErrorIs(t, err, ErrParticipantNotFound)
			unlock()
			next, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
			require.NoError(t, err)
			require.NotEqual(t, string(room.ID()), next.Sid)
			require.NotSame(t, room, rm.GetRoom(ctx, name))
			require.Eventually(t, rm.RoomWorkDrained, time.Second, time.Millisecond)
			require.Equal(t, 1, router.ClearRoomStateCallCount())
			_, err = store.LoadParticipant(ctx, name, p.Identity())
			require.ErrorIs(t, err, ErrParticipantNotFound)
		})
	}
}

func TestParticipantRepairReconcilesBeforeUnlock(t *testing.T) {
	for _, late := range []bool{false, true} {
		for _, after := range []bool{false, true} {
			for _, replace := range []bool{false, true} {
				t.Run(fmt.Sprintf("late=%t/afterWrite=%t/replace=%t", late, after, replace), func(t *testing.T) {
					ctx := context.Background()
					rm, _, store := reassertTestRoomManager(t, testConfig(t))
					gate := &delayedParticipantStore{ObjectStore: rm.roomStore, entered: make(chan struct{}), resume: make(chan struct{}), holdAfter: after}
					rm.roomStore = gate
					resume := sync.OnceFunc(func() { close(gate.resume) })
					defer resume()
					const name = "repair"
					_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
					require.NoError(t, err)
					room := rm.GetRoom(ctx, name)
					// Drive the store side of join/leave explicitly, with no asynchronous
					// participant change able to repair the test's result.
					room.OnParticipantChanged(func(types.Participant) {})
					p := rtc.NewMockParticipant("p", types.CurrentProtocol, false, false, room.LocalParticipantListener())
					require.NoError(t, room.Join(p, nil, &rtc.ParticipantOptions{}, nil))
					interval := 4 * time.Second
					if late {
						interval = 400 * time.Millisecond
					}
					done := make(chan struct{})
					go func() { defer close(done); rm.ReassertRooms(ctx, interval) }()
					select {
					case <-gate.entered:
					case <-time.After(3 * time.Second):
						t.Fatal("no repair")
					}
					wait := func() {
						t.Helper()
						select {
						case <-done:
						case <-time.After(3 * time.Second):
							t.Fatal("scan did not return")
						}
					}
					if late {
						wait()
						require.Len(t, rm.reassertSlots, 1, "the outstanding call must keep its permit")
					}
					p.IsClosedReturns(true)
					p.IsDisconnectedReturns(true)
					room.RemoveParticipant(p.Identity(), p.ID(), types.ParticipantCloseReasonClientRequestLeave)
					require.NoError(t, store.DeleteParticipant(ctx, name, p.Identity(), p.ID()))
					replacement := &livekit.ParticipantInfo{Identity: "p", Sid: "PA_2", Metadata: "replacement metadata"}
					if replace {
						require.NoError(t, store.StoreParticipant(ctx, name, replacement))
					}
					resume()
					wait()
					require.Eventually(t, func() bool { return len(rm.reassertSlots) == 0 }, 2*time.Second, time.Millisecond)
					check := func() {
						t.Helper()
						got, err := store.LoadParticipant(ctx, name, p.Identity())
						if replace {
							require.NoError(t, err)
							require.Equal(t, replacement.Sid, got.Sid)
							require.Equal(t, replacement.Metadata, got.Metadata)
						} else {
							require.ErrorIs(t, err, ErrParticipantNotFound)
						}
					}
					check()
					rm.ReassertRooms(ctx, time.Second)
					check()
				})
			}
		}
	}
}

// A new scan must not start another batch of abandoned calls. Once the
// stalled calls finish, every room must again be eligible for confirmation.
func TestReassertionBoundsOutstandingCallsAcrossScansAndRecovers(t *testing.T) {
	ctx := context.Background()
	rm, router, _ := reassertTestRoomManager(t, testConfig(t))
	const rooms = 2 * maxReassertInFlight
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("bounded-%03d", i)})
		require.NoError(t, err)
	}
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var active, peak atomic.Int64
	self := rm.currentNode.NodeID()
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		now := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
		}
		<-release
		return self, false, nil
	})
	for range 4 {
		rm.ReassertRooms(ctx, 100*time.Millisecond)
	}
	require.Positive(t, active.Load())
	require.LessOrEqual(t, peak.Load(), int64(maxReassertInFlight))
	require.LessOrEqual(t, router.ReassertRoomNodeCallCount(), maxReassertInFlight)
	resume()
	require.Eventually(t, func() bool { return len(rm.reassertSlots) == 0 }, 3*time.Second, time.Millisecond)
	require.Zero(t, active.Load())
	before := router.ConfirmRoomNodeCallCount()
	rm.ReassertRooms(ctx, 4*time.Second)
	require.Equal(t, rooms, router.ConfirmRoomNodeCallCount()-before)
	t.Logf("peak %d outstanding, all %d rooms confirmed after release", peak.Load(), rooms)
}

// Both updates read the same entry. Let the older snapshot commit just
// before the newer one attempts its write, or just after it succeeds.
func TestConcurrentParticipantUpdatesOnLocalStore(t *testing.T) {
	for _, olderFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("olderFirst=%t", olderFirst), func(t *testing.T) {
			ctx := t.Context()
			const name = "updates"
			store := NewLocalStore()
			rm := &RoomManager{roomStore: store}
			p := rtc.NewMockParticipant("alice", types.CurrentProtocol, false, false, nil)
			require.NoError(t, store.StoreParticipant(ctx, name, p.ToProto()))
			older := &livekit.ParticipantInfo{Identity: "alice", Sid: string(p.ID()), Metadata: "older"}
			newer := &livekit.ParticipantInfo{Identity: "alice", Sid: string(p.ID()), Metadata: "newer"}
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			done := make(chan error, 1)
			p.ToProtoCalls(func() *livekit.ParticipantInfo {
				close(entered)
				<-resume
				return older
			})
			go func() { done <- rm.updateParticipant(ctx, name, p) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("first update did not take a snapshot")
			}
			p.ToProtoCalls(func() *livekit.ParticipantInfo {
				p.ToProtoReturns(newer)
				if olderFirst {
					release()
					require.NoError(t, <-done)
				}
				return newer
			})
			require.NoError(t, rm.updateParticipant(ctx, name, p))
			if !olderFirst {
				release()
				require.NoError(t, <-done)
			}
			got, err := store.LoadParticipant(ctx, name, p.Identity())
			require.NoError(t, err)
			require.Equal(t, newer.Metadata, got.Metadata)
		})
	}
}

func TestParticipantUpdateConflict(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			ctx := t.Context()
			const name = "updates"
			store := NewLocalStore()
			rm := &RoomManager{roomStore: store}
			p := rtc.NewMockParticipant("alice", types.CurrentProtocol, false, false, nil)
			candidate := p.ToProto()
			require.NoError(t, store.StoreParticipant(ctx, name, candidate))
			sid := candidate.Sid
			if replace {
				// Join can publish a replacement before this callback sees a close.
				sid = "PA_replacement"
			}
			var attempts uint32
			p.ToProtoCalls(func() *livekit.ParticipantInfo {
				attempts++
				require.LessOrEqual(t, attempts, uint32(10))
				// Change the field after every read, before the conditional write.
				require.NoError(t, store.StoreParticipant(ctx, name, &livekit.ParticipantInfo{
					Identity: candidate.Identity, Sid: sid, Version: attempts,
				}))
				return candidate
			})
			err := rm.updateParticipant(ctx, name, p)
			if replace {
				require.NoError(t, err)
				require.Equal(t, uint32(1), attempts)
			} else {
				require.ErrorContains(t, err, "entry kept changing")
				require.Equal(t, uint32(10), attempts)
			}
			got, err := store.LoadParticipant(ctx, name, p.Identity())
			require.NoError(t, err)
			require.Equal(t, sid, got.Sid)
			require.Equal(t, attempts, got.Version)
		})
	}
}

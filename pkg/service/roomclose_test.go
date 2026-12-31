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
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/rpc/rpcfakes"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

// jitter sleeps a random time up to max, from a seeded source the test logs, so a failing
// interleaving can be looked for again with the same seed.
type jitter struct {
	mu  sync.Mutex
	rng *rand.Rand
}

func newJitter(t *testing.T) *jitter {
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	return &jitter{rng: rand.New(rand.NewPCG(seed, 0))}
}

func (j *jitter) sleep(max time.Duration) {
	j.mu.Lock()
	d := time.Duration(j.rng.Int64N(int64(max)))
	j.mu.Unlock()
	time.Sleep(d)
}

// Fail before a delete is authorized, as a lost reservation or a
// different owner would. A failure clearing the route happens later.
type failedRoomDelete struct {
	ObjectStore
	err error
}

func (s failedRoomDelete) DeleteRoomIfOwner(context.Context, livekit.RoomName, livekit.NodeID, func(string) error) error {
	return s.err
}

func TestDeleteRoomThroughManager(t *testing.T) {
	for _, scenario := range []string{"recreated", "stored only", "cleanup failed", "other owner", "clear failed"} {
		t.Run(scenario, func(t *testing.T) {
			rm, router, store := reassertTestRoomManager(t, testConfig(t))
			ctx := WithGrants(t.Context(), &auth.ClaimGrants{Video: &auth.VideoGrant{RoomCreate: true}}, "")
			const name = "delete"
			room := &livekit.Room{Name: name, Sid: "RM_stored"}
			if scenario == "stored only" {
				require.NoError(t, store.StoreRoom(ctx, room, nil))
			} else {
				var err error
				room, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
				require.NoError(t, err)
			}
			failure := errors.New("could not clear route")
			switch scenario {
			case "cleanup failed":
				rm.roomStore = failedRoomDelete{store, failure}
			case "other owner":
				rm.roomStore = failedRoomDelete{store, routing.ErrRoomNotOnThisNode}
			case "clear failed":
				router.ClearRoomStateReturns(failure)
			}

			router.CreateRoomReturns(room, nil)
			client := &rpcfakes.FakeTypedRoomClient{}
			client.DeleteRoomCalls(func(ctx context.Context, _ rpc.RoomTopic, req *livekit.DeleteRoomRequest, _ ...psrpc.RequestOption) (*livekit.DeleteRoomResponse, error) {
				res, err := rm.DeleteRoom(ctx, req)
				if scenario == "recreated" {
					require.NoError(t, err)
					require.NoError(t, store.StoreRoom(ctx, &livekit.Room{Name: name, Sid: room.Sid, Metadata: "replacement"}, nil))
				}
				return res, err
			})
			svc := &RoomService{router: router, roomStore: store, roomClient: client, topicFormatter: rpc.NewTopicFormatter()}
			res, err := svc.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: name})
			if scenario == "cleanup failed" || scenario == "clear failed" {
				require.ErrorIs(t, err, failure)
				require.Nil(t, res)
			} else {
				require.NoError(t, err)
				require.NotNil(t, res)
			}
			if scenario == "cleanup failed" || scenario == "other owner" {
				require.Zero(t, router.ClearRoomStateCallCount())
			} else {
				require.Equal(t, 1, router.ClearRoomStateCallCount())
			}
			stored, _, err := store.LoadRoom(ctx, name, false)
			if scenario == "stored only" || scenario == "clear failed" {
				require.ErrorIs(t, err, ErrRoomNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, room.Sid, stored.Sid)
			if scenario == "recreated" {
				require.Equal(t, "replacement", stored.Metadata)
			}
		})
	}
}

type pausedMetadataStore struct {
	*LocalStore
	entered, resume chan struct{}
	once            sync.Once
}

func (s *pausedMetadataStore) StoreRoom(ctx context.Context, room *livekit.Room, internal *livekit.RoomInternal) error {
	if room.Metadata == "in flight" {
		s.once.Do(func() {
			close(s.entered)
			<-s.resume
		})
	}
	return s.LocalStore.StoreRoom(ctx, room, internal)
}

func TestRoomStoreWritesDuringClose(t *testing.T) {
	for _, scenario := range []string{"public delete", "replacement after teardown", "shutdown", "idle shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := WithGrants(t.Context(), &auth.ClaimGrants{Video: &auth.VideoGrant{RoomCreate: true}}, "")
			rm, router, store := reassertTestRoomManager(t, testConfig(t))
			paused := &pausedMetadataStore{LocalStore: store, entered: make(chan struct{}), resume: make(chan struct{})}
			rm.roomStore = paused
			resume := sync.OnceFunc(func() { close(paused.resume) })
			defer resume()
			const name = "updating"
			info, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
			require.NoError(t, err)
			old := rm.GetRoom(ctx, name)
			old.SetMetadata("in flight")
			select {
			case <-paused.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("metadata callback did not reach the store")
			}

			wait := func(done <-chan error) {
				t.Helper()
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(3 * time.Second):
					t.Fatal("room operation did not finish")
				}
			}
			done := make(chan error, 1)
			closeIdle := func() {
				go func() {
					old.Close(types.RoomCloseReasonIdleTimeout)
					done <- nil
				}()
				wait(done)
			}
			switch scenario {
			case "public delete":
				router.CreateRoomReturns(info, nil)
				client := &rpcfakes.FakeTypedRoomClient{}
				client.DeleteRoomCalls(func(ctx context.Context, _ rpc.RoomTopic, req *livekit.DeleteRoomRequest, _ ...psrpc.RequestOption) (*livekit.DeleteRoomResponse, error) {
					return rm.DeleteRoom(ctx, req)
				})
				svc := &RoomService{router: router, roomStore: store, roomClient: client, topicFormatter: rpc.NewTopicFormatter()}
				go func() {
					_, err := svc.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: name})
					done <- err
				}()
				require.Eventually(t, old.IsClosed, time.Second, time.Millisecond)
				select {
				case err := <-done:
					t.Fatalf("delete returned before the write finished: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				// Waiting for a write during close must not block unrelated rooms.
				created := make(chan error, 1)
				go func() {
					_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "other"})
					created <- err
				}()
				wait(created)
				require.Zero(t, router.ClearRoomStateCallCount())
				resume()
				wait(done)
				require.Equal(t, 1, router.ClearRoomStateCallCount())
			case "replacement after teardown":
				// Even after the write drains, cleanup must finish before allocation.
				unlock, ok := rm.nameLocks.tryLock(name)
				require.True(t, ok)
				defer unlock()
				closeIdle()
				go func() {
					_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name, Metadata: "replacement", SyncStreams: true})
					done <- err
				}()
				select {
				case err := <-done:
					t.Fatalf("replacement raced the retiring write: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				resume()
				<-old.StoreWritesDone()
				require.Same(t, old, rm.GetRoom(ctx, name))
				require.Zero(t, router.ClearRoomStateCallCount())
				unlock()
				wait(done)
				require.Eventually(t, rm.RoomWorkDrained, time.Second, time.Millisecond)
				next := rm.GetRoom(ctx, name)
				require.NotNil(t, next)
				require.NotSame(t, old, next)
				require.NotEqual(t, old.ID(), next.ID())
				// A callback that starts late must not overwrite the replacement.
				rm.persistRoom(ctx, old, old.ToProto())
				stored, internal, err := store.LoadRoom(ctx, name, true)
				require.NoError(t, err)
				require.Equal(t, "replacement", stored.Metadata)
				require.True(t, internal.GetSyncStreams())

				p := &typesfakes.FakeParticipant{}
				p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: "PA_new"})
				rm.persistParticipant(ctx, next, p, true)
				p.ToProtoReturns(&livekit.ParticipantInfo{Identity: "alice", Sid: "PA_old"})
				rm.persistParticipant(ctx, old, p, true)
				participant, err := store.LoadParticipant(ctx, name, "alice")
				require.NoError(t, err)
				require.Equal(t, "PA_new", participant.Sid)
				_, err = old.AddAgentDispatch(&livekit.AgentDispatch{Room: name, Id: "late"})
				require.ErrorIs(t, err, rtc.ErrRoomClosed)
				require.Equal(t, 1, router.ClearRoomStateCallCount())
				return
			default:
				saved := stopCleanupWait
				stopCleanupWait = 50 * time.Millisecond
				defer func() { stopCleanupWait = saved }()
				if scenario == "idle shutdown" {
					closeIdle()
				}
				go func() {
					rm.Stop()
					done <- nil
				}()
				wait(done)
				require.Same(t, old, rm.GetRoom(ctx, name))
				resume()
				require.Eventually(t, rm.RoomWorkDrained, time.Second, time.Millisecond)
			}

			require.Nil(t, rm.GetRoom(ctx, name))
			rooms, err := store.ListRooms(ctx, []livekit.RoomName{name})
			require.NoError(t, err)
			require.Empty(t, rooms)
		})
	}
}

// A create waits for a repair and the old room's cleanup before replacing it.
func TestRejoinDuringCloseKeepsTheNewInstance(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	const roomName = "rejoined"
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: roomName})
	require.NoError(t, err)
	r1 := rm.GetRoom(ctx, roomName)
	require.NotNil(t, r1)

	// a reassertion of r1 holds the room's lock, so r1's close cleanup waits
	entered := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var once sync.Once
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		once.Do(func() { close(entered) })
		<-release
		return rm.currentNode.NodeID(), false, nil
	})
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		rm.ReassertRooms(ctx, 10*time.Second)
	}()
	<-entered

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		r1.Close(types.RoomCloseReasonAPIDelete)
	}()
	require.Eventually(t, r1.IsClosed, time.Second, 5*time.Millisecond)

	created := make(chan error, 1)
	go func() {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: roomName})
		created <- err
	}()
	select {
	case err := <-created:
		t.Fatalf("create passed a blocked repair: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	require.Same(t, r1, rm.GetRoom(ctx, roomName))
	require.Zero(t, router.ClearRoomStateCallCount())
	unblock()
	require.NoError(t, <-created)
	r2 := rm.GetRoom(ctx, roomName)
	require.NotNil(t, r2)
	require.NotSame(t, r1, r2)

	<-scanned
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("r1's close didn't finish")
	}

	require.False(t, r2.IsClosed())
	require.Same(t, r2, rm.GetRoom(ctx, roomName), "r1's close cleanup removed the running r2 from the room map")
	exists, err := store.RoomExists(ctx, roomName)
	require.NoError(t, err)
	require.True(t, exists, "r1's close cleanup deleted the store entry of the running r2")
	require.Equal(t, 1, router.ClearRoomStateCallCount())
	require.Equal(t, 1, router.ReleaseRoomNodeCallCount())
	require.NotEqual(t, r1.ID(), r2.ID())
}

// Releasing the old confirmation is part of teardown. The closed instance
// stays in the map until this finishes, including when the call stalls.
func TestRejoinDuringConfirmationRelease(t *testing.T) {
	ctx := context.Background()
	rm, router, store := reassertTestRoomManager(t, testConfig(t))
	const name = "same-node"
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
	require.NoError(t, err)
	old := rm.GetRoom(ctx, name)
	entered, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	router.ReleaseRoomNodeCalls(func(ctx context.Context, room livekit.RoomName) error {
		close(entered)
		<-resume
		return nil
	})
	t.Cleanup(func() { router.ReleaseRoomNodeReturns(nil) })
	go func() { defer close(finished); old.Close(types.RoomCloseReasonAPIDelete) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("old cleanup did not reach ReleaseRoomNode")
	}
	require.Same(t, old, rm.GetRoom(ctx, name))
	defer SetClosingRoomWait(30 * time.Millisecond)()
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
	require.ErrorIs(t, err, ErrRoomClosing)
	require.Zero(t, router.ClearRoomStateCallCount())
	unblock()
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name, Metadata: "replacement"})
	require.NoError(t, err)
	replacement := rm.GetRoom(ctx, name)
	require.NotNil(t, replacement)
	require.NotSame(t, old, replacement)
	require.NoError(t, store.StoreParticipant(ctx, name, &livekit.ParticipantInfo{Identity: "alice", Sid: "PA_new"}))
	unblock()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("old cleanup did not finish")
	}

	// Require the entire state to survive before any scan can mask the loss.
	require.Same(t, replacement, rm.GetRoom(ctx, name))
	require.False(t, replacement.IsClosed())
	require.Equal(t, 1, router.ClearRoomStateCallCount())
	stored, _, err := store.LoadRoom(ctx, name, false)
	require.NoError(t, err)
	require.Equal(t, "replacement", stored.Metadata)
	participant, err := store.LoadParticipant(ctx, name, "alice")
	require.NoError(t, err)
	require.Equal(t, "PA_new", participant.Sid)
}

// Closes, rejoins and reassertion scans of a room run at random times against each other. A room
// instance still running is always the one in the room map, and a scan stores it.
func TestClosesRacingRejoinsKeepTheRunningInstance(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	self := rm.currentNode.NodeID()
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		j.sleep(2 * time.Millisecond)
		return self, false, nil
	})

	for i := range 300 {
		roomName := livekit.RoomName(fmt.Sprintf("room-%d", i))
		r1, err := rm.getOrCreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
		require.NoError(t, err)
		r1.Release()

		var mu sync.Mutex
		var r2 *rtc.Room
		var wg sync.WaitGroup
		wg.Go(func() {
			j.sleep(time.Millisecond)
			rm.ReassertRooms(ctx, time.Second)
		})
		wg.Go(func() {
			j.sleep(time.Millisecond)
			r1.Close(types.RoomCloseReasonAPIDelete)
		})
		wg.Go(func() {
			j.sleep(2 * time.Millisecond)
			room, err := rm.getOrCreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
			if err == nil {
				room.Release()
				mu.Lock()
				r2 = room
				mu.Unlock()
			}
		})
		wg.Wait()

		for name, room := range map[string]*rtc.Room{"r1": r1, "r2": r2} {
			if room != nil && !room.IsClosed() {
				require.Same(t, room, rm.GetRoom(ctx, roomName), "%s of %s is running but not in the room map", name, roomName)
			}
		}
		if live := rm.GetRoom(ctx, roomName); live != nil && !live.IsClosed() {
			rm.ReassertRooms(ctx, time.Second)
			exists, err := store.RoomExists(ctx, roomName)
			require.NoError(t, err)
			require.True(t, exists, "the running instance of %s has no store entry after a scan", roomName)
			live.Close(types.RoomCloseReasonAPIDelete)
		}
	}
}

// A room that closes for another reason while a scan decides it is superseded is cleaned up as a
// superseded copy: its cleanup leaves the recorded node's record and store entry, and the
// superseded mark goes with the room.
func TestRoomClosingWhileFoundSupersededLeavesTheRecordedNodesState(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	const roomName = "racing"
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: roomName})
	require.NoError(t, err)
	room := rm.GetRoom(ctx, roomName)

	const other = livekit.NodeID("ND_other")
	router.ReassertRoomNodeReturns(other, false, nil)
	router.ListNodesReturns([]*livekit.Node{{Id: string(other), State: livekit.NodeState_SERVING}}, nil)
	closing := make(chan struct{})
	router.IsRoomNodeConfirmedCalls(func(context.Context, livekit.RoomName, livekit.NodeID) (bool, error) {
		// the room is deleted during this call
		go func() {
			defer close(closing)
			room.Close(types.RoomCloseReasonAPIDelete)
		}()
		require.Eventually(t, room.IsClosed, time.Second, 5*time.Millisecond)
		return true, nil
	})
	rm.ReassertRooms(ctx, 10*time.Second)
	<-closing

	require.Nil(t, rm.GetRoom(ctx, roomName))
	require.False(t, rm.isSuperseded(room), "the superseded mark outlived the room's cleanup")
	require.Zero(t, router.ClearRoomStateCallCount(), "a copy closing for a node that runs the room cleared the room's record")
	exists, err := store.RoomExists(ctx, roomName)
	require.NoError(t, err)
	require.True(t, exists, "a copy closing for a node that runs the room deleted the room's store entry")
}

// A scan finding rooms superseded races deletes of the same rooms at random times. No room keeps a
// superseded mark after its cleanup, and a room the scan found superseded, before or after it
// closed, leaves the recorded node's record and store entry.
func TestSupersededDecisionsRacingClosesLeaveNoMarks(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	const other = livekit.NodeID("ND_other")
	var mu sync.Mutex
	decided := map[livekit.RoomName]bool{}
	cleared := map[livekit.RoomName]bool{}
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		j.sleep(time.Millisecond)
		return other, false, nil
	})
	router.ListNodesCalls(func() ([]*livekit.Node, error) {
		j.sleep(time.Millisecond)
		return []*livekit.Node{{Id: string(other), State: livekit.NodeState_SERVING}}, nil
	})
	router.IsRoomNodeConfirmedCalls(func(_ context.Context, roomName livekit.RoomName, _ livekit.NodeID) (bool, error) {
		j.sleep(time.Millisecond)
		mu.Lock()
		decided[roomName] = true
		mu.Unlock()
		return true, nil
	})
	router.ClearRoomStateCalls(func(_ context.Context, roomName livekit.RoomName, _ string) error {
		mu.Lock()
		cleared[roomName] = true
		mu.Unlock()
		return nil
	})

	superseded := 0
	for i := range 300 {
		roomName := livekit.RoomName(fmt.Sprintf("room-%d", i))
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
		require.NoError(t, err)
		room := rm.GetRoom(ctx, roomName)

		var wg sync.WaitGroup
		wg.Go(func() { rm.ReassertRooms(ctx, time.Second) })
		wg.Go(func() {
			j.sleep(3 * time.Millisecond)
			room.Close(types.RoomCloseReasonAPIDelete)
		})
		wg.Wait()
		// a superseded close runs after the scan has released the room's lock
		require.Eventually(t, func() bool { return rm.GetRoom(ctx, roomName) == nil }, 5*time.Second, time.Millisecond)
		unlock, _ := rm.nameLocks.lock(ctx, roomName, false)
		unlock()

		require.False(t, rm.isSuperseded(room), "%s kept its superseded mark after its cleanup", roomName)
		mu.Lock()
		found, clearedRoom := decided[roomName], cleared[roomName]
		mu.Unlock()
		if found {
			superseded++
			require.False(t, clearedRoom, "%s, found superseded, cleared the recorded node's record", roomName)
			exists, err := store.RoomExists(ctx, roomName)
			require.NoError(t, err)
			require.True(t, exists, "%s, found superseded, deleted the recorded node's store entry", roomName)
		}
	}
	t.Logf("%d of 300 rooms found superseded", superseded)
	require.Positive(t, superseded)
}

// Under a Redis brownout, 5% of calls failing, a scan goes on past the rooms whose calls failed,
// so every live room is confirmed within a confirmation's lifetime.
func TestBrownoutKeepsConfirmingLiveRooms(t *testing.T) {
	ctx := context.Background()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	const rooms = 320
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	self := rm.currentNode.NodeID()
	var mu sync.Mutex
	calls, failed := 0, 0
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if calls++; calls%20 == 0 {
			failed++
			return "", false, fmt.Errorf("i/o timeout")
		}
		return self, false, nil
	})
	confirmed := map[livekit.RoomName]int{}
	router.ConfirmRoomNodeCalls(func(_ context.Context, roomName livekit.RoomName, _ time.Duration) error {
		mu.Lock()
		confirmed[roomName]++
		mu.Unlock()
		return nil
	})
	for range confirmedIntervals {
		rm.ReassertRooms(ctx, time.Second)
	}
	lapsed := 0
	for i := range rooms {
		if confirmed[livekit.RoomName(fmt.Sprintf("r%03d", i))] == 0 {
			lapsed++
		}
	}
	t.Logf("%d calls, %d failed; %d of %d live rooms got no confirmation in %d scans", calls, failed, lapsed, rooms, confirmedIntervals)
	require.Equal(t, confirmedIntervals*rooms, calls, "a scan skipped rooms")
	require.Zero(t, lapsed, "live rooms went a whole confirmation lifetime without being confirmed")
}

// When every call fails, Redis is likely unavailable, and a scan ends after failuresToStop rooms
// in a row failed (and the rooms then in flight) rather than trying every room.
func TestScanEndsWhenEveryCallFails(t *testing.T) {
	ctx := context.Background()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	const rooms = 320
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	router.ReassertRoomNodeReturns("", false, fmt.Errorf("connection refused"))
	rm.ReassertRooms(ctx, time.Second)
	calls := router.ReassertRoomNodeCallCount()
	require.GreaterOrEqual(t, calls, failuresToStop)
	require.LessOrEqual(t, calls, failuresToStop+reassertWorkers)
}

// A failure after a room's confirmation, in repairing its store entries (here ListParticipants,
// as when the store's keys are on a shard that is down while the record's is up), doesn't count
// toward ending the scan, so every room is still confirmed.
func TestStoreRepairFailuresDontEndTheScan(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	const rooms = 320
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	store.listParticipants = func(livekit.RoomName) error { return fmt.Errorf("CLUSTERDOWN") }
	rm.ReassertRooms(ctx, time.Second)
	t.Logf("%d of %d rooms confirmed, every store repair failed", router.ConfirmRoomNodeCallCount(), rooms)
	require.Equal(t, rooms, router.ConfirmRoomNodeCallCount(), "store repair failures kept rooms from being confirmed")
}

// failuresToStop counts rooms that failed in a row, not in all: failures scattered among rooms that
// succeed, half of all rooms here, never end the scan.
func TestScatteredFailuresDontEndTheScan(t *testing.T) {
	ctx := context.Background()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	const rooms, scans = 320, 3
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	self := rm.currentNode.NodeID()
	var failed atomic.Int64
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		j.mu.Lock()
		fail := j.rng.IntN(2) == 0
		j.mu.Unlock()
		if fail {
			failed.Add(1)
			return "", false, fmt.Errorf("connection reset")
		}
		return self, false, nil
	})
	for range scans {
		rm.ReassertRooms(ctx, time.Second)
	}
	calls := router.ReassertRoomNodeCallCount()
	t.Logf("%d calls in %d scans, %d failed", calls, scans, failed.Load())
	require.Equal(t, scans*rooms, calls, "scattered failures ended a scan")
}

// An outage whose calls hang rather than fail, ignoring their context as go-redis's blocked reads
// do, also ends the scan after failuresToStop rooms in a row, each waited for only to its call's
// deadline; and the next scan skips the rooms whose calls are still running.
func TestScanEndsWhenEveryCallHangs(t *testing.T) {
	ctx := context.Background()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	const rooms, interval, hang = 320, 100 * time.Millisecond, 2 * time.Second
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	router.ReassertRoomNodeCalls(func(context.Context, livekit.RoomName) (livekit.NodeID, bool, error) {
		select {
		case <-release:
		case <-time.After(hang):
		}
		return "", false, fmt.Errorf("i/o timeout")
	})
	start := time.Now()
	rm.ReassertRooms(ctx, interval)
	took := time.Since(start)
	calls := router.ReassertRoomNodeCallCount()
	t.Logf("first scan: %d calls, took %v (each call hangs %v)", calls, took, hang)
	require.GreaterOrEqual(t, calls, failuresToStop)
	require.LessOrEqual(t, calls, failuresToStop+reassertWorkers)
	require.Less(t, took, hang/2, "the scan waited for calls hanging past their deadline")

	rm.ReassertRooms(ctx, interval)
	again := router.ReassertRoomNodeCallCount() - calls
	t.Logf("second scan: %d calls", again)
	require.LessOrEqual(t, again, failuresToStop+reassertWorkers)
}

// slowStore makes LoadRoom take a while for some rooms, ignoring its context, as RedisStore's
// calls do.
type slowStore struct {
	*LocalStore
	delays map[livekit.RoomName]time.Duration
}

func (s *slowStore) LoadRoom(ctx context.Context, roomName livekit.RoomName, includeInternal bool) (*livekit.Room, *livekit.RoomInternal, error) {
	time.Sleep(s.delays[roomName])
	return s.LocalStore.LoadRoom(ctx, roomName, includeInternal)
}

// Closing idle rooms doesn't wait on a reassertion of a room it closes, even one whose store call
// ignores its context: each closed room's cleanup waits for its own reassertion, and the other
// idle rooms are cleaned up meanwhile.
func TestIdleRoomsCloseWhileAReassertionStoreCallIsSlow(t *testing.T) {
	ctx := context.Background()
	conf := testConfig(t)
	conf.RTC.TCPPort = 0
	conf.RTC.UDPPort = rtcconfig.PortRange{}
	node, err := routing.NewLocalNode(conf)
	require.NoError(t, err)
	router := &routingfakes.FakeRouter{}
	router.GetNodeForRoomReturns(node.Clone(), nil)
	router.ReassertRoomNodeReturns(node.NodeID(), false, nil)
	j := newJitter(t)
	const rooms = 12
	store := &slowStore{LocalStore: NewLocalStore(), delays: map[livekit.RoomName]time.Duration{}}
	slow := map[livekit.RoomName]bool{}
	for i := range rooms {
		// about a third of the rooms have a store call that takes 1 to 2 s
		if roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i)); i == 0 || j.rng.IntN(3) == 0 {
			store.delays[roomName] = time.Second + time.Duration(j.rng.Int64N(int64(time.Second)))
			slow[roomName] = true
		}
	}
	ra, err := NewRoomAllocator(conf, router, store.LocalStore)
	require.NoError(t, err)
	rm, err := NewLocalRoomManager(conf, store, node, router, ra, &telemetryfakes.FakeTelemetryService{}, nil, store.LocalStore, nil,
		utils.NewDefaultTimedVersionGenerator(), nil, psrpc.NewLocalMessageBus(), nil)
	require.NoError(t, err)
	t.Cleanup(rm.Stop)

	for i := range rooms {
		_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("idle-%d", i), EmptyTimeout: 1})
		require.NoError(t, err)
	}
	time.Sleep(1100 * time.Millisecond) // past their empty timeout

	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		rm.ReassertRooms(ctx, 100*time.Millisecond)
	}()
	time.Sleep(50 * time.Millisecond) // the scan is in the slow rooms' store calls
	start := time.Now()
	rm.CloseIdleRooms()
	took := time.Since(start)
	t.Logf("CloseIdleRooms took %v, %d of %d rooms slow", took, len(slow), rooms)
	require.Less(t, took, 500*time.Millisecond, "closing idle rooms waited on a reassertion's store call")

	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i))
		if !slow[roomName] {
			require.Eventually(t, func() bool { return rm.GetRoom(ctx, roomName) == nil }, 500*time.Millisecond, 5*time.Millisecond,
				"%s's cleanup waited on another room's reassertion", roomName)
		}
	}
	<-scanned
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i))
		require.Eventually(t, func() bool {
			exists, err := store.LocalStore.RoomExists(ctx, roomName)
			return err == nil && !exists && rm.GetRoom(ctx, roomName) == nil
		}, 5*time.Second, 10*time.Millisecond, "%s wasn't cleaned up", roomName)
	}
}

// Leave time to scan 320 rooms with race and lock checking enabled. The fake
// router's delays, call deadlines and confirmation lifetime all scale with this interval.
const routerBrownoutInterval = 300 * time.Millisecond

// Under a brownout in which 5% of calls hang until their deadline rather than failing fast, every
// scan still calls every room, and no live room goes a confirmation's lifetime unconfirmed unless
// its own calls hung scan after scan.
func TestBrownoutOfHangingCallsKeepsConfirmingLiveRooms(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	const rooms = 320
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	self := rm.currentNode.NodeID()
	var mu sync.Mutex
	calls, hung := 0, 0
	attempts := map[livekit.RoomName]int{}
	streak := map[livekit.RoomName]int{}
	maxStreak := map[livekit.RoomName]int{}
	router.ReassertRoomNodeCalls(func(ctx context.Context, roomName livekit.RoomName) (livekit.NodeID, bool, error) {
		mu.Lock()
		calls++
		attempts[roomName]++
		h := calls%20 == 0
		if h {
			hung++
			streak[roomName]++
			maxStreak[roomName] = max(maxStreak[roomName], streak[roomName])
		} else {
			streak[roomName] = 0
		}
		mu.Unlock()
		if h {
			<-ctx.Done()
			return "", false, ctx.Err()
		}
		return self, false, nil
	})
	start := time.Now()
	last := map[livekit.RoomName]time.Time{}
	maxGap := map[livekit.RoomName]time.Duration{}
	router.ConfirmRoomNodeCalls(func(_ context.Context, roomName livekit.RoomName, _ time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		prev, ok := last[roomName]
		if !ok {
			prev = start
		}
		now := time.Now()
		maxGap[roomName] = max(maxGap[roomName], now.Sub(prev))
		last[roomName] = now
		return nil
	})

	const interval = routerBrownoutInterval
	const scans = 30
	done := make(chan struct{})
	go func() {
		defer close(done)
		rm.ReassertRoomsEvery(ctx, interval)
	}()
	time.Sleep(scans * interval)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	end := time.Now()
	ttl := confirmedIntervals * interval
	lapsed, unexplained, fewest, worst := 0, 0, scans, time.Duration(0)
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("r%03d", i))
		fewest = min(fewest, attempts[roomName])
		gap := maxGap[roomName]
		if l, ok := last[roomName]; ok {
			gap = max(gap, end.Sub(l))
		} else {
			gap = end.Sub(start)
		}
		worst = max(worst, gap)
		if gap > ttl {
			lapsed++
			// a lapse needs about confirmedIntervals-1 of the room's own calls in a row to hang
			if maxStreak[roomName] < confirmedIntervals-1 {
				unexplained++
			}
		}
	}
	t.Logf("%d calls, %d hung to their deadline; every room called in at least %d of %d scans; longest unconfirmed %v (lifetime %v); %d of %d lapsed, %d without its own calls hanging in a row",
		calls, hung, fewest, scans, worst, ttl, lapsed, rooms, unexplained)
	require.GreaterOrEqual(t, fewest, scans-3, "scans didn't call every room")
	require.Zero(t, unexplained, "live rooms' confirmations lapsed though their own calls answered")
}

// A room still open at shutdown has no ordinary writes to drain here, but
// its cleanup must still share Stop's bounded wait for outstanding repairs.
func TestStopDuringActiveRoomRepair(t *testing.T) {
	ctx := t.Context()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	saved := stopCleanupWait
	stopCleanupWait = 50 * time.Millisecond
	defer func() { stopCleanupWait = saved }()
	const name = "active"
	_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name})
	require.NoError(t, err)
	router.ReassertRoomNodeReturns(rm.currentNode.NodeID(), true, nil)
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	store.beforeRepairRoom = func() {
		close(entered)
		<-resume
	}
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		rm.ReassertRooms(ctx, time.Minute)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("repair did not reach the store")
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		rm.Stop()
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		unblock()
		<-stopped
		t.Fatal("Stop waited for the outstanding repair")
	}
	check := func() {
		t.Helper()
		require.Nil(t, rm.GetRoom(ctx, name))
		exists, err := store.RoomExists(ctx, name)
		require.NoError(t, err)
		require.False(t, exists)
		require.Equal(t, 1, router.ClearRoomStateCallCount())
	}
	check()
	unblock()
	<-scanned
	require.Eventually(t, rm.RoomWorkDrained, time.Second, time.Millisecond)
	check()
}

// Stop returns only once every idle room's cleanup has run: it waits for the cleanups, and cleans
// up itself the rooms whose cleanup is still waiting on a reassertion after stopCleanupWait. Each
// room's state is deleted once, whichever runs the cleanup.
func TestStopFinishesPendingIdleCleanups(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	saved := stopCleanupWait
	stopCleanupWait = 200 * time.Millisecond
	t.Cleanup(func() { stopCleanupWait = saved })

	const rooms = 12
	holds := map[livekit.RoomName]time.Duration{}
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i))
		// some reassertions end before stopCleanupWait, some after Stop has given up waiting
		switch i {
		case 0:
			holds[roomName] = 350 * time.Millisecond
		case 1:
			holds[roomName] = 50 * time.Millisecond
		default:
			holds[roomName] = time.Duration(j.rng.Int64N(int64(400 * time.Millisecond)))
		}
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
		require.NoError(t, err)
	}
	var entered sync.WaitGroup
	entered.Add(rooms)
	// each reassertion holds its room's lock for a while, ignoring its context
	router.ReassertRoomNodeCalls(func(_ context.Context, roomName livekit.RoomName) (livekit.NodeID, bool, error) {
		entered.Done()
		time.Sleep(holds[roomName])
		return rm.currentNode.NodeID(), false, nil
	})
	var mu sync.Mutex
	cleared := map[livekit.RoomName]int{}
	router.ClearRoomStateCalls(func(_ context.Context, roomName livekit.RoomName, _ string) error {
		mu.Lock()
		cleared[roomName]++
		mu.Unlock()
		return nil
	})
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		rm.ReassertRooms(ctx, time.Minute)
	}()
	entered.Wait()

	for i := range rooms {
		rm.GetRoom(ctx, livekit.RoomName(fmt.Sprintf("idle-%d", i))).Close(types.RoomCloseReasonIdleTimeout)
	}
	rm.Stop()

	mu.Lock()
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i))
		require.True(t, rm.GetRoom(ctx, roomName) == nil, "%s is still in the map after Stop (held %v)", roomName, holds[roomName])
		exists, err := store.RoomExists(ctx, roomName)
		require.NoError(t, err)
		require.False(t, exists, "%s's store entry outlived Stop (held %v)", roomName, holds[roomName])
		require.Equal(t, 1, cleared[roomName], "%s's record wasn't cleared once by Stop (held %v)", roomName, holds[roomName])
	}
	mu.Unlock()

	<-scanned
	require.Eventually(t, func() bool { return rm.idleCleanups.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for roomName, n := range cleared {
		require.Equal(t, 1, n, "%s was cleaned up twice", roomName)
	}
}

// Stop's fallback cleanup of a room whose own cleanup is still waiting can run at once with that
// cleanup. Whichever takes the instance out of the map also takes its superseded mark, so a
// superseded room never has the recorded node's state deleted, whichever cleanup wins.
func TestStopFallbackAndOwnCleanupDontSplitTheSupersededMark(t *testing.T) {
	ctx := context.Background()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	const rounds = 2000
	bad := 0
	for i := range rounds {
		roomName := livekit.RoomName(fmt.Sprintf("s%d", i))
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
		require.NoError(t, err)
		room := rm.GetRoom(ctx, roomName)
		room.OnClose(nil)                     // the two cleanups are run by hand below
		rm.superseded.Store(room, struct{}{}) // found superseded, then closed as idle
		room.Close(types.RoomCloseReasonIdleTimeout)
		j.mu.Lock()
		spinOwn, spinStop := j.rng.IntN(4), j.rng.IntN(4)
		j.mu.Unlock()
		before := router.ClearRoomStateCallCount()
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() { // the room's own cleanup, holding its lock
			<-start
			for range spinOwn {
				runtime.Gosched()
			}
			rm.cleanUpClosedRoom(ctx, room, types.RoomCloseReasonIdleTimeout)
		})
		wg.Go(func() { // Stop's fallback, without the lock
			<-start
			for range spinStop {
				runtime.Gosched()
			}
			rm.cleanUpClosedRoomLocked(ctx, room, types.RoomCloseReasonIdleTimeout)
		})
		close(start)
		wg.Wait()
		if router.ClearRoomStateCallCount() != before {
			bad++
		}
		require.False(t, rm.isSuperseded(room), "%s's mark was left", roomName)
	}
	t.Logf("%d of %d superseded rooms had the recorded node's state deleted", bad, rounds)
	require.Zero(t, bad)
}

// Stop waits for an idle room's cleanup while the room's reassertion still writes, rather than
// cleaning the room up at once: a cleanup that ran before the reassertion's store write would
// leave that write's store entry behind.
func TestStopWaitsForCleanupsBehindAReassertionsWrites(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	saved := stopCleanupWait
	stopCleanupWait = 2 * time.Second
	t.Cleanup(func() { stopCleanupWait = saved })

	const rooms = 8
	holds := map[livekit.RoomName]time.Duration{}
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i))
		holds[roomName] = 20*time.Millisecond + time.Duration(j.rng.Int64N(int64(150*time.Millisecond)))
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
		require.NoError(t, err)
	}
	// every record is new, so each reassertion stores its room again, after a while
	router.ReassertRoomNodeReturns(rm.currentNode.NodeID(), true, nil)
	var entered sync.WaitGroup
	entered.Add(rooms)
	var mu sync.Mutex
	writing := map[string]bool{}
	hook := func(roomName string) {
		mu.Lock()
		first := !writing[roomName]
		writing[roomName] = true
		mu.Unlock()
		if first {
			entered.Done()
			time.Sleep(holds[livekit.RoomName(roomName)])
		}
	}
	wrapped := &namedStoreHook{hookedStore: store, before: hook}
	rm.roomStore = wrapped
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		rm.ReassertRooms(ctx, time.Minute)
	}()
	entered.Wait()
	for i := range rooms {
		rm.GetRoom(ctx, livekit.RoomName(fmt.Sprintf("idle-%d", i))).Close(types.RoomCloseReasonIdleTimeout)
	}
	rm.Stop()
	<-scanned
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("idle-%d", i))
		exists, err := store.LocalStore.RoomExists(ctx, roomName)
		require.NoError(t, err)
		require.False(t, exists, "%s's store entry, written by its reassertion, outlived Stop (held %v)", roomName, holds[roomName])
	}
}

// namedStoreHook runs before, with the room's name, ahead of each RepairRoom.
type namedStoreHook struct {
	*hookedStore
	before func(roomName string)
}

func (s *namedStoreHook) RepairRoom(ctx context.Context, name livekit.RoomName, snapshot RoomSnapshot) error {
	return s.hookedStore.RepairRoom(ctx, name, func() (*livekit.Room, *livekit.RoomInternal, error) {
		room, internal, err := snapshot()
		s.before(string(name))
		return room, internal, err
	})
}

// confirmWatch records, per room, the longest time between confirmations until end is set.
type confirmWatch struct {
	mu     sync.Mutex
	start  time.Time
	end    time.Time
	last   map[livekit.RoomName]time.Time
	maxGap map[livekit.RoomName]time.Duration
}

func watchConfirmations(router *routingfakes.FakeRouter) *confirmWatch {
	w := &confirmWatch{start: time.Now(), last: map[livekit.RoomName]time.Time{}, maxGap: map[livekit.RoomName]time.Duration{}}
	router.ConfirmRoomNodeCalls(func(_ context.Context, roomName livekit.RoomName, _ time.Duration) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.end.IsZero() {
			return nil
		}
		prev, ok := w.last[roomName]
		if !ok {
			prev = w.start
		}
		now := time.Now()
		w.maxGap[roomName] = max(w.maxGap[roomName], now.Sub(prev))
		w.last[roomName] = now
		return nil
	})
	return w
}

// runFor runs ReassertRoomsEvery for scans intervals, then ends the watch.
func (w *confirmWatch) runFor(rm *RoomManager, interval time.Duration, scans int) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rm.ReassertRoomsEvery(ctx, interval)
	}()
	time.Sleep(time.Duration(scans) * interval)
	w.mu.Lock()
	w.end = time.Now()
	w.mu.Unlock()
	cancel()
	<-done
}

// gap is the longest time the room went unconfirmed.
func (w *confirmWatch) gap(roomName livekit.RoomName) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if l, ok := w.last[roomName]; ok {
		return max(w.maxGap[roomName], w.end.Sub(l))
	}
	return w.end.Sub(w.start)
}

// A store call that ignores its context, as RedisStore's do, and hangs past its deadline (here 1.5
// intervals, as go-redis's 3 s ReadTimeout is at the default 2 s interval) holds up its worker only
// to the call's deadline, so a brownout of such calls lets no live room's confirmation lapse.
func TestStoreCallsHangingPastTheirDeadlineKeepConfirmingLiveRooms(t *testing.T) {
	const rooms, interval, scans = 320, 100 * time.Millisecond, 30
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	var calls, hung atomic.Int64
	hang := func() {
		if calls.Add(1)%20 == 0 {
			hung.Add(1)
			time.Sleep(interval * 3 / 2)
		}
	}
	store.loadRoom = func(livekit.RoomName) { hang() }
	store.listParticipants = func(livekit.RoomName) error { hang(); return nil }
	w := watchConfirmations(router)
	w.runFor(rm, interval, scans)
	lapsed, worst := 0, time.Duration(0)
	for i := range rooms {
		gap := w.gap(livekit.RoomName(fmt.Sprintf("r%03d", i)))
		worst = max(worst, gap)
		if gap > confirmedIntervals*interval {
			lapsed++
		}
	}
	t.Logf("%d store calls, %d hung %v ignoring their context; longest unconfirmed %v (lifetime %v); %d of %d lapsed",
		calls.Load(), hung.Load(), interval*3/2, worst, confirmedIntervals*interval, lapsed, rooms)
	require.Zero(t, lapsed, "live rooms lapsed behind store calls hanging past their deadline")
}

// The same for the record's calls: 5% of ReassertRoomNode calls hang a whole confirmation lifetime
// ignoring their context, as go-redis's blocked reads can. A room whose own call hung may lapse;
// no other room does.
func TestRecordCallsHangingPastTheirDeadlineKeepConfirmingLiveRooms(t *testing.T) {
	const rooms, interval, scans = 320, routerBrownoutInterval, 30
	ctx := context.Background()
	rm, router, _ := hookedTestRoomManager(t, testConfig(t))
	for i := range rooms {
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: fmt.Sprintf("r%03d", i)})
		require.NoError(t, err)
	}
	self := rm.currentNode.NodeID()
	var mu sync.Mutex
	calls := 0
	hangs := map[livekit.RoomName]int{}
	router.ReassertRoomNodeCalls(func(_ context.Context, roomName livekit.RoomName) (livekit.NodeID, bool, error) {
		mu.Lock()
		calls++
		h := calls%20 == 0
		if h {
			hangs[roomName]++
		}
		mu.Unlock()
		if h {
			time.Sleep(confirmedIntervals * interval)
		}
		return self, false, nil
	})
	w := watchConfirmations(router)
	w.runFor(rm, interval, scans)
	mu.Lock()
	defer mu.Unlock()
	lapsed, unexplained, worst := 0, 0, time.Duration(0)
	for i := range rooms {
		roomName := livekit.RoomName(fmt.Sprintf("r%03d", i))
		gap := w.gap(roomName)
		worst = max(worst, gap)
		if gap > confirmedIntervals*interval {
			lapsed++
			if hangs[roomName] == 0 {
				unexplained++
			}
		}
	}
	t.Logf("%d record calls, 1 in 20 hung %v ignoring its context; longest unconfirmed %v (lifetime %v); %d of %d lapsed, %d of them without a hang of their own",
		calls, confirmedIntervals*interval, worst, confirmedIntervals*interval, lapsed, rooms, unexplained)
	require.Zero(t, unexplained, "live rooms lapsed behind other rooms' calls hanging past their deadline")
}

// A store write still running past its deadline keeps the room's lock until it lands, so the scan
// moves on without waiting for it, and the room's close cleanup, waiting for the lock, runs after
// the write and deletes what it wrote.
func TestWriteRunningPastItsDeadlineLandsBeforeTheCleanup(t *testing.T) {
	ctx := context.Background()
	rm, router, store := hookedTestRoomManager(t, testConfig(t))
	j := newJitter(t)
	const interval = 100 * time.Millisecond
	for round := range 10 {
		roomName := livekit.RoomName(fmt.Sprintf("w%d", round))
		_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(roomName)})
		require.NoError(t, err)
		room := rm.GetRoom(ctx, roomName)
		// a record this call made: the scan stores the room again, and the write hangs
		router.ReassertRoomNodeReturns(rm.currentNode.NodeID(), true, nil)
		hold := interval + time.Duration(j.rng.Int64N(int64(2*interval)))
		writing := make(chan struct{})
		var once sync.Once
		store.beforeRepairRoom = func() {
			once.Do(func() {
				close(writing)
				time.Sleep(hold)
			})
		}
		start := time.Now()
		rm.ReassertRooms(ctx, interval)
		took := time.Since(start)
		<-writing
		store.beforeRepairRoom = nil
		require.Less(t, took, hold, "the scan waited for a write running past its deadline")

		// a second scan skips the room, as the write still holds its lock
		before := router.ReassertRoomNodeCallCount()
		rm.ReassertRooms(ctx, interval)
		require.Equal(t, before, router.ReassertRoomNodeCallCount(), "a scan reasserted a room whose write is still running")

		room.Close(types.RoomCloseReasonAPIDelete) // its cleanup waits for the write
		exists, err := store.LocalStore.RoomExists(ctx, roomName)
		require.NoError(t, err)
		require.False(t, exists, "the write landed after the room's cleanup (held %v, scan took %v)", hold, took)
	}
}

func TestStopWaitsForStartedCleanup(t *testing.T) {
	saved := stopCleanupWait
	stopCleanupWait = 50 * time.Millisecond
	defer func() { stopCleanupWait = saved }()
	for _, reason := range []types.RoomCloseReason{types.RoomCloseReasonIdleTimeout, types.RoomCloseReasonAPIDelete} {
		t.Run(fmt.Sprint(reason), func(t *testing.T) {
			ctx := t.Context()
			rm, router, store := reassertTestRoomManager(t, testConfig(t))
			_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: "slow"})
			require.NoError(t, err)
			room := rm.GetRoom(ctx, "slow")
			entered, resume, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			router.ReleaseRoomNodeCalls(func(context.Context, livekit.RoomName) error { close(entered); <-resume; return nil })
			go room.Close(reason)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("cleanup did not start")
			}
			go func() { defer close(stopped); rm.Stop() }()
			select {
			case <-stopped:
				t.Fatal("Stop abandoned a running cleanup")
			case <-time.After(3 * stopCleanupWait):
			}
			unblock()
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown did not finish")
			}
			require.Nil(t, rm.GetRoom(ctx, "slow"))
			exists, err := store.RoomExists(ctx, "slow")
			require.NoError(t, err)
			require.False(t, exists)
			require.Equal(t, 1, router.ClearRoomStateCallCount())
		})
	}
}

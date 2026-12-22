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
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/routing/selector"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/types"
)

const (
	// reassertWorkers is how many rooms a reassertion scan works on at once.
	reassertWorkers = 16
	// Include calls that outlive their workers. A full budget defers the rest of the
	// scan instead of adding another batch of calls on every tick.
	maxReassertInFlight = 40
	// callDeadlineDivisor sets each Redis call's deadline in a reassertion to the interval
	// divided by it: a worker waits that long at most for any one call (callDeadlines.do).
	callDeadlineDivisor = 4
	// confirmedIntervals is how many reassertion intervals a node's confirmation that it runs
	// a room lasts without being renewed.
	confirmedIntervals = 5
	// unconfirmedIntervals is how many reassertion intervals a record may name a node that
	// hasn't confirmed running the room before a node running it takes the record over.
	unconfirmedIntervals = 2
	// failuresToStop is how many rooms in a row whose calls failed before the room was
	// confirmed end a scan: Redis is then likely unavailable.
	failuresToStop = 2 * reassertWorkers
)

// ReassertRoomsEvery runs ReassertRooms every interval until ctx is done. A scan that runs past
// the interval delays the next one; scans never overlap.
func (r *RoomManager) ReassertRoomsEvery(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.ReassertRooms(ctx, interval)
		}
	}
}

// ReassertRooms repairs each room this node runs: the room's node record when it has none,
// and with it the room's store entry;
// the store entry when the store has lost the room; and each participant the store lacks. When the
// record names another available node, that node runs the room, and this copy is closed as
// superseded, its participants told to reconnect so they join the recorded copy. When the record
// names a node that is no longer available, this node takes the room over.
//
// A node closes its copy only for a node that has confirmed running the room: each node confirms
// the rooms whose record names it on every call. A record naming an available node that hasn't
// confirmed is a placement whose node has yet to create the room, or never will (its create
// failed); once it stays unconfirmed for unconfirmedIntervals, this node takes the record over.
//
// reassertWorkers workers take the rooms one at a time, each picking up the next room as soon as
// it is done with one, and a worker waits for each Redis call up to a fraction of the interval
// (callDeadlineDivisor), whether or not the call honours its context. A call still running then
// keeps the room's lock and its permit until it returns. When all permits are busy the scan
// waits at most one call deadline for progress, then resumes with the deferred rooms next time.
// failuresToStop rooms in a row whose calls failed before the room was
// confirmed end the scan, as Redis is likely unavailable; the next scan tries again. A failure
// after the confirmation, in repairing the room's store entries, doesn't count toward it.
func (r *RoomManager) ReassertRooms(ctx context.Context, interval time.Duration) {
	r.lock.RLock()
	rooms := maps.Clone(r.rooms)
	next := r.reassertNext
	r.lock.RUnlock()
	names := slices.Sorted(maps.Keys(rooms))
	start, _ := slices.BinarySearch(names, next)

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var failures atomic.Int64
	work := make(chan *rtc.Room)
	var wg sync.WaitGroup
	for range min(reassertWorkers, len(rooms)) {
		wg.Go(func() {
			for room := range work {
				confirmed, err := r.reassertRoom(ctx, room, interval)
				if errors.Is(err, errRoomBusy) {
					// a call of an earlier reassertion, or the room's cleanup, still holds the
					// room's lock: the room is neither a success nor a failure this scan
					continue
				}
				if err != nil && ctx.Err() == nil {
					room.Logger().Warnw("could not reassert room", err)
				}
				// only a failure before the room's confirmation counts toward ending the scan: a
				// failed store repair after it doesn't keep the other rooms from being confirmed
				if err == nil || confirmed {
					failures.Store(0)
				} else if failures.Add(1) >= failuresToStop {
					stop()
				}
			}
		})
	}
	var resume livekit.RoomName
feed:
	for i := range names {
		name := names[(start+i)%len(names)]
		select {
		case r.reassertSlots <- struct{}{}:
		default:
			select {
			case r.reassertSlots <- struct{}{}:
			case <-time.After(interval / callDeadlineDivisor):
				resume = name
				break feed
			case <-ctx.Done():
				resume = name
				break feed
			}
		}
		select {
		case work <- rooms[name]:
		case <-ctx.Done():
			<-r.reassertSlots
			resume = name
			break feed
		}
	}
	close(work)
	wg.Wait()
	r.lock.Lock()
	r.reassertNext = resume
	r.lock.Unlock()
}

func (r *RoomManager) reassertRoom(ctx context.Context, room *rtc.Room, interval time.Duration) (confirmed bool, err error) {
	// The room's close cleanup waits for this lock, so a room seen live under it is cleaned up
	// only after this reassertion's writes, which the cleanup then deletes with the rest. A call
	// still running at its deadline keeps the lock until it returns (callDeadlines.do).
	roomName := room.Name()
	unlock, ok := r.roomLocks.tryLock(roomName)
	if !ok {
		<-r.reassertSlots
		return false, errRoomBusy
	}
	calls := &callDeadlines{parent: ctx, deadline: interval / callDeadlineDivisor, unlock: func() {
		unlock()
		<-r.reassertSlots
	}}
	superseded := false
	defer func() {
		calls.release()
		if superseded {
			// closing runs the room's close cleanup, which takes the lock
			for _, p := range room.GetParticipants() {
				p.IssueFullReconnect(types.ParticipantCloseReasonRoomClosed)
			}
			room.Close(types.RoomCloseReasonSuperseded)
		}
	}()
	if !r.isLive(room) {
		return false, nil
	}

	self := r.currentNode.NodeID()
	var owner livekit.NodeID
	var recorded bool
	err = calls.do(func(ctx context.Context) (err error) {
		owner, recorded, err = r.router.ReassertRoomNode(ctx, roomName)
		return err
	})
	if err != nil {
		return false, err
	}
	if !r.isLive(room) {
		// it closed during the call; its cleanup, waiting for the lock, deletes the record
		return false, nil
	}
	if owner == "" {
		return false, errRoomBusy
	}
	if owner != self {
		available, err := r.nodeAvailable(calls, owner)
		if err != nil {
			return false, err
		}
		if available {
			var ownerConfirmed bool
			err := calls.do(func(ctx context.Context) (err error) {
				ownerConfirmed, err = r.router.IsRoomNodeConfirmed(ctx, roomName, owner)
				return err
			})
			if err != nil {
				return false, err
			}
			if ownerConfirmed {
				r.unconfirmed.Delete(roomName)
				// Marked under the lock, which the room's close cleanup waits for, so the cleanup
				// sees the mark and deletes it, whatever the room closes for: closing it here, or
				// an idle close or delete since the check above. A marked room writes nothing to
				// the room's store entries, and its cleanup leaves them, as they belong to owner.
				r.superseded.Store(room, struct{}{})
				if superseded = r.isLive(room); superseded {
					room.Logger().Infow("room is recorded on another node, closing this copy", "recordedNodeID", owner)
				}
				return false, nil
			}
			if !r.unconfirmedPast(roomName, owner, unconfirmedIntervals*interval) {
				return false, nil
			}
			room.Logger().Infow("room is recorded on a node that doesn't run it", "recordedNodeID", owner)
		}
		from := owner
		if err = calls.do(func(ctx context.Context) (err error) {
			owner, err = r.router.TakeOverRoomNode(ctx, roomName, from, available)
			return err
		}); err != nil {
			return false, err
		}
		if owner != self {
			// The owner changed or confirmed since our observation. Restart grace.
			r.unconfirmed.Delete(roomName)
			return false, nil
		}
		room.Logger().Infow("took over the room", "fromNodeID", from)
		recorded = true
	}
	r.unconfirmed.Delete(roomName)
	if err := calls.do(func(ctx context.Context) error {
		return r.router.ConfirmRoomNode(ctx, roomName, confirmedIntervals*interval)
	}); err != nil {
		return false, err
	}
	// a record this call made means the room's state was lost with it (Redis lost its data, or
	// another copy closed and deleted it), even when an update has stored the room since
	if !recorded {
		var exists bool
		err := calls.do(func(ctx context.Context) (err error) {
			exists, err = r.roomStore.RoomExists(ctx, roomName)
			return err
		})
		if err != nil {
			return true, err
		}
		recorded = !exists
	}
	if recorded {
		room.Logger().Infow("room's record or store entry was missing, storing it again")
		if err := calls.do(func(ctx context.Context) error {
			return r.roomStore.RepairRoom(ctx, roomName, func() (*livekit.Room, *livekit.RoomInternal, error) {
				// The reservation itself may have stalled while the room changed
				// hands, closed, or was recreated with the same SID.
				if !r.isLive(room) {
					return nil, nil, nil
				}
				if err := r.router.ConfirmRoomNode(ctx, roomName, confirmedIntervals*interval); err != nil {
					return nil, nil, err
				}
				return room.ToProto(), room.Internal(), nil
			})
		}); err != nil {
			return true, err
		}
	}
	return true, r.reassertParticipants(calls, room)
}

// reassertParticipants stores each participant of the room that the store lacks, or holds as
// another session, checked on every call, whether or not the room's record or store entry was
// lost: a join can store the room again before a scan, and a store write can fail.
func (r *RoomManager) reassertParticipants(calls *callDeadlines, room *rtc.Room) error {
	roomName := room.Name()
	var stored []*livekit.ParticipantInfo
	err := calls.do(func(ctx context.Context) (err error) {
		stored, err = r.roomStore.ListParticipants(ctx, roomName)
		return err
	})
	if err != nil {
		return err
	}
	observed := make(map[string]*livekit.ParticipantInfo, len(stored))
	for _, p := range stored {
		observed[p.Identity] = p
	}
	for _, p := range room.GetParticipants() {
		prev := observed[string(p.Identity())]
		if p.IsClosed() || p.IsDisconnected() || prev.GetSid() == string(p.ID()) {
			continue
		}
		room.Logger().Infow("participant's store entry was missing, storing it again", "participant", p.Identity())
		info := p.ToProto()
		if err := calls.do(func(ctx context.Context) error {
			if !r.isLive(room) || room.GetParticipant(p.Identity()) != p || p.IsClosed() || p.IsDisconnected() {
				return nil
			}
			// A concurrent write wins over this scan.
			_, err := r.roomStore.RepairParticipant(ctx, roomName, prev, info)
			// Even a write that times out can land after the participant's leave. Reconcile
			// before releasing the room and its permit, including after the scan moved on.
			if p.IsClosed() || p.IsDisconnected() || room.GetParticipant(p.Identity()) != p || !r.isLive(room) {
				return errors.Join(err, r.deleteParticipantAfterWrite(ctx, roomName, p, calls.deadline))
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// errRoomBusy is a room skipped by a scan, as its lock is held: by a call of an earlier
// reassertion still running past its deadline, or by the room's close cleanup.
var errRoomBusy = errors.New("room is busy")

// callDeadlines bounds how long a room's reassertion waits for each of its Redis calls. The
// bound is kept here rather than left to the call's context: go-redis, as livekit's client is
// configured (no ContextTimeoutEnabled), bounds a blocked read by its ReadTimeout and retries, not
// by the context's deadline, and RedisStore and ListNodes don't use the caller's context at all.
type callDeadlines struct {
	parent   context.Context
	deadline time.Duration
	cancel   context.CancelFunc
	// unlock releases the room's lock; do hands it to a call still running at its deadline
	unlock func()
}

// do runs call with a context whose deadline is the next call's, and waits for it up to that
// deadline. A call still running then is left to finish on its own, and it releases the room's
// lock when it returns, so its write still lands before the room's close cleanup runs; do then
// returns an error, and the reassertion makes no further calls.
func (c *callDeadlines) do(call func(ctx context.Context) error) error {
	c.stop()
	ctx, cancel := context.WithTimeout(c.parent, c.deadline)
	c.cancel = cancel
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-done: // it returned at its deadline
		return err
	default:
	}
	unlock := c.unlock
	c.unlock = nil
	go func() {
		<-done
		if unlock != nil {
			unlock()
		}
	}()
	return fmt.Errorf("call still running at its deadline: %w", ctx.Err())
}

func (c *callDeadlines) stop() {
	if c.cancel != nil {
		c.cancel()
	}
}

// release ends the last call's context and releases the room's lock, unless a call still running
// holds it.
func (c *callDeadlines) release() {
	c.stop()
	if c.unlock != nil {
		c.unlock()
		c.unlock = nil
	}
}

// unconfirmedRecord is when a scan first found a room's record naming a node that hasn't
// confirmed running the room.
type unconfirmedRecord struct {
	nodeID livekit.NodeID
	since  time.Time
}

// unconfirmedPast reports whether the room's record has named nodeID, unconfirmed, for longer
// than grace, starting the count when it named another node or none before.
func (r *RoomManager) unconfirmedPast(roomName livekit.RoomName, nodeID livekit.NodeID, grace time.Duration) bool {
	v, _ := r.unconfirmed.LoadOrStore(roomName, unconfirmedRecord{nodeID: nodeID, since: time.Now()})
	seen := v.(unconfirmedRecord)
	if seen.nodeID != nodeID {
		r.unconfirmed.Store(roomName, unconfirmedRecord{nodeID: nodeID, since: time.Now()})
		return false
	}
	return time.Since(seen.since) >= grace
}

// isSuperseded reports whether room is closing because another node runs it.
func (r *RoomManager) isSuperseded(room *rtc.Room) bool {
	_, ok := r.superseded.Load(room)
	return ok
}

// isLive reports whether room is the running instance of its room on this node.
func (r *RoomManager) isLive(room *rtc.Room) bool {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.rooms[room.Name()] == room && !room.IsClosed()
}

func (r *RoomManager) nodeAvailable(calls *callDeadlines, nodeID livekit.NodeID) (bool, error) {
	var nodes []*livekit.Node
	err := calls.do(func(context.Context) (err error) {
		nodes, err = r.router.ListNodes()
		return err
	})
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if livekit.NodeID(n.Id) == nodeID {
			return selector.IsAvailable(n), nil
		}
	}
	return false, nil
}

// roomLocks hands out a mutex per room name, kept while anyone holds or waits for it.
type roomLocks struct {
	mu    sync.Mutex
	locks map[livekit.RoomName]*roomLock
}

type roomLock struct {
	sync.Mutex
	refs int
}

// Pin the entry so neither Lock nor TryLock needs to run under the map lock.
// A worker can return to the map while a timed-out call still holds a room lock.
func (l *roomLocks) retain(roomName livekit.RoomName) *roomLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = make(map[livekit.RoomName]*roomLock)
	}
	rl := l.locks[roomName]
	if rl == nil {
		rl = &roomLock{}
		l.locks[roomName] = rl
	}
	rl.refs++
	return rl
}

func (l *roomLocks) release(roomName livekit.RoomName, rl *roomLock) {
	l.mu.Lock()
	if rl.refs--; rl.refs == 0 {
		delete(l.locks, roomName)
	}
	l.mu.Unlock()
}

func (l *roomLocks) lock(roomName livekit.RoomName) (unlock func()) {
	rl := l.retain(roomName)
	rl.Lock()
	return l.unlocker(roomName, rl)
}

// tryLock is lock, but returns at once, with ok false, when the room's lock is held.
func (l *roomLocks) tryLock(roomName livekit.RoomName) (unlock func(), ok bool) {
	rl := l.retain(roomName)
	if !rl.TryLock() {
		l.release(roomName, rl)
		return nil, false
	}
	return l.unlocker(roomName, rl), true
}

func (l *roomLocks) unlocker(roomName livekit.RoomName, rl *roomLock) func() {
	return func() {
		rl.Unlock()
		l.release(roomName, rl)
	}
}

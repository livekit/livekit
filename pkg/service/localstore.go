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

package service

import (
	"container/list"
	"context"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils"
)

var _ OSSServiceStore = (*LocalStore)(nil)

const tokenRevocationCleanupInterval = time.Minute

type tokenRevocation struct {
	id        string
	notBefore time.Time
	expiresAt time.Time
	expireEle *list.Element
}

// encapsulates CRUD operations for room settings
type LocalStore struct {
	// map of roomName => room
	rooms        map[livekit.RoomName]*livekit.Room
	roomInternal map[livekit.RoomName]*livekit.RoomInternal
	roomRepairs  map[livekit.RoomName]*RoomSnapshot
	// map of roomName => { identity: participant }
	participants map[livekit.RoomName]map[livekit.ParticipantIdentity]*livekit.ParticipantInfo

	agentDispatches map[livekit.RoomName]map[string]*livekit.AgentDispatch
	agentJobs       map[livekit.RoomName]map[string]*livekit.Job

	revocationLock   sync.RWMutex
	tokenRevocations map[string]*tokenRevocation
	// ordered by expiresAt
	tokenRevocationQueue  list.List
	lastRevocationCleanup time.Time

	lock       sync.RWMutex
	globalLock sync.Mutex
}

func NewLocalStore() *LocalStore {
	return &LocalStore{
		rooms:                 make(map[livekit.RoomName]*livekit.Room),
		roomInternal:          make(map[livekit.RoomName]*livekit.RoomInternal),
		roomRepairs:           make(map[livekit.RoomName]*RoomSnapshot),
		participants:          make(map[livekit.RoomName]map[livekit.ParticipantIdentity]*livekit.ParticipantInfo),
		agentDispatches:       make(map[livekit.RoomName]map[string]*livekit.AgentDispatch),
		agentJobs:             make(map[livekit.RoomName]map[string]*livekit.Job),
		tokenRevocations:      make(map[string]*tokenRevocation),
		lastRevocationCleanup: time.Now(),

		lock: sync.RWMutex{},
	}
}

func (s *LocalStore) StoreRoom(_ context.Context, room *livekit.Room, internal *livekit.RoomInternal) error {
	if room.CreationTime == 0 {
		now := time.Now()
		room.CreationTime = now.Unix()
		room.CreationTimeMs = now.UnixMilli()
	}
	roomName := livekit.RoomName(room.Name)

	s.lock.Lock()
	delete(s.roomRepairs, roomName)
	s.rooms[roomName] = room
	s.roomInternal[roomName] = internal
	s.lock.Unlock()

	return nil
}

func (s *LocalStore) RepairRoom(_ context.Context, name livekit.RoomName, snapshot RoomSnapshot) error {
	s.lock.Lock()
	s.roomRepairs[name] = &snapshot
	s.lock.Unlock()

	room, internal, err := snapshot()
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.roomRepairs[name] == &snapshot {
		delete(s.roomRepairs, name)
		if err == nil && room != nil {
			s.rooms[name] = room
			s.roomInternal[name] = internal
		}
	}
	return err
}

func (s *LocalStore) LoadRoom(_ context.Context, roomName livekit.RoomName, includeInternal bool) (*livekit.Room, *livekit.RoomInternal, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	room := s.rooms[roomName]
	if room == nil {
		return nil, nil, ErrRoomNotFound
	}

	var internal *livekit.RoomInternal
	if includeInternal {
		internal = s.roomInternal[roomName]
	}

	return proto.CloneOf(room), proto.CloneOf(internal), nil
}

func (s *LocalStore) RoomExists(ctx context.Context, roomName livekit.RoomName) (bool, error) {
	_, _, err := s.LoadRoom(ctx, roomName, false)
	if err == ErrRoomNotFound {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}

func (s *LocalStore) ListRooms(_ context.Context, roomNames []livekit.RoomName) ([]*livekit.Room, error) {
	names := make(map[livekit.RoomName]struct{}, len(roomNames))
	for _, name := range roomNames {
		names[name] = struct{}{}
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	rooms := make([]*livekit.Room, 0, len(s.rooms))
	for _, r := range s.rooms {
		_, found := names[livekit.RoomName(r.Name)]
		if roomNames == nil || found {
			rooms = append(rooms, r)
		}
	}
	return rooms, nil
}

func (s *LocalStore) DeleteRoom(_ context.Context, roomName livekit.RoomName) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	delete(s.roomRepairs, roomName)
	delete(s.participants, roomName)
	delete(s.rooms, roomName)
	delete(s.roomInternal, roomName)
	delete(s.agentDispatches, roomName)
	delete(s.agentJobs, roomName)
	return nil
}

func (s *LocalStore) DeleteRoomIfOwner(ctx context.Context, name livekit.RoomName, _ livekit.NodeID, clear func(string) error) error {
	// Only one node uses a local store. The manager holds the name lock.
	if err := s.DeleteRoom(ctx, name); err != nil {
		return err
	}
	return clear("")
}

func (s *LocalStore) LockRoom(_ context.Context, _ livekit.RoomName, _ time.Duration) (string, error) {
	// local rooms lock & unlock globally
	s.globalLock.Lock()
	return "", nil
}

func (s *LocalStore) UnlockRoom(_ context.Context, _ livekit.RoomName, _ string) error {
	s.globalLock.Unlock()
	return nil
}

func (s *LocalStore) StoreParticipant(_ context.Context, roomName livekit.RoomName, participant *livekit.ParticipantInfo) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.storeParticipantLocked(roomName, participant)
	return nil
}

func (s *LocalStore) RepairParticipant(_ context.Context, roomName livekit.RoomName, observed, participant *livekit.ParticipantInfo) (bool, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if current := s.participants[roomName][livekit.ParticipantIdentity(participant.Identity)]; !proto.Equal(current, observed) {
		return false, nil
	}
	s.storeParticipantLocked(roomName, participant)
	return true, nil
}

func (s *LocalStore) storeParticipantLocked(roomName livekit.RoomName, participant *livekit.ParticipantInfo) {
	roomParticipants := s.participants[roomName]
	if roomParticipants == nil {
		roomParticipants = make(map[livekit.ParticipantIdentity]*livekit.ParticipantInfo)
		s.participants[roomName] = roomParticipants
	}
	roomParticipants[livekit.ParticipantIdentity(participant.Identity)] = participant
}

func (s *LocalStore) LoadParticipant(_ context.Context, roomName livekit.RoomName, identity livekit.ParticipantIdentity) (*livekit.ParticipantInfo, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	roomParticipants := s.participants[roomName]
	if roomParticipants == nil {
		return nil, ErrParticipantNotFound
	}
	participant := roomParticipants[identity]
	if participant == nil {
		return nil, ErrParticipantNotFound
	}
	return participant, nil
}

func (s *LocalStore) HasParticipant(ctx context.Context, roomName livekit.RoomName, identity livekit.ParticipantIdentity) (bool, error) {
	p, err := s.LoadParticipant(ctx, roomName, identity)
	return p != nil, utils.ScreenError(err, ErrParticipantNotFound)
}

func (s *LocalStore) ListParticipants(_ context.Context, roomName livekit.RoomName) ([]*livekit.ParticipantInfo, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	roomParticipants := s.participants[roomName]
	if roomParticipants == nil {
		// empty array
		return nil, nil
	}

	items := make([]*livekit.ParticipantInfo, 0, len(roomParticipants))
	for _, p := range roomParticipants {
		items = append(items, p)
	}

	return items, nil
}

func (s *LocalStore) DeleteParticipant(_ context.Context, roomName livekit.RoomName, identity livekit.ParticipantIdentity, sid livekit.ParticipantID) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	roomParticipants := s.participants[roomName]
	if p := roomParticipants[identity]; p != nil && p.Sid == string(sid) {
		delete(roomParticipants, identity)
	}
	return nil
}

func (s *LocalStore) StoreAgentDispatch(ctx context.Context, dispatch *livekit.AgentDispatch) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	clone := proto.CloneOf(dispatch)
	if clone.State != nil {
		clone.State.Jobs = nil
	}

	roomDispatches := s.agentDispatches[livekit.RoomName(dispatch.Room)]
	if roomDispatches == nil {
		roomDispatches = make(map[string]*livekit.AgentDispatch)
		s.agentDispatches[livekit.RoomName(dispatch.Room)] = roomDispatches
	}

	roomDispatches[clone.Id] = clone
	return nil
}

func (s *LocalStore) DeleteAgentDispatch(ctx context.Context, dispatch *livekit.AgentDispatch) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	roomDispatches := s.agentDispatches[livekit.RoomName(dispatch.Room)]
	if roomDispatches != nil {
		delete(roomDispatches, dispatch.Id)
	}

	return nil
}

func (s *LocalStore) ListAgentDispatches(ctx context.Context, roomName livekit.RoomName) ([]*livekit.AgentDispatch, error) {
	s.lock.Lock()
	defer s.lock.Unlock()

	agentDispatches := s.agentDispatches[roomName]
	if agentDispatches == nil {
		return nil, nil
	}
	agentJobs := s.agentJobs[roomName]

	var js []*livekit.Job
	for _, j := range agentJobs {
		js = append(js, proto.CloneOf(j))
	}
	var ds []*livekit.AgentDispatch

	m := make(map[string]*livekit.AgentDispatch)
	for _, d := range agentDispatches {
		clone := proto.CloneOf(d)
		m[d.Id] = clone
		ds = append(ds, clone)
	}

	for _, j := range js {
		d := m[j.DispatchId]
		if d != nil {
			d.State.Jobs = append(d.State.Jobs, proto.CloneOf(j))
		}
	}

	return ds, nil
}

func (s *LocalStore) StoreAgentJob(ctx context.Context, job *livekit.Job) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	clone := proto.CloneOf(job)
	clone.Room = nil
	if clone.Participant != nil {
		clone.Participant = &livekit.ParticipantInfo{
			Identity: clone.Participant.Identity,
		}
	}

	roomJobs := s.agentJobs[livekit.RoomName(job.Room.Name)]
	if roomJobs == nil {
		roomJobs = make(map[string]*livekit.Job)
		s.agentJobs[livekit.RoomName(job.Room.Name)] = roomJobs
	}
	roomJobs[clone.Id] = clone

	return nil
}

func (s *LocalStore) DeleteAgentJob(ctx context.Context, job *livekit.Job) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	roomJobs := s.agentJobs[livekit.RoomName(job.Room.Name)]
	if roomJobs != nil {
		delete(roomJobs, job.Id)
	}

	return nil
}

func (s *LocalStore) RevokeRoomParticipant(ctx context.Context, room livekit.RoomName, identity livekit.ParticipantIdentity, notBefore time.Time, ttl time.Duration) error {
	now := time.Now()
	notBefore = time.Unix(notBefore.Unix(), 0)
	expiresAt := now.Add(ttl)

	s.revocationLock.Lock()
	defer s.revocationLock.Unlock()

	s.cleanupRevokedTokensLocked(now)

	id := GenRoomParticipantRevocationIdentifier(identity, room)
	r, ok := s.tokenRevocations[id]
	if !ok {
		r = &tokenRevocation{id: id, notBefore: notBefore, expiresAt: expiresAt}
		s.tokenRevocations[id] = r
		s.queueTokenRevocationLocked(r)
		return nil
	}

	// an expired revocation that was not cleaned up yet is replaced
	if !now.Before(r.expiresAt) || notBefore.After(r.notBefore) {
		r.notBefore = notBefore
	}
	if expiresAt.After(r.expiresAt) {
		r.expiresAt = expiresAt
		s.tokenRevocationQueue.Remove(r.expireEle)
		s.queueTokenRevocationLocked(r)
	}
	return nil
}

func (s *LocalStore) IsRoomParticipantRevoked(ctx context.Context, identity livekit.ParticipantIdentity, room livekit.RoomName) (bool, *time.Time, error) {
	now := time.Now()

	s.revocationLock.RLock()
	var notBefore *time.Time
	if r, ok := s.tokenRevocations[GenRoomParticipantRevocationIdentifier(identity, room)]; ok && now.Before(r.expiresAt) {
		nb := r.notBefore
		notBefore = &nb
	}
	cleanupDue := s.isRevokedTokensCleanupDueLocked(now)
	s.revocationLock.RUnlock()

	if cleanupDue {
		s.revocationLock.Lock()
		s.cleanupRevokedTokensLocked(now)
		s.revocationLock.Unlock()
	}

	return notBefore != nil, notBefore, nil
}

func (s *LocalStore) queueTokenRevocationLocked(r *tokenRevocation) {
	for e := s.tokenRevocationQueue.Back(); e != nil; e = e.Prev() {
		if !e.Value.(*tokenRevocation).expiresAt.After(r.expiresAt) {
			r.expireEle = s.tokenRevocationQueue.InsertAfter(r, e)
			return
		}
	}
	r.expireEle = s.tokenRevocationQueue.PushFront(r)
}

func (s *LocalStore) isRevokedTokensCleanupDueLocked(now time.Time) bool {
	return s.tokenRevocationQueue.Len() > 0 && now.Sub(s.lastRevocationCleanup) >= tokenRevocationCleanupInterval
}

func (s *LocalStore) cleanupRevokedTokensLocked(now time.Time) {
	if !s.isRevokedTokensCleanupDueLocked(now) {
		return
	}
	s.lastRevocationCleanup = now

	for e := s.tokenRevocationQueue.Front(); e != nil; e = s.tokenRevocationQueue.Front() {
		r := e.Value.(*tokenRevocation)
		if now.Before(r.expiresAt) {
			break
		}
		s.tokenRevocationQueue.Remove(e)
		delete(s.tokenRevocations, r.id)
	}
}

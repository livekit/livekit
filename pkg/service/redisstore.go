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
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	goversion "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/ingress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/version"
)

const (
	VersionKey = "livekit_version"

	// RoomsKey is hash of room_name => Room proto
	RoomsKey        = "rooms"
	RoomInternalKey = "room_internal"

	// EgressKey is a hash of egressID => egress info
	EgressKey        = "egress"
	EndedEgressKey   = "ended_egress"
	RoomEgressPrefix = "egress:room:"

	// IngressKey is a hash of ingressID => ingress info
	IngressKey         = "ingress"
	StreamKeyKey       = "{ingress}_stream_key"
	IngressStatePrefix = "{ingress}_state:"
	RoomIngressPrefix  = "room_{ingress}:"

	// RoomParticipantsPrefix is hash of participant_name => ParticipantInfo
	RoomParticipantsPrefix = "room_participants:"

	// RoomLockPrefix is a simple key containing a provided lock uid
	RoomLockPrefix = "room_lock:"

	// Agents
	AgentDispatchPrefix = "agent_dispatch:"
	AgentJobPrefix      = "agent_job:"

	maxRetries = 5
)

var _ OSSServiceStore = (*RedisStore)(nil)

type RedisStore struct {
	rc           redis.UniversalClient
	unlockScript *redis.Script
	ctx          context.Context
	done         chan struct{}
}

func NewRedisStore(rc redis.UniversalClient) *RedisStore {
	unlockScript := `if redis.call("get", KEYS[1]) == ARGV[1] then
						return redis.call("del", KEYS[1])
					 else return 0
					 end`

	return &RedisStore{
		ctx:          context.Background(),
		rc:           rc,
		unlockScript: redis.NewScript(unlockScript),
	}
}

func (s *RedisStore) Start() error {
	if s.done != nil {
		return nil
	}

	s.done = make(chan struct{}, 1)

	v, err := s.rc.Get(s.ctx, VersionKey).Result()
	if err != nil && err != redis.Nil {
		return err
	}
	if v == "" {
		v = "0.0.0"
	}
	existing, _ := goversion.NewVersion(v)
	current, _ := goversion.NewVersion(version.Version)
	if current.GreaterThan(existing) {
		if err = s.rc.Set(s.ctx, VersionKey, version.Version, 0).Err(); err != nil {
			return err
		}
	}

	go s.egressWorker()
	return nil
}

func (s *RedisStore) Stop() {
	select {
	case <-s.done:
	default:
		close(s.done)
	}
}

// The public and internal hashes occupy different Cluster slots. Reserve each
// field before taking a snapshot, then check and consume its reservation in
// the same slot as the write. Ordinary writes and deletes revoke reservations,
// including for absent fields. Expiry only discards stalled work.
func roomRepairKey(hash, name string) string {
	return "{" + hash + "}:repair:" + name
}

func roomPendingDeleteKey(hash, name string) string {
	return "{" + hash + "}:pending-delete:" + name
}

func roomFieldKeys(hash, name string) []string {
	return []string{hash, roomRepairKey(hash, name), roomPendingDeleteKey(hash, name)}
}

func (s *RedisStore) RepairRoom(ctx context.Context, name livekit.RoomName, snapshot RoomSnapshot) error {
	token := guid.New("REPAIR")
	pp := s.rc.Pipeline()
	for _, hash := range []string{RoomsKey, RoomInternalKey} {
		pp.Set(ctx, roomRepairKey(hash, string(name)), token, time.Minute)
	}
	if _, err := pp.Exec(ctx); err != nil {
		return err
	}
	room, internal, err := snapshot()
	if err != nil || room == nil {
		return err
	}
	return s.storeRoom(ctx, room, internal, token)
}

func (s *RedisStore) StoreRoom(_ context.Context, room *livekit.Room, internal *livekit.RoomInternal) error {
	return s.storeRoom(s.ctx, room, internal, "")
}

const storeRoomField = `
if ARGV[2] ~= "" and redis.call("get", KEYS[2]) ~= ARGV[2] then
	return 0
end
redis.call("del", KEYS[2], KEYS[3])
if ARGV[3] then
	return redis.call("hset", KEYS[1], ARGV[1], ARGV[3])
end
return redis.call("hdel", KEYS[1], ARGV[1])
`

func (s *RedisStore) storeRoom(ctx context.Context, room *livekit.Room, internal *livekit.RoomInternal, token string) error {
	if room.CreationTime == 0 {
		now := time.Now()
		room.CreationTime = now.Unix()
		room.CreationTimeMs = now.UnixMilli()
	}

	roomData, err := proto.Marshal(room)
	if err != nil {
		return err
	}

	pp := s.rc.Pipeline()
	pp.Eval(ctx, storeRoomField, roomFieldKeys(RoomsKey, room.Name), room.Name, token, roomData)
	keys := roomFieldKeys(RoomInternalKey, room.Name)

	var internalData []byte
	if internal != nil {
		internalData, err = proto.Marshal(internal)
		if err != nil {
			return err
		}
		pp.Eval(ctx, storeRoomField, keys, room.Name, token, internalData)
	} else {
		pp.Eval(ctx, storeRoomField, keys, room.Name, token)
	}

	if _, err = pp.Exec(ctx); err != nil {
		return errors.Wrap(err, "could not create room")
	}
	return nil
}

func (s *RedisStore) LoadRoom(_ context.Context, roomName livekit.RoomName, includeInternal bool) (*livekit.Room, *livekit.RoomInternal, error) {
	pp := s.rc.Pipeline()
	pp.HGet(s.ctx, RoomsKey, string(roomName))
	if includeInternal {
		pp.HGet(s.ctx, RoomInternalKey, string(roomName))
	}

	res, err := pp.Exec(s.ctx)
	if err != nil && err != redis.Nil {
		// if the room exists but internal does not, the pipeline will still return redis.Nil
		return nil, nil, err
	}

	room := &livekit.Room{}
	roomData, err := res[0].(*redis.StringCmd).Result()
	if err != nil {
		if err == redis.Nil {
			err = ErrRoomNotFound
		}
		return nil, nil, err
	}
	if err = proto.Unmarshal([]byte(roomData), room); err != nil {
		return nil, nil, err
	}

	var internal *livekit.RoomInternal
	if includeInternal {
		internalData, err := res[1].(*redis.StringCmd).Result()
		if err == nil {
			internal = &livekit.RoomInternal{}
			if err = proto.Unmarshal([]byte(internalData), internal); err != nil {
				return nil, nil, err
			}
		} else if err != redis.Nil {
			return nil, nil, err
		}
	}

	return room, internal, nil
}

func (s *RedisStore) RoomExists(ctx context.Context, roomName livekit.RoomName) (bool, error) {
	_, _, err := s.LoadRoom(ctx, roomName, false)
	if err == ErrRoomNotFound {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}

func (s *RedisStore) ListRooms(_ context.Context, roomNames []livekit.RoomName) ([]*livekit.Room, error) {
	var items []string
	var err error
	if roomNames == nil {
		items, err = s.rc.HVals(s.ctx, RoomsKey).Result()
		if err != nil && err != redis.Nil {
			return nil, errors.Wrap(err, "could not get rooms")
		}
	} else {
		names := make([]string, 0, len(roomNames))
		seen := make(map[livekit.RoomName]struct{}, len(roomNames))
		for _, name := range roomNames {
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				names = append(names, string(name))
			}
		}
		if len(names) == 0 {
			return []*livekit.Room{}, nil
		}
		var results []any
		results, err = s.rc.HMGet(s.ctx, RoomsKey, names...).Result()
		if err != nil && err != redis.Nil {
			return nil, errors.Wrap(err, "could not get rooms by names")
		}
		for _, r := range results {
			if item, ok := r.(string); ok {
				items = append(items, item)
			}
		}
	}

	rooms := make([]*livekit.Room, 0, len(items))

	for _, item := range items {
		room := livekit.Room{}
		err := proto.Unmarshal([]byte(item), &room)
		if err != nil {
			return nil, err
		}
		rooms = append(rooms, &room)
	}
	return rooms, nil
}

func (s *RedisStore) DeleteRoom(_ context.Context, roomName livekit.RoomName) error {
	pp := s.rc.Pipeline()
	for _, hash := range []string{RoomsKey, RoomInternalKey} {
		pp.Eval(s.ctx, storeRoomField, roomFieldKeys(hash, string(roomName)), string(roomName), "")
	}
	pp.Del(s.ctx, RoomParticipantsPrefix+string(roomName))
	pp.Del(s.ctx, AgentDispatchPrefix+string(roomName))
	pp.Del(s.ctx, AgentJobPrefix+string(roomName))

	_, err := pp.Exec(s.ctx)
	return err
}

// Reserve deletes in each data slot first. Only once all five reservations
// exist do we block scans in the route slot and renew the allocation lock.
// Thus even a delete stalled beyond the lease has already lost permission
// when the route can be reclaimed. Each script consumes its permission, so
// retries cannot delete a subsequent owner's data.
const (
	cleanupLease     = 5 * time.Second
	cleanupMarkerTTL = time.Minute
)

var renewRoomLock = redis.NewScript(`
if redis.call("get", KEYS[1]) ~= ARGV[1] then
	return 0
end
return redis.call("pexpire", KEYS[1], ARGV[2])
`)

// The longer-lived marker proves continuity across attempts. It cannot
// authorize a delete by itself. Writes revoke it in the data's own slot,
// including writes of identical values. Keep it through partial success so
// a retry can check all five slots before issuing any more deletes.
const reserveRoomDelete = `
local marker = redis.call("get", KEYS[1])
-- A replay after a lost reply must not extend the delete permission.
if marker == ARGV[2] then return 1 end
if ARGV[1] ~= "" and marker ~= ARGV[1] then
	return 0
end
redis.call("psetex", KEYS[1], ARGV[3], ARGV[2])
redis.call("psetex", KEYS[2], ARGV[4], ARGV[2])
return 1
`

const deleteRoomEntry = `
if redis.call("get", KEYS[2]) ~= ARGV[1] then return 0 end
local permission = redis.call("get", KEYS[3])
-- Remember completion through a lost pipeline reply, including at shutdown
-- when we cannot start a new attempt.
if permission == ARGV[1] .. ":done" then return 1 end
if permission ~= ARGV[1] then return 0 end
if ARGV[2] then
	redis.call("del", KEYS[4])
	redis.call("hdel", KEYS[1], ARGV[2])
else
	redis.call("del", KEYS[1])
end
-- APPEND preserves the original expiry.
redis.call("append", KEYS[3], ":done")
return 1
`

// Redis Cluster's CRC16 starts at zero. Prefixing a zero byte preserves
// the slot of an existing key, even with arbitrary braces in a room name.
func roomDataKeys(key string) []string {
	return []string{key, "\x00\x00" + key}
}

// Reserve the route after the individual data slots, so its lease outlives
// their delete permissions. Placement, takeover and repair check this gate.
var reserveRoomRoute = redis.NewScript(`
local owner = redis.call("hget", KEYS[1], ARGV[1])
if owner and owner ~= ARGV[2] then return -1 end
-- Check our own gate before checking the previous attempt's marker.
local gate = redis.call("get", KEYS[2])
if gate == ARGV[4] then return 1 end
local marker = redis.call("get", KEYS[3])
if ARGV[3] ~= "" and marker ~= ARGV[3] and marker ~= ARGV[4] then return -1 end
if gate then return 0 end
redis.call("psetex", KEYS[2], ARGV[5], ARGV[4])
redis.call("psetex", KEYS[3], ARGV[6], ARGV[4])
return 1
`)

func (s *RedisStore) DeleteRoomIfOwner(ctx context.Context, roomName livekit.RoomName, owner livekit.NodeID, clear func(string) error) error {
	name := string(roomName)
	var entries [][]string
	for _, hash := range []string{RoomsKey, RoomInternalKey} {
		entries = append(entries, []string{hash, roomPendingDeleteKey(hash, name), "{" + hash + "}:delete:" + name, roomRepairKey(hash, name)})
	}
	for _, prefix := range []string{RoomParticipantsPrefix, AgentDispatchPrefix, AgentJobPrefix} {
		key := prefix + name
		entries = append(entries, append(roomDataKeys(key), "\x00"+key))
	}

	var previous string
	for range maxRetries {
		token, err := s.LockRoom(ctx, roomName, cleanupLease)
		if err != nil {
			return err
		}
		started := time.Now()
		err = s.deleteRoomAttempt(roomName, owner, entries, previous, token, clear)
		if !errors.Is(err, routing.ErrRoomCleanupExpired) || ctx.Err() != nil || time.Since(started) >= cleanupMarkerTTL {
			return err
		}
		previous = token
	}
	return routing.ErrRoomCleanupExpired
}

func (s *RedisStore) deleteRoomAttempt(roomName livekit.RoomName, owner livekit.NodeID, entries [][]string, previous, token string, clear func(string) error) error {
	// If the delete pipeline fails, commands may still be in flight. Leave
	// both leases to expire after the delete permissions in that case.
	release := true
	defer func() {
		if release {
			_ = s.UnlockRoom(s.ctx, roomName, token)
		}
	}()

	name := string(roomName)
	pp := s.rc.Pipeline()
	for _, keys := range entries {
		pp.Eval(s.ctx, reserveRoomDelete, keys[1:3], previous, token, cleanupMarkerTTL.Milliseconds(), cleanupLease.Milliseconds())
	}
	reservations, err := pp.Exec(s.ctx)
	if err != nil {
		return err
	}
	for _, cmd := range reservations {
		if cmd.(*redis.Cmd).Val() != int64(1) {
			// A write or a different cleanup superseded this one.
			return routing.ErrRoomNotOnThisNode
		}
	}
	gate := routing.RoomCleanupKey(roomName)
	routeKeys := []string{routing.NodeRoomKey, gate, routing.RoomCleanupMarker(roomName)}
	locked, err := reserveRoomRoute.Run(s.ctx, s.rc, routeKeys, name, string(owner), previous, token, cleanupLease.Milliseconds(), cleanupMarkerTTL.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if locked < 0 {
		return routing.ErrRoomNotOnThisNode
	}
	if locked == 0 {
		return ErrRoomLockFailed
	}
	defer func() {
		if release {
			_ = s.unlockScript.Run(s.ctx, s.rc, []string{gate}, token).Err()
		}
	}()
	renewed, err := renewRoomLock.Run(s.ctx, s.rc, []string{RoomLockPrefix + name}, token, cleanupLease.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if renewed == 0 {
		// The first reservations may have landed after losing the lock.
		// They cannot establish ownership for a fresh attempt.
		return ErrRoomLockFailed
	}
	for _, keys := range entries {
		if len(keys) == 4 {
			pp.Eval(s.ctx, deleteRoomEntry, keys, token, name)
		} else {
			pp.Eval(s.ctx, deleteRoomEntry, keys, token)
		}
	}
	cmds, err := pp.Exec(s.ctx)
	if err != nil {
		release = false
		return err
	}
	for _, cmd := range cmds {
		if cmd.(*redis.Cmd).Val() != int64(1) {
			return routing.ErrRoomCleanupExpired
		}
	}
	return clear(token)
}

func (s *RedisStore) LockRoom(_ context.Context, roomName livekit.RoomName, duration time.Duration) (string, error) {
	token := guid.New("LOCK")
	key := RoomLockPrefix + string(roomName)

	startTime := time.Now()
	for {
		locked, err := s.rc.SetNX(s.ctx, key, token, duration).Result()
		if err != nil {
			return "", err
		}
		if locked {
			return token, nil
		}

		// SET NX may have succeeded before a lost reply. Renew only our
		// own token so the caller still gets the full lock duration.
		renewed, err := renewRoomLock.Run(s.ctx, s.rc, []string{key}, token, duration.Milliseconds()).Int()
		if err != nil {
			return "", err
		}
		if renewed == 1 {
			return token, nil
		}

		// stop waiting past lock duration
		if time.Since(startTime) > duration {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	return "", ErrRoomLockFailed
}

func (s *RedisStore) UnlockRoom(_ context.Context, roomName livekit.RoomName, uid string) error {
	key := RoomLockPrefix + string(roomName)
	res, err := s.unlockScript.Run(s.ctx, s.rc, []string{key}, uid).Result()
	if err != nil {
		return err
	}

	// uid does not match
	if i, ok := res.(int64); !ok || i != 1 {
		return ErrRoomUnlockFailed
	}

	return nil
}

var storeRoomDataScript = redis.NewScript(`
redis.call("del", KEYS[2])
return redis.call("hset", KEYS[1], ARGV[1], ARGV[2])
`)

func (s *RedisStore) StoreParticipant(_ context.Context, roomName livekit.RoomName, participant *livekit.ParticipantInfo) error {
	key := RoomParticipantsPrefix + string(roomName)

	data, err := proto.Marshal(participant)
	if err != nil {
		return err
	}

	return storeRoomDataScript.Run(s.ctx, s.rc, roomDataKeys(key), participant.Identity, data).Err()
}

var repairParticipantScript = redis.NewScript(`
local observed = redis.call("hget", KEYS[1], ARGV[1])
if (not ARGV[3] and not observed) or (ARGV[3] and observed == ARGV[3]) then
	redis.call("del", KEYS[2])
	redis.call("hset", KEYS[1], ARGV[1], ARGV[2])
	return 1
end
return 0
`)

func (s *RedisStore) RepairParticipant(_ context.Context, roomName livekit.RoomName, observed, participant *livekit.ParticipantInfo) (bool, error) {
	key := RoomParticipantsPrefix + string(roomName)
	data, err := proto.Marshal(participant)
	if err != nil {
		return false, err
	}
	if observed == nil {
		return repairParticipantScript.Run(s.ctx, s.rc, roomDataKeys(key), participant.Identity, data).Bool()
	}

	// Compare the observed value, then use the exact bytes we read for the
	// atomic comparison. Re-encoding the same protobuf need not produce identical bytes.
	raw, err := s.rc.HGet(s.ctx, key, participant.Identity).Result()
	if err == redis.Nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var current livekit.ParticipantInfo
	if err := proto.Unmarshal([]byte(raw), &current); err != nil {
		return false, err
	}
	if !proto.Equal(&current, observed) {
		return false, nil
	}
	return repairParticipantScript.Run(s.ctx, s.rc, roomDataKeys(key), participant.Identity, data, raw).Bool()
}

func (s *RedisStore) LoadParticipant(_ context.Context, roomName livekit.RoomName, identity livekit.ParticipantIdentity) (*livekit.ParticipantInfo, error) {
	key := RoomParticipantsPrefix + string(roomName)
	data, err := s.rc.HGet(s.ctx, key, string(identity)).Result()
	if err == redis.Nil {
		return nil, ErrParticipantNotFound
	} else if err != nil {
		return nil, err
	}

	pi := livekit.ParticipantInfo{}
	if err := proto.Unmarshal([]byte(data), &pi); err != nil {
		return nil, err
	}
	return &pi, nil
}

func (s *RedisStore) HasParticipant(ctx context.Context, roomName livekit.RoomName, identity livekit.ParticipantIdentity) (bool, error) {
	p, err := s.LoadParticipant(ctx, roomName, identity)
	return p != nil, utils.ScreenError(err, ErrParticipantNotFound)
}

func (s *RedisStore) ListParticipants(_ context.Context, roomName livekit.RoomName) ([]*livekit.ParticipantInfo, error) {
	key := RoomParticipantsPrefix + string(roomName)
	items, err := s.rc.HVals(s.ctx, key).Result()
	if err == redis.Nil {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	participants := make([]*livekit.ParticipantInfo, 0, len(items))
	for _, item := range items {
		pi := livekit.ParticipantInfo{}
		if err := proto.Unmarshal([]byte(item), &pi); err != nil {
			return nil, err
		}
		participants = append(participants, &pi)
	}
	return participants, nil
}

// deleteIfUnchangedScript deletes a hash field (ARGV[1]) only while it holds the given value
// (ARGV[2]), and returns 1 when it deleted the field.
var deleteIfUnchangedScript = redis.NewScript(`
if redis.call("hget", KEYS[1], ARGV[1]) == ARGV[2] then
	return redis.call("hdel", KEYS[1], ARGV[1])
end
return 0
`)

func (s *RedisStore) DeleteParticipant(_ context.Context, roomName livekit.RoomName, identity livekit.ParticipantIdentity, sid livekit.ParticipantID) error {
	key := RoomParticipantsPrefix + string(roomName)

	// The entry is deleted only while it holds the value read here, compared and deleted in one
	// script on the participant's own field, so other participants' writes and deletes never
	// make it fail. Only a write of the same identity between the read and the delete does,
	// and the read is then made again.
	for range 10 {
		data, err := s.rc.HGet(s.ctx, key, string(identity)).Result()
		if err == redis.Nil {
			return nil
		} else if err != nil {
			return err
		}
		pi := livekit.ParticipantInfo{}
		if err := proto.Unmarshal([]byte(data), &pi); err != nil {
			return err
		}
		if pi.Sid != string(sid) {
			// a newer session of the identity
			return nil
		}
		deleted, err := deleteIfUnchangedScript.Run(s.ctx, s.rc, []string{key}, string(identity), data).Int()
		if err != nil {
			return err
		}
		if deleted == 1 {
			return nil
		}
	}
	return errors.New("could not delete participant: its entry kept changing")
}

func (s *RedisStore) StoreEgress(_ context.Context, info *livekit.EgressInfo) error {
	data, err := proto.Marshal(info)
	if err != nil {
		return err
	}

	pp := s.rc.Pipeline()
	pp.HSet(s.ctx, EgressKey, info.EgressId, data)
	pp.SAdd(s.ctx, RoomEgressPrefix+info.RoomName, info.EgressId)
	if _, err = pp.Exec(s.ctx); err != nil {
		return errors.Wrap(err, "could not store egress info")
	}

	return nil
}

func (s *RedisStore) LoadEgress(_ context.Context, egressID string) (*livekit.EgressInfo, error) {
	data, err := s.rc.HGet(s.ctx, EgressKey, egressID).Result()
	switch err {
	case nil:
		info := &livekit.EgressInfo{}
		err = proto.Unmarshal([]byte(data), info)
		if err != nil {
			return nil, err
		}
		return info, nil

	case redis.Nil:
		return nil, ErrEgressNotFound

	default:
		return nil, err
	}
}

func (s *RedisStore) ListEgress(_ context.Context, roomName livekit.RoomName, active bool) ([]*livekit.EgressInfo, error) {
	var infos []*livekit.EgressInfo

	if roomName == "" {
		data, err := s.rc.HGetAll(s.ctx, EgressKey).Result()
		if err != nil {
			if err == redis.Nil {
				return nil, nil
			}
			return nil, err
		}

		for _, d := range data {
			info := &livekit.EgressInfo{}
			err = proto.Unmarshal([]byte(d), info)
			if err != nil {
				return nil, err
			}

			// if active, filter status starting, active, and ending
			if !active || int32(info.Status) < int32(livekit.EgressStatus_EGRESS_COMPLETE) {
				infos = append(infos, info)
			}
		}
	} else {
		egressIDs, err := s.rc.SMembers(s.ctx, RoomEgressPrefix+string(roomName)).Result()
		if err != nil {
			if err == redis.Nil {
				return nil, nil
			}
			return nil, err
		}

		data, _ := s.rc.HMGet(s.ctx, EgressKey, egressIDs...).Result()
		for _, d := range data {
			if d == nil {
				continue
			}
			info := &livekit.EgressInfo{}
			err = proto.Unmarshal([]byte(d.(string)), info)
			if err != nil {
				return nil, err
			}

			// if active, filter status starting, active, and ending
			if !active || int32(info.Status) < int32(livekit.EgressStatus_EGRESS_COMPLETE) {
				infos = append(infos, info)
			}
		}
	}

	return infos, nil
}

func (s *RedisStore) UpdateEgress(_ context.Context, info *livekit.EgressInfo) error {
	data, err := proto.Marshal(info)
	if err != nil {
		return err
	}

	if info.EndedAt != 0 {
		pp := s.rc.Pipeline()
		pp.HSet(s.ctx, EgressKey, info.EgressId, data)
		pp.HSet(s.ctx, EndedEgressKey, info.EgressId, egressEndedValue(info.RoomName, info.EndedAt))
		_, err = pp.Exec(s.ctx)
	} else {
		err = s.rc.HSet(s.ctx, EgressKey, info.EgressId, data).Err()
	}

	if err != nil {
		return errors.Wrap(err, "could not update egress info")
	}

	return nil
}

// Deletes egress info 24h after the egress has ended
func (s *RedisStore) egressWorker() {
	ticker := time.NewTicker(time.Minute * 30)
	defer ticker.Stop()

	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			err := s.CleanEndedEgress()
			if err != nil {
				logger.Errorw("could not clean egress info", err)
			}
		}
	}
}

func (s *RedisStore) CleanEndedEgress() error {
	values, err := s.rc.HGetAll(s.ctx, EndedEgressKey).Result()
	if err != nil && err != redis.Nil {
		return err
	}

	expiry := time.Now().Add(-24 * time.Hour).UnixNano()
	for egressID, val := range values {
		roomName, endedAt, err := parseEgressEnded(val)
		if err != nil {
			return err
		}

		if endedAt < expiry {
			pp := s.rc.Pipeline()
			pp.SRem(s.ctx, RoomEgressPrefix+roomName, egressID)
			pp.HDel(s.ctx, EgressKey, egressID)
			// Delete the EndedEgressKey entry last so that future sweeper runs get another chance to delete dangling data is the deletion partially failed.
			pp.HDel(s.ctx, EndedEgressKey, egressID)
			if _, err := pp.Exec(s.ctx); err != nil {
				return err
			}
		}
	}

	return nil
}

func egressEndedValue(roomName string, endedAt int64) string {
	return fmt.Sprintf("%s|%d", roomName, endedAt)
}

func parseEgressEnded(value string) (roomName string, endedAt int64, err error) {
	// a room name can contain the separator, the timestamp after it cannot
	i := strings.LastIndexByte(value, '|')
	if i < 0 {
		err = errors.New("invalid egressEnded value")
		return
	}

	roomName = value[:i]
	endedAt, err = strconv.ParseInt(value[i+1:], 10, 64)
	return
}

func (s *RedisStore) StoreIngress(ctx context.Context, info *livekit.IngressInfo) error {
	err := s.storeIngress(ctx, info, false)
	if err != nil {
		return err
	}

	return s.storeIngressState(ctx, info.IngressId, nil)
}

// storeIngress writes the ingress info. With mustExist it fails with ErrIngressNotFound
// instead of recreating an ingress that was deleted since the caller loaded it.
func (s *RedisStore) storeIngress(_ context.Context, info *livekit.IngressInfo, mustExist bool) error {
	if info.IngressId == "" {
		return errors.New("Missing IngressId")
	}
	if info.StreamKey == "" && info.InputType != livekit.IngressInput_URL_INPUT {
		return errors.New("Missing StreamKey")
	}

	// ignore state
	infoCopy := proto.CloneOf(info)
	infoCopy.State = nil

	data, err := proto.Marshal(infoCopy)
	if err != nil {
		return err
	}

	// Use a "transaction" to remove the old room association if it changed
	txf := func(tx *redis.Tx) error {
		var oldRoom string

		oldInfo, err := s.loadIngress(tx, info.IngressId)
		switch err {
		case ErrIngressNotFound:
			if mustExist {
				// Checked inside the WATCH: a delete landing after this point
				// fails the EXEC instead of being overwritten.
				return err
			}
			// Ingress doesn't exist yet
		case nil:
			oldRoom = oldInfo.RoomName
		default:
			return err
		}

		results, err := tx.TxPipelined(s.ctx, func(p redis.Pipeliner) error {
			p.HSet(s.ctx, IngressKey, info.IngressId, data)
			if info.StreamKey != "" {
				p.HSet(s.ctx, StreamKeyKey, info.StreamKey, info.IngressId)
			}

			if oldRoom != info.RoomName {
				if oldRoom != "" {
					p.SRem(s.ctx, RoomIngressPrefix+oldRoom, info.IngressId)
				}
				if info.RoomName != "" {
					p.SAdd(s.ctx, RoomIngressPrefix+info.RoomName, info.IngressId)
				}
			}

			return nil
		})

		if err != nil {
			return err
		}

		for _, res := range results {
			if err := res.Err(); err != nil {
				return err
			}
		}

		return nil
	}

	// Retry if the key has been changed.
	for range maxRetries {
		err := s.rc.Watch(s.ctx, txf, IngressKey)
		switch err {
		case redis.TxFailedErr:
			// Optimistic lock lost. Retry.
			continue
		default:
			return err
		}
	}

	return psrpc.NewError(psrpc.Unavailable, errors.Wrapf(redis.TxFailedErr, "could not store ingress %s after %d attempts", info.IngressId, maxRetries))
}

func (s *RedisStore) storeIngressState(_ context.Context, ingressId string, state *livekit.IngressState) error {
	if ingressId == "" {
		return errors.New("Missing IngressId")
	}

	if state == nil {
		state = &livekit.IngressState{}
	}

	data, err := proto.Marshal(state)
	if err != nil {
		return err
	}

	// Use a "transaction" to remove the old room association if it changed
	txf := func(tx *redis.Tx) error {
		var oldStartedAt int64
		var oldUpdatedAt int64

		oldState, err := s.loadIngressState(tx, ingressId)
		switch err {
		case ErrIngressNotFound:
			// Ingress state doesn't exist yet
		case nil:
			oldStartedAt = oldState.StartedAt
			oldUpdatedAt = oldState.UpdatedAt
		default:
			return err
		}

		results, err := tx.TxPipelined(s.ctx, func(p redis.Pipeliner) error {
			if state.StartedAt < oldStartedAt {
				// Do not overwrite the info and state of a more recent session
				return ingress.ErrIngressOutOfDate
			}

			if state.StartedAt == oldStartedAt && state.UpdatedAt < oldUpdatedAt {
				// Do not overwrite with an old state in case RPCs were delivered out of order.
				// All RPCs come from the same ingress server and should thus be on the same clock.
				return nil
			}

			p.Set(s.ctx, IngressStatePrefix+ingressId, data, 0)

			return nil
		})

		if err != nil {
			return err
		}

		for _, res := range results {
			if err := res.Err(); err != nil {
				return err
			}
		}

		return nil
	}

	// Retry if the key has been changed.
	for range maxRetries {
		err := s.rc.Watch(s.ctx, txf, IngressStatePrefix+ingressId)
		switch err {
		case redis.TxFailedErr:
			// Optimistic lock lost. Retry.
			continue
		default:
			return err
		}
	}

	return psrpc.NewError(psrpc.Unavailable, errors.Wrapf(redis.TxFailedErr, "could not store ingress state %s after %d attempts", ingressId, maxRetries))
}

func (s *RedisStore) loadIngress(c redis.Cmdable, ingressId string) (*livekit.IngressInfo, error) {
	data, err := c.HGet(s.ctx, IngressKey, ingressId).Result()
	switch err {
	case nil:
		info := &livekit.IngressInfo{}
		err = proto.Unmarshal([]byte(data), info)
		if err != nil {
			return nil, err
		}
		return info, nil

	case redis.Nil:
		return nil, ErrIngressNotFound

	default:
		return nil, err
	}
}

func (s *RedisStore) loadIngressState(c redis.Cmdable, ingressId string) (*livekit.IngressState, error) {
	data, err := c.Get(s.ctx, IngressStatePrefix+ingressId).Result()
	switch err {
	case nil:
		state := &livekit.IngressState{}
		err = proto.Unmarshal([]byte(data), state)
		if err != nil {
			return nil, err
		}
		return state, nil

	case redis.Nil:
		return nil, ErrIngressNotFound

	default:
		return nil, err
	}
}

func (s *RedisStore) LoadIngress(_ context.Context, ingressId string) (*livekit.IngressInfo, error) {
	info, err := s.loadIngress(s.rc, ingressId)
	if err != nil {
		return nil, err
	}
	state, err := s.loadIngressState(s.rc, ingressId)
	switch err {
	case nil:
		info.State = state
	case ErrIngressNotFound:
		// No state for this ingress
	default:
		return nil, err
	}

	return info, nil
}

func (s *RedisStore) LoadIngressFromStreamKey(_ context.Context, streamKey string) (*livekit.IngressInfo, error) {
	ingressID, err := s.rc.HGet(s.ctx, StreamKeyKey, streamKey).Result()
	switch err {
	case nil:
		return s.LoadIngress(s.ctx, ingressID)

	case redis.Nil:
		return nil, ErrIngressNotFound

	default:
		return nil, err
	}
}

func (s *RedisStore) ListIngress(_ context.Context, roomName livekit.RoomName) ([]*livekit.IngressInfo, error) {
	var infos []*livekit.IngressInfo

	if roomName == "" {
		data, err := s.rc.HGetAll(s.ctx, IngressKey).Result()
		if err != nil {
			if err == redis.Nil {
				return nil, nil
			}
			return nil, err
		}

		for _, d := range data {
			info := &livekit.IngressInfo{}
			err = proto.Unmarshal([]byte(d), info)
			if err != nil {
				return nil, err
			}
			state, err := s.loadIngressState(s.rc, info.IngressId)
			switch err {
			case nil:
				info.State = state
			case ErrIngressNotFound:
				// No state for this ingress
			default:
				return nil, err
			}

			infos = append(infos, info)
		}
	} else {
		ingressIDs, err := s.rc.SMembers(s.ctx, RoomIngressPrefix+string(roomName)).Result()
		if err != nil {
			if err == redis.Nil {
				return nil, nil
			}
			return nil, err
		}

		data, _ := s.rc.HMGet(s.ctx, IngressKey, ingressIDs...).Result()
		for _, d := range data {
			if d == nil {
				continue
			}
			info := &livekit.IngressInfo{}
			err = proto.Unmarshal([]byte(d.(string)), info)
			if err != nil {
				return nil, err
			}
			state, err := s.loadIngressState(s.rc, info.IngressId)
			switch err {
			case nil:
				info.State = state
			case ErrIngressNotFound:
				// No state for this ingress
			default:
				return nil, err
			}

			infos = append(infos, info)
		}
	}

	return infos, nil
}

func (s *RedisStore) UpdateIngress(ctx context.Context, info *livekit.IngressInfo) error {
	return s.storeIngress(ctx, info, true)
}

func (s *RedisStore) UpdateIngressState(ctx context.Context, ingressId string, state *livekit.IngressState) error {
	return s.storeIngressState(ctx, ingressId, state)
}

func (s *RedisStore) DeleteIngress(_ context.Context, info *livekit.IngressInfo) error {
	tx := s.rc.TxPipeline()
	tx.SRem(s.ctx, RoomIngressPrefix+info.RoomName, info.IngressId)
	if info.StreamKey != "" {
		tx.HDel(s.ctx, StreamKeyKey, info.StreamKey)
	}
	tx.HDel(s.ctx, IngressKey, info.IngressId)
	tx.Del(s.ctx, IngressStatePrefix+info.IngressId)
	if _, err := tx.Exec(s.ctx); err != nil {
		return errors.Wrap(err, "could not delete ingress info")
	}

	return nil
}

func (s *RedisStore) StoreAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	di := proto.CloneOf(dispatch)

	// Do not store jobs with the dispatch
	if di.State != nil {
		di.State.Jobs = nil
	}

	key := AgentDispatchPrefix + string(dispatch.Room)

	data, err := proto.Marshal(di)
	if err != nil {
		return err
	}

	return storeRoomDataScript.Run(s.ctx, s.rc, roomDataKeys(key), di.Id, data).Err()
}

// This will not delete the jobs created by the dispatch
func (s *RedisStore) DeleteAgentDispatch(_ context.Context, dispatch *livekit.AgentDispatch) error {
	key := AgentDispatchPrefix + string(dispatch.Room)
	return s.rc.HDel(s.ctx, key, dispatch.Id).Err()
}

func (s *RedisStore) ListAgentDispatches(_ context.Context, roomName livekit.RoomName) ([]*livekit.AgentDispatch, error) {
	key := AgentDispatchPrefix + string(roomName)
	dispatches, err := redisLoadAll[livekit.AgentDispatch](s.ctx, s, key)
	if err != nil {
		return nil, err
	}

	dMap := make(map[string]*livekit.AgentDispatch)
	for _, di := range dispatches {
		dMap[di.Id] = di
	}

	key = AgentJobPrefix + string(roomName)
	jobs, err := redisLoadAll[livekit.Job](s.ctx, s, key)
	if err != nil {
		return nil, err
	}

	// Associate job to dispatch
	for _, jb := range jobs {
		di := dMap[jb.DispatchId]
		if di == nil {
			continue
		}
		if di.State == nil {
			di.State = &livekit.AgentDispatchState{}
		}
		di.State.Jobs = append(di.State.Jobs, jb)
	}

	return dispatches, nil
}

func (s *RedisStore) StoreAgentJob(_ context.Context, job *livekit.Job) error {
	if job.Room == nil {
		return psrpc.NewErrorf(psrpc.InvalidArgument, "job doesn't have a valid Room field")
	}

	key := AgentJobPrefix + string(job.Room.Name)

	jb := proto.CloneOf(job)

	// Do not store room with the job
	jb.Room = nil

	// Only store the participant identity
	if jb.Participant != nil {
		jb.Participant = &livekit.ParticipantInfo{
			Identity: jb.Participant.Identity,
		}
	}

	data, err := proto.Marshal(jb)
	if err != nil {
		return err
	}

	return storeRoomDataScript.Run(s.ctx, s.rc, roomDataKeys(key), job.Id, data).Err()
}

func (s *RedisStore) DeleteAgentJob(_ context.Context, job *livekit.Job) error {
	if job.Room == nil {
		return psrpc.NewErrorf(psrpc.InvalidArgument, "job doesn't have a valid Room field")
	}

	key := AgentJobPrefix + string(job.Room.Name)
	return s.rc.HDel(s.ctx, key, job.Id).Err()
}

// keeps the later notBefore and expiry of an existing revocation
var revokeRoomParticipantScript = redis.NewScript(`
local notBefore = tonumber(ARGV[1])
local ttl = tonumber(ARGV[2])
local current = tonumber(redis.call("GET", KEYS[1]))
if current ~= nil and current > notBefore then
	notBefore = current
end
local currentTTL = redis.call("PTTL", KEYS[1])
if currentTTL > ttl then
	ttl = currentTTL
end
redis.call("SET", KEYS[1], notBefore, "PX", ttl)
return 1
`)

func (s *RedisStore) RevokeRoomParticipant(ctx context.Context, room livekit.RoomName, identity livekit.ParticipantIdentity, notBefore time.Time, ttl time.Duration) error {
	key := GenRoomParticipantRevocationIdentifier(identity, room)
	return revokeRoomParticipantScript.Run(ctx, s.rc, []string{key}, notBefore.Unix(), ttl.Milliseconds()).Err()
}

func (s *RedisStore) IsRoomParticipantRevoked(ctx context.Context, identity livekit.ParticipantIdentity, room livekit.RoomName) (bool, *time.Time, error) {
	revocationTimeInt, err := s.rc.Get(ctx, GenRoomParticipantRevocationIdentifier(identity, room)).Int64()
	if err == redis.Nil {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}

	revocationTime := time.Unix(revocationTimeInt, 0)
	return true, &revocationTime, nil
}

func redisStoreOne(ctx context.Context, s *RedisStore, key, id string, p proto.Message) error {
	if id == "" {
		return errors.New("id is not set")
	}
	data, err := proto.Marshal(p)
	if err != nil {
		return err
	}
	return s.rc.HSet(s.ctx, key, id, data).Err()
}

type protoMsg[T any] interface {
	*T
	proto.Message
}

func redisLoadOne[T any, P protoMsg[T]](ctx context.Context, s *RedisStore, key, id string, notFoundErr error) (P, error) {
	data, err := s.rc.HGet(s.ctx, key, id).Result()
	if err == redis.Nil {
		return nil, notFoundErr
	} else if err != nil {
		return nil, err
	}
	var p P = new(T)
	err = proto.Unmarshal([]byte(data), p)
	if err != nil {
		return nil, err
	}
	return p, err
}

func redisLoadAll[T any, P protoMsg[T]](ctx context.Context, s *RedisStore, key string) ([]P, error) {
	data, err := s.rc.HVals(s.ctx, key).Result()
	if err == redis.Nil {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	list := make([]P, 0, len(data))
	for _, d := range data {
		var p P = new(T)
		if err = proto.Unmarshal([]byte(d), p); err != nil {
			return list, err
		}
		list = append(list, p)
	}

	return list, nil
}

func redisLoadBatch[T any, P protoMsg[T]](ctx context.Context, s *RedisStore, key string, ids []string, keepEmpty bool) ([]P, error) {
	data, err := s.rc.HMGet(s.ctx, key, ids...).Result()
	if err == redis.Nil {
		if keepEmpty {
			return make([]P, len(ids)), nil
		}
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if !keepEmpty {
		list := make([]P, 0, len(data))
		for _, v := range data {
			if d, ok := v.(string); ok {
				var p P = new(T)
				if err = proto.Unmarshal([]byte(d), p); err != nil {
					return list, err
				}
				list = append(list, p)
			}
		}
		return list, nil
	}
	// Keep zero values where ID was not found.
	list := make([]P, len(ids))
	for i := range ids {
		if d, ok := data[i].(string); ok {
			var p P = new(T)
			if err = proto.Unmarshal([]byte(d), p); err != nil {
				return list, err
			}
			list[i] = p
		}
	}
	return list, nil
}

func redisIDs(ctx context.Context, s *RedisStore, key string) ([]string, error) {
	list, err := s.rc.HKeys(s.ctx, key).Result()
	if err == redis.Nil {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	slices.Sort(list)
	return list, nil
}

type protoEntity[T any] interface {
	protoMsg[T]
	ID() string
}

func redisIterPage[T any, P protoEntity[T]](ctx context.Context, s *RedisStore, key string, page *livekit.Pagination) ([]P, error) {
	if page == nil {
		return redisLoadAll[T, P](ctx, s, key)
	}
	ids, err := redisIDs(ctx, s, key)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if page.AfterId != "" {
		i, ok := slices.BinarySearch(ids, page.AfterId)
		if ok {
			i++
		}
		ids = ids[i:]
		if len(ids) == 0 {
			return nil, nil
		}
	}
	limit := 1000
	if page.Limit > 0 {
		limit = int(page.Limit)
	}
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return redisLoadBatch[T, P](ctx, s, key, ids, false)
}

func sortProtos[T any, P protoEntity[T]](arr []P) {
	slices.SortFunc(arr, func(a, b P) int {
		return strings.Compare(a.ID(), b.ID())
	})
}

func sortPage[T any, P protoEntity[T]](items []P, page *livekit.Pagination) []P {
	sortProtos(items)
	if page != nil {
		if limit := int(page.Limit); limit > 0 && len(items) > limit {
			items = items[:limit]
		}
	}
	return items
}

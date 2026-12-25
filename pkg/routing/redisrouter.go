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

package routing

import (
	"bytes"
	"context"
	"runtime/pprof"
	"time"

	"github.com/pkg/errors"
	"github.com/redis/go-redis/v9"
	"go.uber.org/atomic"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"

	"github.com/livekit/livekit-server/pkg/routing/selector"
)

const (
	// hash of node_id => Node proto
	NodesKey = "nodes"

	// hash of room_name => node_id
	NodeRoomKey = "room_node_map"

	// key per node and room (prefix + node_id + ":" + room_name), present while the node runs
	// the room and its record names the node
	// Keep confirmations in the route hash's Redis Cluster slot.
	RoomNodeConfirmedPrefix = "{" + NodeRoomKey + "}:confirmed:"
)

var _ Router = (*RedisRouter)(nil)

// RoomCleanupKey shares the route slot so a scan cannot claim a room between
// removing its route and deleting its store entries.
func RoomCleanupKey(name livekit.RoomName) string {
	return "{" + NodeRoomKey + "}:cleanup:" + string(name)
}

// reassertRoomNodeScript records a node for a room unless the room has a record, and returns the
// node the record names and 1 when this call recorded it.
var reassertRoomNodeScript = redis.NewScript(`
if redis.call("exists", KEYS[2]) == 1 then
	return {"", 0}
end
local created = redis.call("hsetnx", KEYS[1], ARGV[1], ARGV[2])
return {redis.call("hget", KEYS[1], ARGV[1]), created}
`)

// compareAndSetRoomNodeScript records a node (ARGV[2]) for a room (ARGV[1]) whose record is
// absent or names the expected node (ARGV[3]), and returns the node the record names after.
var compareAndSetRoomNodeScript = redis.NewScript(`
local current = redis.call("hget", KEYS[1], ARGV[1])
if current == false or current == ARGV[3] then
	redis.call("hset", KEYS[1], ARGV[1], ARGV[2])
	return ARGV[2]
end
return current
`)

// Unlike placement, takeover must never create a missing record. An available
// node can confirm its room right up to the instant of a grace-based takeover.
var takeOverRoomNodeScript = redis.NewScript(`
local current = redis.call("hget", KEYS[1], ARGV[1])
if redis.call("exists", KEYS[3]) == 1 then
	return ""
end
if current ~= ARGV[2] or (ARGV[4] == "1" and redis.call("exists", KEYS[2]) == 1) then
	return current or ""
end
redis.call("del", KEYS[2])
redis.call("hset", KEYS[1], ARGV[1], ARGV[3])
return ARGV[3]
`)

var confirmRoomNodeScript = redis.NewScript(`
if redis.call("exists", KEYS[3]) == 1 or redis.call("hget", KEYS[1], ARGV[1]) ~= ARGV[2] then
	return 0
end
redis.call("psetex", KEYS[2], ARGV[3], 1)
return 1
`)

// clearRoomNodeScript deletes a room's node record only when it names the given node, so a node
// closing its copy of a room never erases the record of another node running the room.
// Returns 1 when the record named the node and was deleted, 0 when it was absent, and -1 when it
// names another node. An expired cleanup returns -2 without changing the route.
var clearRoomNodeScript = redis.NewScript(`
if ARGV[3] ~= "" and redis.call("get", KEYS[3]) ~= ARGV[3] then
	return -2
end
local current = redis.call("hget", KEYS[1], ARGV[1])
if current == false then
	return 0
end
if current == ARGV[2] then
	redis.call("hdel", KEYS[1], ARGV[1])
	redis.call("del", KEYS[2])
	return 1
end
return -1
`)

// RedisRouter uses Redis pub/sub to route signaling messages across different nodes
// It relies on the RTC node to be the primary driver of the participant connection.
// Because
type RedisRouter struct {
	*LocalRouter

	rc        redis.UniversalClient
	kps       rpc.KeepalivePubSub
	ctx       context.Context
	isStarted atomic.Bool

	cancel func()
}

func NewRedisRouter(lr *LocalRouter, rc redis.UniversalClient, kps rpc.KeepalivePubSub) *RedisRouter {
	rr := &RedisRouter{
		LocalRouter: lr,
		rc:          rc,
		kps:         kps,
	}
	rr.ctx, rr.cancel = context.WithCancel(context.Background())
	return rr
}

func (r *RedisRouter) RegisterNode() error {
	data, err := proto.Marshal(r.currentNode.Clone())
	if err != nil {
		return err
	}
	if err := r.rc.HSet(r.ctx, NodesKey, string(r.currentNode.NodeID()), data).Err(); err != nil {
		return errors.Wrap(err, "could not register node")
	}
	return nil
}

func (r *RedisRouter) UnregisterNode() error {
	// could be called after Stop(), so we'd want to use an unrelated context
	return r.rc.HDel(context.Background(), NodesKey, string(r.currentNode.NodeID())).Err()
}

func (r *RedisRouter) RemoveDeadNodes() error {
	nodes, err := r.ListNodes()
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if !selector.IsAvailable(n) {
			if err := r.rc.HDel(context.Background(), NodesKey, n.Id).Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// GetNodeForRoom finds the node where the room is hosted at
func (r *RedisRouter) GetNodeForRoom(_ context.Context, roomName livekit.RoomName) (*livekit.Node, error) {
	nodeID, err := r.rc.HGet(r.ctx, NodeRoomKey, string(roomName)).Result()
	if err == redis.Nil {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, errors.Wrap(err, "could not get node for room")
	}

	return r.GetNode(livekit.NodeID(nodeID))
}

func (r *RedisRouter) SetNodeForRoom(_ context.Context, roomName livekit.RoomName, nodeID livekit.NodeID) error {
	return r.rc.HSet(r.ctx, NodeRoomKey, string(roomName), string(nodeID)).Err()
}

func (r *RedisRouter) CompareAndSetNodeForRoom(ctx context.Context, roomName livekit.RoomName, expected livekit.NodeID, nodeID livekit.NodeID) (livekit.NodeID, error) {
	current, err := compareAndSetRoomNodeScript.Run(ctx, r.rc, []string{NodeRoomKey}, string(roomName), string(nodeID), string(expected)).Text()
	if err != nil {
		return "", errors.Wrap(err, "could not set node for room")
	}
	return livekit.NodeID(current), nil
}

func (r *RedisRouter) ClearRoomState(_ context.Context, roomName livekit.RoomName, token string) error {
	self := r.currentNode.NodeID()
	keys := []string{NodeRoomKey, roomNodeConfirmedKey(roomName, self), RoomCleanupKey(roomName)}
	res, err := clearRoomNodeScript.Run(context.Background(), r.rc, keys, string(roomName), string(self), token).Int()
	if err != nil {
		return errors.Wrap(err, "could not clear room state")
	}
	if res == -2 {
		return ErrRoomCleanupExpired
	}
	if res < 0 {
		return ErrRoomNotOnThisNode
	}
	return nil
}

func (r *RedisRouter) ReassertRoomNode(ctx context.Context, roomName livekit.RoomName) (livekit.NodeID, bool, error) {
	res, err := reassertRoomNodeScript.Run(ctx, r.rc, []string{NodeRoomKey, RoomCleanupKey(roomName)}, string(roomName), string(r.currentNode.NodeID())).Slice()
	if err != nil {
		return "", false, errors.Wrap(err, "could not reassert room node")
	}
	if len(res) != 2 {
		return "", false, errors.New("could not reassert room node: unexpected reply")
	}
	nodeID, _ := res[0].(string)
	created, _ := res[1].(int64)
	return livekit.NodeID(nodeID), created == 1, nil
}

func (r *RedisRouter) TakeOverRoomNode(ctx context.Context, roomName livekit.RoomName, fromNode livekit.NodeID, requireUnconfirmed bool) (livekit.NodeID, error) {
	keys := []string{NodeRoomKey, roomNodeConfirmedKey(roomName, fromNode), RoomCleanupKey(roomName)}
	nodeID, err := takeOverRoomNodeScript.Run(ctx, r.rc, keys, string(roomName), string(fromNode), string(r.currentNode.NodeID()), requireUnconfirmed).Text()
	if err != nil {
		return "", errors.Wrap(err, "could not take over room node")
	}
	return livekit.NodeID(nodeID), nil
}

func roomNodeConfirmedKey(roomName livekit.RoomName, nodeID livekit.NodeID) string {
	return RoomNodeConfirmedPrefix + string(nodeID) + ":" + string(roomName)
}

func (r *RedisRouter) ConfirmRoomNode(ctx context.Context, roomName livekit.RoomName, ttl time.Duration) error {
	self := r.currentNode.NodeID()
	keys := []string{NodeRoomKey, roomNodeConfirmedKey(roomName, self), RoomCleanupKey(roomName)}
	ok, err := confirmRoomNodeScript.Run(ctx, r.rc, keys, string(roomName), string(self), max(1, ttl.Milliseconds())).Int()
	if err != nil {
		return errors.Wrap(err, "could not confirm room node")
	}
	if ok == 0 {
		return ErrRoomNotOnThisNode
	}
	return nil
}

func (r *RedisRouter) ReleaseRoomNode(ctx context.Context, roomName livekit.RoomName) error {
	if err := r.rc.Del(ctx, roomNodeConfirmedKey(roomName, r.currentNode.NodeID())).Err(); err != nil {
		return errors.Wrap(err, "could not release room node")
	}
	return nil
}

func (r *RedisRouter) IsRoomNodeConfirmed(ctx context.Context, roomName livekit.RoomName, nodeID livekit.NodeID) (bool, error) {
	n, err := r.rc.Exists(ctx, roomNodeConfirmedKey(roomName, nodeID)).Result()
	if err != nil {
		return false, errors.Wrap(err, "could not check room node")
	}
	return n == 1, nil
}

func (r *RedisRouter) GetNode(nodeID livekit.NodeID) (*livekit.Node, error) {
	data, err := r.rc.HGet(r.ctx, NodesKey, string(nodeID)).Result()
	if err == redis.Nil {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	n := livekit.Node{}
	if err = proto.Unmarshal([]byte(data), &n); err != nil {
		return nil, err
	}
	return &n, nil
}

func (r *RedisRouter) ListNodes() ([]*livekit.Node, error) {
	items, err := r.rc.HVals(r.ctx, NodesKey).Result()
	if err != nil {
		return nil, errors.Wrap(err, "could not list nodes")
	}
	nodes := make([]*livekit.Node, 0, len(items))
	for _, item := range items {
		n := livekit.Node{}
		if err := proto.Unmarshal([]byte(item), &n); err != nil {
			return nil, err
		}
		nodes = append(nodes, &n)
	}
	return nodes, nil
}

func (r *RedisRouter) CreateRoom(ctx context.Context, req *livekit.CreateRoomRequest) (res *livekit.Room, err error) {
	rtcNode, err := r.GetNodeForRoom(ctx, livekit.RoomName(req.Name))
	if err != nil {
		return
	}

	return r.CreateRoomWithNodeID(ctx, req, livekit.NodeID(rtcNode.Id))
}

// StartParticipantSignal signal connection sets up paths to the RTC node, and starts to route messages to that message queue
func (r *RedisRouter) StartParticipantSignal(ctx context.Context, roomName livekit.RoomName, pi ParticipantInit) (res StartParticipantSignalResults, err error) {
	rtcNode, err := r.GetNodeForRoom(ctx, roomName)
	if err != nil {
		return
	}

	return r.StartParticipantSignalWithNodeID(ctx, roomName, pi, livekit.NodeID(rtcNode.Id))
}

func (r *RedisRouter) Start() error {
	if r.isStarted.Swap(true) {
		return nil
	}

	workerStarted := make(chan error)
	go r.statsWorker()
	go r.keepaliveWorker(workerStarted)

	// wait until worker is running
	return <-workerStarted
}

func (r *RedisRouter) Drain() {
	r.currentNode.SetState(livekit.NodeState_SHUTTING_DOWN)
	if err := r.RegisterNode(); err != nil {
		logger.Errorw("failed to mark as draining", err, "nodeID", r.currentNode.NodeID())
	}
}

func (r *RedisRouter) Stop() {
	if !r.isStarted.Swap(false) {
		return
	}
	logger.Debugw("stopping RedisRouter")
	_ = r.UnregisterNode()
	r.cancel()
}

// update node stats and cleanup
func (r *RedisRouter) statsWorker() {
	goroutineDumped := false
	for r.ctx.Err() == nil {
		// update periodically
		select {
		case <-time.After(r.nodeStatsConfig.StatsUpdateInterval):
			r.kps.PublishPing(r.ctx, r.currentNode.NodeID(), &rpc.KeepalivePing{Timestamp: time.Now().Unix()})

			delaySeconds := r.currentNode.SecondsSinceNodeStatsUpdate()
			if delaySeconds > r.nodeStatsConfig.StatsMaxDelay.Seconds() {
				if !goroutineDumped {
					goroutineDumped = true
					buf := bytes.NewBuffer(nil)
					_ = pprof.Lookup("goroutine").WriteTo(buf, 2)
					logger.Errorw("status update delayed, possible deadlock", nil,
						"delay", delaySeconds,
						"goroutines", buf.String())
				}
			} else {
				goroutineDumped = false
			}
		case <-r.ctx.Done():
			return
		}
	}
}

func (r *RedisRouter) keepaliveWorker(startedChan chan error) {
	pings, err := r.kps.SubscribePing(r.ctx, r.currentNode.NodeID())
	if err != nil {
		startedChan <- err
		return
	}
	close(startedChan)

	for ping := range pings.Channel() {
		if time.Since(time.Unix(ping.Timestamp, 0)) > r.nodeStatsConfig.StatsUpdateInterval {
			logger.Infow("keep alive too old, skipping", "timestamp", ping.Timestamp)
			continue
		}

		if !r.currentNode.UpdateNodeStats() {
			continue
		}

		// TODO: check stats against config.Limit values
		if err := r.RegisterNode(); err != nil {
			logger.Errorw("could not update node", err)
		}
	}
}

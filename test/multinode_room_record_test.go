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

package test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/testutils"
	testclient "github.com/livekit/livekit-server/test/client"
)

// When Redis loses its data, each node records the rooms it runs again: the room's node record,
// its store entry and its participants.
func TestMultiNodeRoomRecordComesBackAfterRedisLosesIt(t *testing.T) {
	addr := disposableRedis(t)
	s1, _, finish := setupMultiNodeTestWithConfig("TestMultiNodeRoomRecordComesBackAfterRedisLosesIt", onRedis(addr, nil))
	defer finish()

	ctx := context.Background()
	rc := redisClientAt(t, addr)
	_, err := roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: s1.Node().Id})
	require.NoError(t, err)
	c1 := createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)
	defer stopClients(c1)

	require.NoError(t, rc.FlushAll(ctx).Err())

	requireRoomRecorded(t, rc, s1.Node().Id, roomClient)
}

// Start the competing placement after the owner has confirmed the first
// copy. Otherwise the very first scan can confirm the temporary placement
// instead, legitimately closing the copy the test expects to keep.
func waitForRoomConfirmation(t *testing.T, rc *redis.Client, node1 string) {
	t.Helper()
	ctx := context.Background()
	testutils.WithTimeout(t, func() string {
		if rc.Exists(ctx, routing.RoomNodeConfirmedPrefix+node1+":"+testRoom).Val() != 1 {
			return "node 1 hasn't confirmed running the room"
		}
		return ""
	})
}

// A copy of a room on a node the room's record doesn't name closes, and leaves the record and
// store entries of the recorded copy alone.
func TestMultiNodeSecondCopyOfARoomCloses(t *testing.T) {
	addr := disposableRedis(t)
	s1, s2, finish := setupMultiNodeTestWithConfig("TestMultiNodeSecondCopyOfARoomCloses", onRedis(addr, nil))
	defer finish()

	ctx := context.Background()
	rc := redisClientAt(t, addr)
	node1, node2 := s1.Node().Id, s2.Node().Id
	_, err := roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: node1})
	require.NoError(t, err)
	c1 := createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)
	defer stopClients(c1)

	waitForRoomConfirmation(t, rc, node1)
	// A second copy on node 2: the record named node 2 when c2 joined, and node 1 again after
	// (two placements racing, the last write winning).
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, node2).Err())
	c2 := createRTCClient("c2", secondServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c2)
	defer stopClients(c2)
	require.NotNil(t, s2.RoomManager().GetRoom(ctx, testRoom))
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, node1).Err())

	testutils.WithTimeout(t, func() string {
		if s2.RoomManager().GetRoom(ctx, testRoom) != nil {
			return "node 2's copy is still running"
		}
		return ""
	}, 10*time.Second)
	requireRoomRecorded(t, rc, node1, roomClient)
}

// A record naming an available node that doesn't run the room, as a create that failed after
// placing the room leaves it, doesn't close the copy that does run it: that node keeps its
// participants and takes the record back.
func TestMultiNodeRecordNamingANodeWithoutTheRoomKeepsTheRunningCopy(t *testing.T) {
	addr := disposableRedis(t)
	s1, s2, finish := setupMultiNodeTestWithConfig("TestMultiNodeRecordNamingANodeWithoutTheRoomKeepsTheRunningCopy", onRedis(addr, nil))
	defer finish()

	ctx := context.Background()
	rc := redisClientAt(t, addr)
	node1, node2 := s1.Node().Id, s2.Node().Id
	_, err := roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: node1})
	require.NoError(t, err)
	c1 := createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)
	defer stopClients(c1)
	p1 := s1.RoomManager().GetRoom(ctx, testRoom).GetParticipant("c1")
	require.NotNil(t, p1)
	waitForRoomConfirmation(t, rc, node1)

	// the record names node 2, and a create targeting node 2 fails there with an unknown preset
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, node2).Err())
	_, err = roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: node2, RoomPreset: "missing"})
	require.Error(t, err)
	require.Nil(t, s2.RoomManager().GetRoom(ctx, testRoom))

	requireRoomRecorded(t, rc, node1, roomClient)
	require.False(t, p1.IsClosed(), "node 1 closed its participant")
	require.Same(t, p1, s1.RoomManager().GetRoom(ctx, testRoom).GetParticipant("c1"))
}

// A second copy closing as superseded writes nothing over the recorded copy's state: not its
// room entry, nor the entry of a participant in both copies.
func TestMultiNodeSupersededCopyLeavesTheRecordedCopysState(t *testing.T) {
	addr := disposableRedis(t)
	s1, s2, finish := setupMultiNodeTestWithConfig("TestMultiNodeSupersededCopyLeavesTheRecordedCopysState", onRedis(addr, nil))
	defer finish()

	ctx := context.Background()
	rc := redisClientAt(t, addr)
	node1, node2 := s1.Node().Id, s2.Node().Id
	_, err := roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: node1})
	require.NoError(t, err)
	c1 := createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)
	defer stopClients(c1)
	room1 := s1.RoomManager().GetRoom(ctx, testRoom)
	<-room1.SetMetadata("newer")
	testutils.WithTimeout(t, func() string {
		if m := storedRoom(t, rc).Metadata; m != "newer" {
			return "the store has metadata " + m
		}
		return ""
	})
	newer := rc.HGet(ctx, service.RoomsKey, testRoom).Val()

	waitForRoomConfirmation(t, rc, node1)
	// A second copy on node 2, with c1 in it too, made from a store entry older than the
	// metadata update: the record named node 2 while c1 joined there, and node 1 again after.
	older := proto.Clone(storedRoom(t, rc)).(*livekit.Room)
	older.Metadata = ""
	olderData, err := proto.Marshal(older)
	require.NoError(t, err)
	require.NoError(t, rc.HSet(ctx, service.RoomsKey, testRoom, olderData).Err())
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, node2).Err())
	c1b := createRTCClient("c1", secondServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1b)
	defer stopClients(c1b)
	require.NotNil(t, s2.RoomManager().GetRoom(ctx, testRoom))
	require.NoError(t, rc.HSet(ctx, service.RoomsKey, testRoom, newer).Err())
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, node1).Err())

	testutils.WithTimeout(t, func() string {
		if s2.RoomManager().GetRoom(ctx, testRoom) != nil {
			return "node 2's copy is still running"
		}
		return ""
	}, 10*time.Second)
	require.Equal(t, "newer", storedRoom(t, rc).Metadata, "the superseded copy stored its room over the recorded copy's")
	sid := string(room1.GetParticipant("c1").ID())
	testutils.WithTimeout(t, func() string {
		res, err := roomClient.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
		if err != nil {
			return err.Error()
		}
		if len(res.Participants) != 1 || res.Participants[0].Sid != sid {
			return fmt.Sprintf("the room lists %v, want c1 as %s", res.Participants, sid)
		}
		return ""
	}, 10*time.Second)
}

// A participant lost from the store comes back even when the room's record and store entry
// came back first, as a join through the room's node stores them.
func TestMultiNodeLostParticipantComesBackAfterTheRoomIsStoredAgain(t *testing.T) {
	addr := disposableRedis(t)
	s1, _, finish := setupMultiNodeTestWithConfig("TestMultiNodeLostParticipantComesBackAfterTheRoomIsStoredAgain", onRedis(addr, nil))
	defer finish()

	ctx := context.Background()
	rc := redisClientAt(t, addr)
	node1 := s1.Node().Id
	_, err := roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: node1})
	require.NoError(t, err)
	c1 := createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)
	defer stopClients(c1)
	testutils.WithTimeout(t, func() string {
		if !rc.HExists(ctx, service.RoomParticipantsPrefix+testRoom, "c1").Val() {
			return "c1 isn't stored"
		}
		return ""
	})

	// Redis loses its data, and the nodes, the room's record and its store entry come back
	// before any node's next scan: one transaction, so no scan runs in between
	nodes, err := rc.HGetAll(ctx, routing.NodesKey).Result()
	require.NoError(t, err)
	roomData := rc.HGet(ctx, service.RoomsKey, testRoom).Val()
	_, err = rc.TxPipelined(ctx, func(pp redis.Pipeliner) error {
		pp.FlushAll(ctx)
		pp.HSet(ctx, routing.NodesKey, nodes)
		pp.HSet(ctx, routing.NodeRoomKey, testRoom, node1)
		pp.HSet(ctx, service.RoomsKey, testRoom, roomData)
		return nil
	})
	require.NoError(t, err)
	c2 := createRTCClient("c2", defaultServerPort, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c2)
	defer stopClients(c2)

	testutils.WithTimeout(t, func() string {
		res, err := roomClient.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
		if err != nil {
			return err.Error()
		}
		var identities []string
		for _, p := range res.Participants {
			identities = append(identities, p.Identity)
		}
		slices.Sort(identities)
		if !slices.Equal(identities, []string{"c1", "c2"}) {
			return fmt.Sprintf("the room lists %v, want c1 and c2", identities)
		}
		return ""
	}, 10*time.Second)
}

// The stall case: a node that stalls past the nodes' availability window has its room placed on
// another node, whose copy closes empty and deletes the room's record and store entries. When the
// stalled node resumes, it records its room again.
func TestMultiNodeStalledNodesRoomIsRecordedAgain(t *testing.T) {
	ctx := context.Background()
	addr := disposableRedis(t)
	rc := redisClientAt(t, addr)

	bin := filepath.Join(t.TempDir(), "livekit-server")
	build := exec.Command("go", "build", "-o", bin, "../cmd/server")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	require.NoError(t, build.Run())

	const portA, portB = 9780, 9880
	a := startServerProcess(t, bin, addr, portA)
	nodeA := waitForNewNode(t, rc, nil)
	startServerProcess(t, bin, addr, portB)
	waitForNewNode(t, rc, []string{nodeA})
	clientA := livekit.NewRoomServiceJSONClient(fmt.Sprintf("http://localhost:%d", portA), &http.Client{})
	clientB := livekit.NewRoomServiceJSONClient(fmt.Sprintf("http://localhost:%d", portB), &http.Client{})

	_, err := clientA.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom, NodeId: nodeA})
	require.NoError(t, err)
	c1 := createRTCClient("c1", portA, testRTCServicePaths[0], nil)
	waitUntilConnected(t, c1)
	defer stopClients(c1)
	// the room is older than its empty timeout (1 s)
	time.Sleep(2 * time.Second)

	// node A stalls past selector.AvailableSeconds (5 s); a create through node B places the room
	// on B, whose empty copy closes and deletes the room's record and store entries
	require.NoError(t, syscall.Kill(a.Process.Pid, syscall.SIGSTOP))
	time.Sleep(6 * time.Second)
	_, err = clientB.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{Name: testRoom})
	require.NoError(t, err)
	time.Sleep(3 * time.Second)
	require.False(t, rc.HExists(ctx, routing.NodeRoomKey, testRoom).Val(), "node B's copy didn't close and delete the record")
	require.NoError(t, syscall.Kill(a.Process.Pid, syscall.SIGCONT))

	requireRoomRecorded(t, rc, nodeA, clientB)
}

// requireRoomRecorded waits for the room's record to name the node, its store entry to exist, and
// the room service to list c1 in it.
func requireRoomRecorded(t *testing.T, rc *redis.Client, nodeID string, client livekit.RoomService) {
	t.Helper()
	ctx := context.Background()
	testutils.WithTimeout(t, func() string {
		if recorded := rc.HGet(ctx, routing.NodeRoomKey, testRoom).Val(); recorded != nodeID {
			return fmt.Sprintf("the room's record names %q, want %s", recorded, nodeID)
		}
		if !rc.HExists(ctx, service.RoomsKey, testRoom).Val() {
			return "the room isn't in the store"
		}
		res, err := client.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
		if err != nil {
			return err.Error()
		}
		if len(res.Participants) != 1 || res.Participants[0].Identity != "c1" {
			return fmt.Sprintf("the room lists %v, want c1", res.Participants)
		}
		return ""
	}, 15*time.Second)
}

func startServerProcess(t *testing.T, bin, redisAddress string, port int) *exec.Cmd {
	t.Helper()
	conf := fmt.Sprintf(`port: %d
rtc:
  udp_port: %d
  tcp_port: %d
redis:
  address: %s
keys:
  %s: %s
room:
  empty_timeout: 1
`, port, port+1, port+2, redisAddress, testApiKey, testApiSecret)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(conf), 0o600))
	cmd := exec.Command(bin, "--config", path)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGCONT)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// waitForNewNode waits for a node not in known to register, and returns its ID.
func waitForNewNode(t *testing.T, rc *redis.Client, known []string) string {
	t.Helper()
	var id string
	testutils.WithTimeout(t, func() string {
		ids, err := rc.HKeys(context.Background(), routing.NodesKey).Result()
		if err != nil {
			return err.Error()
		}
		for _, n := range ids {
			if !slices.Contains(known, n) {
				id = n
				return ""
			}
		}
		return "no new node registered"
	}, 30*time.Second)
	return id
}

func storedRoom(t *testing.T, rc *redis.Client) *livekit.Room {
	t.Helper()
	data, err := rc.HGet(context.Background(), service.RoomsKey, testRoom).Result()
	require.NoError(t, err)
	var room livekit.Room
	require.NoError(t, proto.Unmarshal([]byte(data), &room))
	return &room
}

// secondCopy starts a room on node 1 with c1 in it, then a second copy of it on node 2 with c2:
// the record named node 2 when c2 joined, and node 1 again after, as two placements racing would
// leave it.
func secondCopy(t *testing.T, name string) (s1, s2 *service.LivekitServer, rc *redis.Client, c1, c2 *testclient.RTCClient) {
	t.Helper()
	addr := disposableRedis(t)
	var finish func()
	s1, s2, finish = setupMultiNodeTestWithConfig(name, onRedis(addr, nil))
	t.Cleanup(finish)
	rc = redisClientAt(t, addr)
	ctx := context.Background()

	_, err := roomClient.CreateRoom(contextWithToken(createRoomToken()), &livekit.CreateRoomRequest{
		Name:   testRoom,
		NodeId: s1.Node().Id,
	})
	require.NoError(t, err)
	c1 = createRTCClient("c1", defaultServerPort, testRTCServicePaths[0], nil)
	t.Cleanup(func() { stopClients(c1) })
	waitUntilConnected(t, c1)
	requireRoomRunsOn(t, s1)
	waitForRoomConfirmation(t, rc, s1.Node().Id)

	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, s2.Node().Id).Err())
	c2 = createRTCClient("c2", secondServerPort, testRTCServicePaths[0], nil)
	t.Cleanup(func() { stopClients(c2) })
	// Placement ends at admission. Wait for the actual session and its
	// stored SID before changing the record. ICE can still be negotiating.
	requireRoomRunsOn(t, s2)
	testutils.WithTimeout(t, func() string {
		room := s2.RoomManager().GetRoom(ctx, testRoom)
		if room != nil {
			if peer := room.GetParticipant("c2"); peer != nil && storedSID(t, rc, "c2") == string(peer.ID()) {
				return ""
			}
		}
		return "the old c2 session has not been stored on node 2"
	})
	require.NoError(t, rc.HSet(ctx, routing.NodeRoomKey, testRoom, s1.Node().Id).Err())
	return
}

// closeCopy closes a node's copy of the room after its participant leaves, and returns once the
// participant's and the room's cleanup have run: both close callbacks run inline. It deletes the
// room rather than closing it as idle, as an idle room's cleanup may run on a goroutine of its own.
func closeCopy(t *testing.T, s *service.LivekitServer, identity livekit.ParticipantIdentity) {
	t.Helper()
	room := s.RoomManager().GetRoom(context.Background(), testRoom)
	require.NotNil(t, room)
	p := room.GetParticipant(identity)
	require.NotNil(t, p)
	require.NoError(t, p.Close(true, types.ParticipantCloseReasonClientRequestLeave, false))
	room.Close(types.RoomCloseReasonAPIDelete)
	require.Nil(t, s.RoomManager().GetRoom(context.Background(), testRoom))
}

// A second copy of a room, on another node, closing must not erase the record and store
// entries of the copy that still runs the room.
func TestMultiNodeClosingSecondCopyKeepsTheRoomsRecord(t *testing.T) {
	s1, s2, rc, _, c2 := secondCopy(t, "TestMultiNodeClosingSecondCopyKeepsTheRoomsRecord")
	waitUntilConnected(t, c2)
	ctx := context.Background()

	closeCopy(t, s2, "c2")

	recorded, err := rc.HGet(ctx, routing.NodeRoomKey, testRoom).Result()
	require.NoError(t, err, "the room's record is gone")
	require.Equal(t, s1.Node().Id, recorded)

	exists, err := rc.HExists(ctx, service.RoomsKey, testRoom).Result()
	require.NoError(t, err)
	require.True(t, exists, "the room's store entry is gone")

	res, err := roomClient.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
	require.NoError(t, err)
	require.Len(t, res.Participants, 1)
	require.Equal(t, "c1", res.Participants[0].Identity)
}

// A second copy closing as idle leaves the record and store entries of the copy that runs the
// room, also where its cleanup runs on a goroutine of its own: stopping the second copy's node
// returns once that cleanup has run.
func TestMultiNodeIdleSecondCopyKeepsTheRoomsRecord(t *testing.T) {
	s1, s2, rc, _, c2 := secondCopy(t, "TestMultiNodeIdleSecondCopyKeepsTheRoomsRecord")
	waitUntilConnected(t, c2)
	ctx := context.Background()

	room := s2.RoomManager().GetRoom(ctx, testRoom)
	require.NotNil(t, room)
	p := room.GetParticipant("c2")
	require.NotNil(t, p)
	require.NoError(t, p.Close(true, types.ParticipantCloseReasonClientRequestLeave, false))
	room.Close(types.RoomCloseReasonIdleTimeout)
	s2.Stop(true)
	require.True(t, s2.RoomManager().GetRoom(ctx, testRoom) == nil, "the idle copy's cleanup hadn't run when its node stopped")

	recorded, err := rc.HGet(ctx, routing.NodeRoomKey, testRoom).Result()
	require.NoError(t, err, "the room's record is gone")
	require.Equal(t, s1.Node().Id, recorded)

	exists, err := rc.HExists(ctx, service.RoomsKey, testRoom).Result()
	require.NoError(t, err)
	require.True(t, exists, "the room's store entry is gone")

	// through node 1, as node 2 has stopped
	client1 := livekit.NewRoomServiceJSONClient(fmt.Sprintf("http://localhost:%d", defaultServerPort), &http.Client{})
	res, err := client1.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
	require.NoError(t, err)
	require.Len(t, res.Participants, 1)
	require.Equal(t, "c1", res.Participants[0].Identity)
}

// A participant that rejoined the recorded copy keeps its store entry when its old session, in
// the second copy, leaves.
func TestMultiNodeOldSessionLeavingKeepsTheRejoinedParticipant(t *testing.T) {
	s1, s2, rc, _, c2 := secondCopy(t, "TestMultiNodeOldSessionLeavingKeepsTheRejoinedParticipant")
	ctx := context.Background()

	c2again := createRTCClient("c2", defaultServerPort, testRTCServicePaths[0], nil)
	defer stopClients(c2again)
	// Both connections must be established before closing the old
	// session. Starting the replacement requires only its predecessor's
	// admission, not completion of that peer's ICE negotiation.
	waitUntilConnected(t, c2, c2again)
	rejoined := s1.RoomManager().GetRoom(ctx, testRoom).GetParticipant("c2")
	require.NotNil(t, rejoined)
	testutils.WithTimeout(t, func() string {
		if sid := storedSID(t, rc, "c2"); sid != string(rejoined.ID()) {
			return "the store has c2 as " + sid + ", want the rejoined session " + string(rejoined.ID())
		}
		return ""
	})

	closeCopy(t, s2, "c2")

	require.Equal(t, string(rejoined.ID()), storedSID(t, rc, "c2"), "the old session's leaving deleted the rejoined participant")
	res, err := roomClient.ListParticipants(contextWithToken(adminRoomToken(testRoom)), &livekit.ListParticipantsRequest{Room: testRoom})
	require.NoError(t, err)
	var identities []string
	for _, p := range res.Participants {
		identities = append(identities, p.Identity)
	}
	require.ElementsMatch(t, []string{"c1", "c2"}, identities)
}

func storedSID(t *testing.T, rc *redis.Client, identity string) string {
	t.Helper()
	data, err := rc.HGet(context.Background(), service.RoomParticipantsPrefix+testRoom, identity).Result()
	if err == redis.Nil {
		return ""
	}
	require.NoError(t, err)
	var pi livekit.ParticipantInfo
	require.NoError(t, proto.Unmarshal([]byte(data), &pi))
	return pi.Sid
}

func requireRoomRunsOn(t *testing.T, s *service.LivekitServer) {
	t.Helper()
	testutils.WithTimeout(t, func() string {
		if s.RoomManager().GetRoom(context.Background(), testRoom) == nil {
			return "the room isn't running on " + s.Node().Id
		}
		return ""
	})
}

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

package service_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/service"
)

// Lose the response after the server has executed the request. The client
// retries on a fresh connection, including when the request was a pipeline.
type cleanupConn struct {
	net.Conn
	name      []byte
	remaining *atomic.Int32
	dropped   *atomic.Bool
	drop      atomic.Bool
}

func (c *cleanupConn) Write(b []byte) (int, error) {
	if bytes.Contains(b, c.name) && c.remaining.Add(-1) == 0 {
		c.drop.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *cleanupConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.drop.Swap(false) {
		c.dropped.Store(true)
		_ = c.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}

func TestCleanupLostReply(t *testing.T) {
	plain := redisClientDocker(t)
	// Warm the scripts so NOSCRIPT fallbacks don't change the request order.
	router, id := redisRouterFor(t, plain)
	warmName := livekit.RoomName(guid.New("RM_"))
	warm := runningRoom(t, plain, router, id, warmName)
	_, err := warm.DeleteRoom(t.Context(), &livekit.DeleteRoomRequest{Room: string(warmName)})
	require.NoError(t, err)

	requests := []string{"lock", "reserve data", "reserve route", "renew", "delete", "clear", "release gate", "unlock"}
	for _, mode := range []string{"idle", "retry", "shutdown"} {
		// One confirmation release, then a lock and seven more requests.
		// On expiry the first attempt finishes without clearing the route.
		sequence := append([]string{"release confirmation"}, requests...)
		if mode == "retry" {
			sequence = append([]string{"release confirmation"}, requests[:5]...)
			sequence = append(sequence, requests[6:]...)
			for _, step := range requests {
				sequence = append(sequence, "second "+step)
			}
		}
		for i, request := range sequence {
			t.Run(mode+"/"+request, func(t *testing.T) {
				ctx := t.Context()
				name := livekit.RoomName(guid.New("RM_"))
				var remaining atomic.Int32
				var dropped atomic.Bool
				rc := redis.NewClient(&redis.Options{Addr: plain.Options().Addr, Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					return &cleanupConn{Conn: conn, name: []byte(name), remaining: &remaining, dropped: &dropped}, nil
				}})
				t.Cleanup(func() { _ = rc.Close() })
				router, id := redisRouterFor(t, rc)
				rm := runningRoom(t, rc, router, id, name)
				room := rm.GetRoom(ctx, name)
				if mode == "retry" {
					// Force a fresh attempt with a previous token, independently of
					// which response we lose. Use a separate connection for injection.
					rc.AddHook(&beforeRoomDelete{pause: func() {
						key := "{" + service.RoomInternalKey + "}:delete:" + string(name)
						require.True(t, plain.PExpire(ctx, key, 0).Val())
					}})
				}
				remaining.Store(int32(i + 1))
				switch mode {
				case "idle":
					room.Close(types.RoomCloseReasonIdleTimeout)
				case "shutdown":
					rm.Stop()
				default:
					_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
					require.NoError(t, err)
				}
				select {
				case <-room.Cleaned():
				case <-time.After(12 * time.Second):
					t.Fatal("cleanup did not finish")
				}
				require.NoError(t, room.CleanupError())
				require.True(t, dropped.Load(), "the requested response was not dropped")
				require.Less(t, remaining.Load(), int32(0), "the requested reply wasn't retried")
				for _, hash := range []string{routing.NodeRoomKey, service.RoomsKey, service.RoomInternalKey} {
					require.ErrorIs(t, plain.HGet(ctx, hash, string(name)).Err(), redis.Nil, hash)
				}
				n, err := plain.Exists(ctx, routing.RoomCleanupKey(name), service.RoomLockPrefix+string(name)).Result()
				require.NoError(t, err)
				require.Zero(t, n)
			})
		}
	}
}

func TestPlacementWaitsForShutdownCleanup(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	a, idA := redisRouterFor(t, rc)
	b, idB := redisRouterFor(t, rc)
	name := livekit.RoomName(guid.New("RM_"))
	rm := runningRoom(t, rc, a, idA, name)
	alloc := allocatorOn(t, b, rc)
	require.NoError(t, a.UnregisterNode())
	entered, resume, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	rc.AddHook(&beforeRoomDelete{pause: func() { close(entered); <-resume }})
	go func() { defer close(stopped); rm.Stop() }()
	waitForRoomOperation(t, entered)
	placed := make(chan error, 1)
	go func() { placed <- alloc.SelectRoomNode(ctx, name, idB) }()
	select {
	case err := <-placed:
		t.Fatalf("placement returned while deletion was paused: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	require.Equal(t, string(idA), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
	unblock()
	waitForRoomOperation(t, stopped)
	require.NoError(t, <-placed)
	require.Equal(t, string(idB), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
}

// A failed delete leaves the gate and lock to expire in case commands
// are still in flight. A same-node create must wait out that reservation.
func TestCreateAfterDeletePipelineFailure(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	router, id := redisRouterFor(t, rc)
	name := livekit.RoomName(guid.New("RM_"))
	rm := runningRoom(t, rc, router, id, name)
	errFailedDelete := errors.New("delete pipeline failed")
	rc.AddHook(&beforeRoomDelete{fail: errFailedDelete})
	_, err := rm.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: string(name)})
	require.ErrorIs(t, err, errFailedDelete)
	require.Equal(t, string(id), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
	gate := routing.RoomCleanupKey(name)
	require.True(t, rc.PExpire(ctx, gate, 200*time.Millisecond).Val())
	require.True(t, rc.PExpire(ctx, service.RoomLockPrefix+string(name), 200*time.Millisecond).Val())
	_, err = rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
	require.NoError(t, err)
	require.Zero(t, rc.Exists(ctx, gate).Val())
	require.Equal(t, string(id), rc.HGet(ctx, routing.NodeRoomKey, string(name)).Val())
}

func TestCleanupWaitIsBounded(t *testing.T) {
	ctx := t.Context()
	rc := redisClientDocker(t)
	router, id := redisRouterFor(t, rc)
	rm := runningRoom(t, rc, router, id, "other")
	alloc := allocatorOn(t, router, rc)
	name := livekit.RoomName(guid.New("RM_"))
	require.NoError(t, rc.Set(ctx, routing.RoomCleanupKey(name), "held", time.Minute).Err())
	defer service.SetClosingRoomWait(100 * time.Millisecond)()
	for _, call := range []func(context.Context) error{
		func(ctx context.Context) error { return alloc.SelectRoomNode(ctx, name, id) },
		func(ctx context.Context) error {
			_, err := rm.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: string(name)})
			return err
		},
	} {
		require.ErrorIs(t, call(ctx), service.ErrRoomClosing)
		short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		err := call(short)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	require.ErrorIs(t, rc.HGet(ctx, routing.NodeRoomKey, string(name)).Err(), redis.Nil)
	require.ErrorIs(t, rc.HGet(ctx, service.RoomsKey, string(name)).Err(), redis.Nil)
}

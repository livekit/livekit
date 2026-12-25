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
	"os"
	"testing"
	"time"

	mobyclient "github.com/moby/moby/client"
	"github.com/ory/dockertest/v4"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/utils/guid"

	"github.com/livekit/livekit-server/pkg/config"
)

// disposableRedisEnv names a Redis the caller lets the tests flush, for a run without docker.
const disposableRedisEnv = "LIVEKIT_TEST_DISPOSABLE_REDIS"

// disposableRedis returns the address of a Redis that only this test uses, so a test that
// flushes it never touches another Redis on the host: the one named by disposableRedisEnv, or a
// Redis started in docker for the test. It never falls back to localhost:6379.
func disposableRedis(t *testing.T) string {
	t.Helper()
	if addr := os.Getenv(disposableRedisEnv); addr != "" {
		rc := redis.NewClient(&redis.Options{Addr: addr})
		defer rc.Close()
		require.NoError(t, rc.FlushAll(context.Background()).Err())
		return addr
	}

	ctx := context.Background()
	pool, err := dockertest.NewPool(ctx, "")
	if err != nil {
		t.Fatalf("this test needs a disposable Redis: set %s or run docker (%v)", disposableRedisEnv, err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	if _, err = pool.Client().Ping(ctx, mobyclient.PingOptions{}); err != nil {
		t.Fatalf("this test needs a disposable Redis: set %s or run docker (%v)", disposableRedisEnv, err)
	}
	c, err := pool.Run(ctx, "redis", dockertest.WithName(guid.New("lktest-redis-")), dockertest.WithTag("latest"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	addr := c.GetHostPort("6379/tcp")
	rc := redis.NewClient(&redis.Options{Addr: addr})
	defer rc.Close()
	require.Eventually(t, func() bool { return rc.Ping(ctx).Err() == nil }, 30*time.Second, 100*time.Millisecond)
	return addr
}

// onRedis points a server's config at addr.
func onRedis(addr string, more func(*config.Config)) func(*config.Config) {
	return func(c *config.Config) {
		c.Redis.Address = addr
		if more != nil {
			more(c)
		}
	}
}

func redisClientAt(t *testing.T, addr string) *redis.Client {
	t.Helper()
	rc := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rc.Close() })
	return rc
}

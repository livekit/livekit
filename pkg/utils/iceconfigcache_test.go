package utils

import (
	"context"
	"testing"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

func TestIceConfigCache(t *testing.T) {
	cache := NewIceConfigCache[string](10 * time.Second)
	t.Cleanup(cache.Stop)

	cache.Put("test", &livekit.ICEConfig{})
	require.NotNil(t, cache)
}

func TestIceConfigCachePutEvictsExpired(t *testing.T) {
	cache := NewIceConfigCache[string](0)
	evicted := make(chan string, 1)
	cache.c.OnEviction(func(_ context.Context, reason ttlcache.EvictionReason, item *ttlcache.Item[string, *livekit.ICEConfig]) {
		if reason == ttlcache.EvictionReasonExpired {
			evicted <- item.Key()
		}
	})

	cache.c.Set("expired", &livekit.ICEConfig{PreferencePublisher: livekit.ICECandidateType_ICT_TLS}, time.Nanosecond)
	time.Sleep(time.Millisecond)
	require.Equal(t, livekit.ICECandidateType_ICT_NONE, cache.Get("expired").PreferencePublisher)

	cache.Put("active", &livekit.ICEConfig{PreferencePublisher: livekit.ICECandidateType_ICT_TLS})
	select {
	case key := <-evicted:
		require.Equal(t, "expired", key)
	case <-time.After(time.Second):
		t.Fatal("expired entry not evicted by Put")
	}
	require.Equal(t, livekit.ICECandidateType_ICT_TLS, cache.Get("active").PreferencePublisher)
}

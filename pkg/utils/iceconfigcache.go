package utils

import (
	"time"

	"github.com/jellydator/ttlcache/v3"

	"github.com/livekit/protocol/livekit"
)

const (
	iceConfigTTLMin = 5 * time.Minute
)

type IceConfigCache[T comparable] struct {
	c *ttlcache.Cache[T, *livekit.ICEConfig]
}

func NewIceConfigCache[T comparable](ttl time.Duration) *IceConfigCache[T] {
	cache := ttlcache.New(
		ttlcache.WithTTL[T, *livekit.ICEConfig](max(ttl, iceConfigTTLMin)),
		ttlcache.WithDisableTouchOnHit[T, *livekit.ICEConfig](),
	)
	return &IceConfigCache[T]{cache}
}

// Stop is a no-op. Expired entries are evicted in Put, so the cache has no
// background worker to stop.
func (icc *IceConfigCache[T]) Stop() {}

func (icc *IceConfigCache[T]) Put(key T, iceConfig *livekit.ICEConfig) {
	// All entries share one TTL, so this only pops entries from the head of the
	// expiration queue. Get ignores expired entries on its own.
	icc.c.DeleteExpired()
	icc.c.Set(key, iceConfig, ttlcache.DefaultTTL)
}

func (icc *IceConfigCache[T]) Get(key T) *livekit.ICEConfig {
	if it := icc.c.Get(key); it != nil {
		return it.Value()
	}
	return &livekit.ICEConfig{}
}

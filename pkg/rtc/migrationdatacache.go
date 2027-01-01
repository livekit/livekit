package rtc

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/livekit/protocol/livekit"
)

type MigrationDataCacheState int

const (
	MigrationDataCacheStateWaiting MigrationDataCacheState = iota
	MigrationDataCacheStateTimeout
	MigrationDataCacheStateDone
)

const (
	migrationDataCacheMaxSize = 4 << 20 // 4 MiB
)

type cachedMigrationPacket struct {
	pkt  *livekit.DataPacket
	size int
}

type MigrationDataCache struct {
	mu        sync.Mutex
	lastSeq   uint32
	pkts      []cachedMigrationPacket
	size      int
	state     MigrationDataCacheState
	expiredAt time.Time
}

func NewMigrationDataCache(lastSeq uint32, expiredAt time.Time) *MigrationDataCache {
	return &MigrationDataCache{
		lastSeq:   lastSeq,
		expiredAt: expiredAt,
	}
}

// Add buffers out-of-order reliable packets after publisher migration and returns the cache state along with
// any contiguous prefix of packets unlocked by pkt:
//   - MigrationDataCacheStateWaiting: waiting for the next missing packet (lastSeq + 1)
//   - MigrationDataCacheStateTimeout: the next packet was not received before expiredAt or the cache is full
//   - MigrationDataCacheStateDone: all buffered sequence gaps have been closed
func (c *MigrationDataCache) Add(pkt *livekit.DataPacket, size int) (MigrationDataCacheState, []*livekit.DataPacket) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state == MigrationDataCacheStateDone || c.state == MigrationDataCacheStateTimeout {
		return c.state, nil
	}

	if pkt.Sequence <= c.lastSeq {
		return c.state, nil
	}

	if pkt.Sequence == c.lastSeq+1 {
		c.lastSeq = pkt.Sequence
		ready := []*livekit.DataPacket{pkt}

		slices.SortFunc(c.pkts, func(a, b cachedMigrationPacket) int {
			return cmp.Compare(a.pkt.Sequence, b.pkt.Sequence)
		})

		consumed := 0
		for consumed < len(c.pkts) {
			item := c.pkts[consumed]
			if item.pkt.Sequence <= c.lastSeq {
				c.size -= item.size
				consumed++
				continue
			}
			if item.pkt.Sequence != c.lastSeq+1 {
				break
			}
			c.lastSeq = item.pkt.Sequence
			c.size -= item.size
			ready = append(ready, item.pkt)
			consumed++
		}
		if consumed > 0 {
			c.pkts = slices.Delete(c.pkts, 0, consumed)
		}
		if len(c.pkts) == 0 {
			c.state = MigrationDataCacheStateDone
		}
		return c.state, ready
	}

	c.pkts = append(c.pkts, cachedMigrationPacket{pkt: pkt, size: size})
	c.size += size
	if c.size >= migrationDataCacheMaxSize || time.Now().After(c.expiredAt) {
		c.state = MigrationDataCacheStateTimeout
	}
	return c.state, nil
}

func (c *MigrationDataCache) Get() []*livekit.DataPacket {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make([]*livekit.DataPacket, len(c.pkts))
	for i, item := range c.pkts {
		out[i] = item.pkt
	}
	return out
}

// Expire transitions the cache into MigrationDataCacheStateTimeout if it is still waiting.
func (c *MigrationDataCache) Expire() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state == MigrationDataCacheStateWaiting {
		c.state = MigrationDataCacheStateTimeout
	}
}

// Drain flushes and returns all buffered packets sorted by sequence number.
func (c *MigrationDataCache) Drain() []*livekit.DataPacket {
	c.mu.Lock()
	items := c.pkts
	c.pkts = nil
	c.size = 0
	c.mu.Unlock()

	slices.SortFunc(items, func(a, b cachedMigrationPacket) int {
		return cmp.Compare(a.pkt.Sequence, b.pkt.Sequence)
	})
	out := make([]*livekit.DataPacket, len(items))
	for i, item := range items {
		out[i] = item.pkt
	}
	return out
}

func (c *MigrationDataCache) Size() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.size
}

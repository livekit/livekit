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

type MigrationDataCache struct {
	mu        sync.Mutex
	lastSeq   uint32
	pkts      []*livekit.DataPacket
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

// Add adds a message to the cache if there is a gap between the last sequence number and cached messages then return the cache State:
//   - MigrationDataCacheStateWaiting: waiting for the next packet (lastSeq + 1) of last sequence from old node
//   - MigrationDataCacheStateTimeout: the next packet is not received before the expiredAt or the cache is full, participant
//     will continue to process the reliable messages, subscribers will see the gap after the publisher migration
//   - MigrationDataCacheStateDone: the next packet is received, participant can continue to process the reliable messages
func (c *MigrationDataCache) Add(pkt *livekit.DataPacket, size int) MigrationDataCacheState {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state == MigrationDataCacheStateDone || c.state == MigrationDataCacheStateTimeout {
		return c.state
	}

	if pkt.Sequence <= c.lastSeq {
		return c.state
	}

	if pkt.Sequence == c.lastSeq+1 {
		c.state = MigrationDataCacheStateDone
		return c.state
	}

	c.pkts = append(c.pkts, pkt)
	c.size += size
	if c.size >= migrationDataCacheMaxSize || time.Now().After(c.expiredAt) {
		c.state = MigrationDataCacheStateTimeout
	}
	return c.state
}

func (c *MigrationDataCache) Get() []*livekit.DataPacket {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.pkts
}

func (c *MigrationDataCache) Drain() []*livekit.DataPacket {
	c.mu.Lock()
	pkts := c.pkts
	c.pkts = nil
	c.size = 0
	c.mu.Unlock()

	slices.SortFunc(pkts, func(a, b *livekit.DataPacket) int {
		return cmp.Compare(a.Sequence, b.Sequence)
	})
	return pkts
}

func (c *MigrationDataCache) Size() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.size
}

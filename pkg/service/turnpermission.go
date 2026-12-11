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

package service

import (
	"net"
	"sync"
)

// turnPermissionBudget admits at most limit distinct peer IPs for each source
// with a live authenticated allocation. Admission reserves the IP before Pion
// installs its permission, bounding a multi-address request atomically. Peers
// remain charged until the last allocation for the source closes, including
// after a permission expires; this avoids unbounded admission/timer bookkeeping.
// Pion's permission callback lacks the allocation's destination, so sources
// shared across server addresses conservatively share one budget.
type turnPermissionBudget struct {
	mu      sync.Mutex
	limit   int
	clients map[string]*turnClientPermissions
}

type turnClientPermissions struct {
	allocations map[string]int
	peers       map[string]struct{}
}

func newTURNPermissionBudget(limit int) *turnPermissionBudget {
	return &turnPermissionBudget{limit: limit, clients: make(map[string]*turnClientPermissions)}
}

func (q *turnPermissionBudget) OnCreated(src, dst net.Addr) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := srcAddrKey(src)
	client := q.clients[key]
	if client == nil {
		client = &turnClientPermissions{allocations: make(map[string]int), peers: make(map[string]struct{})}
		q.clients[key] = client
	}
	client.allocations[srcAddrKey(dst)]++
}

func (q *turnPermissionBudget) OnDeleted(src, dst net.Addr) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := srcAddrKey(src)
	if client := q.clients[key]; client != nil {
		// A replacement allocation can be created before the previous one's
		// deletion callback runs. Keep both lifecycle references in that case.
		destination := srcAddrKey(dst)
		if client.allocations[destination] > 1 {
			client.allocations[destination]--
		} else {
			delete(client.allocations, destination)
		}
		if len(client.allocations) == 0 {
			delete(q.clients, key)
		}
	}
}

func (q *turnPermissionBudget) Allow(src net.Addr, peer net.IP) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	client := q.clients[srcAddrKey(src)]
	if client == nil || peer.To16() == nil {
		return false
	}
	key := peer.String()
	if _, ok := client.peers[key]; ok {
		return true
	}
	if len(client.peers) >= q.limit {
		return false
	}
	client.peers[key] = struct{}{}
	return true
}

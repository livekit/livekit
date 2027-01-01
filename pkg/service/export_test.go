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
	"context"
	"time"

	"github.com/livekit/protocol/rpc"
)

// SetNoSubscriberRetry shortens the egress and ingress no-subscriber retries for
// a test, and returns a func that restores them.
func SetNoSubscriberRetry(timeout, interval time.Duration) func() {
	prevTimeout, prevInterval := noSubscriberRetryTimeout, noSubscriberRetryInterval
	noSubscriberRetryTimeout, noSubscriberRetryInterval = timeout, interval
	return func() { noSubscriberRetryTimeout, noSubscriberRetryInterval = prevTimeout, prevInterval }
}

// WHIPCreate calls the WHIP service of the room manager directly.
func (r *RoomManager) WHIPCreate(ctx context.Context, req *rpc.WHIPCreateRequest) (*rpc.WHIPCreateResponse, error) {
	return r.whipService.Create(ctx, req)
}

// SetClosingRoomWait changes how long a create waits for a closing room, and returns a func that
// restores it.
func SetClosingRoomWait(wait time.Duration) func() {
	prev := closingRoomWait
	closingRoomWait = wait
	return func() { closingRoomWait = prev }
}

// SetMaxRoomNameLocks changes how many room names can have a lock at the same time, and returns a
// func that restores it.
func SetMaxRoomNameLocks(n int) func() {
	prev := maxRoomNameLocks
	maxRoomNameLocks = n
	return func() { maxRoomNameLocks = prev }
}

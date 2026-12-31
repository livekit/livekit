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
	"errors"

	"github.com/livekit/psrpc"
)

var (
	ErrNotFound             = errors.New("could not find object")
	ErrIPNotSet             = errors.New("ip address is required and not set")
	ErrHandlerNotDefined    = errors.New("handler not defined")
	ErrIncorrectRTCNode     = errors.New("current node isn't the RTC node for the room")
	ErrNodeNotFound         = errors.New("could not locate the node")
	ErrNodeLimitReached     = errors.New("reached configured limit for node")
	ErrInvalidRouterMessage = errors.New("invalid router message")
	ErrChannelClosed        = errors.New("channel closed")
	ErrChannelFull          = errors.New("channel is full")

	// A placement can wait for cleanup without redirecting to another node.
	ErrRoomCleanupInProgress = errors.New("room cleanup in progress")
	ErrRoomCleanupExpired    = errors.New("room cleanup expired")
	ErrRoomNotOnThisNode     = errors.New("room is recorded on another node")

	// ErrRoomClaimed is the code of the error a node answers to a create of a room that another node
	// holds. It is a code of its own, not a stock one, so that a check for it cannot match other errors.
	ErrRoomClaimed = psrpc.ErrorCode("room_claimed")

	// ErrRoomOnOtherNode is what a node answers to a create of a room that another node holds. It is
	// not retried against the same node: the caller looks the node of the room up again.
	ErrRoomOnOtherNode = psrpc.NewErrorf(ErrRoomClaimed, "room is hosted on another node")

	// errors when starting signal connection
	ErrRequestChannelClosed       = errors.New("request channel closed")
	ErrCouldNotMigrateParticipant = errors.New("could not migrate participant")
	ErrClientInfoNotSet           = errors.New("client info not set")
)

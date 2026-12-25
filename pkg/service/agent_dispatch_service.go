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

package service

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/protocol/agent"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"
	"github.com/twitchtv/twirp"
)

type AgentDispatchService struct {
	limitConf           config.LimitConfig
	agentDispatchClient rpc.TypedAgentDispatchInternalClient
	topicFormatter      rpc.TopicFormatter
	roomAllocator       RoomAllocator
	router              routing.MessageRouter
}

func NewAgentDispatchService(
	limitConf config.LimitConfig,
	agentDispatchClient rpc.TypedAgentDispatchInternalClient,
	topicFormatter rpc.TopicFormatter,
	roomAllocator RoomAllocator,
	router routing.MessageRouter,
) *AgentDispatchService {
	return &AgentDispatchService{
		limitConf:           limitConf,
		agentDispatchClient: agentDispatchClient,
		topicFormatter:      topicFormatter,
		roomAllocator:       roomAllocator,
		router:              router,
	}
}

func (ag *AgentDispatchService) CreateDispatch(ctx context.Context, req *livekit.CreateAgentDispatchRequest) (*livekit.AgentDispatch, error) {
	AppendLogFields(ctx, "room", req.Room, "request", logger.ProtoWithLimit(redactCreateAgentDispatchRequest(req), limits.MaxLoggedProtoBytes))
	err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room))
	if err != nil {
		return nil, twirpAuthError(err)
	}

	if err := agent.ValidateDeployment(req.GetDeployment()); err != nil {
		return nil, psrpc.NewError(psrpc.InvalidArgument, err)
	}

	if len(req.AgentName) > limits.MaxIdentifierLength {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "agent name exceeds limit")
	}
	if !ag.limitConf.CheckRoomNameLength(req.Room) {
		return nil, fmt.Errorf("%w: max length %d", ErrRoomNameExceedsLimits, ag.limitConf.MaxRoomNameLength)
	}
	if !ag.limitConf.CheckMetadataSize(req.Metadata) {
		return nil, ErrMetadataExceedsLimits
	}
	if !ag.limitConf.CheckAttributesSize(req.Attributes) {
		return nil, ErrAttributeExceedsLimits
	}
	if !ag.limitConf.CheckLKAttributesSize(req.Attributes) {
		return nil, fmt.Errorf("%w: lk. attributes max size %d", ErrAttributeExceedsLimits, ag.limitConf.MaxLKAttributesSize)
	}
	if err := agent.ValidateThreadID(req.GetThreadId()); err != nil {
		return nil, twirp.InvalidArgumentError("thread_id", err.Error())
	}
	if err := agent.ValidateThreadSessionChannel(req.GetThreadSessionChannel()); err != nil {
		return nil, twirp.InvalidArgumentError("thread_session_channel", err.Error())
	}
	// Dropping these silently would run the agent with no thread.
	if req.GetThreadKey() != "" {
		return nil, twirp.NewError(twirp.Unimplemented, "thread_key is supported only on LiveKit Cloud")
	}
	if req.GetThreadTtl() != nil {
		return nil, twirp.NewError(twirp.Unimplemented, "thread_ttl is supported only on LiveKit Cloud")
	}

	if ag.roomAllocator.AutoCreateEnabled(ctx) {
		err := ag.roomAllocator.SelectRoomNode(ctx, livekit.RoomName(req.Room), "")
		if err != nil {
			return nil, err
		}

		_, err = ag.router.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: req.Room})
		if err != nil {
			return nil, err
		}
	}

	dispatch := &livekit.AgentDispatch{
		Id:                   DeterministicID(guid.AgentDispatchPrefix, RequestID(ctx)),
		AgentName:            req.AgentName,
		Room:                 req.Room,
		Metadata:             req.Metadata,
		RestartPolicy:        req.RestartPolicy,
		Deployment:           req.Deployment,
		Attributes:           req.Attributes,
		ThreadId:             req.ThreadId,
		ThreadSessionChannel: req.ThreadSessionChannel,
	}
	return ag.agentDispatchClient.CreateDispatch(ctx, ag.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), dispatch)
}

func (ag *AgentDispatchService) DeleteDispatch(ctx context.Context, req *livekit.DeleteAgentDispatchRequest) (*livekit.AgentDispatch, error) {
	AppendLogFields(ctx, "room", req.Room, "request", logger.ProtoWithLimit(req, limits.MaxLoggedProtoBytes))
	err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room))
	if err != nil {
		return nil, twirpAuthError(err)
	}

	return ag.agentDispatchClient.DeleteDispatch(ctx, ag.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
}

func (ag *AgentDispatchService) ListDispatch(ctx context.Context, req *livekit.ListAgentDispatchRequest) (*livekit.ListAgentDispatchResponse, error) {
	AppendLogFields(ctx, "room", req.Room, "request", logger.ProtoWithLimit(req, limits.MaxLoggedProtoBytes))
	err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room))
	if err != nil {
		return nil, twirpAuthError(err)
	}

	return ag.agentDispatchClient.ListDispatch(ctx, ag.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
}

func redactCreateAgentDispatchRequest(req *livekit.CreateAgentDispatchRequest) *livekit.CreateAgentDispatchRequest {
	if req.Metadata == "" {
		return req
	}

	clone := proto.CloneOf(req)

	// replace with size of metadata to provide visibility on request size
	if clone.Metadata != "" {
		clone.Metadata = fmt.Sprintf("__size: %d", len(clone.Metadata))
	}

	return clone
}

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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/twitchtv/twirp"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/protocol/agent"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/psrpc"
)

type RoomService struct {
	limitConf         config.LimitConfig
	apiConf           config.APIConfig
	router            routing.Router
	roomAllocator     RoomAllocator
	roomStore         ServiceStore
	egressLauncher    rtc.EgressLauncher
	topicFormatter    rpc.TopicFormatter
	roomClient        rpc.TypedRoomClient
	participantClient rpc.TypedParticipantClient
	revokeTokenClient RevokeTokenClient

	rpc.UnimplementedRoomServer
	rpc.UnimplementedParticipantServer
}

func NewRoomService(
	limitConf config.LimitConfig,
	apiConf config.APIConfig,
	router routing.Router,
	roomAllocator RoomAllocator,
	serviceStore ServiceStore,
	egressLauncher rtc.EgressLauncher,
	topicFormatter rpc.TopicFormatter,
	roomClient rpc.TypedRoomClient,
	participantClient rpc.TypedParticipantClient,
	revokeTokenClient RevokeTokenClient,
) (svc *RoomService, err error) {
	svc = &RoomService{
		limitConf:         limitConf,
		apiConf:           apiConf,
		router:            router,
		roomAllocator:     roomAllocator,
		roomStore:         serviceStore,
		egressLauncher:    egressLauncher,
		topicFormatter:    topicFormatter,
		roomClient:        roomClient,
		participantClient: participantClient,
		revokeTokenClient: revokeTokenClient,
	}
	return
}

func (s *RoomService) CreateRoom(ctx context.Context, req *livekit.CreateRoomRequest) (*livekit.Room, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Name, "request", logger.Proto(req))
	if err := EnsureCreatePermission(ctx); err != nil {
		return nil, twirpAuthError(err)
	} else if req.Egress != nil && s.egressLauncher == nil {
		return nil, ErrEgressNotConnected
	}

	if !s.limitConf.CheckRoomNameLength(req.Name) {
		return nil, fmt.Errorf("%w: max length %d", ErrRoomNameExceedsLimits, s.limitConf.MaxRoomNameLength)
	}

	if !s.limitConf.CheckMetadataSize(req.Metadata) {
		return nil, twirp.InvalidArgumentError(ErrMetadataExceedsLimits.Error(), strconv.Itoa(int(s.limitConf.MaxMetadataSize)))
	}

	if !s.limitConf.CheckAgentDispatchCount(len(req.Agents)) {
		return nil, twirp.InvalidArgumentError("agents", "too many agent dispatches")
	}
	for _, ad := range req.Agents {
		if len(ad.AgentName) > limits.MaxIdentifierLength {
			return nil, twirp.InvalidArgumentError("agent_name", "agent name exceeds limit")
		}
		if !s.limitConf.CheckMetadataSize(ad.Metadata) {
			return nil, twirp.InvalidArgumentError(ErrMetadataExceedsLimits.Error(), strconv.Itoa(int(s.limitConf.MaxMetadataSize)))
		}
		if !s.limitConf.CheckAttributesSize(ad.Attributes) {
			return nil, twirp.InvalidArgumentError(ErrAttributeExceedsLimits.Error(), strconv.Itoa(int(s.limitConf.MaxAttributesSize)))
		}
		if !s.limitConf.CheckLKAttributesSize(ad.Attributes) {
			return nil, twirp.InvalidArgumentError(ErrAttributeExceedsLimits.Error(), "lk. attributes max size "+strconv.Itoa(int(s.limitConf.MaxLKAttributesSize)))
		}
		if err := agent.ValidateThreadID(ad.GetThreadId()); err != nil {
			return nil, twirp.InvalidArgumentError("thread_id", err.Error())
		}
		if err := agent.ValidateThreadSessionChannel(ad.GetThreadSessionChannel()); err != nil {
			return nil, twirp.InvalidArgumentError("thread_session_channel", err.Error())
		}
	}

	err := s.roomAllocator.SelectRoomNode(ctx, livekit.RoomName(req.Name), livekit.NodeID(req.NodeId))
	if err != nil {
		return nil, err
	}

	room, err := s.router.CreateRoom(ctx, req)
	RecordResponse(ctx, room)
	return room, err
}

func (s *RoomService) ListRooms(ctx context.Context, req *livekit.ListRoomsRequest) (*livekit.ListRoomsResponse, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Names)
	err := EnsureListPermission(ctx)
	if err != nil {
		return nil, twirpAuthError(err)
	}

	var names []livekit.RoomName
	if len(req.Names) > 0 {
		names = livekit.StringsAsIDs[livekit.RoomName](req.Names)
	}
	rooms, err := s.roomStore.ListRooms(ctx, names)
	if err != nil {
		// TODO: translate error codes to Twirp
		return nil, err
	}

	if req.DrainingOnly {
		if rooms, err = s.filterRoomsOnDrainingNodes(ctx, rooms); err != nil {
			return nil, err
		}
	}

	res := &livekit.ListRoomsResponse{
		Rooms: rooms,
	}
	RecordResponse(ctx, res)
	return res, nil
}

func (s *RoomService) filterRoomsOnDrainingNodes(ctx context.Context, rooms []*livekit.Room) ([]*livekit.Room, error) {
	if len(rooms) == 0 {
		return rooms, nil
	}
	nodes, err := s.router.ListNodes()
	if err != nil {
		return nil, err
	}
	draining := make(map[livekit.NodeID]struct{})
	for _, n := range nodes {
		if n.State == livekit.NodeState_SHUTTING_DOWN {
			draining[livekit.NodeID(n.Id)] = struct{}{}
		}
	}
	if len(draining) == 0 {
		return []*livekit.Room{}, nil
	}

	roomNames := make([]livekit.RoomName, len(rooms))
	for i, room := range rooms {
		roomNames[i] = livekit.RoomName(room.Name)
	}
	roomNodes, err := s.router.GetNodeIDsForRooms(ctx, roomNames)
	if err != nil {
		return nil, err
	}

	filtered := make([]*livekit.Room, 0, len(rooms))
	for _, room := range rooms {
		if nodeID, ok := roomNodes[livekit.RoomName(room.Name)]; ok {
			if _, isDraining := draining[nodeID]; isDraining {
				filtered = append(filtered, room)
			}
		}
	}
	return filtered, nil
}

func (s *RoomService) DeleteRoom(ctx context.Context, req *livekit.DeleteRoomRequest) (*livekit.DeleteRoomResponse, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room)
	if err := EnsureCreatePermission(ctx); err != nil {
		return nil, twirpAuthError(err)
	}

	exists, err := s.roomStore.RoomExists(ctx, livekit.RoomName(req.Room))
	if err != nil {
		return nil, err
	} else if !exists {
		return nil, ErrRoomNotFound
	}

	// ensure at least one node is available to handle the request
	room, err := s.router.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: req.Room})
	if err != nil {
		return nil, err
	}

	_, err = s.roomClient.DeleteRoom(ctx, s.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
	if err != nil {
		return nil, err
	}

	if os, ok := s.roomStore.(OSSServiceStore); ok {
		err = os.DeleteRoom(ctx, livekit.RoomName(req.Room))
	}
	res := &livekit.DeleteRoomResponse{}
	RecordResponse(ctx, room)
	return res, err
}

func (s *RoomService) ListParticipants(ctx context.Context, req *livekit.ListParticipantsRequest) (res *livekit.ListParticipantsResponse, err error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room)
	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	if s.apiConf.EnablePsrpcForGetListParticpants {
		res, err = s.roomClient.ListParticipants(ctx, s.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
	} else if store, ok := s.roomStore.(OSSServiceStore); ok {
		var participants []*livekit.ParticipantInfo
		participants, err = store.ListParticipants(ctx, livekit.RoomName(req.Room))
		if err == nil {
			res = &livekit.ListParticipantsResponse{
				Participants: participants,
			}
		}
	} else {
		err = psrpc.ErrUnimplemented
	}

	if err != nil {
		return nil, err
	}

	RecordResponse(ctx, res)
	return res, nil
}

func (s *RoomService) GetParticipant(ctx context.Context, req *livekit.RoomParticipantIdentity) (participant *livekit.ParticipantInfo, err error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room, "participant", req.Identity)
	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	if s.apiConf.EnablePsrpcForGetListParticpants {
		participant, err = s.roomClient.GetParticipant(ctx, s.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
	} else if store, ok := s.roomStore.(OSSServiceStore); ok {
		participant, err = store.LoadParticipant(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity))
	} else {
		err = psrpc.ErrUnimplemented
	}

	if err != nil {
		return nil, err
	}

	RecordResponse(ctx, participant)
	return participant, nil
}

func (s *RoomService) RemoveParticipant(ctx context.Context, req *livekit.RoomParticipantIdentity) (*livekit.RemoveParticipantResponse, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room, "participant", req.Identity)

	// the revocation below is stored even when the participant does not exist
	if !s.limitConf.CheckRoomNameLength(req.Room) {
		return nil, fmt.Errorf("%w: max length %d", ErrRoomNameExceedsLimits, s.limitConf.MaxRoomNameLength)
	}
	if !s.limitConf.CheckParticipantIdentityLength(req.Identity) {
		return nil, fmt.Errorf("%w: max length %d", ErrParticipantIdentityExceedsLimits, s.limitConf.MaxParticipantIdentityLength)
	}

	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	notBefore := time.Now()
	if req.RevokeTokenTs != 0 {
		now := notBefore.Unix()
		if req.RevokeTokenTs < now-60 || req.RevokeTokenTs > now+60 {
			return nil, ErrInvalidRevokeTokenTs
		}
		// revoke_token_ts has no leeway, add it here as the check subtracts it
		notBefore = time.Unix(req.RevokeTokenTs, 0).Add(tokenRevocationLeeway)
	}

	res, err := s.removeParticipant(ctx, req)
	if (err == nil || isParticipantNotFound(err)) && s.revokeTokenClient.IsRevokeTokenEnabled(ctx, livekit.RoomName(req.Room)) {
		revokeErr := s.revokeTokenClient.RevokeToken(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity), notBefore)
		// callers may rely on not found to learn whether the participant exists, keep it unless revoke_token_ts is given
		if req.RevokeTokenTs != 0 {
			err = revokeErr
		}
		if err == nil && res == nil {
			res = &livekit.RemoveParticipantResponse{}
		}
	}
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) removeParticipant(ctx context.Context, req *livekit.RoomParticipantIdentity) (*livekit.RemoveParticipantResponse, error) {
	if os, ok := s.roomStore.(OSSServiceStore); ok {
		found, err := os.HasParticipant(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity))
		if err != nil {
			return nil, err
		} else if !found {
			return nil, ErrParticipantNotFound
		}
	}

	return s.participantClient.RemoveParticipant(ctx, s.topicFormatter.ParticipantTopic(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity)), req)
}

// the error may have crossed psrpc, which keeps only its message
func isParticipantNotFound(err error) bool {
	return errors.Is(err, ErrParticipantNotFound) || strings.Contains(err.Error(), ErrParticipantNotFound.Error())
}

func (s *RoomService) MutePublishedTrack(ctx context.Context, req *livekit.MuteRoomTrackRequest) (*livekit.MuteRoomTrackResponse, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room, "participant", req.Identity, "trackID", req.TrackSid, "muted", req.Muted)
	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	res, err := s.participantClient.MutePublishedTrack(ctx, s.topicFormatter.ParticipantTopic(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity)), req)
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) UpdateParticipant(ctx context.Context, req *livekit.UpdateParticipantRequest) (*livekit.ParticipantInfo, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room, "participant", req.Identity)

	if !s.limitConf.CheckParticipantNameLength(req.Name) {
		return nil, twirp.InvalidArgumentError(ErrNameExceedsLimits.Error(), strconv.Itoa(s.limitConf.MaxParticipantNameLength))
	}

	if !s.limitConf.CheckMetadataSize(req.Metadata) {
		return nil, twirp.InvalidArgumentError(ErrMetadataExceedsLimits.Error(), strconv.Itoa(int(s.limitConf.MaxMetadataSize)))
	}

	if !s.limitConf.CheckAttributesSize(req.Attributes) {
		return nil, twirp.InvalidArgumentError(ErrAttributeExceedsLimits.Error(), strconv.Itoa(int(s.limitConf.MaxAttributesSize)))
	}
	if !s.limitConf.CheckLKAttributesSize(req.Attributes) {
		return nil, twirp.InvalidArgumentError(ErrAttributeExceedsLimits.Error(), "lk. attributes max size "+strconv.Itoa(int(s.limitConf.MaxLKAttributesSize)))
	}

	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	if os, ok := s.roomStore.(OSSServiceStore); ok {
		found, err := os.HasParticipant(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity))
		if err != nil {
			return nil, err
		} else if !found {
			return nil, ErrParticipantNotFound
		}
	}

	res, err := s.participantClient.UpdateParticipant(ctx, s.topicFormatter.ParticipantTopic(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity)), req)
	if err == nil && req.Permission != nil && s.revokeTokenClient.IsRevokeTokenEnabled(ctx, livekit.RoomName(req.Room)) {
		// the participant was sent a refreshed token, older ones are revoked
		_ = s.revokeTokenClient.RevokeToken(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity), time.Now())
	}
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) UpdateSubscriptions(ctx context.Context, req *livekit.UpdateSubscriptionsRequest) (*livekit.UpdateSubscriptionsResponse, error) {
	RecordRequest(ctx, req)

	trackSIDs := append(make([]string, 0), req.TrackSids...)
	for _, pt := range req.ParticipantTracks {
		trackSIDs = append(trackSIDs, pt.TrackSids...)
	}
	AppendLogFields(ctx, "room", req.Room, "participant", req.Identity, "trackID", trackSIDs)

	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	res, err := s.participantClient.UpdateSubscriptions(ctx, s.topicFormatter.ParticipantTopic(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity)), req)
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) SendData(ctx context.Context, req *livekit.SendDataRequest) (*livekit.SendDataResponse, error) {
	RecordRequest(ctx, req)

	roomName := livekit.RoomName(req.Room)
	AppendLogFields(ctx, "room", roomName, "size", len(req.Data))
	if err := EnsureAdminPermission(ctx, roomName); err != nil {
		return nil, twirpAuthError(err)
	}

	// nonce is either absent or 128-bit UUID
	if len(req.Nonce) != 0 && len(req.Nonce) != 16 {
		return nil, twirp.NewError(twirp.InvalidArgument, fmt.Sprintf("nonce should be 16-bytes or not present, got: %d bytes", len(req.Nonce)))
	}

	res, err := s.roomClient.SendData(ctx, s.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) UpdateRoomMetadata(ctx context.Context, req *livekit.UpdateRoomMetadataRequest) (*livekit.Room, error) {
	RecordRequest(ctx, req)

	AppendLogFields(ctx, "room", req.Room, "size", len(req.Metadata))
	if !s.limitConf.CheckMetadataSize(req.Metadata) {
		return nil, twirp.InvalidArgumentError(ErrMetadataExceedsLimits.Error(), strconv.Itoa(int(s.limitConf.MaxMetadataSize)))
	}

	if err := EnsureAdminPermission(ctx, livekit.RoomName(req.Room)); err != nil {
		return nil, twirpAuthError(err)
	}

	exists, err := s.roomStore.RoomExists(ctx, livekit.RoomName(req.Room))
	if err != nil {
		return nil, err
	} else if !exists {
		return nil, ErrRoomNotFound
	}

	room, err := s.roomClient.UpdateRoomMetadata(ctx, s.topicFormatter.RoomTopic(ctx, livekit.RoomName(req.Room)), req)
	if err != nil {
		return nil, err
	}

	RecordResponse(ctx, room)
	return room, nil
}

func (s *RoomService) ForwardParticipant(ctx context.Context, req *livekit.ForwardParticipantRequest) (*livekit.ForwardParticipantResponse, error) {
	RecordRequest(ctx, req)

	roomName := livekit.RoomName(req.Room)
	AppendLogFields(ctx, "room", roomName, "participant", req.Identity)
	if err := EnsureDestRoomPermission(ctx, roomName, livekit.RoomName(req.DestinationRoom)); err != nil {
		return nil, twirpAuthError(err)
	}

	if req.Room == req.DestinationRoom {
		return nil, twirp.InvalidArgumentError(ErrDestinationSameAsSourceRoom.Error(), "")
	}

	res, err := s.participantClient.ForwardParticipant(ctx, s.topicFormatter.ParticipantTopic(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity)), req)
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) MoveParticipant(ctx context.Context, req *livekit.MoveParticipantRequest) (*livekit.MoveParticipantResponse, error) {
	RecordRequest(ctx, req)

	roomName := livekit.RoomName(req.Room)
	AppendLogFields(ctx, "room", roomName, "participant", req.Identity)
	if err := EnsureDestRoomPermission(ctx, roomName, livekit.RoomName(req.DestinationRoom)); err != nil {
		return nil, twirpAuthError(err)
	}

	if req.Room == req.DestinationRoom {
		return nil, twirp.InvalidArgumentError(ErrDestinationSameAsSourceRoom.Error(), "")
	}

	res, err := s.participantClient.MoveParticipant(ctx, s.topicFormatter.ParticipantTopic(ctx, livekit.RoomName(req.Room), livekit.ParticipantIdentity(req.Identity)), req)
	RecordResponse(ctx, res)
	return res, err
}

func (s *RoomService) PerformRpc(ctx context.Context, req *livekit.PerformRpcRequest) (*livekit.PerformRpcResponse, error) {
	RecordRequest(ctx, req)

	roomName := livekit.RoomName(req.Room)
	AppendLogFields(ctx, "room", roomName, "participant", req.DestinationIdentity)

	if err := EnsureAdminPermission(ctx, roomName); err != nil {
		return nil, twirpAuthError(err)
	}
	if req.DestinationIdentity == "" {
		return nil, ErrDestinationIdentityRequired
	}

	res, err := s.participantClient.PerformRpc(
		ctx,
		s.topicFormatter.ParticipantTopic(ctx, roomName, livekit.ParticipantIdentity(req.DestinationIdentity)),
		req,
		psrpc.WithRequestTimeout(performRpcRequestTimeout(req)),
	)
	RecordResponse(ctx, res)
	return res, err
}

// performRpcRequestTimeout covers the participant's response window plus the ack round trip,
// since the psrpc default request timeout is shorter than the default RPC response timeout
func performRpcRequestTimeout(req *livekit.PerformRpcRequest) time.Duration {
	responseTimeout := time.Duration(req.GetResponseTimeoutMs()) * time.Millisecond
	if responseTimeout <= 0 {
		responseTimeout = utils.DataChannelRpcDefaultResponseTimeout
	}
	return responseTimeout + utils.DataChannelRpcMaxRoundTripLatency
}

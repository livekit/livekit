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
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/egress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability"
	"github.com/livekit/protocol/observability/roomobs"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/protocol/utils/must"
	"github.com/livekit/psrpc"
	"github.com/livekit/psrpc/pkg/middleware"

	"github.com/livekit/livekit-server/pkg/agent"
	"github.com/livekit/livekit-server/pkg/sfu"
	sutils "github.com/livekit/livekit-server/pkg/utils"

	"github.com/livekit/livekit-server/pkg/clientconfiguration"
	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/livekit-server/pkg/rtc/signalling"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/livekit-server/version"
)

const (
	tokenRefreshInterval = 5 * time.Minute
	tokenDefaultTTL      = 10 * time.Minute
)

type iceConfigCacheKey struct {
	roomName            livekit.RoomName
	participantIdentity livekit.ParticipantIdentity
}

// RoomManager manages rooms and its interaction with participants.
// It's responsible for creating, deleting rooms, as well as running sessions for participants
type RoomManager struct {
	lock sync.RWMutex

	config            *config.Config
	rtcConfig         *rtc.WebRTCConfig
	serverInfo        *livekit.ServerInfo
	currentNode       routing.LocalNode
	router            routing.Router
	roomAllocator     RoomAllocator
	roomManagerServer rpc.TypedRoomManagerServer
	whipService       *whipService
	whipServer        rpc.WHIPServer[livekit.NodeID]
	roomStore         ObjectStore
	telemetry         telemetry.TelemetryService
	clientConfManager clientconfiguration.ClientConfigurationManager
	agentClient       agent.Client
	agentStore        AgentStore
	egressLauncher    rtc.EgressLauncher
	versionGenerator  utils.TimedVersionGenerator
	turnAuthHandler   *TURNAuthHandler
	bus               psrpc.MessageBus

	rooms map[livekit.RoomName]*rtc.Room
	// One permit per active repair, held through completion even on timeout.
	reassertSlots chan struct{}
	// Start a partial scan at the first room deferred by the last one. Protected by lock.
	reassertNext livekit.RoomName
	// superseded holds the rooms closing because another node runs them; they write nothing
	// to the room's store entries, which belong to that node
	superseded sync.Map
	// unconfirmed holds, per room, a record naming a node that hasn't confirmed running it
	unconfirmed sync.Map
	// idleCleanups counts asynchronous idle and shutdown cleanups.
	// Idle rooms may still close while Stop waits.
	idleCleanups atomic.Int64
	// Room cleanup outlives the create RPC. Stop still makes the initial
	// cleanup attempt, but does not start another lease after expiry.
	cleanupCtx         context.Context
	stopCleanupRetries context.CancelFunc
	// nameLocks serialize registration, repair and teardown for each room name.
	nameLocks *roomNameLocks
	// cleaning holds the closed rooms whose cleanup has started, so each is torn down once
	cleaning map[*rtc.Room]bool

	roomServers                  utils.MultitonService[rpc.RoomTopic]
	agentDispatchServers         utils.MultitonService[rpc.RoomTopic]
	participantServers           utils.MultitonService[rpc.ParticipantTopic]
	httpSignalParticipantServers utils.MultitonService[rpc.ParticipantTopic]
	whipParticipantServers       utils.MultitonService[rpc.ParticipantTopic]

	iceConfigCache *sutils.IceConfigCache[iceConfigCacheKey]

	forwardStats *sfu.ForwardStats

	subscribePacer *rtc.SubscribePacer

	rpc.UnimplementedParticipantServer
	rpc.UnimplementedRoomServer
	rpc.UnimplementedRoomManagerServer
}

func NewLocalRoomManager(
	conf *config.Config,
	roomStore ObjectStore,
	currentNode routing.LocalNode,
	router routing.Router,
	roomAllocator RoomAllocator,
	telemetry telemetry.TelemetryService,
	agentClient agent.Client,
	agentStore AgentStore,
	egressLauncher rtc.EgressLauncher,
	versionGenerator utils.TimedVersionGenerator,
	turnAuthHandler *TURNAuthHandler,
	bus psrpc.MessageBus,
	forwardStats *sfu.ForwardStats,
) (*RoomManager, error) {
	rtcConf, err := rtc.NewWebRTCConfig(conf)
	if err != nil {
		return nil, err
	}

	r := &RoomManager{
		config:            conf,
		rtcConfig:         rtcConf,
		currentNode:       currentNode,
		router:            router,
		roomAllocator:     roomAllocator,
		roomStore:         roomStore,
		telemetry:         telemetry,
		clientConfManager: clientconfiguration.NewStaticClientConfigurationManager(clientconfiguration.StaticConfigurations),
		egressLauncher:    egressLauncher,
		agentClient:       agentClient,
		agentStore:        agentStore,
		versionGenerator:  versionGenerator,
		turnAuthHandler:   turnAuthHandler,
		bus:               bus,
		forwardStats:      forwardStats,
		subscribePacer:    rtc.NewSubscribePacer(conf.Limit.SubscribePaceShadowRates),

		rooms:         make(map[livekit.RoomName]*rtc.Room),
		cleaning:      make(map[*rtc.Room]bool),
		reassertSlots: make(chan struct{}, maxReassertInFlight),

		iceConfigCache: sutils.NewIceConfigCache[iceConfigCacheKey](0),

		serverInfo: &livekit.ServerInfo{
			Edition:       livekit.ServerInfo_Standard,
			Version:       version.Version,
			Protocol:      types.CurrentProtocol,
			AgentProtocol: agent.CurrentProtocol,
			Region:        conf.Region,
			NodeId:        string(currentNode.NodeID()),
		},
	}

	r.cleanupCtx, r.stopCleanupRetries = context.WithCancel(context.Background())
	r.nameLocks = newRoomNameLocks(maxRoomNameLocks)

	initialized := false
	defer func() {
		if !initialized {
			r.stopCleanupRetries()
			r.cleanupOwnedResources()
		}
	}()
	r.roomManagerServer, err = rpc.NewTypedRoomManagerServer(r, bus, rpc.WithServerLogger(logger.GetLogger()), middleware.WithServerMetrics(rpc.PSRPCMetricsObserver{}), psrpc.WithServerChannelSize(conf.PSRPC.BufferSize))
	if err != nil {
		return nil, err
	}
	if err := r.roomManagerServer.RegisterAllNodeTopics(currentNode.NodeID()); err != nil {
		return nil, err
	}

	whipService, err := newWhipService(r)
	if err != nil {
		return nil, err
	}
	r.whipService = whipService
	r.whipServer, err = rpc.NewWHIPServer[livekit.NodeID](whipService, bus, rpc.WithDefaultServerOptions(conf.PSRPC, logger.GetLogger()))
	if err != nil {
		return nil, err
	}
	if err := r.whipServer.RegisterAllCommonTopics(currentNode.NodeID()); err != nil {
		return nil, err
	}

	initialized = true
	return r, nil
}

// cleanupOwnedResources releases the resources NewLocalRoomManager creates. It
// runs from Stop and when the constructor fails part way, so each field may be
// nil. Passed-in dependencies, such as the message bus, belong to the caller.
func (r *RoomManager) cleanupOwnedResources() {
	if r.whipServer != nil {
		r.whipServer.Kill()
	}
	if r.whipService != nil {
		r.whipService.ingressRpcCli.Close()
	}
	if r.roomManagerServer != nil {
		r.roomManagerServer.Kill()
	}
	if r.rtcConfig != nil {
		if r.rtcConfig.UDPMux != nil {
			_ = r.rtcConfig.UDPMux.Close()
		}
		if r.rtcConfig.TCPMuxListener != nil {
			_ = r.rtcConfig.TCPMuxListener.Close()
		}
	}
	r.iceConfigCache.Stop()
}

func (r *RoomManager) GetRoom(_ context.Context, roomName livekit.RoomName) *rtc.Room {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.rooms[roomName]
}

// deleteRoom runs under the name lock, or during shutdown with the closed
// room still in the map. Keep the route until the store deletes finish.
func (r *RoomManager) deleteRoom(ctx context.Context, roomName livekit.RoomName) error {
	logger.Infow("deleting room state", "room", roomName)
	err := r.roomStore.DeleteRoomIfOwner(ctx, roomName, r.currentNode.NodeID(), func(token string) error {
		return r.router.ClearRoomState(ctx, roomName, token)
	})
	if errors.Is(err, routing.ErrRoomNotOnThisNode) {
		logger.Infow("room ownership changed, keeping its state", "room", roomName)
		return nil
	}
	return err
}

// cleanUpClosedRoom removes a closed room instance from the room map, and deletes the room's
// record and store entries unless another instance runs the room: a newer one on this node, or,
// when the instance was superseded, the one on the recorded node. It waits for any reassertion of
// the room.
func (r *RoomManager) cleanUpClosedRoom(ctx context.Context, newRoom *rtc.Room, reason types.RoomCloseReason) {
	// Drain first, so no ordinary write lands after the deletes.
	<-newRoom.StoreWritesDone()
	unlock, _ := r.nameLocks.lock(context.Background(), newRoom.Name(), false)
	defer unlock()
	r.cleanUpClosedRoomLocked(ctx, newRoom, reason)
}

// cleanUpClosedRoomLocked is cleanUpClosedRoom for a caller holding the room's lock, or Stop
// cleaning up a room whose cleanup is still waiting for it.
func (r *RoomManager) cleanUpClosedRoomLocked(ctx context.Context, newRoom *rtc.Room, reason types.RoomCloseReason) {
	roomName := newRoom.Name()
	// Of two cleanups of one instance (Stop's, and the room's own when it gets the room's lock),
	// only the one that claims it tears it down and sees its superseded mark.
	r.lock.Lock()
	claimed := r.rooms[roomName] == newRoom && !r.cleaning[newRoom]
	var superseded bool
	if claimed {
		r.cleaning[newRoom] = true
		_, superseded = r.superseded.LoadAndDelete(newRoom)
	}
	r.lock.Unlock()
	if !claimed {
		newRoom.Logger().Infow("room closed, another cleanup has its state")
		return
	}

	// The closed room stays in r.rooms until its shared state is gone, so that a create for the
	// same name waits for this teardown instead of racing it.
	var err error
	defer func() {
		r.lock.Lock()
		if r.rooms[roomName] == newRoom {
			delete(r.rooms, roomName)
		}
		delete(r.cleaning, newRoom)
		r.lock.Unlock()
		newRoom.MarkCleaned(err)
	}()
	r.unconfirmed.Delete(roomName)
	if err := r.router.ReleaseRoomNode(context.Background(), roomName); err != nil {
		newRoom.Logger().Warnw("could not release room node", err)
	}
	// a superseded copy leaves the record and store entries to the node that runs the room
	if !superseded && reason != types.RoomCloseReasonSuperseded {
		if err = r.deleteRoom(ctx, roomName); err != nil {
			newRoom.Logger().Errorw("could not delete room", err)
			return
		}
	}

	newRoom.Logger().Infow("room closed")
}

// stopCleanupWait bounds the shared wait for outstanding writes and reassertions.
var stopCleanupWait = 5 * time.Second

// After the deadline, Stop can bypass a stalled repair because its reservation
// is revoked by deletion. An ordinary write has no such reservation, so leave
// cleanup to the waiting goroutine if that write still hasn't returned.
func (r *RoomManager) finishIdleCleanups() {
	// Include concurrent API closes, even while they are waiting for writes
	// and have not yet claimed cleanup. All rooms share one deadline.
	wait, cancel := context.WithTimeout(context.Background(), stopCleanupWait)
	defer cancel()
	r.lock.RLock()
	var pending []*rtc.Room
	for _, room := range r.rooms {
		if room.IsClosed() {
			pending = append(pending, room)
		}
	}
	r.lock.RUnlock()
	for _, room := range pending {
		select {
		case <-room.Cleaned():
			continue
		case <-wait.Done():
		}
		select {
		case <-room.StoreWritesDone():
		default:
			room.Logger().Warnw("room cleanup deferred until outstanding writes finish", nil)
			continue
		}
		// Bypass a stalled repair, but never abandon a store delete that
		// has already started. If another goroutine claimed cleanup it
		// alone can signal completion.
		r.cleanUpClosedRoomLocked(r.cleanupCtx, room, types.RoomCloseReasonIdleTimeout)
		<-room.Cleaned()
	}
}

// claimRoomNode records this node as the host of the room when no node is recorded. It fails with
// routing.ErrRoomOnOtherNode when another node holds the room, so that the caller retries and is routed
// there, instead of this node hosting a second copy of the room.
func (r *RoomManager) claimRoomNode(ctx context.Context, roomName livekit.RoomName, deadline time.Time) error {
	for {
		hostID, err := r.router.GetOrClaimNodeForRoom(ctx, roomName, r.currentNode.NodeID())
		if errors.Is(err, routing.ErrRoomCleanupInProgress) {
			if err := waitForRoomCleanup(ctx, deadline); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		// a router that keeps no room-to-node map answers with no node
		if hostID != "" && hostID != r.currentNode.NodeID() {
			return routing.ErrRoomOnOtherNode
		}
		return nil
	}
}

func (r *RoomManager) CloseIdleRooms() {
	r.lock.RLock()
	rooms := slices.Collect(maps.Values(r.rooms))
	r.lock.RUnlock()

	for _, room := range rooms {
		room.CloseIfEmpty()
	}
}

func (r *RoomManager) HasParticipants() bool {
	r.lock.RLock()
	defer r.lock.RUnlock()

	for _, room := range r.rooms {
		if len(room.GetParticipants()) != 0 {
			return true
		}
	}
	return false
}

func (r *RoomManager) Stop() {
	r.stopCleanupRetries()
	// disconnect all clients
	r.lock.RLock()
	rooms := slices.Collect(maps.Values(r.rooms))
	r.lock.RUnlock()

	for _, room := range rooms {
		room.Close(types.RoomCloseReasonServerShutdown)
	}
	r.finishIdleCleanups()

	r.roomServers.Kill()
	r.agentDispatchServers.Kill()
	r.participantServers.Kill()
	r.httpSignalParticipantServers.Kill()
	r.whipParticipantServers.Kill()

	r.cleanupOwnedResources()

	if r.forwardStats != nil {
		r.forwardStats.Stop()
	}
}

func (r *RoomManager) CreateRoom(ctx context.Context, req *livekit.CreateRoomRequest) (*livekit.Room, error) {
	room, err := r.getOrCreateRoom(ctx, req)
	if err != nil {
		return nil, err
	}
	defer room.Release()

	return room.ToProto(), nil
}

// StartSession starts WebRTC session when a new participant is connected, takes place on RTC node
func (r *RoomManager) StartSession(
	ctx context.Context,
	pi routing.ParticipantInit,
	requestSource routing.MessageSource,
	responseSink routing.MessageSink,
	useOneShotSignallingMode bool,
) error {
	sessionStartTime := time.Now()

	if pi.Identity != "" && pi.Grants != nil {
		if err := CheckConnectLimits(sutils.GetLogger(ctx), r.config.Limit, string(pi.Identity), livekit.RoomName(pi.CreateRoom.GetName()), pi.Grants); err != nil {
			return err
		}
	}

	createRoom := pi.CreateRoom
	room, err := r.getOrCreateRoom(ctx, createRoom)
	if err != nil {
		if pi.Identity != "" {
			prometheus.IncrementParticipantRtcCanceled(1, false, pi.Client.GetSdk())
		}
		return err
	}
	defer room.Release()

	protoRoom, roomInternal := room.ToProto(), room.Internal()

	// only create the room, but don't start a participant session
	if pi.Identity == "" {
		return nil
	}

	// should not error out, error is logged in iceServersForParticipant even if it fails
	// since this is used for TURN server credentials, we don't want to fail the request even if there's no TURN for the session
	apiKey, _, _ := r.getFirstKeyPair()

	participant := room.GetParticipant(pi.Identity)
	if participant != nil {
		// When reconnecting, it means WS has interrupted but underlying peer connection is still ok in this state,
		// we'll keep the participant SID, and just swap the sink for the underlying connection
		if pi.Reconnect {
			if participant.IsClosed() {
				// Send leave request if participant is closed, i. e. handle the case of client trying to resume crossing wires with
				// server closing the participant due to some irrecoverable condition. Such a condition would have triggered
				// a full reconnect when that condition occurred.
				//
				// It is possible that the client did not get that send request. So, send it again.
				logger.Infow("cannot restart a closed participant",
					"room", room.Name(),
					"nodeID", r.currentNode.NodeID(),
					"participant", pi.Identity,
					"reason", pi.ReconnectReason,
				)

				var leave *livekit.LeaveRequest
				pv := types.ProtocolVersion(pi.Client.Protocol)
				if pv.SupportsRegionsInLeaveRequest() {
					leave = &livekit.LeaveRequest{
						Reason: livekit.DisconnectReason_STATE_MISMATCH,
						Action: livekit.LeaveRequest_RECONNECT,
					}
				} else {
					leave = &livekit.LeaveRequest{
						CanReconnect: true,
						Reason:       livekit.DisconnectReason_STATE_MISMATCH,
					}
				}
				_ = responseSink.WriteMessage(&livekit.SignalResponse{
					Message: &livekit.SignalResponse_Leave{
						Leave: leave,
					},
				})
				prometheus.IncrementParticipantRtcCanceled(1, participant.IsWarpEnabled(), participant.GetClientInfo().GetSdk())
				return errors.New("could not restart closed participant")
			}

			participant.GetLogger().Infow(
				"resuming RTC session",
				"nodeID", r.currentNode.NodeID(),
				"participantInit", &pi,
				"numParticipants", room.GetParticipantCount(),
			)
			if err = room.ResumeParticipant(
				participant,
				requestSource,
				responseSink,
				// applied before the resume response, so it carries the matching client configuration
				func() (*livekit.ICEConfig, []*livekit.ICEServer) {
					return r.resumeICE(room.Name(), participant, apiKey, pi.CandidateProtocol)
				},
				pi.ReconnectReason,
				pi.LastPongTimestamp,
			); err != nil {
				participant.GetLogger().Warnw("could not resume participant", err)
				prometheus.IncrementParticipantRtcCanceled(1, participant.IsWarpEnabled(), participant.GetClientInfo().GetSdk())
				return err
			}
			r.telemetry.ParticipantResumed(ctx, room.ToProto(), participant.ToProto(), r.currentNode.NodeID(), pi.ReconnectReason)
			prometheus.IncrementParticipantRtcActive(1, participant.IsWarpEnabled())

			go room.HandleSyncState(participant, pi.SyncState)

			go r.rtcSessionWorker(room, participant, requestSource)
			return nil
		}

		// we need to clean up the existing participant, so a new one can join
		participant.GetLogger().Infow("removing duplicate participant")
		room.RemoveParticipant(participant.Identity(), participant.ID(), types.ParticipantCloseReasonDuplicateIdentity)
	} else if pi.Reconnect {
		// send leave request if participant is trying to reconnect without keep subscribe state
		// but missing from the room
		var leave *livekit.LeaveRequest
		pv := types.ProtocolVersion(pi.Client.Protocol)
		if pv.SupportsRegionsInLeaveRequest() {
			leave = &livekit.LeaveRequest{
				Reason: livekit.DisconnectReason_STATE_MISMATCH,
				Action: livekit.LeaveRequest_RECONNECT,
			}
		} else {
			leave = &livekit.LeaveRequest{
				CanReconnect: true,
				Reason:       livekit.DisconnectReason_STATE_MISMATCH,
			}
		}
		_ = responseSink.WriteMessage(&livekit.SignalResponse{
			Message: &livekit.SignalResponse_Leave{
				Leave: leave,
			},
		})
		prometheus.IncrementParticipantRtcCanceled(1, false, pi.Client.GetSdk())
		return errors.New("could not restart participant")
	}

	sid := livekit.ParticipantID(guid.New(utils.ParticipantPrefix))
	pLogger := rtc.LoggerWithParticipant(
		rtc.LoggerWithRoom(logger.GetLogger(), room.Name(), room.ID()),
		pi.Identity,
		sid,
		false,
	)
	pLogger.Infow(
		"starting RTC session",
		"room", room.Name(),
		"nodeID", r.currentNode.NodeID(),
		"numParticipants", room.GetParticipantCount(),
		"participantInit", &pi,
		"apiKey", pi.APIKey,
	)

	clientConf := r.clientConfManager.GetConfiguration(pi.Client)

	pv := types.ProtocolVersion(pi.Client.Protocol)
	rtcConf := *r.rtcConfig
	rtcConf.SetBufferFactory(room.GetBufferFactory())
	if pi.DisableICELite {
		rtcConf.DisableICELite()
	}
	rtcConf.UpdatePublisherConfig(pi.UseSinglePeerConnection)

	// default allow forceTCP
	allowFallback := true
	if r.config.RTC.AllowTCPFallback != nil {
		allowFallback = *r.config.RTC.AllowTCPFallback
	}

	// default do not force full reconnect on a publication error
	reconnectOnPublicationError := false
	if r.config.RTC.ReconnectOnPublicationError != nil {
		reconnectOnPublicationError = *r.config.RTC.ReconnectOnPublicationError
	}

	// default do not force full reconnect on a subscription error
	reconnectOnSubscriptionError := false
	if r.config.RTC.ReconnectOnSubscriptionError != nil {
		reconnectOnSubscriptionError = *r.config.RTC.ReconnectOnSubscriptionError
	}

	// default do not force full reconnect on a data channel error
	reconnectOnDataChannelError := false
	if r.config.RTC.ReconnectOnDataChannelError != nil {
		reconnectOnDataChannelError = *r.config.RTC.ReconnectOnDataChannelError
	}

	subscriberAllowPause := r.config.RTC.CongestionControl.AllowPause
	if pi.SubscriberAllowPause != nil {
		subscriberAllowPause = *pi.SubscriberAllowPause
	}

	enabledCodecs := protoRoom.EnabledCodecs
	if !slices.ContainsFunc(enabledCodecs, func(codec *livekit.Codec) bool {
		return mime.IsMimeTypeStringRTX(codec.Mime)
	}) {
		enabledCodecs = append(enabledCodecs, &livekit.Codec{Mime: mime.MimeTypeRTX.String()})
	}

	enableWarp := !useOneShotSignallingMode && r.config.RTC.EnableWarp
	participant, err = rtc.NewParticipant(rtc.ParticipantParams{
		Identity:                 pi.Identity,
		Name:                     pi.Name,
		SID:                      sid,
		Config:                   &rtcConf,
		Sink:                     responseSink,
		AudioConfig:              r.config.Audio,
		VideoConfig:              r.config.Video,
		LimitConfig:              r.config.Limit,
		ProtocolVersion:          pv,
		SessionStartTime:         sessionStartTime,
		SessionTimer:             observability.NewSessionTimer(sessionStartTime),
		TelemetryListener:        room.ParticipantTelemetryListener(),
		Trailer:                  room.Trailer(),
		PLIThrottleConfig:        r.config.RTC.PLIThrottle,
		CongestionControlConfig:  r.config.RTC.CongestionControl,
		PublishEnabledCodecs:     enabledCodecs,
		SubscribeEnabledCodecs:   enabledCodecs,
		Grants:                   pi.Grants,
		TokenExpiresAt:           pi.TokenExpiresAt,
		APIKey:                   pi.APIKey,
		Reconnect:                pi.Reconnect,
		Logger:                   pLogger,
		Reporter:                 roomobs.NewNoopParticipantSessionReporter(),
		ClientConf:               clientConf,
		ClientInfo:               rtc.ClientInfo{ClientInfo: pi.Client},
		Region:                   pi.Region,
		AdaptiveStream:           pi.AdaptiveStream,
		AllowTCPFallback:         allowFallback,
		TCPFallbackRTTThreshold:  r.config.RTC.TCPFallbackRTTThreshold,
		AllowUDPUnstableFallback: r.config.RTC.AllowUDPUnstableFallback,
		TURNSEnabled:             r.config.IsTURNSEnabled(),
		ParticipantListener:      room.LocalParticipantListener(),
		ParticipantHelper: &roomManagerParticipantHelper{
			room:                     room,
			codecRegressionThreshold: r.config.Video.CodecRegressionThreshold,
		},
		ReconnectOnPublicationError:       reconnectOnPublicationError,
		ReconnectOnSubscriptionError:      reconnectOnSubscriptionError,
		ReconnectOnDataChannelError:       reconnectOnDataChannelError,
		VersionGenerator:                  r.versionGenerator,
		SubscriberAllowPause:              subscriberAllowPause,
		SubscriptionLimitAudio:            r.config.Limit.SubscriptionLimitAudio,
		SubscriptionLimitVideo:            r.config.Limit.SubscriptionLimitVideo,
		SubscribePacer:                    r.subscribePacer,
		PlayoutDelay:                      roomInternal.GetPlayoutDelay(),
		SyncStreams:                       roomInternal.GetSyncStreams(),
		ForwardStats:                      r.forwardStats,
		MetricConfig:                      r.config.Metric,
		UseOneShotSignallingMode:          useOneShotSignallingMode,
		DataChannelMaxBufferedAmount:      r.config.RTC.DataChannelMaxBufferedAmount,
		DatachannelSlowThreshold:          r.config.RTC.DatachannelSlowThreshold,
		DatachannelLossyTargetLatency:     r.config.RTC.DatachannelLossyTargetLatency,
		DatachannelDataTrackTargetLatency: r.config.RTC.DatachannelDataTrackTargetLatency,
		FireOnTrackBySdp:                  true,
		UseSinglePeerConnection:           pi.UseSinglePeerConnection,
		CandidateProtocol:                 pi.CandidateProtocol,
		EnableDataTracks:                  r.config.EnableDataTracks,
		EnableParticipantDataBlob:         r.config.EnableParticipantDataBlob,
		EnableRTPStreamRestartDetection:   r.config.RTC.EnableRTPStreamRestartDetection,
		EnableWarp:                        enableWarp,
		EnableDTLSPQC:                     true,
		MediaBatchIOEnabled: r.config.RTC.BatchIO.BatchSize > 0 &&
			(r.config.RTC.ICEPortRangeStart == 0 || r.config.RTC.ICEPortRangeEnd == 0) &&
			r.config.RTC.UDPPort.Valid(),
	})
	if err != nil {
		prometheus.IncrementParticipantRtcCanceled(1, enableWarp, pi.Client.GetSdk())
		return err
	}
	iceConfig := r.setIceConfig(room.Name(), participant, pi.CandidateProtocol)

	// join room
	opts := rtc.ParticipantOptions{
		AutoSubscribe: pi.AutoSubscribe,
	}
	if pi.AutoSubscribeDataTrack != nil {
		opts.AutoSubscribeDataTrack = *pi.AutoSubscribeDataTrack
	}
	iceServers := r.iceServersForParticipant(apiKey, room.Name(), participant, iceConfig.PreferenceSubscriber == livekit.ICECandidateType_ICT_TLS)
	if err = room.Join(participant, requestSource, &opts, iceServers); err != nil {
		pLogger.Errorw("could not join room", err)
		_ = participant.Close(true, types.ParticipantCloseReasonJoinFailed, false)
		prometheus.IncrementParticipantRtcCanceled(1, enableWarp, pi.Client.GetSdk())
		return err
	}

	var participantServerClosers utils.Closers
	participantTopic := rpc.FormatParticipantTopic(room.Name(), participant.Identity())
	participantServer := must.Get(rpc.NewTypedParticipantServer(r, r.bus))
	participantServerClosers = append(participantServerClosers, utils.CloseFunc(r.participantServers.Replace(participantTopic, participantServer)))
	if err := participantServer.RegisterAllParticipantTopics(participantTopic); err != nil {
		participantServerClosers.Close()
		pLogger.Errorw("could not join register participant topic", err)
		_ = participant.Close(true, types.ParticipantCloseReasonMessageBusFailed, false)
		prometheus.IncrementParticipantRtcCanceled(1, enableWarp, pi.Client.GetSdk())
		return err
	}

	if useOneShotSignallingMode {
		whipParticipantServer := must.Get(rpc.NewTypedWHIPParticipantServer(whipParticipantService{r}, r.bus))
		participantServerClosers = append(participantServerClosers, utils.CloseFunc(r.whipParticipantServers.Replace(participantTopic, whipParticipantServer)))
		if err := whipParticipantServer.RegisterAllCommonTopics(participantTopic); err != nil {
			participantServerClosers.Close()
			pLogger.Errorw("could not join register participant topic for rtc rest participant server", err)
			_ = participant.Close(true, types.ParticipantCloseReasonMessageBusFailed, false)
			prometheus.IncrementParticipantRtcCanceled(1, enableWarp, pi.Client.GetSdk())
			return err
		}
	}

	r.persistParticipant(ctx, room, participant, false)

	persistRoomForParticipantCount := func(proto *livekit.Room) {
		if !participant.Hidden() {
			r.persistRoom(ctx, room, proto)
		}
	}

	// update room store with new numParticipants
	persistRoomForParticipantCount(room.ToProto())

	clientMeta := &livekit.AnalyticsClientMeta{Region: r.currentNode.Region(), Node: string(r.currentNode.NodeID())}
	r.telemetry.ParticipantJoined(ctx, protoRoom, participant.ToProto(), pi.Client, clientMeta, true, participant.TelemetryGuard())
	participant.AddOnClose(types.ParticipantCloseKeyNormal, func(p types.LocalParticipant) {
		participantServerClosers.Close()

		// This delete is conditional on the departing session's SID and
		// must still run when a replacement takes over the room.
		if err := r.roomStore.DeleteParticipant(ctx, room.Name(), p.Identity(), p.ID()); err != nil {
			pLogger.Errorw("could not delete participant", err)
		}

		// update room store with new numParticipants
		proto := room.ToProto()
		persistRoomForParticipantCount(proto)
		r.telemetry.ParticipantLeft(ctx, proto, p.ToProto(), true, participant.TelemetryGuard())
	})
	participant.OnClaimsChanged(func(participant types.LocalParticipant) {
		pLogger.Debugw("refreshing client token after claims change")
		if err := r.refreshToken(participant); err != nil {
			pLogger.Errorw("could not refresh token", err)
		}
	})
	participant.OnICEConfigChanged(func(participant types.LocalParticipant, iceConfig *livekit.ICEConfig) {
		r.iceConfigCache.Put(iceConfigCacheKey{room.Name(), participant.Identity()}, iceConfig)
	})

	for _, addTrackRequest := range pi.AddTrackRequests {
		participant.AddTrack(addTrackRequest)
	}
	if pi.PublisherOffer != nil {
		participant.HandleOffer(pi.PublisherOffer)
	}

	go r.rtcSessionWorker(room, participant, requestSource)
	return nil
}

func (r *RoomManager) persistRoom(ctx context.Context, room *rtc.Room, info *livekit.Room) {
	room.PersistIfOpen(func() {
		if !r.isSuperseded(room) {
			if err := r.roomStore.StoreRoom(ctx, info, room.Internal()); err != nil {
				room.Logger().Errorw("could not store room", err)
			}
		}
	})
}

func (r *RoomManager) persistParticipant(ctx context.Context, room *rtc.Room, p types.Participant, joining bool) {
	room.PersistIfOpen(func() {
		if p.IsClosed() || p.IsDisconnected() || r.isSuperseded(room) {
			return
		}
		// Only Join can replace another SID. It holds the room lock through
		// publication, so neither path may look the participant up in the room.
		var err error
		if joining {
			err = r.roomStore.StoreParticipant(ctx, room.Name(), p.ToProto())
		} else {
			err = r.updateParticipant(ctx, room.Name(), p)
		}
		if err != nil {
			room.Logger().Errorw("could not store participant", err)
		}
		// Even a timed-out write can land after the leave callback's delete.
		// Reconcile before a replacement room can inherit the store. Join
		// can hold the room lock here, so check only the participant itself.
		if p.IsClosed() || p.IsDisconnected() {
			if err := r.deleteParticipantAfterWrite(ctx, room.Name(), p, 5*time.Second); err != nil {
				room.Logger().Errorw("could not delete participant", err)
			}
		}
	})
}

func (r *RoomManager) updateParticipant(ctx context.Context, name livekit.RoomName, p types.Participant) error {
	for range 10 {
		observed, err := r.roomStore.LoadParticipant(ctx, name, p.Identity())
		if err != nil && !errors.Is(err, ErrParticipantNotFound) {
			return err
		}
		if p.IsClosed() || p.IsDisconnected() || (observed != nil && observed.Sid != string(p.ID())) {
			return nil
		}
		// A join or another update can win after the read, even for a missing
		// entry. On conflict, check the SID again and take a fresh snapshot
		// so an older callback never retries with stale participant state.
		stored, err := r.roomStore.RepairParticipant(ctx, name, observed, p.ToProto())
		if err != nil || stored {
			return err
		}
	}
	return errors.New("could not update participant: its entry kept changing")
}

func (r *RoomManager) deleteParticipantAfterWrite(ctx context.Context, name livekit.RoomName, p types.Participant, timeout time.Duration) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return r.roomStore.DeleteParticipant(cleanup, name, p.Identity(), p.ID())
}

// how long a create waits for the teardown of a closed room of the same name
var closingRoomWait = 5 * time.Second

func (r *RoomManager) currentRoom(roomName livekit.RoomName) *rtc.Room {
	r.lock.RLock()
	defer r.lock.RUnlock()
	return r.rooms[roomName]
}

// create the actual room object, to be used on RTC node
func (r *RoomManager) getOrCreateRoom(ctx context.Context, createRoom *livekit.CreateRoomRequest) (*rtc.Room, error) {
	roomName := livekit.RoomName(createRoom.Name)

	deadline := time.Now().Add(closingRoomWait)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	// a closed room that is still being torn down must not be replaced yet: its teardown removes the
	// store entry by name, and would remove the entry of the room that replaces it. Wait for each such
	// room, for closingRoomWait in all, and fail with ErrRoomClosing after that rather than race it.
	var unlock func()
	for {
		if room := r.currentRoom(roomName); room != nil {
			if room.Hold() {
				return room, nil
			}
			select {
			case <-room.Cleaned():
			case <-waitCtx.Done():
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, ErrRoomClosing
			}
			continue
		}

		var err error
		unlock, err = r.nameLocks.lock(waitCtx, roomName, true)
		if ctxErr := ctx.Err(); ctxErr != nil {
			// the lock may have been granted to a request that is already canceled
			if unlock != nil {
				unlock()
			}
			return nil, ctxErr
		}
		if err != nil {
			if err == ErrTooManyRoomLocks {
				return nil, err
			}
			// a teardown of this room is still removing its state
			return nil, ErrRoomLockFailed
		}
		if r.currentRoom(roomName) != nil {
			// a room was registered while this create waited for the lock
			unlock()
			continue
		}
		break
	}
	defer unlock()

	lastSeenRoom := r.currentRoom(roomName)

	// A create that waited for a teardown was routed to this node before the teardown cleared the
	// node entry, so the entry is gone now. Without it, a later join of this room would pick a node
	// again, and could pick another one. This comes before the room is stored, so that a failure
	// leaves nothing behind that a retry would take for an existing room.
	if err := r.claimRoomNode(ctx, roomName, deadline); err != nil {
		return nil, err
	}

	// create new room, get details first
	// createRoom is reassigned to the request with the room preset applied, so that a room
	// composite egress from the preset, which RoomInternal has no field for, is started
	ri, internal, createRoom, created, err := r.roomAllocator.CreateRoom(ctx, createRoom, true)
	if err != nil {
		return nil, err
	}

	r.lock.Lock()

	currentRoom := r.rooms[roomName]
	for currentRoom != lastSeenRoom {
		r.lock.Unlock()
		if currentRoom != nil && currentRoom.Hold() {
			return currentRoom, nil
		}

		lastSeenRoom = currentRoom
		r.lock.Lock()
		currentRoom = r.rooms[roomName]
	}

	// construct ice servers
	newRoom := rtc.NewRoom(ri, internal, *r.rtcConfig, r.config.Room, r.config.Limit, &r.config.Audio, r.serverInfo, r.telemetry, r.agentClient, r.agentStore, r.egressLauncher)

	roomTopic := rpc.FormatRoomTopic(roomName)
	roomServer := must.Get(rpc.NewTypedRoomServer(r, r.bus))
	killRoomServer := r.roomServers.Replace(roomTopic, roomServer)
	if err := roomServer.RegisterAllRoomTopics(roomTopic); err != nil {
		killRoomServer()
		r.lock.Unlock()
		return nil, err
	}
	agentDispatchServer := must.Get(rpc.NewTypedAgentDispatchInternalServer(r, r.bus))
	killDispServer := r.agentDispatchServers.Replace(roomTopic, agentDispatchServer)
	if err := agentDispatchServer.RegisterAllRoomTopics(roomTopic); err != nil {
		killRoomServer()
		killDispServer()
		r.lock.Unlock()
		return nil, err
	}

	newRoom.OnClose(func(reason types.RoomCloseReason) {
		killRoomServer()
		killDispServer()

		roomInfo := newRoom.ToProto()
		r.telemetry.RoomEnded(ctx, roomInfo, reason.ToProto())
		prometheus.RoomEnded(time.Unix(roomInfo.CreationTime, 0))
		prometheus.RoomIncludedEnded(roomName)
		if reason == types.RoomCloseReasonIdleTimeout || reason == types.RoomCloseReasonServerShutdown {
			// Even after ordinary writes drain, a repair can still hold the
			// room's lock. Stop waits for both in finishIdleCleanups.
			r.idleCleanups.Add(1)
			go func() {
				defer r.idleCleanups.Add(-1)
				r.cleanUpClosedRoom(r.cleanupCtx, newRoom, reason)
			}()
			return
		}
		r.cleanUpClosedRoom(r.cleanupCtx, newRoom, reason)
	})

	newRoom.OnRoomUpdated(func() {
		r.persistRoom(ctx, newRoom, newRoom.ToProto())
	})

	newRoom.OnParticipantJoinAndChange(
		func(p types.Participant) { r.persistParticipant(ctx, newRoom, p, true) },
		func(p types.Participant) { r.persistParticipant(ctx, newRoom, p, false) },
	)

	r.rooms[roomName] = newRoom

	r.lock.Unlock()
	unlock()

	newRoom.Hold()

	r.telemetry.RoomStarted(ctx, newRoom.ToProto())
	prometheus.RoomStarted()
	prometheus.RoomIncludedStarted(roomName)

	if created {
		if req := egress.AutoRoomRequest(createRoom.GetEgress(), createRoom.Name); req != nil {
			if r.egressLauncher == nil {
				newRoom.Release()
				return nil, ErrEgressNotConnected
			}

			req.RoomId = ri.Sid
			if _, err = r.egressLauncher.StartEgress(ctx, req); err != nil {
				newRoom.Release()
				return nil, err
			}
		}
	}

	return newRoom, nil
}

// manages an RTC session for a participant, runs on the RTC node
func (r *RoomManager) rtcSessionWorker(room *rtc.Room, participant types.LocalParticipant, requestSource routing.MessageSource) {
	pLogger := participant.GetLogger()
	defer func() {
		pLogger.Debugw("RTC session finishing", "connID", requestSource.ConnectionID())
		requestSource.Close()
	}()

	defer func() {
		if r := rtc.Recover(pLogger); r != nil {
			os.Exit(1)
		}
	}()

	// send first refresh for cases when client token is close to expiring
	_ = r.refreshToken(participant)
	tokenTicker := time.NewTicker(tokenRefreshInterval)
	defer tokenTicker.Stop()
	for {
		select {
		case <-participant.Disconnected():
			return

		case <-tokenTicker.C:
			// refresh token with the first API Key/secret pair
			if err := r.refreshToken(participant); err != nil {
				pLogger.Errorw("could not refresh token", err, "connID", requestSource.ConnectionID())
			}

		case obj := <-requestSource.ReadChan():
			if obj == nil {
				if room.GetParticipantRequestSource(participant.Identity()) == requestSource {
					participant.HandleSignalSourceClose()
				}
				return
			}

			if err := participant.HandleSignalMessage(obj); err != nil {
				// more specific errors are already logged
				// treat errors returned as fatal
				return
			}
		}
	}
}

type participantReq interface {
	GetRoom() string
	GetIdentity() string
}

func (r *RoomManager) roomAndParticipantForReq(ctx context.Context, req participantReq) (*rtc.Room, types.LocalParticipant, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.GetRoom()))
	if room == nil {
		return nil, nil, ErrRoomNotFound
	}

	participant := room.GetParticipant(livekit.ParticipantIdentity(req.GetIdentity()))
	if participant == nil {
		return nil, nil, ErrParticipantNotFound
	}

	return room, participant, nil
}

func (r *RoomManager) ListParticipants(ctx context.Context, req *livekit.ListParticipantsRequest) (*livekit.ListParticipantsResponse, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	participants := room.GetParticipants()
	items := make([]*livekit.ParticipantInfo, 0, len(participants))
	for _, p := range participants {
		items = append(items, p.ToProto())
	}

	return &livekit.ListParticipantsResponse{
		Participants: items,
	}, nil
}

func (r *RoomManager) GetParticipant(ctx context.Context, req *livekit.RoomParticipantIdentity) (*livekit.ParticipantInfo, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	participant := room.GetParticipant(livekit.ParticipantIdentity(req.Identity))
	if participant == nil {
		return nil, ErrParticipantNotFound
	}

	return participant.ToProto(), nil
}

func (r *RoomManager) RemoveParticipant(ctx context.Context, req *livekit.RoomParticipantIdentity) (*livekit.RemoveParticipantResponse, error) {
	room, participant, err := r.roomAndParticipantForReq(ctx, req)
	if err != nil {
		return nil, err
	}

	participant.GetLogger().Infow("removing participant")
	room.RemoveParticipant(livekit.ParticipantIdentity(req.Identity), "", types.ParticipantCloseReasonServiceRequestRemoveParticipant)
	return &livekit.RemoveParticipantResponse{}, nil
}

func (r *RoomManager) MutePublishedTrack(ctx context.Context, req *livekit.MuteRoomTrackRequest) (*livekit.MuteRoomTrackResponse, error) {
	_, participant, err := r.roomAndParticipantForReq(ctx, req)
	if err != nil {
		return nil, err
	}

	participant.GetLogger().Debugw("setting track muted",
		"trackID", req.TrackSid, "muted", req.Muted)
	if !req.Muted && !r.config.Room.EnableRemoteUnmute {
		participant.GetLogger().Errorw("cannot unmute track, remote unmute is disabled", nil)
		return nil, ErrRemoteUnmuteNoteEnabled
	}
	track := participant.SetTrackMuted(&livekit.MuteTrackRequest{
		Sid:   req.TrackSid,
		Muted: req.Muted,
	}, true)
	return &livekit.MuteRoomTrackResponse{Track: track}, nil
}

func (r *RoomManager) UpdateParticipant(ctx context.Context, req *livekit.UpdateParticipantRequest) (*livekit.ParticipantInfo, error) {
	_, participant, err := r.roomAndParticipantForReq(ctx, req)
	if err != nil {
		return nil, err
	}

	if err = participant.UpdateMetadata(&livekit.UpdateParticipantMetadata{
		Name:       req.Name,
		Metadata:   req.Metadata,
		Attributes: req.Attributes,
	}, true); err != nil {
		if errors.Is(err, signalling.ErrAttributesExceedsLimits) {
			// the request passed the patch check, but the merged attributes exceed a limit
			return nil, psrpc.NewError(psrpc.InvalidArgument, err)
		}
		return nil, err
	}

	if req.Permission != nil {
		participant.GetLogger().Debugw(
			"updating participant permission",
			"permission", req.Permission,
		)

		participant.SetPermission(req.Permission)

		// the API revokes older tokens on every permission update, but the participant
		// only refreshes its token when the permission actually changed
		if r.config.TokenRevocation.Enabled {
			if err := r.refreshToken(participant); err != nil {
				participant.GetLogger().Errorw("could not refresh token", err)
			}
		}
	}

	return participant.ToProto(), nil
}

func (r *RoomManager) ForwardParticipant(ctx context.Context, req *livekit.ForwardParticipantRequest) (*livekit.ForwardParticipantResponse, error) {
	return nil, errors.New("not implemented")
}

func (r *RoomManager) MoveParticipant(ctx context.Context, req *livekit.MoveParticipantRequest) (*livekit.MoveParticipantResponse, error) {
	return nil, errors.New("not implemented")
}

func (r *RoomManager) PerformRpc(ctx context.Context, req *livekit.PerformRpcRequest) (*livekit.PerformRpcResponse, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.GetRoom()))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	participant := room.GetParticipant(livekit.ParticipantIdentity(req.GetDestinationIdentity()))
	if participant == nil {
		return nil, ErrParticipantNotFound
	}

	resultChan := make(chan string, 1)
	errorChan := make(chan error, 1)

	participant.PerformRpc(req, resultChan, errorChan)

	select {
	case result := <-resultChan:
		return &livekit.PerformRpcResponse{Payload: result}, nil
	case err := <-errorChan:
		return nil, err
	}
}

func (r *RoomManager) DeleteRoom(ctx context.Context, req *livekit.DeleteRoomRequest) (*livekit.DeleteRoomResponse, error) {
	name := livekit.RoomName(req.Room)
	if room := r.GetRoom(ctx, name); room != nil {
		room.Logger().Infow("deleting room")
		room.Close(types.RoomCloseReasonAPIDelete)
		// Close returns at once when another caller is already closing the room, so wait for the
		// teardown and report its result: the room is not deleted until its state is gone
		select {
		case <-room.Cleaned():
			if err := room.CleanupError(); err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		// Serialize deletion of a stored-only room with a racing create.
		unlock, err := r.nameLocks.lock(ctx, name, false)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if r.currentRoom(name) == nil {
			if err := r.deleteRoom(ctx, name); err != nil {
				return nil, err
			}
		}
	}
	return &livekit.DeleteRoomResponse{}, nil
}

func (r *RoomManager) UpdateSubscriptions(ctx context.Context, req *livekit.UpdateSubscriptionsRequest) (*livekit.UpdateSubscriptionsResponse, error) {
	room, participant, err := r.roomAndParticipantForReq(ctx, req)
	if err != nil {
		return nil, err
	}

	participant.GetLogger().Debugw("updating participant subscriptions")
	room.UpdateSubscriptions(
		participant,
		livekit.StringsAsIDs[livekit.TrackID](req.TrackSids),
		req.ParticipantTracks,
		req.Subscribe,
	)
	return &livekit.UpdateSubscriptionsResponse{}, nil
}

func (r *RoomManager) SendData(ctx context.Context, req *livekit.SendDataRequest) (*livekit.SendDataResponse, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	room.Logger().Debugw("api send data", "size", len(req.Data))
	room.SendDataPacket(&livekit.DataPacket{
		Kind:                  req.Kind,
		DestinationIdentities: req.DestinationIdentities,
		Value: &livekit.DataPacket_User{
			User: &livekit.UserPacket{
				Payload:               req.Data,
				DestinationSids:       req.DestinationSids,
				DestinationIdentities: req.DestinationIdentities,
				Topic:                 req.Topic,
				Nonce:                 req.Nonce,
			},
		},
	}, req.Kind)
	return &livekit.SendDataResponse{}, nil
}

func (r *RoomManager) UpdateRoomMetadata(ctx context.Context, req *livekit.UpdateRoomMetadataRequest) (*livekit.Room, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	room.Logger().Debugw("updating room")
	done := room.SetMetadata(req.Metadata)
	// wait till the update is applied
	<-done
	return room.ToProto(), nil
}

func (r *RoomManager) ListDispatch(ctx context.Context, req *livekit.ListAgentDispatchRequest) (*livekit.ListAgentDispatchResponse, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	disp, err := room.GetAgentDispatches(req.DispatchId)
	if err != nil {
		return nil, err
	}

	ret := &livekit.ListAgentDispatchResponse{
		AgentDispatches: disp,
	}

	return ret, nil
}

func (r *RoomManager) CreateDispatch(ctx context.Context, req *livekit.AgentDispatch) (*livekit.AgentDispatch, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	disp, err := room.AddAgentDispatch(req)
	if err != nil {
		return nil, err
	}

	return disp, nil
}

func (r *RoomManager) DeleteDispatch(ctx context.Context, req *livekit.DeleteAgentDispatchRequest) (*livekit.AgentDispatch, error) {
	room := r.GetRoom(ctx, livekit.RoomName(req.Room))
	if room == nil {
		return nil, ErrRoomNotFound
	}

	disp, err := room.DeleteAgentDispatch(req.DispatchId)
	if err != nil {
		return nil, err
	}

	return disp, nil
}

func (r *RoomManager) iceServersForParticipant(apiKey string, roomName livekit.RoomName, participant types.LocalParticipant, tlsOnly bool) []*livekit.ICEServer {
	var iceServers []*livekit.ICEServer
	rtcConf := r.config.RTC

	if tlsOnly && !r.config.IsTURNSEnabled() {
		logger.Warnw("tls only enabled but no turn tls config", nil)
		tlsOnly = false
	}

	hasSTUN := false
	if r.config.TURN.Enabled {
		var urls []string
		if r.config.TURN.UDPPort > 0 && !tlsOnly {
			// UDP TURN is used as STUN
			hasSTUN = true
			for _, ip := range r.config.RTC.NodeIP.ToStringSlice() {
				urls = append(urls, fmt.Sprintf("turn:%s?transport=udp", net.JoinHostPort(ip, strconv.Itoa(int(r.config.TURN.UDPPort)))))
			}
		}
		if r.config.TURN.TLSPort > 0 {
			urls = append(urls, fmt.Sprintf("turns:%s:443?transport=tcp", r.config.TURN.Domain))
		}
		if len(urls) > 0 {
			principal := turnQuotaPrincipal(apiKey, roomName, participant.Identity())
			username, expiry := r.turnAuthHandler.CreateUsername(apiKey, principal, r.config.TURN.TTLSeconds)
			password, err := r.turnAuthHandler.CreatePassword(apiKey, principal, expiry)
			if err != nil {
				participant.GetLogger().Warnw("could not create turn password", err)
				hasSTUN = false
			} else {
				iceServers = append(iceServers, &livekit.ICEServer{
					Urls:       urls,
					Username:   username,
					Credential: password,
				})
			}
		}
	}

	if len(rtcConf.TURNServers) > 0 {
		hasSTUN = true
		for _, s := range r.config.RTC.TURNServers {
			if tlsOnly && s.Protocol != "tls" {
				continue
			}
			scheme := "turn"
			transport := "tcp"
			switch s.Protocol {
			case "tls":
				scheme = "turns"
			case "udp":
				transport = "udp"
			}

			var username, credential string
			if s.Secret != "" {
				// Generate dynamic credentials using TURN static auth secrets.
				// 0 means use the default; clamp the rest so a negative or overflowing TTL
				// cannot produce a wrong-lifetime credential.
				ttl := s.TTL
				if ttl == 0 {
					ttl = config.DefaultExternalTURNTTLSeconds
				}
				ttl, _ = config.ClampTURNTTLSeconds(ttl)

				expiry := time.Now().Add(time.Duration(ttl) * time.Second).Unix()
				participantID := string(participant.ID())
				username = fmt.Sprintf("%d:%s", expiry, participantID)

				// HMAC-SHA1 signature
				h := hmac.New(sha1.New, []byte(s.Secret))
				h.Write([]byte(username))
				credential = base64.StdEncoding.EncodeToString(h.Sum(nil))
			} else {
				// Use static credentials
				username = s.Username
				credential = s.Credential
			}

			host := strings.Trim(s.Host, "[]")
			is := &livekit.ICEServer{
				Urls: []string{
					fmt.Sprintf("%s:%s?transport=%s", scheme, net.JoinHostPort(host, strconv.Itoa(s.Port)), transport),
				},
				Username:   username,
				Credential: credential,
			}
			iceServers = append(iceServers, is)
		}
	}

	if len(rtcConf.STUNServers) > 0 {
		hasSTUN = true
		iceServers = append(iceServers, iceServerForStunServers(r.config.RTC.STUNServers))
	}

	if !hasSTUN {
		iceServers = append(iceServers, iceServerForStunServers(rtcconfig.DefaultStunServers))
	}
	return iceServers
}

func (r *RoomManager) refreshToken(participant types.LocalParticipant) error {
	key, secret, err := r.getSigningKeyPair(participant.APIKey())
	if err != nil {
		return err
	}

	grants := participant.ClaimGrants()

	// Preserve the original token's expiry
	validFor := tokenDefaultTTL
	if expiresAt := participant.TokenExpiresAt(); !expiresAt.IsZero() {
		if remaining := time.Until(expiresAt); remaining > validFor {
			validFor = remaining
		}
	}

	token := auth.NewAccessToken(key, secret)
	token.SetName(grants.Name).
		SetIdentity(string(participant.Identity())).
		SetKind(grants.GetParticipantKind()).
		SetValidFor(validFor).
		SetMetadata(grants.Metadata).
		SetAttributes(grants.Attributes).
		SetVideoGrant(grants.Video).
		SetRoomConfig(grants.GetRoomConfiguration()).
		SetRoomPreset(grants.RoomPreset)
	jwt, err := token.ToJWT()
	if err == nil {
		err = participant.SendRefreshToken(jwt)
	}
	if err != nil {
		return err
	}

	return nil
}

func (r *RoomManager) setIceConfig(roomName livekit.RoomName, participant types.LocalParticipant, clientPreference livekit.CandidateProtocol) *livekit.ICEConfig {
	iceConfig := r.getIceConfig(roomName, participant, clientPreference)
	participant.SetICEConfig(iceConfig)
	return iceConfig
}

// resumeICE applies the ICE config for a resume and returns it with the ICE servers that match it.
func (r *RoomManager) resumeICE(roomName livekit.RoomName, participant types.LocalParticipant, apiKey string, requested livekit.CandidateProtocol) (*livekit.ICEConfig, []*livekit.ICEServer) {
	iceConfig := r.setIceConfig(roomName, participant, resumeCandidateProtocol(r.supportedCandidateProtocol(requested), participant.GetCandidateProtocol()))
	return iceConfig, r.iceServersForParticipant(apiKey, roomName, participant, iceConfig.PreferenceSubscriber == livekit.ICECandidateType_ICT_TLS)
}

// getIceConfig returns the stronger of the learned fallback and the client preference (NONE < TCP < TLS).
func (r *RoomManager) getIceConfig(roomName livekit.RoomName, participant types.LocalParticipant, clientPreference livekit.CandidateProtocol) *livekit.ICEConfig {
	iceConfig := r.iceConfigCache.Get(iceConfigCacheKey{roomName, participant.Identity()})

	// CandidateProtocol and ICECandidateType share values (UDP/NONE, TCP, TLS)
	preferred := livekit.ICECandidateType(r.supportedCandidateProtocol(clientPreference))
	if preferred <= iceConfig.PreferenceSubscriber {
		return iceConfig
	}
	return &livekit.ICEConfig{
		PreferenceSubscriber: preferred,
		PreferencePublisher:  preferred,
	}
}

// supportedCandidateProtocol lowers a preference to a transport the server offers, as TCP mode drops UDP candidates.
func (r *RoomManager) supportedCandidateProtocol(cp livekit.CandidateProtocol) livekit.CandidateProtocol {
	tcpEnabled := r.config.RTC.TCPPort != 0
	switch {
	case cp == livekit.CandidateProtocol_TLS && r.config.IsTURNSEnabled():
		return livekit.CandidateProtocol_TLS
	case (cp == livekit.CandidateProtocol_TCP || cp == livekit.CandidateProtocol_TLS) && tcpEnabled:
		return livekit.CandidateProtocol_TCP
	}
	return livekit.CandidateProtocol_UDP
}

// getSigningKeyPair prefers the key that signed the join token so refreshed tokens stay valid when other keys are rotated.
func (r *RoomManager) getSigningKeyPair(apiKey string) (string, string, error) {
	if secret := r.config.Keys[apiKey]; apiKey != "" && secret != "" {
		return apiKey, secret, nil
	}
	return r.getFirstKeyPair()
}

func (r *RoomManager) getFirstKeyPair() (string, string, error) {
	for key, secret := range r.config.Keys {
		return key, secret, nil
	}
	return "", "", errors.New("no API keys configured")
}

// ------------------------------------

func iceServerForStunServers(servers []string) *livekit.ICEServer {
	iceServer := &livekit.ICEServer{}
	for _, stunServer := range servers {
		iceServer.Urls = append(iceServer.Urls, fmt.Sprintf("stun:%s", stunServer))
	}
	return iceServer
}

// ------------------------------------

type roomManagerParticipantHelper struct {
	room                     *rtc.Room
	codecRegressionThreshold int
}

func (h *roomManagerParticipantHelper) GetParticipantInfo(pID livekit.ParticipantID) *livekit.ParticipantInfo {
	if p := h.room.GetParticipantByID(pID); p != nil {
		return p.ToProto()
	}
	return nil
}

func (h *roomManagerParticipantHelper) GetRegionSettings(ip string) *livekit.RegionSettings {
	return nil
}

func (h *roomManagerParticipantHelper) ResolveMediaTrack(lp types.LocalParticipant, trackID livekit.TrackID) types.MediaResolverResult {
	return h.room.ResolveMediaTrackForSubscriber(lp, trackID)
}

func (h *roomManagerParticipantHelper) ResolveDataTrack(lp types.LocalParticipant, trackID livekit.TrackID) types.DataResolverResult {
	return h.room.ResolveDataTrackForSubscriber(lp, trackID)
}

func (h *roomManagerParticipantHelper) ShouldRegressCodec() bool {
	return h.codecRegressionThreshold == 0 || h.room.GetParticipantCount() < h.codecRegressionThreshold
}

func (h *roomManagerParticipantHelper) GetCachedReliableDataMessage(seqs map[livekit.ParticipantID]uint32) []*types.DataMessageCache {
	return h.room.GetCachedReliableDataMessage(seqs)
}

func (h *roomManagerParticipantHelper) IsMigratingOut(lp types.LocalParticipant) bool {
	return false
}

// resumeCandidateProtocol uses the preference sent on resume, and the one from join when none was sent.
func resumeCandidateProtocol(requested, joined livekit.CandidateProtocol) livekit.CandidateProtocol {
	if requested != livekit.CandidateProtocol_UDP {
		return requested
	}
	return joined
}

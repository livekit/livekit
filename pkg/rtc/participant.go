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

package rtc

import (
	"fmt"
	"io"
	"maps"
	"math/rand"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/pion/rtcp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pkg/errors"
	"go.uber.org/atomic"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/mediatransportutil/pkg/twcc"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability"
	"github.com/livekit/protocol/observability/roomobs"
	protosdp "github.com/livekit/protocol/sdp"
	protosignalling "github.com/livekit/protocol/signalling"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/protocol/utils/pointer"
	"github.com/livekit/psrpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/metric"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc/signalling"
	"github.com/livekit/livekit-server/pkg/rtc/supervisor"
	"github.com/livekit/livekit-server/pkg/rtc/transport"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/sfu"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/connectionquality"
	"github.com/livekit/livekit-server/pkg/sfu/interceptor"
	"github.com/livekit/livekit-server/pkg/sfu/pacer"
	"github.com/livekit/livekit-server/pkg/sfu/streamallocator"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	sutils "github.com/livekit/livekit-server/pkg/utils"
)

var _ types.LocalParticipant = (*ParticipantImpl)(nil)

const (
	sdBatchSize       = 30
	rttUpdateInterval = 5 * time.Second

	publisherAnswerDynacastResendDelay    = 2 * time.Second
	publisherAnswerDynacastResendMaxDelay = 8 * time.Second

	disconnectCleanupDuration          = 5 * time.Second
	disconnectMigrationWaitMax         = 75 * time.Second
	migrationWaitDuration              = 3 * time.Second
	migrationWaitContinuousMsgDuration = 2 * time.Second

	// how long a migrated data track is kept on while the subscriber nodes report again,
	// as long as video waits for its first quality update
	dataTrackMigrationDemandWait = 10 * time.Second

	cMaxPendingTracks       = 20
	cMaxPendingQueuedTracks = 3
	cMaxReleasedTracks      = 32

	// reliable data forwarded to a participant is held here until its reliable data channel
	// is writable, the room's data message cache keeps a message only for dataMessageCacheTTL
	cMaxJoiningReliableBytes = 1_000_000
	// unsequenced reliable data (server API sends) cannot be recovered from the cache, so it has
	// an allowance of its own, apart from the sequenced data's bound and overflow
	cMaxJoiningUnsequencedReliableBytes = 100_000
	// sequence numbers kept per participant, across its senders, of the messages refused past
	// the bound, to count those the cache cannot fill in, past it the count is bounded by their span
	cMaxJoiningRefusedSeqs = 1024

	PingIntervalSeconds = 5
	PingTimeoutSeconds  = 15
)

var (
	ErrMoveOldClientVersion = psrpc.NewErrorf(psrpc.FailedPrecondition, "participant client version does not support moving")

	errLKAttributesExceedsLimits = fmt.Errorf("%w: lk. attributes", signalling.ErrAttributesExceedsLimits)
)

// -------------------------------------------------

type pendingTrackInfo struct {
	trackInfos []*livekit.TrackInfo
	sdpRids    buffer.VideoLayersRid
	migrated   bool
	createdAt  time.Time

	// indicates if this track is queued for publishing to avoid a track has been published
	// before the previous track is unpublished(closed) because client is allowed to negotiate
	// webrtc track before AddTrackRequest return to speed up the publishing process
	queued bool
}

func (p *pendingTrackInfo) MarshalLogObject(e zapcore.ObjectEncoder) error {
	if p == nil {
		return nil
	}

	e.AddArray("trackInfos", logger.ProtoSlice(p.trackInfos))
	e.AddArray("sdpRids", logger.StringSlice(p.sdpRids[:]))
	e.AddBool("migrated", p.migrated)
	e.AddTime("createdAt", p.createdAt)
	e.AddBool("queued", p.queued)
	return nil
}

// --------------------------------------------------

type pendingRemoteTrack struct {
	track    *webrtc.TrackRemote
	receiver *webrtc.RTPReceiver
}

type downTrackState struct {
	transceiver *webrtc.RTPTransceiver
	downTrack   sfu.DownTrackState
}

type postRtcpOp struct {
	*ParticipantImpl
	pkts []rtcp.Packet
}

// ---------------------------------------------------------------

type participantUpdateInfo struct {
	identity  livekit.ParticipantIdentity
	version   uint32
	state     livekit.ParticipantInfo_State
	updatedAt time.Time
}

func (p participantUpdateInfo) String() string {
	return fmt.Sprintf("identity: %s, version: %d, state: %s, updatedAt: %s", p.identity, p.version, p.state.String(), p.updatedAt.String())
}

type joiningReliableMessage struct {
	data   []byte
	sender livekit.ParticipantID // empty for unsequenced data
	seq    uint32
}

// sequence numbers of a sender's messages, first and last inclusive
type joiningSeqRange struct {
	first, last uint32
	count       int
}

func (r *joiningSeqRange) add(seq uint32) {
	if r.count == 0 {
		r.first = seq
	}
	r.last = seq
	r.count++
}

func (r joiningSeqRange) contains(seq uint32) bool {
	return r.count != 0 && seq >= r.first && seq <= r.last
}

// a sender's refused messages: their span and count, and the sequence numbers of the first of
// them, which can be sparse as the sender's messages to others take sequence numbers in between
type joiningRefusedSeqs struct {
	joiningSeqRange
	seqs []uint32
}

// add counts seq and keeps it, up to cMaxJoiningRefusedSeqs
func (r *joiningRefusedSeqs) add(seq uint32) {
	r.joiningSeqRange.add(seq)
	if len(r.seqs) < cMaxJoiningRefusedSeqs {
		r.seqs = append(r.seqs, seq)
	}
}

// addUnkept counts seq without keeping it, once the participant keeps no more, every later one
// of the sender is past the kept ones
func (r *joiningRefusedSeqs) addUnkept(seq uint32) {
	r.joiningSeqRange.add(seq)
}

// lost returns how many of the refused messages from firstSeq on the cache did not recover
func (r *joiningRefusedSeqs) lost(firstSeq uint32, recovered map[uint32]struct{}) int {
	lost := 0
	var lastKept uint32
	for _, seq := range r.seqs {
		lastKept = max(lastKept, seq)
		if _, ok := recovered[seq]; seq >= firstSeq && !ok {
			lost++
		}
	}
	if untracked := r.count - len(r.seqs); untracked > 0 {
		// the ones not kept are past the kept ones, at most this many of them are from firstSeq on
		from := max(lastKept+1, firstSeq)
		n := min(untracked, max(int(r.last)-int(from)+1, 0))
		for seq := range recovered {
			if seq >= from && seq <= r.last {
				n--
			}
		}
		lost += max(n, 0)
	}
	return lost
}

type reliableDataInfo struct {
	joiningMessageLock            sync.Mutex
	joiningMessageFirstSeqs       map[livekit.ParticipantID]uint32
	joiningMessageLastWrittenSeqs map[livekit.ParticipantID]uint32
	joiningMessages               []joiningReliableMessage
	joiningBytes                  int
	lastPubReliableSeq            atomic.Uint32
	stopReliableByMigrateOut      atomic.Bool
	canWriteReliable              bool
	migrateInPubDataCache         atomic.Pointer[MigrationDataCache]

	// once a message is refused, every later one is too until the replay, so that what is held
	// is a prefix of each sender's stream and the cache can only fill in after it
	joiningOverflowed     bool
	joiningOverflowReason string
	joiningRefusedSeqs    map[livekit.ParticipantID]*joiningRefusedSeqs
	// refused sequence numbers kept across the senders, at most cMaxJoiningRefusedSeqs
	joiningRefusedKept int
	// shared by the node's participants, held messages are counted against it as well
	joiningBudget *joiningDataBudget
	// unsequenced data's own allowance, per participant and across the node
	joiningUnsequencedBytes  int
	joiningUnsequencedBudget *joiningDataBudget
	joiningClosed            bool
}

// ---------------------------------------------------------------

var _ types.LocalParticipant = (*ParticipantImpl)(nil)

type ParticipantParams struct {
	Identity                livekit.ParticipantIdentity
	Name                    livekit.ParticipantName
	SID                     livekit.ParticipantID
	Config                  *WebRTCConfig
	Sink                    routing.MessageSink
	AudioConfig             sfu.AudioConfig
	VideoConfig             config.VideoConfig
	LimitConfig             config.LimitConfig
	ProtocolVersion         types.ProtocolVersion
	SessionStartTime        time.Time
	SessionTimer            *observability.SessionTimer
	TelemetryListener       types.ParticipantTelemetryListener
	Trailer                 []byte
	PLIThrottleConfig       sfu.PLIThrottleConfig
	CongestionControlConfig config.CongestionControlConfig
	// codecs that are enabled for this room
	PublishEnabledCodecs              []*livekit.Codec
	SubscribeEnabledCodecs            []*livekit.Codec
	Logger                            logger.Logger
	LoggerResolver                    logger.DeferredFieldResolver
	Reporter                          roomobs.ParticipantSessionReporter
	ReporterResolver                  roomobs.ParticipantReporterResolver
	SimTracks                         map[uint32]interceptor.SimulcastTrackInfo
	Grants                            *auth.ClaimGrants
	TokenExpiresAt                    time.Time
	APIKey                            string
	InitialVersion                    uint32
	ClientConf                        *livekit.ClientConfiguration
	ClientInfo                        ClientInfo
	Region                            string
	Migration                         bool
	Reconnect                         bool
	AdaptiveStream                    bool
	AllowTCPFallback                  bool
	TCPFallbackRTTThreshold           int
	AllowUDPUnstableFallback          bool
	TURNSEnabled                      bool
	ParticipantListener               types.LocalParticipantListener
	ParticipantHelper                 types.LocalParticipantHelper
	DisableSupervisor                 bool
	ReconnectOnPublicationError       bool
	ReconnectOnSubscriptionError      bool
	ReconnectOnDataChannelError       bool
	VersionGenerator                  utils.TimedVersionGenerator
	DisableDynacast                   bool
	DisableDataTrackDynacast          bool
	SubscriberAllowPause              bool
	SubscriptionLimitAudio            int32
	SubscriptionLimitVideo            int32
	SubscribePacer                    *SubscribePacer
	PlayoutDelay                      *livekit.PlayoutDelay
	SyncStreams                       bool
	ForwardStats                      *sfu.ForwardStats
	DisableSenderReportPassThrough    bool
	MetricConfig                      metric.MetricConfig
	UseOneShotSignallingMode          bool
	EnableMetrics                     bool
	DataChannelMaxBufferedAmount      uint64
	DatachannelSlowThreshold          int
	DatachannelLossyTargetLatency     time.Duration
	DatachannelDataTrackTargetLatency time.Duration
	FireOnTrackBySdp                  bool
	DisableCodecRegression            bool
	LastPubReliableSeq                uint32
	Country                           string
	PreferVideoSizeFromMedia          bool
	UseSinglePeerConnection           bool
	CandidateProtocol                 livekit.CandidateProtocol
	EnableDataTracks                  bool
	EnableRTPStreamRestartDetection   bool
	ForceBackupCodecPolicySimulcast   bool
	DisableTransceiverReuseForE2EE    bool
	EnableParticipantDataBlob         bool
	EnableStartAtDesiredQuality       bool
	MigrationWaitDuration             time.Duration
	ExcludeIPv6LocalCandidates        bool
	EnableWarp                        bool
	EnableDTLSPQC                     bool
	DisableNominationFollower         bool
	MediaBatchIOEnabled               bool
	ReceiveFilter                     types.ReceiveFilter
}

type ParticipantImpl struct {
	// utils.TimedVersion is a atomic. To be correctly aligned also on 32bit archs
	// 64it atomics need to be at the front of a struct
	timedVersion utils.TimedVersion

	params ParticipantParams

	participantListener atomic.Pointer[types.LocalParticipantListener]
	telemetryListener   atomic.Pointer[types.ParticipantTelemetryListener]
	participantHelper   atomic.Value // types.LocalParticipantHelper
	id                  atomic.Value // types.ParticipantID

	isClosed    atomic.Bool
	closeReason atomic.Value // types.ParticipantCloseReason

	state        atomic.Value // livekit.ParticipantInfo_State
	disconnected chan struct{}
	closeDone    chan struct{}

	// a migrating in participant resumes on a reconnect response, the client takes it
	// only as the first message on the resumed signal connection
	reconnectResponseSent atomic.Bool

	grants      atomic.Pointer[auth.ClaimGrants]
	isPublisher atomic.Bool

	sessionStartRecorded atomic.Bool
	lastActiveAt         atomic.Pointer[time.Time]
	// when first connected
	connectedAt    time.Time
	disconnectedAt atomic.Pointer[time.Time]
	// timer that's set when disconnect is detected on primary PC
	disconnectTimer *time.Timer
	migrationTimer  *time.Timer
	// re-send of the subscribed qualities pending after publisher answers
	dynacastResendTimer    *time.Timer
	dynacastResendDeadline time.Time

	migratedInAt atomic.Pointer[time.Time]

	pubRTCPQueue *sutils.TypedOpsQueue[postRtcpOp]

	// hold reference for MediaTrack
	twcc *twcc.Responder

	// client intended to publish, yet to be reconciled
	pendingTracksLock       utils.RWMutex
	pendingTracks           map[string]*pendingTrackInfo
	pendingPublishingTracks map[livekit.TrackID]*pendingTrackInfo
	pendingRemoteTracks     []*pendingRemoteTrack
	// client ids (signal, codec and SDP) of each pending track released without media, so that
	// media or an offer for them is dropped instead of being matched by type to another pending
	// track, bounded to cMaxReleasedTracks, oldest out first
	releasedTrackCids [][]string

	// supported codecs
	enabledPublishCodecs   []*livekit.Codec
	enabledSubscribeCodecs []*livekit.Codec

	*TransportManager
	*UpTrackManager
	*UpDataTrackManager
	*SubscriptionManager

	nextSubscribedDataTrackHandle uint16

	icQueue [2]atomic.Pointer[webrtc.ICECandidate]

	requireBroadcast bool
	// queued participant updates before join response is sent
	// guarded by updateLock
	queuedUpdates []*livekit.ParticipantInfo
	// cache of recently sent updates, to ensure ordering by version
	// guarded by updateLock
	updateCache *lru.Cache[livekit.ParticipantID, participantUpdateInfo]
	updateLock  utils.Mutex

	dataChannelStats *BytesTrackStats
	bytesStatsGroup  *types.StatsReporterGroup

	reliableDataInfo reliableDataInfo

	rttUpdatedAt time.Time
	lastRTT      uint32

	// idempotent reference guard for telemetry stats worker
	telemetryGuard *telemetry.ReferenceGuard

	lock utils.RWMutex

	dirty   atomic.Bool
	version atomic.Uint32

	migrateState                atomic.Value // types.MigrateState
	migratedTracksPublishedFuse core.Fuse

	onClose            map[string]func(types.LocalParticipant)
	onClaimsChanged    func(participant types.LocalParticipant)
	onICEConfigChanged func(participant types.LocalParticipant, iceConfig *livekit.ICEConfig)

	cachedDownTracks map[livekit.TrackID]*downTrackState
	forwarderState   map[livekit.TrackID]*livekit.RTPForwarderState

	supervisor *supervisor.ParticipantSupervisor

	connectionQuality livekit.ConnectionQuality

	metricTimestamper *metric.MetricTimestamper
	metricsCollector  *metric.MetricsCollector
	metricsReporter   *metric.MetricsReporter

	signalling    signalling.ParticipantSignalling
	signalHandler signalling.ParticipantSignalHandler
	signaller     signalling.ParticipantSignaller

	// loggers for publisher and subscriber
	pubLogger logger.Logger
	subLogger logger.Logger

	rpcLock             sync.Mutex
	rpcPendingAcks      map[string]*utils.DataChannelRpcPendingAckHandler
	rpcPendingResponses map[string]*utils.DataChannelRpcPendingResponseHandler

	dataBlob *ParticipantDataBlob
}

func NewParticipant(params ParticipantParams) (*ParticipantImpl, error) {
	if params.Identity == "" {
		return nil, ErrEmptyIdentity
	}
	if params.SID == "" {
		return nil, ErrEmptyParticipantID
	}
	if params.Grants == nil || params.Grants.Video == nil {
		return nil, ErrMissingGrants
	}
	p := &ParticipantImpl{
		params:       params,
		disconnected: make(chan struct{}),
		closeDone:    make(chan struct{}),
		pubRTCPQueue: sutils.NewTypedOpsQueue[postRtcpOp](sutils.OpsQueueParams{
			Name:    "pub-rtcp",
			MinSize: 64,
			Logger:  params.Logger,
		}),
		pendingTracks:           make(map[string]*pendingTrackInfo),
		pendingPublishingTracks: make(map[livekit.TrackID]*pendingTrackInfo),
		connectedAt:             time.Now().Truncate(time.Millisecond),
		rttUpdatedAt:            time.Now(),
		cachedDownTracks:        make(map[livekit.TrackID]*downTrackState),
		connectionQuality:       livekit.ConnectionQuality_EXCELLENT,
		pubLogger:               params.Logger.WithComponent(sutils.ComponentPub),
		subLogger:               params.Logger.WithComponent(sutils.ComponentSub),
		reliableDataInfo: reliableDataInfo{
			joiningMessageFirstSeqs:       make(map[livekit.ParticipantID]uint32),
			joiningMessageLastWrittenSeqs: make(map[livekit.ParticipantID]uint32),
			joiningRefusedSeqs:            make(map[livekit.ParticipantID]*joiningRefusedSeqs),
			joiningBudget:                 nodeJoiningDataBudget,
			joiningUnsequencedBudget:      nodeJoiningUnsequencedDataBudget,
		},
		rpcPendingAcks:                make(map[string]*utils.DataChannelRpcPendingAckHandler),
		rpcPendingResponses:           make(map[string]*utils.DataChannelRpcPendingResponseHandler),
		onClose:                       make(map[string]func(types.LocalParticipant)),
		telemetryGuard:                &telemetry.ReferenceGuard{},
		nextSubscribedDataTrackHandle: uint16(rand.Intn(256)),
		requireBroadcast:              params.Grants.Metadata != "" || len(params.Grants.Attributes) != 0,
		dataBlob: NewParticipantDataBlob(ParticipantDataBlobParams{
			Logger: params.Logger,
		}),
	}
	p.setupSignalling()

	p.id.Store(params.SID)
	p.setListener(params.ParticipantListener)
	p.setTelemetryListener(params.TelemetryListener)
	p.participantHelper.Store(params.ParticipantHelper)
	if !params.DisableSupervisor {
		p.supervisor = supervisor.NewParticipantSupervisor(supervisor.ParticipantSupervisorParams{Logger: params.Logger})
	}
	p.closeReason.Store(types.ParticipantCloseReasonNone)
	p.version.Store(params.InitialVersion)
	p.timedVersion.Update(params.VersionGenerator.Next())

	p.bytesStatsGroup = types.NewStatsReporterGroup(BytesTrackStatsReportInterval)
	p.dataChannelStats = NewBytesTrackStats(
		p.params.Country,
		BytesTrackIDForParticipantID(BytesTrackTypeData, p.ID()),
		"",
		p.ID(),
		params.Grants.GetParticipantKind(),
		params.Grants.GetKindDetails(),
		p.GetTelemetryListener,
		params.Reporter,
		p.bytesStatsGroup,
	)
	p.reliableDataInfo.lastPubReliableSeq.Store(params.LastPubReliableSeq)

	p.migrateState.Store(types.MigrateStateInit)

	p.state.Store(livekit.ParticipantInfo_JOINING)
	p.grants.Store(params.Grants.Clone())
	p.SwapResponseSink(params.Sink, types.SignallingCloseReasonUnknown)
	p.setupEnabledCodecs(params.PublishEnabledCodecs, params.SubscribeEnabledCodecs, params.ClientConf.GetDisabledCodecs())

	if p.supervisor != nil {
		p.supervisor.OnPublicationError(p.onPublicationError)
	}

	var timerStarted bool
	params.Reporter.RegisterFunc(func(ts time.Time, tx roomobs.ParticipantSessionTx) bool {
		if dts := p.disconnectedAt.Load(); dts != nil {
			if p.CloseReason() != types.ParticipantCloseReasonMigrationComplete { // participant has migrated to another node
				ts = *dts
				tx.ReportEndTime(ts)
			}
		}

		// Don't publish duration if participant never became active. Otherwise short-lived
		// JOINING/JOINED -> DISCONNECTED transitions would still get rounded up to a
		// minute by the session timer and inflate billed/reported duration.
		if lastActive := p.lastActiveAt.Load(); lastActive == nil {
			return !p.IsClosed()
		} else if !timerStarted {
			timerStarted = true
			p.params.SessionTimer.Reset(*lastActive)
		}

		tx.ReportKindCode(roomobs.ParticipantKindCode(p.Kind()))
		tx.ReportKindDetailsCodes(roomobs.ParticipantKindDetailsCodes(p.KindDetails()))

		millis, secs, mins := p.params.SessionTimer.Advance(ts)
		tx.ReportDuration(uint16(millis))
		tx.ReportDurationSeconds(uint16(secs))
		tx.ReportDurationMinutes(uint8(mins))

		return !p.IsClosed()
	})

	var err error
	// keep last participants and when updates were sent
	if p.updateCache, err = lru.New[livekit.ParticipantID, participantUpdateInfo](128); err != nil {
		return nil, err
	}

	err = p.setupTransportManager()
	if err != nil {
		return nil, err
	}

	p.setupUpTrackManager()
	p.setupUpDataTrackManager()
	p.setupSubscriptionManager()
	p.setupMetrics()

	return p, nil
}

func (p *ParticipantImpl) setListener(listener types.LocalParticipantListener) {
	if listener == nil {
		p.participantListener.Store(nil)
		return
	}
	p.participantListener.Store(&listener)
}

func (p *ParticipantImpl) listener() types.LocalParticipantListener {
	if l := p.participantListener.Load(); l != nil {
		return *l
	}
	return &types.NullLocalParticipantListener{}
}

func (p *ParticipantImpl) GetParticipantListener() types.ParticipantListener {
	return p.listener()
}

func (p *ParticipantImpl) ClearParticipantListener() {
	p.setListener(nil)
}

func (p *ParticipantImpl) setTelemetryListener(listener types.ParticipantTelemetryListener) {
	if listener == nil {
		p.telemetryListener.Store(nil)
		return
	}
	p.telemetryListener.Store(&listener)
}

func (p *ParticipantImpl) GetTelemetryListener() types.ParticipantTelemetryListener {
	if l := p.telemetryListener.Load(); l != nil {
		return *l
	}
	return &types.NullParticipantTelemetryListener{}
}

func (p *ParticipantImpl) ClearTelemetryListener() {
	p.setTelemetryListener(nil)
}

func (p *ParticipantImpl) GetCountry() string {
	return p.params.Country
}

func (p *ParticipantImpl) GetTrailer() []byte {
	trailer := make([]byte, len(p.params.Trailer))
	copy(trailer, p.params.Trailer)
	return trailer
}

func (p *ParticipantImpl) GetLogger() logger.Logger {
	return p.params.Logger
}

func (p *ParticipantImpl) GetLoggerResolver() logger.DeferredFieldResolver {
	return p.params.LoggerResolver
}

func (p *ParticipantImpl) GetReporter() roomobs.ParticipantSessionReporter {
	return p.params.Reporter
}

func (p *ParticipantImpl) GetStatsReporterGroup() *types.StatsReporterGroup {
	return p.bytesStatsGroup
}

func (p *ParticipantImpl) GetReporterResolver() roomobs.ParticipantReporterResolver {
	return p.params.ReporterResolver
}

func (p *ParticipantImpl) GetAdaptiveStream() bool {
	return p.params.AdaptiveStream
}

func (p *ParticipantImpl) GetEnableStartAtDesiredQuality() bool {
	return p.params.EnableStartAtDesiredQuality
}

func (p *ParticipantImpl) GetPacer() pacer.Pacer {
	return p.TransportManager.GetSubscriberPacer()
}

func (p *ParticipantImpl) GetDisableSenderReportPassThrough() bool {
	return p.params.DisableSenderReportPassThrough
}

func (p *ParticipantImpl) ID() livekit.ParticipantID {
	return p.id.Load().(livekit.ParticipantID)
}

func (p *ParticipantImpl) Identity() livekit.ParticipantIdentity {
	return p.params.Identity
}

func (p *ParticipantImpl) State() livekit.ParticipantInfo_State {
	return p.state.Load().(livekit.ParticipantInfo_State)
}

func (p *ParticipantImpl) Kind() livekit.ParticipantInfo_Kind {
	return p.grants.Load().GetParticipantKind()
}

func (p *ParticipantImpl) KindDetails() []livekit.ParticipantInfo_KindDetail {
	return p.grants.Load().GetKindDetails()
}

func (p *ParticipantImpl) IsRecorder() bool {
	grants := p.grants.Load()
	return grants.GetParticipantKind() == livekit.ParticipantInfo_EGRESS || grants.Video.Recorder
}

func (p *ParticipantImpl) IsAgent() bool {
	grants := p.grants.Load()
	return grants.GetParticipantKind() == livekit.ParticipantInfo_AGENT || grants.Video.Agent
}

func (p *ParticipantImpl) IsDependent() bool {
	grants := p.grants.Load()
	switch grants.GetParticipantKind() {
	case livekit.ParticipantInfo_AGENT, livekit.ParticipantInfo_EGRESS:
		return true
	default:
		return grants.Video.Agent || grants.Video.Recorder
	}
}

func (p *ParticipantImpl) ProtocolVersion() types.ProtocolVersion {
	return p.params.ProtocolVersion
}

func (p *ParticipantImpl) IsReady() bool {
	state := p.State()

	// when migrating, there is no JoinResponse, state transitions from JOINING -> ACTIVE -> DISCONNECTED
	// so JOINING is considered ready. The ReconnectResponse takes the place of the JoinResponse
	// as the message the resumed signal connection opens with, so readiness waits for it.
	if p.params.Migration {
		return state != livekit.ParticipantInfo_DISCONNECTED && p.reconnectResponseSent.Load()
	}

	// when not migrating, there is a JoinResponse, state transitions from JOINING -> JOINED -> ACTIVE -> DISCONNECTED
	return state == livekit.ParticipantInfo_JOINED || state == livekit.ParticipantInfo_ACTIVE
}

func (p *ParticipantImpl) IsDisconnected() bool {
	return p.State() == livekit.ParticipantInfo_DISCONNECTED
}

func (p *ParticipantImpl) Disconnected() <-chan struct{} {
	return p.disconnected
}

// CloseDone is closed after Close runs its close callbacks, which a second Close does not wait for
func (p *ParticipantImpl) CloseDone() <-chan struct{} {
	return p.closeDone
}

func (p *ParticipantImpl) IsIdle() bool {
	// check if there are any published tracks that are subscribed
	for _, t := range p.GetPublishedTracks() {
		if t.GetNumSubscribers() > 0 {
			return false
		}
	}

	return !p.SubscriptionManager.HasSubscriptions()
}

func (p *ParticipantImpl) ConnectedAt() time.Time {
	return p.connectedAt
}

func (p *ParticipantImpl) ActiveAt() time.Time {
	if activeAt := p.lastActiveAt.Load(); activeAt != nil {
		return *activeAt
	}

	return time.Time{}
}

func (p *ParticipantImpl) GetClientInfo() *livekit.ClientInfo {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.params.ClientInfo.ClientInfo
}

func (p *ParticipantImpl) GetClientConfiguration() *livekit.ClientConfiguration {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return proto.CloneOf(p.params.ClientConf)
}

func (p *ParticipantImpl) GetBufferFactory() *buffer.Factory {
	return p.params.Config.BufferFactory
}

// checkMetadataLimits check if name/metadata/attributes of a participant is within configured limits
func (p *ParticipantImpl) checkMetadataLimits(
	name string,
	metadata string,
	attributes map[string]string,
) error {
	if !p.params.LimitConfig.CheckParticipantNameLength(name) {
		return signalling.ErrNameExceedsLimits
	}

	if !p.params.LimitConfig.CheckMetadataSize(metadata) {
		return signalling.ErrMetadataExceedsLimits
	}

	if !p.params.LimitConfig.CheckAttributesSize(attributes) {
		return signalling.ErrAttributesExceedsLimits
	}

	if !p.params.LimitConfig.CheckLKAttributesSize(attributes) {
		return errLKAttributesExceedsLimits
	}

	return nil
}

func (p *ParticipantImpl) UpdateMetadata(update *livekit.UpdateParticipantMetadata, fromAdmin bool) error {
	lgr := p.params.Logger.WithUnlikelyValues(
		"update", logger.ProtoWithLimit(update, limits.MaxLoggedProtoBytes),
		"fromAdmin", fromAdmin,
	)
	lgr.Debugw("updating participant metadata")

	var err error
	requestResponse := &livekit.RequestResponse{
		RequestId: update.RequestId,
	}
	sendRequestResponse := func() error {
		if !fromAdmin || (update.RequestId != 0 || err != nil) {
			requestResponse.Request = &livekit.RequestResponse_UpdateMetadata{
				UpdateMetadata: proto.CloneOf(update),
			}
			p.sendRequestResponse(requestResponse)
		}
		if err != nil {
			lgr.Warnw("could not update metadata", err)
		}
		return err
	}

	if !fromAdmin && !p.ClaimGrants().Video.GetCanUpdateOwnMetadata() {
		requestResponse.Reason = livekit.RequestResponse_NOT_ALLOWED
		requestResponse.Message = "does not have permission to update own metadata"
		err = signalling.ErrUpdateOwnMetadataNotAllowed
		return sendRequestResponse()
	}

	// shortcut: two concurrent updates can each pass before either is stored, serialize check and store if that matters
	if err = p.checkMetadataLimits(update.Name, update.Metadata, p.mergedAttributes(update.Attributes)); err != nil {
		switch err {
		case signalling.ErrNameExceedsLimits:
			requestResponse.Reason = livekit.RequestResponse_LIMIT_EXCEEDED
			requestResponse.Message = "exceeds name length limit"

		case signalling.ErrMetadataExceedsLimits:
			requestResponse.Reason = livekit.RequestResponse_LIMIT_EXCEEDED
			requestResponse.Message = "exceeds metadata size limit"

		case signalling.ErrAttributesExceedsLimits:
			requestResponse.Reason = livekit.RequestResponse_LIMIT_EXCEEDED
			requestResponse.Message = "exceeds attributes size limit"

		case errLKAttributesExceedsLimits:
			requestResponse.Reason = livekit.RequestResponse_LIMIT_EXCEEDED
			requestResponse.Message = "exceeds lk. attributes size limit"
		}
		return sendRequestResponse()
	}

	if update.Attributes != nil {
		if err = p.setAttributes(update.Attributes); err != nil {
			requestResponse.Reason = livekit.RequestResponse_LIMIT_EXCEEDED
			requestResponse.Message = "exceeds attributes size limit"
			return sendRequestResponse()
		}
	}
	if update.Name != "" {
		p.SetName(update.Name)
	}
	if update.Metadata != "" {
		p.SetMetadata(update.Metadata)
	}
	return sendRequestResponse()
}

// SetName attaches name to the participant
func (p *ParticipantImpl) SetName(name string) {
	p.lock.Lock()
	grants := p.grants.Load()
	if grants.Name == name {
		p.lock.Unlock()
		return
	}

	grants = grants.Clone()
	grants.Name = name
	p.grants.Store(grants)
	p.dirty.Store(true)

	onClaimsChanged := p.onClaimsChanged
	p.lock.Unlock()

	p.listener().OnParticipantUpdate(p)

	if onClaimsChanged != nil {
		onClaimsChanged(p)
	}
}

// SetMetadata attaches metadata to the participant
func (p *ParticipantImpl) SetMetadata(metadata string) {
	p.lock.Lock()
	grants := p.grants.Load()
	if grants.Metadata == metadata {
		p.lock.Unlock()
		return
	}

	grants = grants.Clone()
	grants.Metadata = metadata
	p.grants.Store(grants)
	p.requireBroadcast = p.requireBroadcast || metadata != ""
	p.dirty.Store(true)

	onClaimsChanged := p.onClaimsChanged
	p.lock.Unlock()

	p.listener().OnParticipantUpdate(p)

	if onClaimsChanged != nil {
		onClaimsChanged(p)
	}
}

// mergedAttributes returns the attributes that SetAttributes(update) would store, so limits check the result
func (p *ParticipantImpl) mergedAttributes(update map[string]string) map[string]string {
	if len(update) == 0 {
		return nil
	}

	merged := maps.Clone(p.grants.Load().Attributes)
	if merged == nil {
		merged = make(map[string]string, len(update))
	}
	for k, v := range update {
		if v == "" {
			delete(merged, k)
		} else {
			merged[k] = v
		}
	}
	return merged
}

func (p *ParticipantImpl) SetAttributes(attrs map[string]string) {
	_ = p.setAttributes(attrs)
}

func (p *ParticipantImpl) setAttributes(attrs map[string]string) error {
	if len(attrs) == 0 {
		return nil
	}
	p.lock.Lock()
	grants := p.grants.Load().Clone()
	if grants.Attributes == nil {
		grants.Attributes = make(map[string]string)
	}
	var keysToDelete []string
	for k, v := range attrs {
		if v == "" {
			keysToDelete = append(keysToDelete, k)
		} else {
			grants.Attributes[k] = v
		}
	}
	for _, k := range keysToDelete {
		delete(grants.Attributes, k)
	}
	if !p.params.LimitConfig.CheckAttributesSize(grants.Attributes) {
		p.lock.Unlock()
		return signalling.ErrAttributesExceedsLimits
	}

	p.grants.Store(grants)
	p.requireBroadcast = true // already checked above
	p.dirty.Store(true)

	onClaimsChanged := p.onClaimsChanged
	p.lock.Unlock()

	p.listener().OnParticipantUpdate(p)

	if onClaimsChanged != nil {
		onClaimsChanged(p)
	}
	return nil
}

func (p *ParticipantImpl) ClaimGrants() *auth.ClaimGrants {
	return p.grants.Load()
}

func (p *ParticipantImpl) TokenExpiresAt() time.Time {
	return p.params.TokenExpiresAt
}

func (p *ParticipantImpl) APIKey() string {
	return p.params.APIKey
}

func (p *ParticipantImpl) SetPermission(permission *livekit.ParticipantPermission) bool {
	if permission == nil {
		return false
	}
	p.lock.Lock()
	grants := p.grants.Load()

	if grants.Video.MatchesPermission(permission) {
		p.lock.Unlock()
		return false
	}

	p.params.Logger.Infow("updating participant permission", "permission", permission)

	grants = grants.Clone()
	grants.Video.UpdateFromPermission(permission)
	p.grants.Store(grants)
	p.dirty.Store(true)

	canPublish := grants.Video.GetCanPublish()
	canSubscribe := grants.Video.GetCanSubscribe()

	onClaimsChanged := p.onClaimsChanged

	isPublisher := canPublish && p.TransportManager.IsPublisherEstablished()
	p.requireBroadcast = p.requireBroadcast || isPublisher
	p.lock.Unlock()

	// publish permission has been revoked then remove offending tracks
	for _, track := range p.GetPublishedTracks() {
		if !grants.Video.GetCanPublishSource(track.Source()) {
			p.removePublishedTrack(track)
		}
	}

	if canSubscribe {
		// reconcile everything
		p.SubscriptionManager.ReconcileAll()
	} else {
		// revoke all subscriptions
		for _, st := range p.SubscriptionManager.GetSubscribedTracks() {
			st.MediaTrack().RemoveSubscriber(p.ID(), false)
		}
		for _, ddt := range p.SubscriptionManager.GetSubscribedDataTracks() {
			ddt.PublishDataTrack().RemoveSubscriber(p.ID())
		}
	}

	if !grants.Video.GetCanPublishData() {
		for _, dt := range p.UpDataTrackManager.GetPublishedDataTracks() {
			p.UpDataTrackManager.RemovePublishedDataTrack(dt)
		}
	}

	// update isPublisher attribute
	p.isPublisher.Store(isPublisher)

	p.listener().OnParticipantUpdate(p)

	if onClaimsChanged != nil {
		onClaimsChanged(p)
	}
	return true
}

func (p *ParticipantImpl) CanSkipBroadcast() bool {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return !p.requireBroadcast
}

func (p *ParticipantImpl) maybeIncVersion() {
	if p.dirty.Load() {
		p.lock.Lock()
		if p.dirty.Swap(false) {
			p.version.Inc()
			p.timedVersion.Update(p.params.VersionGenerator.Next())
		}
		p.lock.Unlock()
	}
}

func (p *ParticipantImpl) Version() utils.TimedVersion {
	p.maybeIncVersion()

	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.timedVersion
}

func (p *ParticipantImpl) ToProtoWithVersion() (*livekit.ParticipantInfo, utils.TimedVersion) {
	p.maybeIncVersion()

	p.lock.RLock()
	grants := p.grants.Load()
	v := p.version.Load()
	piv := p.timedVersion

	var clientProtocol int32
	if p.params.ClientInfo.ClientInfo != nil {
		clientProtocol = p.params.ClientInfo.ClientInfo.GetClientProtocol()
	}
	pi := &livekit.ParticipantInfo{
		Sid:              string(p.ID()),
		Identity:         string(p.params.Identity),
		Name:             grants.Name,
		State:            p.State(),
		JoinedAt:         p.ConnectedAt().Unix(),
		JoinedAtMs:       p.ConnectedAt().UnixMilli(),
		Version:          v,
		Permission:       grants.Video.ToPermission(),
		Metadata:         grants.Metadata,
		Attributes:       grants.Attributes,
		Region:           p.params.Region,
		IsPublisher:      p.IsPublisher(),
		Kind:             grants.GetParticipantKind(),
		KindDetails:      grants.GetKindDetails(),
		DisconnectReason: p.CloseReason().ToDisconnectReason(),
		ClientProtocol:   clientProtocol,
		Capabilities:     p.params.ClientInfo.GetCapabilities(),
	}
	p.lock.RUnlock()

	p.pendingTracksLock.RLock()
	pi.Tracks = p.UpTrackManager.ToProto()

	// add any pending migrating tracks, else an update could delete/unsubscribe from yet to be published, migrating tracks
	maybeAdd := func(pti *pendingTrackInfo) {
		if !pti.migrated {
			return
		}

		found := false
		for _, ti := range pi.Tracks {
			if ti.Sid == pti.trackInfos[0].Sid {
				found = true
				break
			}
		}

		if !found {
			pi.Tracks = append(pi.Tracks, proto.CloneOf(pti.trackInfos[0]))
		}
	}

	for _, pt := range p.pendingTracks {
		maybeAdd(pt)
	}
	for _, ppt := range p.pendingPublishingTracks {
		maybeAdd(ppt)
	}
	p.pendingTracksLock.RUnlock()

	pi.DataTracks = p.UpDataTrackManager.ToProto()

	return pi, piv
}

func (p *ParticipantImpl) ToProto() *livekit.ParticipantInfo {
	pi, _ := p.ToProtoWithVersion()
	return pi
}

func (p *ParticipantImpl) TelemetryGuard() *telemetry.ReferenceGuard {
	p.lock.RLock()
	defer p.lock.RUnlock()

	return p.telemetryGuard
}

func (p *ParticipantImpl) AddOnClose(key string, callback func(types.LocalParticipant)) {
	p.lock.Lock()
	if p.isClosed.Load() {
		p.lock.Unlock()
		if callback != nil {
			go callback(p)
		}
		return
	}
	if callback == nil {
		delete(p.onClose, key)
	} else {
		p.onClose[key] = callback
	}
	p.lock.Unlock()
}

func (p *ParticipantImpl) OnClaimsChanged(callback func(types.LocalParticipant)) {
	p.lock.Lock()
	p.onClaimsChanged = callback
	p.lock.Unlock()
}

func (p *ParticipantImpl) HandleSignalSourceClose() {
	p.TransportManager.SetSignalSourceValid(false)

	if !p.HasICEConnected() {
		_ = p.Close(false, types.ParticipantCloseReasonSignalSourceClose, false)
	}
}

func (p *ParticipantImpl) synthesizeAddTrackRequests(parsedOffer *sdp.SessionDescription) error {
	for _, m := range parsedOffer.MediaDescriptions {
		if !strings.EqualFold(m.MediaName.Media, "audio") && !strings.EqualFold(m.MediaName.Media, "video") {
			continue
		}

		cid := protosdp.GetMediaStreamTrack(m)
		if cid == "" {
			cid = guid.New(utils.TrackPrefix)
		}

		rids, ridsOk := protosdp.GetSimulcastRids(m)

		var (
			name        string
			trackSource livekit.TrackSource
			trackType   livekit.TrackType
		)
		if strings.EqualFold(m.MediaName.Media, "audio") {
			name = "synthesized-microphone"
			trackSource = livekit.TrackSource_MICROPHONE
			trackType = livekit.TrackType_AUDIO
		} else {
			name = "synthesized-camera"
			trackSource = livekit.TrackSource_CAMERA
			trackType = livekit.TrackType_VIDEO
		}
		req := &livekit.AddTrackRequest{
			Cid:        cid,
			Name:       name,
			Source:     trackSource,
			Type:       trackType,
			DisableDtx: true,
			Stereo:     false,
			Stream:     "camera",
		}
		if strings.EqualFold(m.MediaName.Media, "video") {
			if ridsOk {
				// add simulcast layers, NOTE: only quality can be set as dimensions/fps is not available
				n := min(len(rids), int(buffer.DefaultMaxLayerSpatial)+1)
				for i := range n {
					// WARN: casting int -> protobuf enum
					req.Layers = append(req.Layers, &livekit.VideoLayer{Quality: livekit.VideoQuality(i)})
				}
			} else {
				// dummy layer to ensure at least one layer is available
				req.Layers = []*livekit.VideoLayer{{}}
			}
		}
		p.AddTrack(req)
	}
	return nil
}

func (p *ParticipantImpl) updateRidsFromSDP(parsed *sdp.SessionDescription, unmatchVideos []*sdp.MediaDescription) {
	for _, m := range parsed.MediaDescriptions {
		if m.MediaName.Media != "video" || !slices.Contains(unmatchVideos, m) {
			continue
		}

		mst := protosdp.GetMediaStreamTrack(m)
		if mst == "" {
			continue
		}

		getRids := func(inRids buffer.VideoLayersRid) buffer.VideoLayersRid {
			var outRids buffer.VideoLayersRid
			rids, ok := protosdp.GetSimulcastRids(m)
			if ok {
				n := min(len(rids), len(inRids))
				for i := range n {
					// disabled layers will have a `~` prefix, remove it while determining actual rid
					if len(rids[i]) != 0 && rids[i][0] == '~' {
						outRids[i] = rids[i][1:]
					} else {
						outRids[i] = rids[i]
					}
				}
				for i := n; i < len(inRids); i++ {
					outRids[i] = ""
				}
				outRids = buffer.NormalizeVideoLayersRid(outRids)
			} else {
				for i := range len(inRids) {
					outRids[i] = ""
				}
			}

			return outRids
		}

		p.pendingTracksLock.Lock()
		pti := p.getPendingTrackPrimaryBySdpCid(mst)
		if pti != nil {
			pti.sdpRids = getRids(pti.sdpRids)
			p.pubLogger.Debugw(
				"pending track rids updated",
				"trackID", pti.trackInfos[0].Sid,
				"pendingTrack", pti,
			)

			ti := pti.trackInfos[0]
			for _, codec := range ti.Codecs {
				if codec.Cid == mst || codec.SdpCid == mst {
					mimeType := mime.NormalizeMimeType(codec.MimeType)
					for _, layer := range codec.Layers {
						layer.SpatialLayer = buffer.VideoQualityToSpatialLayer(mimeType, layer.Quality, ti)
						layer.Rid = buffer.VideoQualityToRid(mimeType, layer.Quality, ti, pti.sdpRids)
					}
				}
			}
		}
		p.pendingTracksLock.Unlock()

		if pti == nil {
			// track could already be published, but this could be back up codec offer,
			// so check in published tracks also
			mt := p.getPublishedTrackBySdpCid(mst)
			if mt != nil {
				mimeType := mt.(*MediaTrack).GetMimeTypeForSdpCid(mst)
				if mimeType != mime.MimeTypeUnknown {
					rids := getRids(buffer.DefaultVideoLayersRid)
					mt.(*MediaTrack).UpdateCodecRids(mimeType, rids)
					p.pubLogger.Debugw(
						"published track rids updated",
						"trackID", mt.ID(),
						"mime", mimeType,
						"track", logger.Proto(mt.ToProto()),
					)
				} else {
					p.pubLogger.Warnw(
						"could not get mime type for sdp cid", nil,
						"trackID", mt.ID(),
						"sdpCid", mst,
						"track", logger.Proto(mt.ToProto()),
					)
				}
			}
		}
	}
}

func (p *ParticipantImpl) HandleICETrickle(trickleRequest *livekit.TrickleRequest) {
	candidateInit, err := protosignalling.FromProtoTrickle(trickleRequest)
	if err != nil {
		p.params.Logger.Warnw("could not decode trickle", err)
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason:  livekit.RequestResponse_UNCLASSIFIED_ERROR,
			Message: err.Error(),
			Request: &livekit.RequestResponse_Trickle{
				Trickle: proto.CloneOf(trickleRequest),
			},
		})
		return
	}

	p.TransportManager.AddICECandidate(candidateInit, trickleRequest.Target)
}

// HandleOffer an offer from remote participant, used when clients make the initial connection
func (p *ParticipantImpl) HandleOffer(sd *livekit.SessionDescription) error {
	offer, offerId, _ := protosignalling.FromProtoSessionDescription(sd)
	lgr := p.pubLogger.WithUnlikelyValues(
		"transport", livekit.SignalTarget_PUBLISHER,
		"offer", offer,
		"offerId", offerId,
	)

	lgr.Debugw("received offer")

	if p.params.UseOneShotSignallingMode {
		parsedOffer, err := offer.Unmarshal()
		if err != nil {
			lgr.Warnw("could not parse offer", err)
			return err
		}
		if err := p.synthesizeAddTrackRequests(parsedOffer); err != nil {
			lgr.Warnw("could not synthesize add track requests", err)
			return err
		}
	}

	err := p.TransportManager.HandleOffer(offer, offerId, p.MigrateState() == types.MigrateStateInit)
	if err != nil {
		lgr.Warnw("could not handle offer", err, "mungedOffer", offer)
		return err
	}

	if p.params.UseOneShotSignallingMode {
		go p.listener().OnSubscriberReady(p)
	}

	p.handlePendingRemoteTracks()
	return nil
}

func (p *ParticipantImpl) onPublisherSetRemoteDescription() {
	parsedOffer := p.TransportManager.LastPublisherOfferParsed()
	if parsedOffer == nil {
		return
	}

	// set publish codec preferences after remote description is set
	// and required transceivers are created
	unmatchAudios, unmatchVideos := p.populateSdpCid(parsedOffer)
	p.setCodecPreferencesForPublisher(parsedOffer, unmatchAudios, unmatchVideos)
	p.updateRidsFromSDP(parsedOffer, unmatchVideos)
}

func (p *ParticipantImpl) onPublisherAnswer(answer webrtc.SessionDescription, answerId uint32, midToTrackID map[string]string) error {
	if p.IsClosed() || p.IsDisconnected() {
		return nil
	}

	answer = p.configurePublisherAnswer(answer)
	p.pubLogger.Debugw(
		"sending answer",
		"transport", livekit.SignalTarget_PUBLISHER,
		"answer", answer,
		"answerId", answerId,
		"midToTrackID", midToTrackID,
	)

	if err := p.sendSdpAnswer(answer, answerId, midToTrackID); err != nil {
		return err
	}

	// The answer does not carry the pause state of the simulcast layers (SetIgnoreRidPauseForRecv),
	// so applying it re-enables in the publisher the layers paused by dynacast. Send the subscribed
	// qualities again with a delay to ensure the answer has been applied, once for a burst of answers:
	// the delay restarts with each answer, up to a maximum from the first one
	p.lock.Lock()
	if p.dynacastResendTimer == nil {
		p.dynacastResendDeadline = time.Now().Add(publisherAnswerDynacastResendMaxDelay)
		p.dynacastResendTimer = time.AfterFunc(publisherAnswerDynacastResendDelay, p.resendSubscribedQualities)
	} else {
		p.dynacastResendTimer.Reset(min(publisherAnswerDynacastResendDelay, time.Until(p.dynacastResendDeadline)))
	}
	p.lock.Unlock()
	return nil
}

func (p *ParticipantImpl) resendSubscribedQualities() {
	p.lock.Lock()
	p.dynacastResendTimer = nil
	p.lock.Unlock()

	if p.IsClosed() || p.IsDisconnected() {
		return
	}
	for _, track := range p.GetPublishedTracks() {
		if mt, ok := track.(*MediaTrack); ok {
			mt.ResendSubscribedQuality()
		}
	}
}

func (p *ParticipantImpl) GetAnswer() (webrtc.SessionDescription, uint32, error) {
	if p.IsClosed() || p.IsDisconnected() {
		return webrtc.SessionDescription{}, 0, ErrParticipantSessionClosed
	}

	answer, answerId, err := p.TransportManager.GetAnswer()
	if err != nil {
		return answer, answerId, err
	}

	answer = p.configurePublisherAnswer(answer)
	p.pubLogger.Debugw(
		"returning answer",
		"transport", livekit.SignalTarget_PUBLISHER,
		"answer", answer,
		"answerId", answerId,
	)
	return answer, answerId, nil
}

// HandleAnswer handles a client answer response, with subscriber PC, server initiates the
// offer and client answers
func (p *ParticipantImpl) HandleAnswer(sd *livekit.SessionDescription) {
	answer, answerId, _ := protosignalling.FromProtoSessionDescription(sd)
	p.subLogger.Debugw(
		"received answer",
		"transport", livekit.SignalTarget_SUBSCRIBER,
		"answer", answer,
		"answerId", answerId,
	)

	/* from server received join request to client answer
	 * 1. server send join response & offer
	 * ... swap candidates
	 * 2. client send answer
	 */
	signalConnCost := time.Since(p.ConnectedAt()).Milliseconds()
	p.TransportManager.UpdateSignalingRTT(uint32(signalConnCost))

	p.TransportManager.HandleAnswer(answer, answerId)
}

func (p *ParticipantImpl) handleMigrateTracks() []*MediaTrack {
	// muted track won't send rtp packet, so it is required to add mediatrack manually.
	// But, synthesising track publish for unmuted tracks also keeps a consistent path.
	// In both cases (muted and unmuted), when publisher sends media packets, OnTrack would register and go from there.
	var addedTracks []*MediaTrack
	p.pendingTracksLock.Lock()
	for cid, pti := range p.pendingTracks {
		if !pti.migrated {
			continue
		}

		if len(pti.trackInfos) > 1 {
			p.pubLogger.Warnw(
				"too many pending migrated tracks", nil,
				"trackID", pti.trackInfos[0].Sid,
				"count", len(pti.trackInfos),
				"cid", cid,
			)
		}

		mt := p.addMigratedTrack(cid, pti.trackInfos[0])
		if mt != nil {
			addedTracks = append(addedTracks, mt)
		} else {
			p.pubLogger.Warnw("could not find migrated track, migration failed", nil, "cid", cid)
			p.pendingTracksLock.Unlock()
			p.IssueFullReconnect(types.ParticipantCloseReasonMigrateCodecMismatch)
			return nil
		}
	}

	if len(addedTracks) != 0 {
		p.dirty.Store(true)
	}
	p.pendingTracksLock.Unlock()

	return addedTracks
}

// MaxTrackSource bounds client-sent track sources. Sources below it pass
// through, so subscribers can see values that this server does not know.
var MaxTrackSource = sutils.EnumBound[livekit.TrackSource](livekit.TrackSource_name)

// AddTrack is called when client intends to publish track.
// records track details and lets client know it's ok to proceed
func (p *ParticipantImpl) AddTrack(req *livekit.AddTrackRequest) {
	if !validAddTrackRequest(req) {
		p.pubLogger.Warnw("track description exceeds limits", nil, "trackID", req.Sid, "size", proto.Size(req))
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason:  livekit.RequestResponse_INVALID_REQUEST,
			Message: "track description exceeds limits",
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})
		return
	}
	p.params.Logger.Debugw("add track request", "trackID", req.Cid, "request", logger.Proto(req))
	// keep sources from newer clients, but bound them for metric labels
	if req.Source < 0 || req.Source >= MaxTrackSource {
		req.Source = livekit.TrackSource_UNKNOWN
	}
	if !p.CanPublishSource(req.Source) {
		p.pubLogger.Warnw("no permission to publish track", nil, "trackID", req.Sid, "kind", req.Type)
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason: livekit.RequestResponse_NOT_ALLOWED,
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})
		return
	}

	if req.Type != livekit.TrackType_AUDIO && req.Type != livekit.TrackType_VIDEO {
		p.pubLogger.Warnw("unsupported track type", nil, "trackID", req.Sid, "kind", req.Type)
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason: livekit.RequestResponse_UNSUPPORTED_TYPE,
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})
		return
	}

	if !validTrackSourceKind(req.Source, req.Type) {
		p.pubLogger.Warnw("track source does not match kind", nil, "trackID", req.Sid, "source", req.Source, "kind", req.Type)
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason:  livekit.RequestResponse_INVALID_REQUEST,
			Message: fmt.Sprintf("track source %s does not match kind %s", req.Source, req.Type),
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})
		return
	}

	if !buffer.ValidVideoLayers(req) {
		p.pubLogger.Warnw("invalid video layer quality", nil, "trackID", req.Sid)
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason: livekit.RequestResponse_INVALID_REQUEST,
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})
		return
	}

	ti := p.addPendingTrack(req)
	if ti == nil {
		return
	}

	p.sendTrackPublished(req.Cid, ti)

	p.handlePendingRemoteTracks()
}

func (p *ParticipantImpl) SetMigrateInfo(
	previousOffer, previousAnswer *webrtc.SessionDescription,
	mediaTracks []*livekit.TrackPublishedResponse,
	dataChannels []*livekit.DataChannelInfo,
	dataChannelReceiveState []*livekit.DataChannelReceiveState,
	dataTracks []*livekit.PublishDataTrackResponse,
) {
	now := time.Now()
	p.migratedInAt.Store(pointer.To(now))

	p.pendingTracksLock.Lock()
	for _, t := range mediaTracks {
		ti := t.GetTrack()

		if p.supervisor != nil {
			p.supervisor.AddPublication(livekit.TrackID(ti.Sid))
			p.supervisor.SetPublicationMute(livekit.TrackID(ti.Sid), ti.Muted)
		}

		p.pendingTracks[t.GetCid()] = &pendingTrackInfo{
			trackInfos: []*livekit.TrackInfo{ti},
			migrated:   true,
			createdAt:  now,
		}
		p.pubLogger.Infow(
			"pending track added (migration)",
			"trackID", ti.Sid,
			"cid", t.GetCid(),
			"pendingTrack", p.pendingTracks[t.GetCid()],
		)
	}
	p.pendingTracksLock.Unlock()

	// for migrating in tracks, there is no AddTrack, so record a synthetic publish request
	for _, t := range mediaTracks {
		p.GetTelemetryListener().OnTrackPublishRequested(p.ID(), p.Identity(), t.GetTrack(), false)
	}

	for _, t := range dataTracks {
		dti := t.GetInfo()
		dt := NewDataTrack(
			DataTrackParams{
				Logger:              p.params.Logger.WithValues("trackID", dti.Sid),
				ParticipantID:       p.ID,
				ParticipantIdentity: p.params.Identity,
				BytesTrackStats: NewBytesTrackStats(
					p.params.Country,
					livekit.TrackID(dti.Sid),
					dti.Name,
					p.ID(),
					p.Kind(),
					p.KindDetails(),
					p.GetTelemetryListener,
					p.params.Reporter,
					p.bytesStatsGroup,
				),
				DemandNotifyQueue:  p.UpDataTrackManager.DemandNotifyQueue(),
				DynacastPauseDelay: p.params.VideoConfig.DynacastPauseDelay,
				OnDemandChanged: func(hasSubscribers bool) {
					p.onDataTrackDemandChange(dti.PubHandle, hasSubscribers)
				},
			},
			dti,
		)
		p.UpDataTrackManager.AddPublishedDataTrack(dt)
		dt.StartDemandUpdatesDeferred(dataTrackMigrationDemandWait)
	}

	if len(mediaTracks) != 0 || len(dataTracks) != 0 {
		p.setIsPublisher(true)
	}

	p.reliableDataInfo.joiningMessageLock.Lock()
	for _, state := range dataChannelReceiveState {
		p.reliableDataInfo.joiningMessageFirstSeqs[livekit.ParticipantID(state.PublisherSid)] = state.LastSeq + 1
	}
	p.reliableDataInfo.joiningMessageLock.Unlock()

	p.TransportManager.SetMigrateInfo(previousOffer, previousAnswer, dataChannels)
}

func (p *ParticipantImpl) IsReconnect() bool {
	return p.params.Reconnect
}

func (p *ParticipantImpl) IsMigration() bool {
	return p.params.Migration
}

func (p *ParticipantImpl) recordRTCState(closeReason types.ParticipantCloseReason) {
	canceled := p.IsConnectionCanceled(closeReason)
	// a session that never reached primary transport connected records its time at close
	if !canceled && !p.sessionStartRecorded.Swap(true) {
		prometheus.RecordSessionStartTime(p.ProtocolVersion().MetricLabel(), p.params.EnableWarp, p.GetClientInfo().GetSdk(), time.Since(p.params.SessionStartTime))
	}

	if p.HasICEConnected() {
		return
	}

	if canceled {
		prometheus.IncrementParticipantRtcCanceled(1, p.params.EnableWarp, p.GetClientInfo().GetSdk())
	} else {
		prometheus.IncrementParticipantRtcFailure(1, p.params.EnableWarp, p.GetClientInfo().GetSdk())
	}
}

func (p *ParticipantImpl) IsConnectionCanceled(closeReason types.ParticipantCloseReason) bool {
	return closeReason == types.ParticipantCloseReasonJoinFailed ||
		closeReason == types.ParticipantCloseReasonClientRequestLeave ||
		closeReason == types.ParticipantCloseReasonDuplicateIdentity ||
		closeReason == types.ParticipantCloseReasonRoomClosed ||
		closeReason == types.ParticipantCloseReasonMigrationRequested ||
		closeReason == types.ParticipantCloseReasonMigrationComplete ||
		// client closing signal connection too quickly, a quick close could be an indication of client leaving before a timeout
		// something longer could be clients timing out without sending a leave message and is usually a sign of failed connection
		(time.Since(p.params.SessionStartTime) < 3*time.Second && closeReason == types.ParticipantCloseReasonSignalSourceClose)
}

func (p *ParticipantImpl) Close(sendLeave bool, reason types.ParticipantCloseReason, isExpectedToResume bool) error {
	if p.isClosed.Swap(true) {
		// already closed
		return nil
	}

	p.recordRTCState(reason)

	var sessionDuration time.Duration
	if activeAt := p.ActiveAt(); !activeAt.IsZero() {
		sessionDuration = time.Since(activeAt)
	}
	p.params.Logger.Infow(
		"participant closing",
		"sendLeave", sendLeave,
		"reason", reason.String(),
		"isExpectedToResume", isExpectedToResume,
		"clientInfo", logger.Proto(sutils.ClientInfoWithoutAddress(p.GetClientInfo())),
		"kind", p.Kind(),
		"country", p.params.Country,
		"sessionDuration", sessionDuration,
	)
	p.closeReason.Store(reason)
	p.clearDisconnectTimer()
	p.clearMigrationTimer()

	if sendLeave {
		p.sendLeaveRequest(
			reason,
			isExpectedToResume,
			false, // isExpectedToReconnect
			false, // sendOnlyIfSupportingLeaveRequestWithAction
		)
	}

	if p.supervisor != nil {
		p.supervisor.Stop()
	}

	sdk := p.GetClientInfo().GetSdk()
	p.pendingTracksLock.Lock()
	if p.IsConnectionCanceled(reason) {
		for _, pti := range p.pendingTracks {
			if len(pti.trackInfos) == 0 {
				continue
			}
			prometheus.RecordTrackPublishCancels(pti.trackInfos[0].Type.String(), int32(len(pti.trackInfos)))
		}
	} else {
		// record close time as publish time for non canceled pending tracks,
		// this will inflate publish time and can signal a node wide issue if
		// enough participants are closing without publishing tracks.
		for _, pti := range p.pendingTracks {
			if len(pti.trackInfos) == 0 {
				continue
			}
			prometheus.RecordTrackPublishFailures(pti.trackInfos[0].Type.String(), len(pti.trackInfos))
			for _, ti := range pti.trackInfos {
				prometheus.RecordPubSubOutcome("publish", ti.Type, false, time.Since(pti.createdAt))
				prometheus.RecordPublishTime(
					p.params.Country,
					ti.Source,
					ti.Type,
					time.Since(pti.createdAt),
					sdk,
					p.Kind(),
				)
			}
		}
	}
	p.pendingTracks = make(map[string]*pendingTrackInfo)
	p.pendingPublishingTracks = make(map[livekit.TrackID]*pendingTrackInfo)
	p.pendingTracksLock.Unlock()

	p.UpTrackManager.Close(isExpectedToResume)
	p.UpDataTrackManager.Close()

	p.rpcLock.Lock()
	clear(p.rpcPendingAcks)
	for _, handler := range p.rpcPendingResponses {
		handler.Resolve("", utils.DataChannelRpcErrorFromBuiltInCodes(utils.DataChannelRpcRecipientDisconnected, ""))
	}
	p.rpcPendingResponses = make(map[string]*utils.DataChannelRpcPendingResponseHandler)
	p.rpcLock.Unlock()

	p.closeJoiningData()

	p.updateState(livekit.ParticipantInfo_DISCONNECTED)
	close(p.disconnected)

	// ensure this is synchronized
	p.CloseSignalConnection(types.SignallingCloseReasonParticipantClose)
	p.lock.RLock()
	onClose := slices.Collect(maps.Values(p.onClose))
	p.lock.RUnlock()
	for _, cb := range onClose {
		cb(p)
	}
	close(p.closeDone)

	// Close peer connections without blocking participant Close. If peer connections are gathering candidates
	// Close will block.
	go func() {
		p.SubscriptionManager.Close(isExpectedToResume)
		p.TransportManager.Close()

		p.metricsCollector.Stop()
		p.metricsReporter.Stop()
	}()

	p.dataChannelStats.Stop()
	p.bytesStatsGroup.Stop()
	return nil
}

func (p *ParticipantImpl) IsClosed() bool {
	return p.isClosed.Load()
}

func (p *ParticipantImpl) CloseReason() types.ParticipantCloseReason {
	return p.closeReason.Load().(types.ParticipantCloseReason)
}

// Negotiate subscriber SDP with client, if force is true, will cancel pending
// negotiate task and negotiate immediately
func (p *ParticipantImpl) Negotiate(force bool) {
	if p.params.UseOneShotSignallingMode {
		return
	}

	if p.MigrateState() != types.MigrateStateInit {
		p.TransportManager.NegotiateSubscriber(force)
	}
}

func (p *ParticipantImpl) clearMigrationTimer() {
	p.lock.Lock()
	if p.migrationTimer != nil {
		p.migrationTimer.Stop()
		p.migrationTimer = nil
	}
	p.lock.Unlock()
}

func (p *ParticipantImpl) setupMigrationTimerLocked() {
	//
	// The remote side will try ICE on both pre- and post-migration ICE
	// candidates as the migrating out peer connections leave themselves
	// open to enable transition of media with as less disruption as possible.
	//
	// But, sometimes clients could delay the migration because of
	// pinging the incorrect ICE candidates, or keep using a pair to this
	// node as it keeps answering. Give the remote some time to try and
	// succeed. If not, stop ICE on the publisher peer connection and close
	// the subscriber peer connection to help the remote side to narrow
	// down its ICE candidate pool.
	//
	p.migrationTimer = time.AfterFunc(max(p.params.MigrationWaitDuration, migrationWaitDuration), func() {
		p.clearMigrationTimer()

		if p.IsClosed() || p.IsDisconnected() {
			return
		}

		p.pubLogger.Debugw("shutting down publisher ICE to aid migration")
		p.TransportManager.PublisherShutdownICE()

		if p.params.UseSinglePeerConnection {
			return
		}

		p.subLogger.Debugw("closing subscriber peer connection to aid migration")

		//
		// Close all down tracks before closing subscriber peer connection.
		// Closing subscriber peer connection will call `Unbind` on all down tracks.
		// DownTrack close has checks to handle the case of closing before bind.
		// So, an `Unbind` before close would bypass that logic.
		//
		p.SubscriptionManager.Close(true)

		p.TransportManager.SubscriberClose()
	})
}

func (p *ParticipantImpl) MaybeStartMigration(force bool, onStart func()) bool {
	if p.IsClosed() || p.params.UseOneShotSignallingMode {
		return false
	}

	allTransportConnected := p.TransportManager.HasSubscriberEverConnected()
	if p.IsPublisher() {
		allTransportConnected = allTransportConnected && p.TransportManager.HasPublisherEverConnected()
	}
	if !force && !allTransportConnected {
		return false
	}

	if onStart != nil {
		onStart()
	}

	p.sendLeaveRequest(
		types.ParticipantCloseReasonMigrationRequested,
		true,  // isExpectedToResume
		false, // isExpectedToReconnect
		true,  // sendOnlyIfSupportingLeaveRequestWithAction
	)
	p.CloseSignalConnection(types.SignallingCloseReasonMigration)

	p.clearMigrationTimer()

	p.lock.Lock()
	p.setupMigrationTimerLocked()
	p.lock.Unlock()

	return true
}

func (p *ParticipantImpl) NotifyMigration() {
	p.lock.Lock()
	defer p.lock.Unlock()

	if p.migrationTimer != nil {
		// already set up
		return
	}

	p.setupMigrationTimerLocked()
}

func (p *ParticipantImpl) SetMigrateState(s types.MigrateState) {
	preState := p.MigrateState()
	if preState == types.MigrateStateComplete || preState == s {
		return
	}

	p.params.Logger.Debugw("SetMigrateState", "state", s)
	var migratedTracks []*MediaTrack
	if s == types.MigrateStateComplete {
		migratedTracks = p.handleMigrateTracks()
	}
	p.migrateState.Store(s)
	p.dirty.Store(true)

	switch s {
	case types.MigrateStateSync:
		p.TransportManager.ProcessPendingPublisherOffer()

	case types.MigrateStateComplete:
		if preState == types.MigrateStateSync {
			p.params.Logger.Infow("migration complete")

			if p.params.LastPubReliableSeq > 0 {
				p.reliableDataInfo.migrateInPubDataCache.Store(NewMigrationDataCache(p.params.LastPubReliableSeq, time.Now().Add(migrationWaitContinuousMsgDuration)))
			}
		}
		p.TransportManager.ProcessPendingPublisherDataChannels()
		go p.cacheForwarderState()
	}

	go func() {
		// launch callbacks in goroutine since they could block.
		// callbacks handle webhooks as well as db persistence
		for _, t := range migratedTracks {
			p.handleTrackPublished(t, true, true)
		}

		if s == types.MigrateStateComplete {
			// wait for all migrated tracks to be published,
			// it is possible that synthesized track publish above could
			// race with actual publish from client and the above synthesized
			// one could actually be a no-op because the actual publish path is active.
			//
			// if the actual publish path has not finished, the migration state change
			// callback could close the remote participant/tracks before the local track
			// is fully active.
			//
			// that could lead to subscribers unsubscribing due to source
			// track going away, i. e. in this case, the remote track close would have
			// notified the subscription manager, the subscription manager would
			// re-resolve to check if the track is still active and unsubscribe if none
			// is active, as local track is in the process of completing publish,
			// the check would have resolved to an empty track leading to unsubscription.
			go func() {
				startTime := time.Now()
				for {
					if !p.hasPendingMigratedTrack() || p.IsDisconnected() || time.Since(startTime) > 15*time.Second {
						// a time out just to be safe, but it should not be needed
						p.migratedTracksPublishedFuse.Break()
						return
					}

					time.Sleep(20 * time.Millisecond)
				}
			}()

			<-p.migratedTracksPublishedFuse.Watch()
		}

		p.listener().OnMigrateStateChange(p, s)
	}()
}

func (p *ParticipantImpl) MigrateState() types.MigrateState {
	return p.migrateState.Load().(types.MigrateState)
}

// ICERestart restarts subscriber ICE connections
func (p *ParticipantImpl) ICERestart(iceConfig *livekit.ICEConfig) {
	if p.params.UseOneShotSignallingMode {
		return
	}

	p.clearDisconnectTimer()
	p.clearMigrationTimer()

	for _, t := range p.GetPublishedTracks() {
		t.(types.LocalMediaTrack).Restart()
	}

	if err := p.TransportManager.ICERestart(iceConfig); err != nil {
		p.IssueFullReconnect(types.ParticipantCloseReasonNegotiateFailed)
	}
}

// SimulateICEFallback restarts ICE with the config and reports it like a learned fallback, so the rejoin that follows keeps it.
func (p *ParticipantImpl) SimulateICEFallback(iceConfig *livekit.ICEConfig) {
	if p.params.UseOneShotSignallingMode {
		return
	}

	p.ICERestart(iceConfig)

	// only a transport the node offers stays for the rejoin
	switch iceConfig.GetPreferenceSubscriber() {
	case livekit.ICECandidateType_ICT_TCP:
		if p.params.Config.TCPMuxListener == nil {
			return
		}
	case livekit.ICECandidateType_ICT_TLS:
		if !p.params.TURNSEnabled {
			return
		}
	default:
		return
	}

	p.lock.RLock()
	onICEConfigChanged := p.onICEConfigChanged
	p.lock.RUnlock()
	if onICEConfigChanged != nil {
		onICEConfigChanged(p, iceConfig)
	}
}

func (p *ParticipantImpl) OnICEConfigChanged(f func(participant types.LocalParticipant, iceConfig *livekit.ICEConfig)) {
	p.lock.Lock()
	p.onICEConfigChanged = f
	p.lock.Unlock()
}

func (p *ParticipantImpl) GetConnectionQuality() *livekit.ConnectionQualityInfo {
	minQuality := livekit.ConnectionQuality_EXCELLENT
	minScore := connectionquality.MaxMOS

	for _, pt := range p.GetPublishedTracks() {
		score, quality := pt.(types.LocalMediaTrack).GetConnectionScoreAndQuality()
		if utils.IsConnectionQualityLower(minQuality, quality) {
			minQuality = quality
			minScore = score
		} else if quality == minQuality && score < minScore {
			minScore = score
		}
	}

	subscribedTracks := p.SubscriptionManager.GetSubscribedTracks()
	for _, subTrack := range subscribedTracks {
		score, quality := subTrack.DownTrack().GetConnectionScoreAndQuality()
		if utils.IsConnectionQualityLower(minQuality, quality) {
			minQuality = quality
			minScore = score
		} else if quality == minQuality && score < minScore {
			minScore = score
		}
	}

	prometheus.RecordQuality(minQuality, minScore)

	if minQuality == livekit.ConnectionQuality_LOST && !p.ProtocolVersion().SupportsConnectionQualityLost() {
		minQuality = livekit.ConnectionQuality_POOR
	}

	p.lock.Lock()
	if minQuality != p.connectionQuality {
		p.params.Logger.Debugw("connection quality changed", "from", p.connectionQuality, "to", minQuality)
	}
	p.connectionQuality = minQuality
	p.lock.Unlock()

	return &livekit.ConnectionQualityInfo{
		ParticipantSid: string(p.ID()),
		Quality:        minQuality,
		Score:          minScore,
	}
}

func (p *ParticipantImpl) IsPublisher() bool {
	return p.isPublisher.Load()
}

func (p *ParticipantImpl) CanPublish() bool {
	return p.grants.Load().Video.GetCanPublish()
}

func (p *ParticipantImpl) CanPublishSource(source livekit.TrackSource) bool {
	return p.grants.Load().Video.GetCanPublishSource(source)
}

func (p *ParticipantImpl) CanSubscribe() bool {
	return p.grants.Load().Video.GetCanSubscribe()
}

func (p *ParticipantImpl) CanReceiveDataPacket(dp *livekit.DataPacket) bool {
	return p.params.ReceiveFilter == nil || p.params.ReceiveFilter.CanReceiveDataPacket(p.ClaimGrants(), dp)
}

func (p *ParticipantImpl) CanPublishData() bool {
	return p.grants.Load().Video.GetCanPublishData()
}

func (p *ParticipantImpl) Hidden() bool {
	return p.grants.Load().Video.Hidden
}

func (p *ParticipantImpl) CanSubscribeMetrics() bool {
	return p.grants.Load().Video.GetCanSubscribeMetrics()
}

func (p *ParticipantImpl) Verify() bool {
	state := p.State()
	isActive := state != livekit.ParticipantInfo_JOINING && state != livekit.ParticipantInfo_JOINED
	if p.params.UseOneShotSignallingMode {
		isActive = isActive && p.TransportManager.HasPublisherEverConnected()
	}

	return isActive
}

func (p *ParticipantImpl) VerifySubscribeParticipantInfo(pID livekit.ParticipantID, version uint32) {
	if !p.IsReady() {
		// we have not sent a JoinResponse yet. metadata would be covered in JoinResponse
		return
	}
	if info, ok := p.updateCache.Get(pID); ok && info.version >= version {
		return
	}

	if info := p.helper().GetParticipantInfo(pID); info != nil {
		_ = p.SendParticipantUpdate([]*livekit.ParticipantInfo{info})
	}
}

// onTrackSubscribed handles post-processing after a track is subscribed
func (p *ParticipantImpl) onTrackSubscribed(subTrack types.SubscribedTrack) {
	if p.params.ClientInfo.FireTrackByRTPPacket() {
		subTrack.DownTrack().SetActivePaddingOnMuteUpTrack()
	}

	subTrack.AddOnBind(func(err error) {
		if err != nil {
			return
		}
		if p.params.UseOneShotSignallingMode {
			if p.TransportManager.HasPublisherEverConnected() {
				dt := subTrack.DownTrack()
				dt.SeedState(sfu.DownTrackState{ForwarderState: p.getAndDeleteForwarderState(subTrack.ID())})
				dt.SetConnected()
			}
			// ONE-SHOT-SIGNALLING-MODE-TODO: video support should add to publisher PC for congestion control
		} else {
			if p.TransportManager.HasSubscriberEverConnected() {
				dt := subTrack.DownTrack()
				dt.SeedState(sfu.DownTrackState{ForwarderState: p.getAndDeleteForwarderState(subTrack.ID())})
				dt.SetConnected()
			}
			p.TransportManager.AddSubscribedTrack(subTrack)
		}
	})
}

// onTrackUnsubscribed handles post-processing after a track is unsubscribed
func (p *ParticipantImpl) onTrackUnsubscribed(subTrack types.SubscribedTrack) {
	p.TransportManager.RemoveSubscribedTrack(subTrack)
}

func (p *ParticipantImpl) UpdateMediaRTT(rtt uint32) {
	now := time.Now()
	p.lock.Lock()
	if now.Sub(p.rttUpdatedAt) < rttUpdateInterval || p.lastRTT == rtt {
		p.lock.Unlock()
		return
	}
	p.rttUpdatedAt = now
	p.lastRTT = rtt
	p.lock.Unlock()
	p.TransportManager.UpdateMediaRTT(rtt)

	for _, pt := range p.GetPublishedTracks() {
		pt.(types.LocalMediaTrack).SetRTT(rtt)
	}
}

// ----------------------------------------------------------

var _ transport.Handler = (*AnyTransportHandler)(nil)

type AnyTransportHandler struct {
	transport.UnimplementedHandler
	p *ParticipantImpl
}

func (h AnyTransportHandler) OnFailed(_isShortLived bool, _ici *types.ICEConnectionInfo) {
	h.p.onAnyTransportFailed()
}

func (h AnyTransportHandler) OnNegotiationFailed() {
	h.p.onAnyTransportNegotiationFailed()
}

func (h AnyTransportHandler) OnICECandidate(c *webrtc.ICECandidate, target livekit.SignalTarget) error {
	return h.p.onICECandidate(c, target)
}

func (h AnyTransportHandler) OnSubscribedTrackCodecUnmatched(trackID livekit.TrackID) {
	h.p.onSubscribedTrackCodecUnmatched(trackID)
}

// ----------------------------------------------------------

type PublisherTransportHandler struct {
	AnyTransportHandler
}

func (h PublisherTransportHandler) OnSetRemoteDescriptionOffer() {
	h.p.onPublisherSetRemoteDescription()
}

func (h PublisherTransportHandler) OnAnswer(sd webrtc.SessionDescription, answerId uint32, midToTrackID map[string]string) error {
	return h.p.onPublisherAnswer(sd, answerId, midToTrackID)
}

func (h PublisherTransportHandler) OnTrack(track *webrtc.TrackRemote, rtpReceiver *webrtc.RTPReceiver) {
	h.p.onMediaTrack(track, rtpReceiver)
}

func (h PublisherTransportHandler) OnInitialConnected() {
	h.p.onPublisherInitialConnected()
}

func (h PublisherTransportHandler) OnDataMessage(kind livekit.DataPacket_Kind, data []byte) {
	h.p.onReceivedDataMessage(kind, data)
}

func (h PublisherTransportHandler) OnDataMessageUnlabeled(data []byte) {
	h.p.onReceivedDataMessageUnlabeled(data)
}

func (h PublisherTransportHandler) OnDataTrackMessage(data []byte, arrivalTime int64) {
	h.p.onReceivedDataTrackMessage(data, arrivalTime)
}

func (h PublisherTransportHandler) OnDataSendError(err error) {
	h.p.onDataSendError(err)
}

func (h PublisherTransportHandler) OnUnmatchedMedia(numAudios uint32, numVideos uint32) error {
	return h.p.sendMediaSectionsRequirement(numAudios, numVideos)
}

// ----------------------------------------------------------

type SubscriberTransportHandler struct {
	AnyTransportHandler
}

func (h SubscriberTransportHandler) OnOffer(sd webrtc.SessionDescription, offerId uint32, midToTrackID map[string]string) error {
	return h.p.onSubscriberOffer(sd, offerId, midToTrackID)
}

func (h SubscriberTransportHandler) OnStreamStateChange(update *streamallocator.StreamStateUpdate) error {
	return h.p.onStreamStateChange(update)
}

func (h SubscriberTransportHandler) OnInitialConnected() {
	h.p.onSubscriberInitialConnected()
}

func (h SubscriberTransportHandler) OnDataSendError(err error) {
	h.p.onDataSendError(err)
}

// ----------------------------------------------------------

type PrimaryTransportHandler struct {
	transport.Handler
	p *ParticipantImpl
}

func (h PrimaryTransportHandler) OnInitialConnected() {
	h.Handler.OnInitialConnected()
	h.p.onPrimaryTransportInitialConnected()
}

func (h PrimaryTransportHandler) OnFullyEstablished() {
	h.p.onPrimaryTransportFullyEstablished()
}

// ----------------------------------------------------------

func (p *ParticipantImpl) setupSignalling() {
	p.signalling = signalling.NewSignalling(signalling.SignallingParams{
		Logger: p.params.Logger,
	})
	p.signalHandler = signalling.NewSignalHandler(signalling.SignalHandlerParams{
		Logger:      p.params.Logger,
		Participant: p,
	})
	p.signaller = signalling.NewSignallerAsync(signalling.SignallerAsyncParams{
		Logger:            p.params.Logger,
		Participant:       p,
		OnHandshakeOpened: p.flushQueuedUpdates,
	})
}

func (p *ParticipantImpl) setupTransportManager() error {
	p.twcc = twcc.NewTransportWideCCResponder()
	p.twcc.OnFeedback(func(pkts []rtcp.Packet) {
		p.postRtcp(pkts)
	})
	ath := AnyTransportHandler{p: p}
	var pth transport.Handler = PublisherTransportHandler{ath}
	var sth transport.Handler = SubscriberTransportHandler{ath}

	subscriberAsPrimary := !p.params.UseOneShotSignallingMode && (p.ProtocolVersion().SubscriberAsPrimary() && p.CanSubscribe()) && !p.params.UseSinglePeerConnection
	if subscriberAsPrimary {
		sth = PrimaryTransportHandler{sth, p}
	} else {
		pth = PrimaryTransportHandler{pth, p}
	}

	params := TransportManagerParams{
		// primary connection does not change, canSubscribe can change if permission was updated
		// after the participant has joined
		SubscriberAsPrimary:               subscriberAsPrimary,
		UseSinglePeerConnection:           p.params.UseSinglePeerConnection,
		Config:                            p.params.Config,
		Twcc:                              p.twcc,
		ProtocolVersion:                   p.params.ProtocolVersion,
		CongestionControlConfig:           p.params.CongestionControlConfig,
		EnabledPublishCodecs:              p.enabledPublishCodecs,
		EnabledSubscribeCodecs:            p.enabledSubscribeCodecs,
		SimTracks:                         p.params.SimTracks,
		ClientInfo:                        p.params.ClientInfo,
		Migration:                         p.params.Migration,
		AllowTCPFallback:                  p.params.AllowTCPFallback,
		TCPFallbackRTTThreshold:           p.params.TCPFallbackRTTThreshold,
		AllowUDPUnstableFallback:          p.params.AllowUDPUnstableFallback,
		TURNSEnabled:                      p.params.TURNSEnabled,
		AllowPlayoutDelay:                 p.params.PlayoutDelay.GetEnabled(),
		DataChannelMaxBufferedAmount:      p.params.DataChannelMaxBufferedAmount,
		DatachannelSlowThreshold:          p.params.DatachannelSlowThreshold,
		DatachannelLossyTargetLatency:     p.params.DatachannelLossyTargetLatency,
		DatachannelDataTrackTargetLatency: p.params.DatachannelDataTrackTargetLatency,
		Logger:                            p.params.Logger.WithComponent(sutils.ComponentTransport),
		PublisherHandler:                  pth,
		SubscriberHandler:                 sth,
		DataChannelStats:                  p.dataChannelStats,
		UseOneShotSignallingMode:          p.params.UseOneShotSignallingMode,
		FireOnTrackBySdp:                  p.params.FireOnTrackBySdp,
		EnableDataTracks:                  p.params.EnableDataTracks,
		ExcludeIPv6LocalCandidates:        p.params.ExcludeIPv6LocalCandidates,
		EnableWarp:                        p.params.EnableWarp,
		EnableDTLSPQC:                     p.params.EnableDTLSPQC,
		DisableNominationFollower:         p.params.DisableNominationFollower,
	}
	if p.params.SyncStreams && p.params.PlayoutDelay.GetEnabled() && p.params.ClientInfo.isFirefox() {
		// we will disable playout delay for Firefox if the user is expecting
		// the streams to be synced. Firefox doesn't support SyncStreams
		params.AllowPlayoutDelay = false
	}
	tm, err := NewTransportManager(params)
	if err != nil {
		return err
	}

	tm.OnICEConfigChanged(func(iceConfig *livekit.ICEConfig, learned bool) {
		p.lock.Lock()
		onICEConfigChanged := p.onICEConfigChanged

		if p.params.ClientConf == nil {
			p.params.ClientConf = &livekit.ClientConfiguration{}
		}
		if iceConfig.PreferenceSubscriber == livekit.ICECandidateType_ICT_TLS {
			p.params.ClientConf.ForceRelay = livekit.ClientConfigSetting_ENABLED
		} else {
			// UNSET indicates that clients could override RTCConfiguration to forceRelay
			p.params.ClientConf.ForceRelay = livekit.ClientConfigSetting_UNSET
		}
		p.lock.Unlock()

		// only learned fallbacks are reported, an explicit config comes from the client preference
		if learned && onICEConfigChanged != nil {
			onICEConfigChanged(p, iceConfig)
		}
	})

	tm.SetSubscriberAllowPause(p.params.SubscriberAllowPause)
	p.TransportManager = tm
	return nil
}

func (p *ParticipantImpl) setupUpTrackManager() {
	p.UpTrackManager = NewUpTrackManager(UpTrackManagerParams{
		Logger:           p.pubLogger,
		VersionGenerator: p.params.VersionGenerator,
	})

	p.UpTrackManager.OnPublishedTrackUpdated(func(track types.MediaTrack) {
		p.dirty.Store(true)
		p.listener().OnTrackUpdated(p, track)
	})

	p.UpTrackManager.OnUpTrackManagerClose(p.onUpTrackManagerClose)
}

func (p *ParticipantImpl) setupUpDataTrackManager() {
	p.UpDataTrackManager = NewUpDataTrackManager(UpDataTrackManagerParams{
		Logger:      p.pubLogger,
		Participant: p,
		LimitConfig: p.params.LimitConfig,
	})
}

func (p *ParticipantImpl) setupSubscriptionManager() {
	p.SubscriptionManager = NewSubscriptionManager(SubscriptionManagerParams{
		Participant: p,
		Logger:      p.subLogger.WithoutSampler(),
		TrackResolver: func(lp types.LocalParticipant, ti livekit.TrackID) types.MediaResolverResult {
			return p.helper().ResolveMediaTrack(lp, ti)
		},
		DataTrackResolver: func(lp types.LocalParticipant, ti livekit.TrackID) types.DataResolverResult {
			return p.helper().ResolveDataTrack(lp, ti)
		},
		OnTrackSubscribed:        p.onTrackSubscribed,
		OnTrackUnsubscribed:      p.onTrackUnsubscribed,
		OnSubscriptionError:      p.onSubscriptionError,
		SubscriptionLimitVideo:   p.params.SubscriptionLimitVideo,
		SubscriptionLimitAudio:   p.params.SubscriptionLimitAudio,
		SubscribePacer:           p.params.SubscribePacer,
		UseOneShotSignallingMode: p.params.UseOneShotSignallingMode,
	})
	p.SubscriptionManager.OnSubscribeStatusChanged(func(publisherID livekit.ParticipantID, subscribed bool) {
		p.listener().OnSubscribeStatusChanged(p, publisherID, subscribed)
	})
}

func (p *ParticipantImpl) MetricsCollectorTimeToCollectMetrics() {
	publisherRTT, ok := p.TransportManager.GetPublisherRTT()
	if ok {
		p.metricsCollector.AddPublisherRTT(p.Identity(), float32(publisherRTT))
	}

	subscriberRTT, ok := p.TransportManager.GetSubscriberRTT()
	if ok {
		p.metricsCollector.AddSubscriberRTT(float32(subscriberRTT))
	}
}

func (p *ParticipantImpl) MetricsCollectorBatchReady(mb *livekit.MetricsBatch) {
	p.listener().OnMetrics(p, &livekit.DataPacket{
		ParticipantIdentity: string(p.Identity()),
		Value: &livekit.DataPacket_Metrics{
			Metrics: mb,
		},
	})
}

func (p *ParticipantImpl) MetricsReporterBatchReady(mb *livekit.MetricsBatch) {
	dpData, err := proto.Marshal(&livekit.DataPacket{
		ParticipantIdentity: string(p.Identity()),
		Value: &livekit.DataPacket_Metrics{
			Metrics: mb,
		},
	})
	if err != nil {
		p.params.Logger.Errorw("failed to marshal data packet", err)
		return
	}

	p.TransportManager.SendDataMessage(livekit.DataPacket_RELIABLE, dpData)
}

func (p *ParticipantImpl) setupMetrics() {
	if !p.params.EnableMetrics {
		return
	}

	p.metricTimestamper = metric.NewMetricTimestamper(metric.MetricTimestamperParams{
		Config: p.params.MetricConfig.Timestamper,
		Logger: p.params.Logger,
	})
	p.metricsCollector = metric.NewMetricsCollector(metric.MetricsCollectorParams{
		ParticipantIdentity: p.Identity(),
		Config:              p.params.MetricConfig.Collector,
		Provider:            p,
		Logger:              p.params.Logger,
	})
	p.metricsReporter = metric.NewMetricsReporter(metric.MetricsReporterParams{
		ParticipantIdentity: p.Identity(),
		Config:              p.params.MetricConfig.Reporter,
		Consumer:            p,
		Logger:              p.params.Logger,
	})
}

func (p *ParticipantImpl) updateState(state livekit.ParticipantInfo_State) {
	var oldState livekit.ParticipantInfo_State
	for {
		oldState = p.state.Load().(livekit.ParticipantInfo_State)
		if state <= oldState {
			p.params.Logger.Debugw("ignoring out of order participant state", "state", state.String())
			return
		}
		if state == livekit.ParticipantInfo_ACTIVE {
			p.lastActiveAt.CompareAndSwap(nil, pointer.To(time.Now()))
		}
		if p.state.CompareAndSwap(oldState, state) {
			break
		}
	}

	p.params.Logger.Debugw("updating participant state", "state", state.String())
	p.dirty.Store(true)

	go p.listener().OnStateChange(p)

	if state == livekit.ParticipantInfo_DISCONNECTED && oldState == livekit.ParticipantInfo_ACTIVE {
		p.disconnectedAt.Store(pointer.To(time.Now()))
		prometheus.RecordSessionDuration(p.ProtocolVersion().MetricLabel(), time.Since(*p.lastActiveAt.Load()))
	}
}

func (p *ParticipantImpl) setIsPublisher(isPublisher bool) {
	if p.isPublisher.Swap(isPublisher) == isPublisher {
		return
	}

	p.lock.Lock()
	p.requireBroadcast = true
	p.lock.Unlock()

	p.dirty.Store(true)

	// trigger update as well if participant is already fully connected
	if p.State() == livekit.ParticipantInfo_ACTIVE {
		p.listener().OnParticipantUpdate(p)
	}
}

// when the server has an offer for participant
func (p *ParticipantImpl) onSubscriberOffer(offer webrtc.SessionDescription, offerId uint32, midToTrackID map[string]string) error {
	p.subLogger.Debugw(
		"sending offer",
		"transport", livekit.SignalTarget_SUBSCRIBER,
		"offer", offer,
		"offerId", offerId,
		"midToTrackID", midToTrackID,
	)
	return p.sendSdpOffer(offer, offerId, midToTrackID)
}

func (p *ParticipantImpl) removePublishedTrack(track types.MediaTrack) {
	p.RemovePublishedTrack(track, false)
	if p.ProtocolVersion().SupportsUnpublish() {
		p.sendTrackUnpublished(track.ID())
	} else {
		// for older clients that don't support unpublish, mute to avoid them sending data
		p.sendTrackMuted(track.ID(), true)
	}
}

// when a new remoteTrack is created, creates a Track and adds it to room
func (p *ParticipantImpl) onMediaTrack(rtcTrack *webrtc.TrackRemote, rtpReceiver *webrtc.RTPReceiver) {
	if p.IsDisconnected() {
		return
	}

	var codec webrtc.RTPCodecParameters
	var fromSdp bool
	if rtcTrack.Kind() == webrtc.RTPCodecTypeVideo && p.params.ClientInfo.FireTrackByRTPPacket() {
		if rtcTrack.Codec().PayloadType == 0 {
			go func() {
				// wait for the first packet to determine the codec
				bytes := make([]byte, 1500)
				_, _, err := rtcTrack.Read(bytes)
				if err != nil {
					if !errors.Is(err, io.EOF) {
						p.params.Logger.Warnw(
							"could not read first packet to determine codec, track will be ignored", err,
							"trackID", rtcTrack.ID(),
							"StreamID", rtcTrack.StreamID(),
						)
					}
					return
				}
				p.onMediaTrack(rtcTrack, rtpReceiver)
			}()
			return
		}
		codec = rtcTrack.Codec()
	} else {
		// track fired by sdp
		codecs := rtpReceiver.GetParameters().Codecs
		if len(codecs) == 0 {
			p.pubLogger.Errorw(
				"no negotiated codecs for track, track will be ignored", nil,
				"trackID", rtcTrack.ID(),
				"StreamID", rtcTrack.StreamID(),
			)
			return
		}
		codec = codecs[0]
		fromSdp = true
	}
	p.params.Logger.Debugw(
		"onMediaTrack",
		"codec", codec,
		"payloadType", codec.PayloadType,
		"fromSdp", fromSdp,
		"parameters", rtpReceiver.GetParameters(),
	)

	var track sfu.TrackRemote = sfu.NewTrackRemoteFromSdp(rtcTrack, codec)
	publishedTrack, isNewTrack, isReceiverAdded, sdpRids := p.mediaTrackReceived(track, rtpReceiver)
	if publishedTrack == nil {
		p.pubLogger.Debugw(
			"webrtc track published but can't find MediaTrack in pendingTracks",
			"kind", track.Kind().String(),
			"webrtcTrackID", track.ID(),
			"rid", track.RID(),
			"ssrc", track.SSRC(),
			"rtxSsrc", track.RtxSSRC(),
			"mime", mime.NormalizeMimeType(codec.MimeType),
			"isNewTrack", isNewTrack,
			"isReceiverAdded", isReceiverAdded,
			"sdpRids", logger.StringSlice(sdpRids[:]),
		)
		return
	}

	if !p.CanPublishSource(publishedTrack.Source()) {
		p.pubLogger.Warnw("no permission to publish mediaTrack", nil,
			"source", publishedTrack.Source(),
		)
		p.removePublishedTrack(publishedTrack)
		return
	}

	p.TransportManager.RTPStreamPublished(
		uint32(track.SSRC()),
		p.TransportManager.GetPublisherMid(rtpReceiver),
		track.RID(),
	)

	p.setIsPublisher(true)
	p.dirty.Store(true)

	p.pubLogger.Infow(
		"mediaTrack published",
		"kind", track.Kind().String(),
		"trackID", publishedTrack.ID(),
		"webrtcTrackID", track.ID(),
		"rid", track.RID(),
		"ssrc", track.SSRC(),
		"rtxSsrc", track.RtxSSRC(),
		"mime", mime.NormalizeMimeType(codec.MimeType),
		"trackInfo", logger.Proto(publishedTrack.ToProto()),
		"fromSdp", fromSdp,
		"isReceiverAdded", isReceiverAdded,
		"sdpRids", logger.StringSlice(sdpRids[:]),
	)

	if !isNewTrack && !publishedTrack.HasPendingCodec() && p.IsReady() {
		p.dirty.Store(true)
		p.listener().OnTrackUpdated(p, publishedTrack)
	}
}

func (p *ParticipantImpl) handlePendingRemoteTracks() {
	p.pendingTracksLock.Lock()
	pendingTracks := p.pendingRemoteTracks
	p.pendingRemoteTracks = nil
	p.pendingTracksLock.Unlock()
	for _, rt := range pendingTracks {
		p.onMediaTrack(rt.track, rt.receiver)
	}
}

func (p *ParticipantImpl) onReceivedDataMessage(kind livekit.DataPacket_Kind, data []byte) {
	if p.IsDisconnected() || !p.CanPublishData() {
		return
	}

	p.dataChannelStats.AddBytes(uint64(len(data)), false)

	dp := &livekit.DataPacket{}
	if err := proto.Unmarshal(data, dp); err != nil {
		p.pubLogger.Warnw("could not parse data packet", err)
		return
	}

	dp.ParticipantSid = string(p.ID())
	if kind == livekit.DataPacket_RELIABLE && dp.Sequence > 0 {
		if p.reliableDataInfo.stopReliableByMigrateOut.Load() {
			return
		}

		if migrationCache := p.reliableDataInfo.migrateInPubDataCache.Load(); migrationCache != nil {
			switch migrationCache.Add(dp, len(data)) {
			case MigrationDataCacheStateWaiting:
				// waiting for the reliable sequence to continue from last node
				return

			case MigrationDataCacheStateTimeout:
				p.reliableDataInfo.migrateInPubDataCache.Store(nil)
				// waiting time out, handle all cached messages
				cachedMsgs := migrationCache.Get()
				if len(cachedMsgs) == 0 {
					p.pubLogger.Warnw(
						"migration data cache timed out, no cached messages received", nil,
						"lastPubReliableSeq", p.params.LastPubReliableSeq,
					)
				} else {
					p.pubLogger.Warnw(
						"migration data cache timed out, handling cached messages", nil,
						"cachedFirstSeq", cachedMsgs[0].Sequence,
						"cachedLastSeq", cachedMsgs[len(cachedMsgs)-1].Sequence,
						"cachedNum", len(cachedMsgs),
						"cachedSize", migrationCache.Size(),
						"lastPubReliableSeq", p.params.LastPubReliableSeq,
					)
				}
				for _, cachedDp := range cachedMsgs {
					p.handleReceivedDataMessage(kind, cachedDp)
				}
				return

			case MigrationDataCacheStateDone:
				// see the continuous message, drop the cache
				p.reliableDataInfo.migrateInPubDataCache.Store(nil)
			}
		}
	}

	p.handleReceivedDataMessage(kind, dp)
}

func (p *ParticipantImpl) handleReceivedDataMessage(kind livekit.DataPacket_Kind, dp *livekit.DataPacket) {
	if kind == livekit.DataPacket_RELIABLE && dp.Sequence > 0 {
		if p.reliableDataInfo.lastPubReliableSeq.Load() >= dp.Sequence {
			p.params.Logger.Infow(
				"received out of order reliable data packet",
				"lastPubReliableSeq", p.reliableDataInfo.lastPubReliableSeq.Load(),
				"dpSequence", dp.Sequence,
			)
			return
		}

		p.reliableDataInfo.lastPubReliableSeq.Store(dp.Sequence)
	}

	// trust the channel that it came in as the source of truth
	dp.Kind = kind

	// An agent may name the participant it is sending on behalf of in either participant_identity
	// or data_stream_on_behalf_of_identity. Treat the latter as the former when participant_identity
	// is empty, so it goes through the same checks below; the field itself is always recomputed.
	if p.IsAgent() && dp.ParticipantIdentity == "" {
		dp.ParticipantIdentity = dp.DataStreamOnBehalfOfIdentity
	}

	shouldForwardData := true
	shouldForwardMetrics := false
	overrideSenderIdentity := true
	sentOnBehalf := false
	// only forward on user payloads
	switch payload := dp.Value.(type) {
	case *livekit.DataPacket_User:
		if payload.User == nil {
			return
		}
		u := payload.User
		if p.Hidden() {
			u.ParticipantSid = ""
			u.ParticipantIdentity = ""
		} else {
			u.ParticipantSid = string(p.ID())
			u.ParticipantIdentity = string(p.params.Identity)
		}
		if len(dp.DestinationIdentities) != 0 {
			u.DestinationIdentities = dp.DestinationIdentities
		} else {
			dp.DestinationIdentities = u.DestinationIdentities
		}
	case *livekit.DataPacket_SipDtmf:
		if payload.SipDtmf == nil {
			return
		}
	case *livekit.DataPacket_Transcription:
		if payload.Transcription == nil {
			return
		}
		if !p.IsAgent() {
			shouldForwardData = false
		}
	case *livekit.DataPacket_ChatMessage:
		if payload.ChatMessage == nil {
			return
		}
		if p.IsAgent() && dp.ParticipantIdentity != "" && string(p.params.Identity) != dp.ParticipantIdentity {
			overrideSenderIdentity = false
			sentOnBehalf = true
			payload.ChatMessage.Generated = true
		}
	case *livekit.DataPacket_Metrics:
		if payload.Metrics == nil {
			return
		}
		shouldForwardData = false
		shouldForwardMetrics = true
		p.metricTimestamper.Process(payload.Metrics)
	case *livekit.DataPacket_RpcRequest:
		if payload.RpcRequest == nil {
			return
		}
		p.pubLogger.Debugw(
			"received RPC request",
			"method", payload.RpcRequest.Method,
			"rpc_request_id", payload.RpcRequest.Id,
			"destinationIdentities", dp.DestinationIdentities,
		)
	case *livekit.DataPacket_RpcResponse:
		if payload.RpcResponse == nil {
			return
		}
		p.pubLogger.Debugw(
			"received RPC response",
			"rpc_request_id", payload.RpcResponse.RequestId,
		)

		rpcResponse := payload.RpcResponse
		switch res := rpcResponse.Value.(type) {
		case *livekit.RpcResponse_Payload:
			shouldForwardData = !p.handleIncomingRpcResponse(payload.RpcResponse.GetRequestId(), res.Payload, nil)
		case *livekit.RpcResponse_Error:
			shouldForwardData = !p.handleIncomingRpcResponse(payload.RpcResponse.GetRequestId(), "", &utils.DataChannelRpcError{
				Code:    utils.DataChannelRpcErrorCode(res.Error.GetCode()),
				Message: res.Error.GetMessage(),
				Data:    res.Error.GetData(),
			})
		default:
			// Unknown response encoding: still forwarded downstream, logged as a canary.
			p.pubLogger.Warnw("unhandled RPC response value type", nil, "rpc_request_id", rpcResponse.GetRequestId())
		}
	case *livekit.DataPacket_RpcAck:
		if payload.RpcAck == nil {
			return
		}
		p.pubLogger.Debugw(
			"received RPC ack",
			"rpc_request_id", payload.RpcAck.RequestId,
		)

		shouldForwardData = !p.handleIncomingRpcAck(payload.RpcAck.GetRequestId())
	case *livekit.DataPacket_StreamHeader:
		if payload.StreamHeader == nil {
			return
		}

		prometheus.RecordDataPacketStream(payload.StreamHeader, len(dp.DestinationIdentities))

		if p.IsAgent() && dp.ParticipantIdentity != "" && string(p.params.Identity) != dp.ParticipantIdentity {
			switch contentHeader := payload.StreamHeader.ContentHeader.(type) {
			case *livekit.DataStream_Header_TextHeader:
				contentHeader.TextHeader.Generated = true
				overrideSenderIdentity = false
				sentOnBehalf = true
			default:
				overrideSenderIdentity = true
			}
		}
	case *livekit.DataPacket_StreamChunk:
		if payload.StreamChunk == nil {
			return
		}
	case *livekit.DataPacket_StreamTrailer:
		if payload.StreamTrailer == nil {
			return
		}
	case *livekit.DataPacket_EncryptedPacket:
		if payload.EncryptedPacket == nil {
			return
		}
		// The payload can't be inspected, so an agent's encrypted packet sent on another
		// participant's behalf (e.g. an end-to-end encrypted transcription stream) still has
		// its identity overwritten with the agent's, and the participant it was sent on
		// behalf of is recorded below.
		if p.IsAgent() && dp.ParticipantIdentity != "" && string(p.params.Identity) != dp.ParticipantIdentity {
			sentOnBehalf = true
		}
	case *livekit.DataPacket_Speaker:
		// speaker updates are sent by the server only
		return
	default:
		p.pubLogger.Warnw("received unsupported data packet", nil, "payloadType", fmt.Sprintf("%T", payload))
	}

	// The data stream on-behalf-of fields are only ever set by the SFU, so they are cleared
	// on every packet, replacing anything the client sent (an agent's
	// data_stream_on_behalf_of_identity was already folded into participant_identity above).
	// When an agent sends a packet on
	// behalf of another participant, they record who it was sent on behalf of and who
	// actually sent it. This is recorded before the identity is overwritten below, which
	// still happens for encrypted packets.
	dp.DataStreamOnBehalfOfIdentity = ""
	dp.DataStreamActualSenderIdentity = ""
	if sentOnBehalf {
		dp.DataStreamOnBehalfOfIdentity = dp.ParticipantIdentity
		if !p.Hidden() {
			dp.DataStreamActualSenderIdentity = string(p.params.Identity)
		}
	}

	// SFU typically asserts the sender's identity. However, agents are able to
	// publish data on behalf of the participant in case of transcriptions/text streams
	// in those cases we'd leave the existing identity on the data packet alone.
	if overrideSenderIdentity {
		if p.Hidden() {
			dp.ParticipantIdentity = ""
		} else {
			dp.ParticipantIdentity = string(p.params.Identity)
		}
	}

	if shouldForwardData {
		p.listener().OnDataMessage(p, kind, dp)
	}
	if shouldForwardMetrics {
		p.listener().OnMetrics(p, dp)
	}
}

func (p *ParticipantImpl) onReceivedDataMessageUnlabeled(data []byte) {
	if p.IsDisconnected() || !p.CanPublishData() {
		return
	}

	p.dataChannelStats.AddBytes(uint64(len(data)), false)

	p.listener().OnDataMessageUnlabeled(p, data)
}

func (p *ParticipantImpl) onICECandidate(c *webrtc.ICECandidate, target livekit.SignalTarget) error {
	if p.IsDisconnected() || p.IsClosed() {
		return nil
	}

	if target == livekit.SignalTarget_SUBSCRIBER && p.MigrateState() == types.MigrateStateInit {
		return nil
	}

	return p.sendICECandidate(c, target)
}

func (p *ParticipantImpl) onPublisherInitialConnected() {
	p.SetMigrateState(types.MigrateStateComplete)

	if p.supervisor != nil {
		p.supervisor.SetPublisherPeerConnectionConnected(true)
	}

	if p.params.UseOneShotSignallingMode || p.params.UseSinglePeerConnection {
		go p.subscriberRTCPWorker()

		p.setDownTracksConnected()
	}

	p.pubRTCPQueue.Start()
}

func (p *ParticipantImpl) onSubscriberInitialConnected() {
	go p.subscriberRTCPWorker()

	p.setDownTracksConnected()
}

func (p *ParticipantImpl) onPrimaryTransportInitialConnected() {
	if !p.hasPendingMigratedTrack() && len(p.GetPublishedTracks()) == 0 {
		// if there are no published tracks, declare migration complete on primary transport initial connect,
		// else, wait for all tracks to be published and publisher peer connection established
		p.SetMigrateState(types.MigrateStateComplete)
	}

	if !p.sessionStartRecorded.Swap(true) {
		prometheus.RecordSessionStartTime(p.ProtocolVersion().MetricLabel(), p.params.EnableWarp, p.GetClientInfo().GetSdk(), time.Since(p.params.SessionStartTime))
		prometheus.IncrementParticipantRtcSuccess(1, p.params.EnableWarp, p.GetClientInfo().GetSdk())
	}
	p.updateState(livekit.ParticipantInfo_ACTIVE)
}

func (p *ParticipantImpl) onPrimaryTransportFullyEstablished() {
	p.replayJoiningReliableMessages()
}

func (p *ParticipantImpl) clearDisconnectTimer() {
	p.lock.Lock()
	if p.disconnectTimer != nil {
		p.disconnectTimer.Stop()
		p.disconnectTimer = nil
	}
	p.lock.Unlock()
}

func (p *ParticipantImpl) setupDisconnectTimer(
	cleanupDuration time.Duration,
	migrationWaitMax time.Duration,
	expire func(),
) {
	// the longest wait counts from the first failure, not from the first check
	migrationWaitDeadline := time.Now().Add(migrationWaitMax)

	p.lock.Lock()
	// a running timer keeps its longest wait and its expiry
	if p.disconnectTimer != nil {
		p.lock.Unlock()
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(cleanupDuration, func() {
		if p.IsClosed() || p.IsDisconnected() {
			p.clearDisconnectTimer()
			return
		}

		// a completed migration closes the participant
		wait := p.helper().IsMigratingOut(p) && time.Now().Before(migrationWaitDeadline)

		p.lock.Lock()
		// a timer cleared during the check above stays cleared
		if p.disconnectTimer != timer {
			p.lock.Unlock()
			return
		}
		if wait {
			timer.Reset(cleanupDuration)
			p.lock.Unlock()
			return
		}
		p.disconnectTimer = nil
		p.lock.Unlock()

		expire()
	})
	p.disconnectTimer = timer
	p.lock.Unlock()
}

func (p *ParticipantImpl) onAnyTransportFailed() {
	if p.params.UseOneShotSignallingMode {
		// as there is no way to notify participant, close the participant on transport failure
		_ = p.Close(false, types.ParticipantCloseReasonPeerConnectionDisconnected, false)
		return
	}

	p.sendLeaveRequest(
		types.ParticipantCloseReasonPeerConnectionDisconnected,
		true,  // isExpectedToResume
		false, // isExpectedToReconnect
		true,  // sendOnlyIfSupportingLeaveRequestWithAction
	)

	// clients support resuming of connections when signalling becomes disconnected
	p.CloseSignalConnection(types.SignallingCloseReasonTransportFailure)

	// detect when participant has actually left.
	p.setupDisconnectTimer(disconnectCleanupDuration, disconnectMigrationWaitMax, func() {
		_ = p.Close(true, types.ParticipantCloseReasonPeerConnectionDisconnected, false)
	})
}

// subscriberRTCPWorker sends SenderReports periodically when the participant is subscribed to
// other publishedTracks in the room.
func (p *ParticipantImpl) subscriberRTCPWorker() {
	defer func() {
		if r := Recover(p.GetLogger()); r != nil {
			os.Exit(1)
		}
	}()
	for {
		if p.IsDisconnected() {
			return
		}

		subscribedTracks := p.SubscriptionManager.GetSubscribedTracks()

		// send in batches of sdBatchSize
		batchSize := 0
		var pkts []rtcp.Packet
		var sd []rtcp.SourceDescriptionChunk
		for _, subTrack := range subscribedTracks {
			sr := subTrack.DownTrack().CreateSenderReport()
			chunks := subTrack.DownTrack().CreateSourceDescriptionChunks()
			if sr == nil || chunks == nil {
				continue
			}

			pkts = append(pkts, sr)
			sd = append(sd, chunks...)
			numItems := 0
			for _, chunk := range chunks {
				numItems += len(chunk.Items)
			}
			batchSize = batchSize + 1 + numItems
			if batchSize >= sdBatchSize {
				if len(sd) != 0 {
					pkts = append(pkts, &rtcp.SourceDescription{Chunks: sd})
				}
				if err := p.TransportManager.WriteSubscriberRTCP(pkts); err != nil {
					if IsEOF(err) {
						return
					}
					p.subLogger.Errorw("could not send down track reports", err)
				}

				pkts = pkts[:0]
				sd = sd[:0]
				batchSize = 0
			}
		}

		if len(pkts) != 0 || len(sd) != 0 {
			if len(sd) != 0 {
				pkts = append(pkts, &rtcp.SourceDescription{Chunks: sd})
			}
			if err := p.TransportManager.WriteSubscriberRTCP(pkts); err != nil {
				if IsEOF(err) {
					return
				}
				p.subLogger.Errorw("could not send down track reports", err)
			}
		}

		time.Sleep(3 * time.Second)
	}
}

func (p *ParticipantImpl) onStreamStateChange(update *streamallocator.StreamStateUpdate) error {
	if len(update.StreamStates) == 0 {
		return nil
	}

	streamStateUpdate := &livekit.StreamStateUpdate{}
	for _, streamStateInfo := range update.StreamStates {
		state := livekit.StreamState_ACTIVE
		if streamStateInfo.State == streamallocator.StreamStatePaused {
			state = livekit.StreamState_PAUSED
		}
		streamStateUpdate.StreamStates = append(streamStateUpdate.StreamStates, &livekit.StreamStateInfo{
			ParticipantSid: string(streamStateInfo.ParticipantID),
			TrackSid:       string(streamStateInfo.TrackID),
			State:          state,
		})
	}

	return p.sendStreamStateUpdate(streamStateUpdate)
}

func (p *ParticipantImpl) onSubscribedMaxQualityChange(
	trackID livekit.TrackID,
	trackInfo *livekit.TrackInfo,
	subscribedQualities []*livekit.SubscribedCodec,
	maxSubscribedQualities []types.SubscribedCodecQuality,
) error {
	if p.params.DisableDynacast {
		return nil
	}

	if len(subscribedQualities) == 0 {
		return nil
	}

	// send layer info about max subscription changes to telemetry
	for _, maxSubscribedQuality := range maxSubscribedQualities {
		ti := &livekit.TrackInfo{
			Sid:  trackInfo.Sid,
			Type: trackInfo.Type,
		}
		for _, layer := range buffer.GetVideoLayersForMimeType(maxSubscribedQuality.CodecMime, trackInfo) {
			if layer.Quality == maxSubscribedQuality.Quality {
				ti.Width = layer.Width
				ti.Height = layer.Height
				break
			}
		}
		p.GetTelemetryListener().OnTrackMaxSubscribedVideoQuality(
			p.ID(),
			ti,
			maxSubscribedQuality.CodecMime,
			maxSubscribedQuality.Quality,
		)
	}

	// normalize the codec name
	for _, subscribedQuality := range subscribedQualities {
		subscribedQuality.Codec = strings.ToLower(strings.TrimPrefix(subscribedQuality.Codec, mime.MimeTypePrefixVideo))
	}

	subscribedQualityUpdate := &livekit.SubscribedQualityUpdate{
		TrackSid:            string(trackID),
		SubscribedQualities: subscribedQualities[0].Qualities, // for compatible with old client
		SubscribedCodecs:    subscribedQualities,
	}

	p.pubLogger.Debugw(
		"sending max subscribed quality",
		"trackID", trackID,
		"qualities", subscribedQualities,
		"max", maxSubscribedQualities,
	)
	return p.sendSubscribedQualityUpdate(subscribedQualityUpdate)
}

func (p *ParticipantImpl) onSubscribedAudioCodecChange(
	trackID livekit.TrackID,
	codecs []*livekit.SubscribedAudioCodec,
) error {
	if p.params.DisableDynacast {
		return nil
	}

	if len(codecs) == 0 {
		return nil
	}

	// normalize the codec name
	for _, codec := range codecs {
		codec.Codec = strings.ToLower(strings.TrimPrefix(codec.Codec, mime.MimeTypePrefixAudio))
	}

	subscribedAudioCodecUpdate := &livekit.SubscribedAudioCodecUpdate{
		TrackSid:              string(trackID),
		SubscribedAudioCodecs: codecs,
	}
	p.pubLogger.Debugw(
		"sending subscribed audio codec update",
		"trackID", trackID,
		"update", logger.Proto(subscribedAudioCodecUpdate),
	)
	return p.sendSubscribedAudioCodecUpdate(subscribedAudioCodecUpdate)
}

func (p *ParticipantImpl) onDataTrackDemandChange(pubHandle uint32, hasSubscribers bool) error {
	if p.params.DisableDynacast || p.params.DisableDataTrackDynacast {
		return nil
	}

	return p.sendDataTrackDemandUpdate(&livekit.DataTrackDemandUpdate{
		PubHandle:      pubHandle,
		HasSubscribers: hasSubscribers,
	})
}

// releasePendingTrackLocked drops every pending entry of a track whose media never arrived,
// so it stops counting against cMaxPendingTracks. Must be called with pendingTracksLock held.
func (p *ParticipantImpl) releasePendingTrackLocked(trackID livekit.TrackID, extraCids ...string) {
	var (
		released     *livekit.TrackInfo
		releasedCids = slices.Clone(extraCids)
	)
	for cid, pti := range p.pendingTracks {
		remaining := pti.trackInfos[:0]
		for _, ti := range pti.trackInfos {
			if livekit.TrackID(ti.Sid) == trackID {
				released = ti
				releasedCids = append(releasedCids, cid)
				for _, c := range ti.Codecs {
					releasedCids = append(releasedCids, c.Cid, c.SdpCid)
				}
				continue
			}
			remaining = append(remaining, ti)
		}
		pti.trackInfos = remaining
		if len(pti.trackInfos) == 0 {
			delete(p.pendingTracks, cid)
		}
	}
	if released == nil {
		return
	}
	p.addReleasedTrackCidsLocked(releasedCids)

	p.pubLogger.Infow(
		"releasing pending track that never received media",
		"trackID", trackID,
		"trackInfo", logger.Proto(released),
		"numPendingTracks", len(p.pendingTracks),
	)
	if p.supervisor != nil {
		p.supervisor.RemovePublication(trackID)
	}
	if p.ProtocolVersion().SupportsUnpublish() {
		p.sendTrackUnpublished(trackID)
	} else {
		p.sendTrackMuted(trackID, true)
	}
}

// releasePendingTrackOnUnknownCodecLocked releases a pending track whose media arrived in a codec that
// its track info does not list, as it could never be forwarded. Must be called with pendingTracksLock held.
func (p *ParticipantImpl) releasePendingTrackOnUnknownCodecLocked(signalCid string, ti *livekit.TrackInfo, webrtcTrackID string, mimeType string) bool {
	if codecPriority(ti, mimeType) >= 0 {
		return false
	}
	// a replacement queued on the cid shares the track id, releasing would drop it too
	pti := p.pendingTracks[signalCid]
	if pti != nil && len(pti.trackInfos) > 1 {
		p.pubLogger.Warnw(
			"not releasing pending track with a queued replacement, received codec is not in track info", nil,
			"trackID", ti.Sid,
			"mime", mimeType,
			"trackInfo", logger.Proto(ti),
		)
		return false
	}

	p.pubLogger.Warnw(
		"releasing pending track, received codec is not in track info", nil,
		"trackID", ti.Sid,
		"webrtcTrackID", webrtcTrackID,
		"mime", mimeType,
		"trackInfo", logger.Proto(ti),
	)
	prometheus.RecordTrackPublishFailures(ti.Type.String(), 1)
	if pti != nil {
		prometheus.RecordPubSubOutcome("publish", ti.Type, false, time.Since(pti.createdAt))
	}
	// later layers of this webrtc track must not claim another pending track, a new request
	// for the track clears the webrtc track id along with its other cids
	p.releasePendingTrackLocked(livekit.TrackID(ti.Sid), webrtcTrackID)
	return true
}

// must be called with pendingTracksLock held
func (p *ParticipantImpl) addReleasedTrackCidsLocked(cids []string) {
	cids = slices.DeleteFunc(cids, func(cid string) bool { return cid == "" })
	slices.Sort(cids)
	cids = slices.Compact(cids)
	if len(cids) == 0 {
		return
	}
	p.releasedTrackCids = append(p.releasedTrackCids, cids)
	if len(p.releasedTrackCids) > cMaxReleasedTracks {
		p.releasedTrackCids = p.releasedTrackCids[1:]
	}
}

// must be called with pendingTracksLock held
func (p *ParticipantImpl) isReleasedTrackCidLocked(cid string) bool {
	for _, cids := range p.releasedTrackCids {
		if slices.Contains(cids, cid) {
			return true
		}
	}
	return false
}

// clearReleasedTrackCidsLocked drops every released track that shares a client id with
// this request. A client re-adding a released track intends to publish on it again, so all
// of its ids are cleared, including an SDP id a reused transceiver keeps.
// Must be called with pendingTracksLock held.
func (p *ParticipantImpl) clearReleasedTrackCidsLocked(req *livekit.AddTrackRequest) {
	p.releasedTrackCids = slices.DeleteFunc(p.releasedTrackCids, func(cids []string) bool {
		if slices.Contains(cids, req.Cid) {
			return true
		}
		for _, sc := range req.SimulcastCodecs {
			if sc.Cid != "" && slices.Contains(cids, sc.Cid) {
				return true
			}
		}
		return false
	})
}

func (p *ParticipantImpl) addPendingTrack(req *livekit.AddTrackRequest) *livekit.TrackInfo {
	// spatial layer, rid and ssrcs are set by the server from SDP/RTP, never taken from the client
	clearServerOwnedFields := func(layers []*livekit.VideoLayer) {
		for _, layer := range layers {
			layer.SpatialLayer, layer.Rid, layer.Ssrc, layer.RepairSsrc = 0, "", 0, 0
		}
	}
	clearServerOwnedFields(req.Layers)
	for _, codec := range req.SimulcastCodecs {
		clearServerOwnedFields(codec.Layers)
	}

	p.pendingTracksLock.Lock()
	if req.Sid != "" {
		track := p.GetPublishedTrack(livekit.TrackID(req.Sid))
		if track == nil {
			p.pubLogger.Infow("could not find existing track for multi-codec simulcast", "trackID", req.Sid)
			p.sendRequestResponse(&livekit.RequestResponse{
				Reason: livekit.RequestResponse_NOT_FOUND,
				Request: &livekit.RequestResponse_AddTrack{
					AddTrack: proto.CloneOf(req),
				},
			})
			p.pendingTracksLock.Unlock()
			return nil
		}

		track.(*MediaTrack).UpdateCodecInfo(req.SimulcastCodecs)
		ti := track.ToProto()
		p.pendingTracksLock.Unlock()
		return ti
	}

	if len(p.pendingTracks) >= cMaxPendingTracks && p.supervisor != nil {
		// a client can abandon a publish without any signal the server acts on,
		// so before rejecting, release pending tracks the supervisor reports as timed out
		for _, trackID := range p.supervisor.TimedOutPublications() {
			p.releasePendingTrackLocked(trackID)
		}
	}

	if len(p.pendingTracks) >= cMaxPendingTracks {
		p.pubLogger.Infow("too many pending tracks, rejecting new track", "numPendingTracks", len(p.pendingTracks))
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason:  livekit.RequestResponse_LIMIT_EXCEEDED,
			Message: fmt.Sprintf("too many pending tracks, rejecting new track, numPendingTracks: %d", len(p.pendingTracks)),
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})
		p.pendingTracksLock.Unlock()
		return nil
	}

	p.clearReleasedTrackCidsLocked(req)

	backupCodecPolicy := req.BackupCodecPolicy

	// enable simulcast codec for audio by default
	if (backupCodecPolicy != livekit.BackupCodecPolicy_REGRESSION && req.Type == livekit.TrackType_AUDIO) ||
		(backupCodecPolicy != livekit.BackupCodecPolicy_SIMULCAST && p.params.DisableCodecRegression) {
		backupCodecPolicy = livekit.BackupCodecPolicy_SIMULCAST
	}

	cloneLayers := func(layers []*livekit.VideoLayer) []*livekit.VideoLayer {
		if len(layers) == 0 {
			return nil
		}

		clonedLayers := make([]*livekit.VideoLayer, 0, len(layers))
		for _, l := range layers {
			clonedLayers = append(clonedLayers, proto.CloneOf(l))
		}
		slices.SortFunc(clonedLayers, func(i, j *livekit.VideoLayer) int {
			return int(i.Quality) - int(j.Quality)
		})
		return clonedLayers
	}

	ti := &livekit.TrackInfo{
		Type:                  req.Type,
		Name:                  req.Name,
		Width:                 req.Width,
		Height:                req.Height,
		Muted:                 req.Muted,
		DisableDtx:            req.DisableDtx,
		Source:                req.Source,
		Layers:                cloneLayers(req.Layers),
		DisableRed:            req.DisableRed,
		Stereo:                req.Stereo,
		Encryption:            req.Encryption,
		Stream:                req.Stream,
		BackupCodecPolicy:     backupCodecPolicy,
		AudioFeatures:         sutils.DedupeSlice(req.AudioFeatures),
		PacketTrailerFeatures: sutils.DedupeSlice(req.PacketTrailerFeatures),
	}
	if req.Stereo && !slices.Contains(ti.AudioFeatures, livekit.AudioTrackFeature_TF_STEREO) {
		ti.AudioFeatures = append(ti.AudioFeatures, livekit.AudioTrackFeature_TF_STEREO)
	}
	if req.DisableDtx && !slices.Contains(ti.AudioFeatures, livekit.AudioTrackFeature_TF_NO_DTX) {
		ti.AudioFeatures = append(ti.AudioFeatures, livekit.AudioTrackFeature_TF_NO_DTX)
	}
	if ti.Stream == "" {
		ti.Stream = StreamFromTrackSource(ti.Source)
	}
	p.setTrackID(req.Cid, ti)

	if len(req.SimulcastCodecs) == 0 {
		// clients not supporting simulcast codecs, synthesise a codec
		videoLayerMode := livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM
		if p.params.ClientInfo.isOBS() {
			videoLayerMode = livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM_INCOMPLETE_RTCP_SR
		}
		ti.Codecs = append(ti.Codecs, &livekit.SimulcastCodecInfo{
			Cid:            req.Cid,
			Layers:         cloneLayers(req.Layers),
			VideoLayerMode: videoLayerMode,
		})
	} else {
		seenCodecs := make(map[string]struct{})
		for _, codec := range req.SimulcastCodecs {
			if codec.Codec == "" {
				p.pubLogger.Warnw(
					"simulcast codec without mime type", nil,
					"trackID", ti.Sid,
					"track", logger.ProtoWithLimit(ti, limits.MaxLoggedProtoBytes),
					"addTrackRequest", logger.ProtoWithLimit(req, limits.MaxLoggedProtoBytes),
				)
			}

			mimeType := codec.Codec
			videoLayerMode := codec.VideoLayerMode
			switch req.Type {
			case livekit.TrackType_VIDEO:
				if !mime.IsMimeTypeStringVideo(mimeType) {
					mimeType = mime.MimeTypePrefixVideo + mimeType
				}
				if !IsCodecEnabled(p.enabledPublishCodecs, webrtc.RTPCodecCapability{MimeType: mimeType}) {
					altCodec := selectAlternativeVideoCodec(p.enabledPublishCodecs)
					p.pubLogger.Infow(
						"falling back to alternative video codec",
						"codec", mimeType,
						"altCodec", altCodec,
						"enabledPublishCodecs", logger.ProtoSlice(p.enabledPublishCodecs),
						"trackID", ti.Sid,
					)
					// select an alternative MIME type that's generally supported
					mimeType = altCodec
				}
				serverVideoLayerMode := livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM
				if mime.IsMimeTypeStringSVCCapable(mimeType) {
					serverVideoLayerMode = livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM
				} else if p.params.ClientInfo.isOBS() {
					serverVideoLayerMode = livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM_INCOMPLETE_RTCP_SR
				}
				if videoLayerMode == livekit.VideoLayer_MODE_UNUSED {
					videoLayerMode = serverVideoLayerMode
				} else if videoLayerMode != serverVideoLayerMode {
					p.pubLogger.Warnw(
						"client video layer mode differs from server determined mode, using client mode", nil,
						"codec", mimeType,
						"clientVideoLayerMode", videoLayerMode,
						"serverVideoLayerMode", serverVideoLayerMode,
						"trackID", ti.Sid,
					)
				}

			case livekit.TrackType_AUDIO:
				if !mime.IsMimeTypeStringAudio(mimeType) {
					mimeType = mime.MimeTypePrefixAudio + mimeType
				}
				if !IsCodecEnabled(p.enabledPublishCodecs, webrtc.RTPCodecCapability{MimeType: mimeType}) {
					altCodec := selectAlternativeAudioCodec(p.enabledPublishCodecs)
					p.pubLogger.Infow(
						"falling back to alternative audio codec",
						"codec", mimeType,
						"altCodec", altCodec,
						"enabledPublishCodecs", logger.ProtoSlice(p.enabledPublishCodecs),
						"trackID", ti.Sid,
					)
					// select an alternative MIME type that's generally supported
					mimeType = altCodec
				}
			}

			if _, ok := seenCodecs[mimeType]; ok || mimeType == "" {
				continue
			}
			seenCodecs[mimeType] = struct{}{}

			ti.Codecs = append(ti.Codecs, &livekit.SimulcastCodecInfo{
				MimeType:       mimeType,
				Cid:            codec.Cid,
				VideoLayerMode: videoLayerMode,
			})
		}

		// set up layers with codec specific layers,
		// fall back to common layers if codec specific layer is not available
		for idx, codec := range ti.Codecs {
			found := false
			for _, simulcastCodec := range req.SimulcastCodecs {
				if mime.GetMimeTypeCodec(codec.MimeType) != mime.NormalizeMimeTypeCodec(simulcastCodec.Codec) {
					continue
				}

				if len(simulcastCodec.Layers) != 0 {
					codec.Layers = cloneLayers(simulcastCodec.Layers)
				} else {
					codec.Layers = cloneLayers(req.Layers)
				}
				found = true
				break
			}

			if !found {
				// could happen if an alternate codec is selected and that is not in the simulcast codecs list
				codec.Layers = cloneLayers(req.Layers)
			}

			// populate simulcast flag for compatibility, true if primary codec is not SVC and has multiple layers
			if idx == 0 && codec.VideoLayerMode != livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM && len(codec.Layers) > 1 {
				ti.Simulcast = true
			}
		}
	}

	if p.getPublishedTrackBySignalCid(req.Cid) != nil || p.getPublishedTrackBySdpCid(req.Cid) != nil || p.pendingTracks[req.Cid] != nil {
		if p.pendingTracks[req.Cid] == nil {
			pti := &pendingTrackInfo{
				trackInfos: []*livekit.TrackInfo{ti},
				createdAt:  time.Now(),
				queued:     true,
			}
			if ti.Type == livekit.TrackType_VIDEO {
				pti.sdpRids = buffer.DefaultVideoLayersRid // could get updated from SDP
			}
			p.pendingTracks[req.Cid] = pti
		} else {
			if len(p.pendingTracks[req.Cid].trackInfos) >= cMaxPendingQueuedTracks {
				p.pubLogger.Infow("too many pending queued tracks, rejecting new track", "trackID", ti.Sid, "numPendingTracksQueued", len(p.pendingTracks[req.Cid].trackInfos))
				p.sendRequestResponse(&livekit.RequestResponse{
					Reason:  livekit.RequestResponse_LIMIT_EXCEEDED,
					Message: fmt.Sprintf("too many pending queued tracks, rejecting new track, numPendingTracksQueued: %d", len(p.pendingTracks[req.Cid].trackInfos)),
					Request: &livekit.RequestResponse_AddTrack{
						AddTrack: proto.CloneOf(req),
					},
				})
				p.pendingTracksLock.Unlock()
				return nil
			}

			p.pendingTracks[req.Cid].trackInfos = append(p.pendingTracks[req.Cid].trackInfos, ti)
		}
		p.pubLogger.Infow(
			"pending track queued",
			"trackID", ti.Sid,
			"request", logger.Proto(req),
			"pendingTrack", p.pendingTracks[req.Cid],
		)
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason: livekit.RequestResponse_QUEUED,
			Request: &livekit.RequestResponse_AddTrack{
				AddTrack: proto.CloneOf(req),
			},
		})

		if p.supervisor != nil {
			p.supervisor.AddPublication(livekit.TrackID(ti.Sid))
			p.supervisor.SetPublicationMute(livekit.TrackID(ti.Sid), ti.Muted)
		}
		p.pendingTracksLock.Unlock()

		p.GetTelemetryListener().OnTrackPublishRequested(p.ID(), p.Identity(), proto.CloneOf(ti), true)
		return nil
	}

	pti := &pendingTrackInfo{
		trackInfos: []*livekit.TrackInfo{ti},
		createdAt:  time.Now(),
	}
	if ti.Type == livekit.TrackType_VIDEO {
		pti.sdpRids = buffer.DefaultVideoLayersRid // could get updated from SDP
	}
	p.pendingTracks[req.Cid] = pti
	p.pubLogger.Debugw(
		"pending track added",
		"trackID", ti.Sid,
		"request", logger.Proto(req),
		"pendingTrack", p.pendingTracks[req.Cid],
	)

	if p.supervisor != nil {
		p.supervisor.AddPublication(livekit.TrackID(ti.Sid))
		p.supervisor.SetPublicationMute(livekit.TrackID(ti.Sid), ti.Muted)
	}
	p.pendingTracksLock.Unlock()

	p.GetTelemetryListener().OnTrackPublishRequested(p.ID(), p.Identity(), proto.CloneOf(ti), true)
	return ti
}

func (p *ParticipantImpl) GetPendingTrack(trackID livekit.TrackID) *livekit.TrackInfo {
	p.pendingTracksLock.RLock()
	defer p.pendingTracksLock.RUnlock()

	for _, t := range p.pendingTracks {
		if livekit.TrackID(t.trackInfos[0].Sid) == trackID {
			return t.trackInfos[0]
		}
	}

	return nil
}

func (p *ParticipantImpl) HasICEConnected() bool {
	return p.TransportManager.HasSubscriberICEEverConnected() || p.TransportManager.HasPublisherICEEverConnected()
}

func (p *ParticipantImpl) HasConnected() bool {
	return p.TransportManager.HasSubscriberEverConnected() || p.TransportManager.HasPublisherEverConnected()
}

func (p *ParticipantImpl) SetTrackMuted(mute *livekit.MuteTrackRequest, fromAdmin bool) *livekit.TrackInfo {
	// when request is coming from admin, send message to current participant
	if fromAdmin {
		p.sendTrackMuted(livekit.TrackID(mute.Sid), mute.Muted)
	}

	return p.setTrackMuted(mute, fromAdmin)
}

func (p *ParticipantImpl) setTrackMuted(mute *livekit.MuteTrackRequest, fromAdmin bool) *livekit.TrackInfo {
	trackID := livekit.TrackID(mute.Sid)
	p.dirty.Store(true)
	if p.supervisor != nil {
		p.supervisor.SetPublicationMute(trackID, mute.Muted)
	}

	var trackInfo *livekit.TrackInfo
	changed := false
	p.pendingTracksLock.Lock()
	// update mute status in any pending/queued add track requests too
	for _, pti := range p.pendingTracks {
		for i, ti := range pti.trackInfos {
			if livekit.TrackID(ti.Sid) == trackID {
				ti = proto.CloneOf(ti)
				changed = changed || ti.Muted != mute.Muted
				ti.Muted = mute.Muted
				pti.trackInfos[i] = ti
				if trackInfo == nil {
					// callers marshal it unlocked, and updateRidsFromSDP writes the stored one in place
					trackInfo = proto.CloneOf(ti)
				}
			}
		}
	}
	p.pendingTracksLock.Unlock()

	// after the pending pass, so a publish that moves the track in between is still found
	if track, muteChanged := p.UpTrackManager.SetPublishedTrackMuted(trackID, mute.Muted); track != nil {
		trackInfo = track.ToProto()
		changed = changed || muteChanged
	}

	if trackInfo != nil && changed {
		if mute.Muted {
			p.GetTelemetryListener().OnTrackMuted(p.ID(), trackInfo)
		} else {
			p.GetTelemetryListener().OnTrackUnmuted(p.ID(), trackInfo)
		}
	}

	if trackInfo == nil && !fromAdmin {
		p.sendRequestResponse(&livekit.RequestResponse{
			Reason: livekit.RequestResponse_NOT_FOUND,
			Request: &livekit.RequestResponse_Mute{
				Mute: proto.CloneOf(mute),
			},
		})
	}

	return trackInfo
}

func (p *ParticipantImpl) mediaTrackReceived(
	track sfu.TrackRemote,
	rtpReceiver *webrtc.RTPReceiver,
) (*MediaTrack, bool, bool, buffer.VideoLayersRid) {
	if !validMediaTrackCodec(track.Kind(), rtpReceiver.GetParameters(), track.Codec()) {
		p.pubLogger.Warnw(
			"media track codec not negotiated for its kind", nil,
			"kind", track.Kind().String(),
			"trackID", track.ID(),
			"mime", track.Codec().MimeType,
			"payloadType", track.Codec().PayloadType,
		)
		return nil, false, false, buffer.VideoLayersRid{}
	}
	p.pendingTracksLock.Lock()

	mid := p.TransportManager.GetPublisherMid(rtpReceiver)
	p.pubLogger.Debugw(
		"media track received",
		"kind", track.Kind().String(),
		"trackID", track.ID(),
		"rid", track.RID(),
		"ssrc", track.SSRC(),
		"rtxSsrc", track.RtxSSRC(),
		"mime", mime.NormalizeMimeType(track.Codec().MimeType),
		"mid", mid,
	)
	if mid == "" {
		p.pendingRemoteTracks = append(
			p.pendingRemoteTracks,
			&pendingRemoteTrack{track: track.RTCTrack(), receiver: rtpReceiver},
		)
		p.pendingTracksLock.Unlock()
		p.pubLogger.Warnw("could not get mid for track", nil, "trackID", track.ID())
		return nil, false, false, buffer.VideoLayersRid{}
	}

	// use existing media track to handle simulcast
	var (
		createdAt   time.Time
		isNewTrack  bool
		isMigrated  bool
		ridsFromSdp buffer.VideoLayersRid
		pubTime     time.Duration
	)
	mt, ok := p.getPublishedTrackBySdpCid(track.ID()).(*MediaTrack)
	if ok && mt.Kind() != ToProtoTrackKind(track.Kind()) {
		p.pendingTracksLock.Unlock()
		p.pubLogger.Warnw(
			"media kind does not match published track", nil,
			"trackID", mt.ID(),
			"kind", track.Kind().String(),
		)
		return nil, false, false, buffer.VideoLayersRid{}
	}
	if !ok {
		if p.isReleasedTrackCidLocked(track.ID()) {
			p.pendingTracksLock.Unlock()
			p.pubLogger.Infow(
				"dropping media for a released pending track",
				"trackID", track.ID(),
				"mid", mid,
			)
			return nil, false, false, buffer.VideoLayersRid{}
		}

		var (
			signalCid string
			ti        *livekit.TrackInfo
		)
		signalCid, ti, ridsFromSdp, isMigrated, createdAt = p.getPendingTrack(track.ID(), ToProtoTrackKind(track.Kind()), true)
		if ti == nil {
			p.pendingRemoteTracks = append(
				p.pendingRemoteTracks,
				&pendingRemoteTrack{track: track.RTCTrack(), receiver: rtpReceiver},
			)
			p.pendingTracksLock.Unlock()
			return nil, false, false, ridsFromSdp
		}

		// check if the migrated track has correct codec
		if isMigrated && len(ti.Codecs) > 0 {
			parameters := rtpReceiver.GetParameters()
			var codecFound int
			for _, c := range ti.Codecs {
				for _, nc := range parameters.Codecs {
					if mime.IsMimeTypeStringEqual(nc.MimeType, c.MimeType) {
						codecFound++
						break
					}
				}
			}
			if codecFound != len(ti.Codecs) {
				p.pubLogger.Warnw(
					"migrated track codec mismatched", nil,
					"trackID", ti.Sid,
					"track", logger.Proto(ti),
					"webrtcCodec", parameters,
					"codecFound", codecFound,
					"codecCount", len(ti.Codecs),
				)
				p.pendingTracksLock.Unlock()
				p.IssueFullReconnect(types.ParticipantCloseReasonMigrateCodecMismatch)
				return nil, false, false, ridsFromSdp
			}
		}

		if !isMigrated && p.releasePendingTrackOnUnknownCodecLocked(signalCid, ti, track.ID(), track.Codec().MimeType) {
			p.pendingTracksLock.Unlock()
			return nil, false, false, ridsFromSdp
		}

		ti.MimeType = track.Codec().MimeType
		// set mime_type for tracks that the AddTrackRequest do not have simulcast_codecs set
		if len(ti.Codecs) == 1 && ti.Codecs[0].MimeType == "" {
			ti.Codecs[0].MimeType = track.Codec().MimeType
		}
		if utils.TimedVersionFromProto(ti.Version).IsZero() {
			// only assign version on a fresh publish, i. e. avoid updating version in scenarios like migration
			ti.Version = p.params.VersionGenerator.Next().ToProto()
		}

		mimeType := mime.NormalizeMimeType(ti.MimeType)
		for _, layer := range ti.Layers {
			layer.SpatialLayer = buffer.VideoQualityToSpatialLayer(mimeType, layer.Quality, ti)
			layer.Rid = buffer.VideoQualityToRid(mimeType, layer.Quality, ti, ridsFromSdp)
		}

		mt = p.addMediaTrack(signalCid, ti)
		isNewTrack = true
	}

	// a track might have been set up in migrate-in path and won't show up as a new track here,
	// so we need to check if it's migrated and published separately
	if !isMigrated {
		if isMigrated = mt.Migrated(); isMigrated {
			if migratedInAt := p.migratedInAt.Load(); migratedInAt != nil {
				createdAt = *migratedInAt
			}
		}
	}
	if !isNewTrack {
		isNewTrack = !mt.Published()
	}
	mt.SetPublished(true)

	if isNewTrack {
		// if the addTrackRequest is sent before publisher peer connection is established, then it means the client tries to publish
		// before fully connected, in this case we only record the time when publisher peer connection is established since
		// we want this metric to represent the time cost by publishing.
		if connectedAt := p.TransportManager.PublisherFirstConnectedAt(); !connectedAt.IsZero() && createdAt.Before(connectedAt) {
			createdAt = connectedAt
		}
		pubTime = time.Since(createdAt)
		p.dirty.Store(true)
	}
	p.pendingTracksLock.Unlock()

	_, isReceiverAdded := mt.AddReceiver(rtpReceiver, track, mid)
	if isNewTrack && !isReceiverAdded {
		p.removeUnboundTrack(mt, isMigrated)
		return nil, false, false, buffer.VideoLayersRid{}
	}

	if isNewTrack {
		go func() {
			// TODO: remove this after we know where the high delay is coming from
			if pubTime > 3*time.Second {
				p.pubLogger.Infow(
					"track published with high delay",
					"trackID", mt.ID(),
					"track", logger.Proto(mt.ToProto()),
					"cost", pubTime.Milliseconds(),
					"rid", track.RID(),
					"mime", track.Codec().MimeType,
					"isMigrated", isMigrated,
				)
			} else {
				p.pubLogger.Debugw(
					"track published",
					"trackID", mt.ID(),
					"track", logger.Proto(mt.ToProto()),
					"cost", pubTime.Milliseconds(),
					"isMigrated", isMigrated,
				)
			}

			prometheus.RecordPublishTime(
				p.params.Country,
				mt.Source(),
				mt.Kind(),
				pubTime,
				p.GetClientInfo().GetSdk(),
				p.Kind(),
			)
			prometheus.RecordPubSubOutcome("publish", mt.Kind(), true, pubTime)

			p.handleTrackPublished(mt, isMigrated, false)
		}()
	}

	return mt, isNewTrack, isReceiverAdded, ridsFromSdp
}

func (p *ParticipantImpl) addMigratedTrack(cid string, ti *livekit.TrackInfo) *MediaTrack {
	p.pubLogger.Infow("add migrated track", "cid", cid, "trackID", ti.Sid, "track", logger.Proto(ti))
	rtpReceiver := p.TransportManager.GetPublisherRTPReceiver(ti.Mid)
	if rtpReceiver == nil {
		p.pubLogger.Errorw(
			"could not find receiver for migrated track", nil,
			"trackID", ti.Sid,
			"mid", ti.Mid,
		)
		return nil
	}

	// check if the migrated track has correct codec
	if len(ti.Codecs) > 0 {
		parameters := rtpReceiver.GetParameters()
		var codecFound int
		for _, c := range ti.Codecs {
			for _, nc := range parameters.Codecs {
				if mime.IsMimeTypeStringEqual(nc.MimeType, c.MimeType) {
					codecFound++
					break
				}
			}
		}
		if codecFound != len(ti.Codecs) {
			p.pubLogger.Warnw(
				"migrated track codec mismatched", nil,
				"trackID", ti.Sid,
				"track", logger.Proto(ti),
				"webrtcCodec", parameters,
				"codecFound", codecFound,
				"codecCount", len(ti.Codecs),
			)
			return nil
		}
	}

	mt := p.addMediaTrack(cid, ti)
	mt.SetMigrated(true)

	potentialCodecs := make([]webrtc.RTPCodecParameters, 0, len(ti.Codecs))
	parameters := rtpReceiver.GetParameters()
	for _, c := range ti.Codecs {
		for _, nc := range parameters.Codecs {
			if mime.IsMimeTypeStringEqual(nc.MimeType, c.MimeType) {
				potentialCodecs = append(potentialCodecs, nc)
				break
			}
		}
	}
	// check for mime_type for tracks that do not have simulcast_codecs set
	if ti.MimeType != "" {
		for _, nc := range parameters.Codecs {
			if mime.IsMimeTypeStringEqual(nc.MimeType, ti.MimeType) {
				alreadyAdded := false
				for _, pc := range potentialCodecs {
					if mime.IsMimeTypeStringEqual(pc.MimeType, ti.MimeType) {
						alreadyAdded = true
						break
					}
				}
				if !alreadyAdded {
					potentialCodecs = append(potentialCodecs, nc)
				}
				break
			}
		}
	}
	mt.SetPotentialCodecs(potentialCodecs, parameters.HeaderExtensions)

	for _, codec := range ti.Codecs {
		for ssrc, info := range p.params.SimTracks {
			if info.Mid == codec.Mid && !info.IsRepairStream {
				mt.SetLayerSsrcsForRid(mime.NormalizeMimeType(codec.MimeType), info.StreamID, ssrc, info.RepairSSRC)
			}
		}
	}

	return mt
}

func (p *ParticipantImpl) addMediaTrack(signalCid string, ti *livekit.TrackInfo) *MediaTrack {
	mt := NewMediaTrack(MediaTrackParams{
		ParticipantID:          p.ID,
		ParticipantIdentity:    p.params.Identity,
		ParticipantVersion:     p.version.Load(),
		ParticipantCountry:     p.params.Country,
		ParticipantKind:        p.Kind(),
		ParticipantKindDetails: p.KindDetails(),
		BufferFactory:          p.params.Config.BufferFactory,
		ReceiverConfig:         p.params.Config.Receiver,
		AudioConfig:            p.params.AudioConfig,
		VideoConfig:            p.params.VideoConfig,
		TelemetryListener:      p.GetTelemetryListener,
		Logger:                 LoggerWithTrack(p.pubLogger, livekit.TrackID(ti.Sid), false),
		Reporter:               p.params.Reporter.WithTrack(ti.Sid),
		SubscriberConfig:       p.params.Config.Subscriber,
		PLIThrottleConfig:      p.params.PLIThrottleConfig,
		SimTracks:              p.params.SimTracks,
		OnRTCP:                 p.postRtcp,
		ForwardStats:           p.params.ForwardStats,
		OnTrackEverSubscribed:  p.sendTrackHasBeenSubscribed,
		ShouldRegressCodec: func() bool {
			return p.helper().ShouldRegressCodec()
		},
		PreferVideoSizeFromMedia:         p.params.PreferVideoSizeFromMedia,
		EnableRTPStreamRestartDetection:  p.params.EnableRTPStreamRestartDetection,
		UpdateTrackInfoByVideoSizeChange: p.params.UseOneShotSignallingMode || ti.Source == livekit.TrackSource_SCREEN_SHARE,
		ForceBackupCodecPolicySimulcast:  p.params.ForceBackupCodecPolicySimulcast,
		MediaBatchIOEnabled:              p.params.MediaBatchIOEnabled,
		OnSubscribedMaxQualityChange:     p.onSubscribedMaxQualityChange,
		OnSubscribedAudioCodecChange:     p.onSubscribedAudioCodecChange,
	}, ti)

	// add to published and clean up pending
	if p.supervisor != nil {
		p.supervisor.SetPublishedTrack(livekit.TrackID(ti.Sid), mt)
	}
	p.UpTrackManager.AddPublishedTrack(mt)

	pti := p.pendingTracks[signalCid]
	if pti != nil {
		if p.pendingPublishingTracks[livekit.TrackID(ti.Sid)] != nil {
			p.pubLogger.Infow("unexpected pending publish track", "trackID", ti.Sid)
		}
		p.pendingPublishingTracks[livekit.TrackID(ti.Sid)] = &pendingTrackInfo{
			trackInfos: []*livekit.TrackInfo{pti.trackInfos[0]},
			migrated:   pti.migrated,
		}
	}

	p.pendingTracks[signalCid].trackInfos = p.pendingTracks[signalCid].trackInfos[1:]
	if len(p.pendingTracks[signalCid].trackInfos) == 0 {
		delete(p.pendingTracks, signalCid)
	} else {
		p.pendingTracks[signalCid].queued = true
		p.pendingTracks[signalCid].createdAt = time.Now()
	}

	trackID := livekit.TrackID(ti.Sid)
	mt.AddOnClose(func(isExpectedToResume bool) {
		if p.supervisor != nil {
			p.supervisor.ClearPublishedTrack(trackID, mt)
		}

		p.GetTelemetryListener().OnTrackUnpublished(
			p.ID(),
			p.Identity(),
			mt.ToProto(),
			mt.Published(),
			// a track that is neither published here nor migrated in was never announced
			!isExpectedToResume && (mt.Published() || mt.Migrated()),
		)

		p.pendingTracksLock.Lock()
		// a replacement queued behind any cid of this track waits till no open track holds that cid,
		// this close may be an older track's
		for cid, pti := range p.pendingTracks {
			if pti.queued && (cid == signalCid || mt.HasSdpCid(cid)) &&
				p.getPublishedTrackBySignalCid(cid) == nil && p.getPublishedTrackBySdpCid(cid) == nil {
				p.sendTrackPublished(cid, pti.trackInfos[0])
				pti.queued = false
			}
		}
		p.pendingTracksLock.Unlock()
		p.handlePendingRemoteTracks()

		p.dirty.Store(true)

		p.pubLogger.Debugw(
			"track unpublished",
			"trackID", ti.Sid,
			"expectedToResume", isExpectedToResume,
			"track", logger.Proto(ti),
		)
		p.listener().OnTrackUnpublished(p, mt)
	})

	return mt
}

// removeUnboundTrack removes a new track whose first receiver could not bind. This node did
// not announce the track, so it is marked unpublished before it closes: the close handler
// then does not count it as published here, and sends track_unpublished only for a
// migrated track, which the previous node announced. The publisher was told that the track
// was published, so it is told that the track is removed.
func (p *ParticipantImpl) removeUnboundTrack(mt *MediaTrack, isMigrated bool) {
	p.pubLogger.Warnw(
		"removing track, receiver could not bind", nil,
		"trackID", mt.ID(),
		"isMigrated", isMigrated,
	)

	p.pendingTracksLock.Lock()
	mt.SetPublished(false)
	mt.SetMigrated(isMigrated)
	delete(p.pendingPublishingTracks, mt.ID())
	p.pendingTracksLock.Unlock()

	// Notify before closing, which can acknowledge a queued replacement with the same SID.
	if p.ProtocolVersion().SupportsUnpublish() {
		p.sendTrackUnpublished(mt.ID())
	} else {
		p.sendTrackMuted(mt.ID(), true)
	}
	p.RemovePublishedTrack(mt, false)
}

func (p *ParticipantImpl) handleTrackPublished(track types.MediaTrack, isMigrated bool, isSynthetic bool) {
	p.listener().OnTrackPublished(p, track)

	if !isSynthetic {
		// send webhook after callbacks are complete, persistence and state handling happens
		// in `onTrackPublished` cb
		p.GetTelemetryListener().OnTrackPublished(
			p.ID(),
			p.Identity(),
			track.ToProto(),
			!isMigrated,
		)
	}

	p.pendingTracksLock.Lock()
	delete(p.pendingPublishingTracks, track.ID())
	p.pendingTracksLock.Unlock()
}

func (p *ParticipantImpl) hasPendingMigratedTrack() bool {
	p.pendingTracksLock.RLock()
	defer p.pendingTracksLock.RUnlock()

	for _, t := range p.pendingTracks {
		if t.migrated {
			return true
		}
	}

	for _, t := range p.pendingPublishingTracks {
		if t.migrated {
			return true
		}
	}

	return false
}

func (p *ParticipantImpl) onUpTrackManagerClose() {
	p.pubRTCPQueue.Stop()
}

func (p *ParticipantImpl) getPendingTrack(clientId string, kind livekit.TrackType, skipQueued bool) (string, *livekit.TrackInfo, buffer.VideoLayersRid, bool, time.Time) {
	signalCid := clientId
	if p.isReleasedTrackCidLocked(clientId) {
		// do not fall back to matching by type, it would hand this to another pending track
		return signalCid, nil, buffer.VideoLayersRid{}, false, time.Time{}
	}

	pendingInfo := p.pendingTracks[clientId]
	if pendingInfo == nil {
	track_loop:
		for cid, pti := range p.pendingTracks {
			ti := pti.trackInfos[0]
			for _, c := range ti.Codecs {
				if c.Cid == clientId {
					pendingInfo = pti
					signalCid = cid
					break track_loop
				}
			}
		}

		if pendingInfo == nil {
			//
			// If no match on client id, find first one matching type
			// as MediaStreamTrack can change client id when transceiver
			// is added to peer connection.
			//
			for cid, pti := range p.pendingTracks {
				ti := pti.trackInfos[0]
				if ti.Type == kind {
					pendingInfo = pti
					signalCid = cid
					break
				}
			}
		}
	}

	// if still not found, we are done
	if pendingInfo == nil || pendingInfo.trackInfos[0].Type != kind || (skipQueued && pendingInfo.queued) {
		return signalCid, nil, buffer.VideoLayersRid{}, false, time.Time{}
	}

	return signalCid, proto.CloneOf(pendingInfo.trackInfos[0]), pendingInfo.sdpRids, pendingInfo.migrated, pendingInfo.createdAt
}

func (p *ParticipantImpl) getPendingTrackPrimaryBySdpCid(sdpCid string) *pendingTrackInfo {
	for _, pti := range p.pendingTracks {
		ti := pti.trackInfos[0]
		if len(ti.Codecs) == 0 {
			continue
		}
		if ti.Codecs[0].Cid == sdpCid || ti.Codecs[0].SdpCid == sdpCid {
			return pti
		}
	}

	return nil
}

// setTrackID either generates a new TrackID for an AddTrackRequest
func (p *ParticipantImpl) setTrackID(cid string, info *livekit.TrackInfo) {
	var trackID string
	// if already pending, use the same SID
	// it is possible to have multiple AddTrackRequests for the same track
	if pti := p.pendingTracks[cid]; pti != nil {
		trackID = pti.trackInfos[0].Sid
	}

	// otherwise generate
	if trackID == "" {
		trackPrefix := utils.TrackPrefix
		switch info.Type {
		case livekit.TrackType_VIDEO:
			trackPrefix += "V"
		case livekit.TrackType_AUDIO:
			trackPrefix += "A"
		}

		switch info.Source {
		case livekit.TrackSource_CAMERA:
			trackPrefix += "C"
		case livekit.TrackSource_MICROPHONE:
			trackPrefix += "M"
		case livekit.TrackSource_SCREEN_SHARE:
			trackPrefix += "S"
		case livekit.TrackSource_SCREEN_SHARE_AUDIO:
			trackPrefix += "s"
		}
		trackID = guid.New(trackPrefix)
	}
	info.Sid = trackID
}

// a track whose receiver closed stays published while its subscribers flush, a republish of its cid must not land on it
func (p *ParticipantImpl) getPublishedTrackBySignalCid(clientId string) types.MediaTrack {
	for _, publishedTrack := range p.GetPublishedTracks() {
		if publishedTrack.IsOpen() && publishedTrack.(types.LocalMediaTrack).HasSignalCid(clientId) {
			p.pubLogger.Debugw("found track by signal cid", "signalCid", clientId, "trackID", publishedTrack.ID())
			return publishedTrack
		}
	}

	return nil
}

func (p *ParticipantImpl) getPublishedTrackBySdpCid(clientId string) types.MediaTrack {
	for _, publishedTrack := range p.GetPublishedTracks() {
		if publishedTrack.IsOpen() && publishedTrack.(types.LocalMediaTrack).HasSdpCid(clientId) {
			p.pubLogger.Debugw("found track by SDP cid", "sdpCid", clientId, "trackID", publishedTrack.ID())
			return publishedTrack
		}
	}

	return nil
}

// The move from pending to published in mediaTrackReceived happens under this lock, so holding it
// across both lookups keeps a moving track from being missed by both.
func (p *ParticipantImpl) getTrackInfoBySdpCid(sdpCid string, kind livekit.TrackType) *livekit.TrackInfo {
	p.pendingTracksLock.RLock()
	defer p.pendingTracksLock.RUnlock()

	if mt := p.getPublishedTrackBySdpCid(sdpCid); mt != nil {
		return mt.ToProto()
	}
	_, ti, _, _, _ := p.getPendingTrack(sdpCid, kind, false)
	return ti
}

func (p *ParticipantImpl) DebugInfo() map[string]any {
	info := map[string]any{
		"ID":    p.ID(),
		"State": p.State().String(),
	}

	pendingTrackInfo := make(map[string]any)
	p.pendingTracksLock.RLock()
	for clientID, pti := range p.pendingTracks {
		var trackInfos []string
		for _, ti := range pti.trackInfos {
			trackInfos = append(trackInfos, ti.String())
		}

		pendingTrackInfo[clientID] = map[string]any{
			"TrackInfos": trackInfos,
			"Migrated":   pti.migrated,
		}
	}
	p.pendingTracksLock.RUnlock()
	info["PendingTracks"] = pendingTrackInfo

	info["UpTrackManager"] = p.UpTrackManager.DebugInfo()

	return info
}

func (p *ParticipantImpl) postRtcp(pkts []rtcp.Packet) {
	p.lock.RLock()
	migrationTimer := p.migrationTimer
	p.lock.RUnlock()

	// Once migration out is active, layers getting added would not be communicated to
	// where the publisher is migrating to. Without SSRC, `UnhandleSimulcastInterceptor`
	// cannot be set up on the migrating in node. Without that interceptor, simulcast
	// probing will fail.
	//
	// Clients usually send `rid` RTP header extension till they get an RTCP Receiver Report
	// from the remote side. So, by curbing RTCP when migration is active, even if a new layer
	// get published to this node, client should continue to send `rid` to the new node
	// post migration and the new node can do regular simulcast probing (without the
	// `UnhandleSimulcastInterceptor`) to fire `OnTrack` on that layer. And when the new node
	// sends RTCP Receiver Report back to the client, client will stop `rid`.
	if migrationTimer != nil {
		return
	}

	p.pubRTCPQueue.Enqueue(func(op postRtcpOp) {
		if err := op.TransportManager.WritePublisherRTCP(op.pkts); err != nil && !IsEOF(err) {
			op.pubLogger.Errorw("could not write RTCP to participant", err)
		}
	}, postRtcpOp{p, pkts})
}

func (p *ParticipantImpl) setDownTracksConnected() {
	for _, t := range p.SubscriptionManager.GetSubscribedTracks() {
		if dt := t.DownTrack(); dt != nil {
			dt.SeedState(sfu.DownTrackState{ForwarderState: p.getAndDeleteForwarderState(t.ID())})
			dt.SetConnected()
		}
	}
}

func (p *ParticipantImpl) cacheForwarderState() {
	// if migrating in, get forwarder state from migrating out node to facilitate resume
	if fs, err := p.helper().GetSubscriberForwarderState(p); err == nil && fs != nil {
		p.lock.Lock()
		p.forwarderState = fs
		p.lock.Unlock()

		for _, t := range p.SubscriptionManager.GetSubscribedTracks() {
			if dt := t.DownTrack(); dt != nil {
				dt.SeedState(sfu.DownTrackState{ForwarderState: p.getAndDeleteForwarderState(t.ID())})
			}
		}
	}
}

func (p *ParticipantImpl) getAndDeleteForwarderState(trackID livekit.TrackID) *livekit.RTPForwarderState {
	p.lock.Lock()
	fs := p.forwarderState[trackID]
	delete(p.forwarderState, trackID)
	p.lock.Unlock()

	return fs
}

func (p *ParticipantImpl) CacheDownTrack(trackID livekit.TrackID, rtpTransceiver *webrtc.RTPTransceiver, downTrack sfu.DownTrackState) {
	p.lock.Lock()
	if existing := p.cachedDownTracks[trackID]; existing != nil && existing.transceiver != rtpTransceiver {
		p.subLogger.Warnw("cached transceiver changed", nil, "trackID", trackID)
	}
	p.cachedDownTracks[trackID] = &downTrackState{transceiver: rtpTransceiver, downTrack: downTrack}
	p.subLogger.Debugw("caching downtrack", "trackID", trackID)
	p.lock.Unlock()
}

func (p *ParticipantImpl) UncacheDownTrack(rtpTransceiver *webrtc.RTPTransceiver) {
	p.lock.Lock()
	for trackID, dts := range p.cachedDownTracks {
		if dts.transceiver == rtpTransceiver {
			if dts := p.cachedDownTracks[trackID]; dts != nil {
				p.subLogger.Debugw("uncaching downtrack", "trackID", trackID)
			}
			delete(p.cachedDownTracks, trackID)
			break
		}
	}
	p.lock.Unlock()
}

func (p *ParticipantImpl) GetCachedDownTrack(trackID livekit.TrackID) (*webrtc.RTPTransceiver, sfu.DownTrackState) {
	p.lock.RLock()
	defer p.lock.RUnlock()

	if dts := p.cachedDownTracks[trackID]; dts != nil {
		return dts.transceiver, dts.downTrack
	}

	return nil, sfu.DownTrackState{}
}

func (p *ParticipantImpl) IssueFullReconnect(reason types.ParticipantCloseReason) {
	p.sendLeaveRequest(
		reason,
		false, // isExpectedToResume
		true,  // isExpectedToReconnect
		false, // sendOnlyIfSupportingLeaveRequestWithAction
	)

	scr := types.SignallingCloseReasonUnknown
	switch reason {
	case types.ParticipantCloseReasonPublicationError, types.ParticipantCloseReasonMigrateCodecMismatch:
		scr = types.SignallingCloseReasonFullReconnectPublicationError
	case types.ParticipantCloseReasonSubscriptionError:
		scr = types.SignallingCloseReasonFullReconnectSubscriptionError
	case types.ParticipantCloseReasonDataChannelError:
		scr = types.SignallingCloseReasonFullReconnectDataChannelError
	case types.ParticipantCloseReasonNegotiateFailed, types.ParticipantCloseReasonMigrationSyncStateTimeout:
		scr = types.SignallingCloseReasonFullReconnectNegotiateFailed
	}
	p.CloseSignalConnection(scr)

	// a full reconnect == client should connect back with a new session, close current one
	p.Close(false, reason, false)
}

func (p *ParticipantImpl) onPublicationError(trackID livekit.TrackID) {
	if p.params.ReconnectOnPublicationError {
		p.pubLogger.Infow("issuing full reconnect on publication error", "trackID", trackID)
		p.IssueFullReconnect(types.ParticipantCloseReasonPublicationError)
	}
}

// onSubscribedTrackCodecUnmatched tears down a subscription whose codecs the subscriber
// did not offer. The transport parks the sender before the answer, so the subscriber
// never sees the track, and this ends the subscription as a failed bind does.
func (p *ParticipantImpl) onSubscribedTrackCodecUnmatched(trackID livekit.TrackID) {
	p.SubscriptionManager.FailTrackBind(trackID, webrtc.ErrUnsupportedCodec)
}

func (p *ParticipantImpl) onSubscriptionError(trackID livekit.TrackID, fatal bool, err error) {
	signalErr := livekit.SubscriptionError_SE_UNKNOWN
	switch {
	case errors.Is(err, webrtc.ErrUnsupportedCodec):
		signalErr = livekit.SubscriptionError_SE_CODEC_UNSUPPORTED
	case errors.Is(err, ErrTrackNotFound):
		signalErr = livekit.SubscriptionError_SE_TRACK_NOTFOUND
	}

	p.sendSubscriptionResponse(trackID, signalErr)

	if p.params.ReconnectOnSubscriptionError && fatal {
		p.subLogger.Infow("issuing full reconnect on subscription error", "trackID", trackID)
		p.IssueFullReconnect(types.ParticipantCloseReasonSubscriptionError)
	}
}

func (p *ParticipantImpl) onAnyTransportNegotiationFailed() {
	// the client signals the node taking over, so no answer can arrive here
	if p.helper().IsMigratingOut(p) {
		p.params.Logger.Infow("negotiation failed while migrating out, waiting for migration")
		p.setupDisconnectTimer(disconnectCleanupDuration, disconnectMigrationWaitMax, func() {
			p.IssueFullReconnect(types.ParticipantCloseReasonNegotiateFailed)
		})
		return
	}

	if p.TransportManager.SinceLastSignal() < negotiationFailedTimeout/2 {
		p.params.Logger.Infow("negotiation failed, starting full reconnect")
	}
	p.IssueFullReconnect(types.ParticipantCloseReasonNegotiateFailed)
}

func (p *ParticipantImpl) UpdateSubscribedQuality(nodeID livekit.NodeID, trackID livekit.TrackID, maxQualities []types.SubscribedCodecQuality) error {
	track := p.GetPublishedTrack(trackID)
	if track == nil {
		p.pubLogger.Debugw("could not find track", "trackID", trackID)
		return errors.New("could not find published track")
	}

	track.(types.LocalMediaTrack).NotifySubscriberNodeMaxQuality(nodeID, maxQualities)
	return nil
}

func (p *ParticipantImpl) UpdateSubscribedAudioCodecs(nodeID livekit.NodeID, trackID livekit.TrackID, codecs []*livekit.SubscribedAudioCodec) error {
	track := p.GetPublishedTrack(trackID)
	if track == nil {
		p.pubLogger.Debugw("could not find track", "trackID", trackID)
		return errors.New("could not find published track")
	}

	track.(types.LocalMediaTrack).NotifySubscriptionNode(nodeID, codecs)
	return nil
}

func (p *ParticipantImpl) UpdateMediaLoss(nodeID livekit.NodeID, trackID livekit.TrackID, fractionalLoss uint32) error {
	track := p.GetPublishedTrack(trackID)
	if track == nil {
		p.pubLogger.Debugw("could not find track", "trackID", trackID)
		return errors.New("could not find published track")
	}

	track.(types.LocalMediaTrack).NotifySubscriberNodeMediaLoss(nodeID, uint8(fractionalLoss))
	return nil
}

func (p *ParticipantImpl) GetPlayoutDelayConfig() *livekit.PlayoutDelay {
	return p.params.PlayoutDelay
}

func (p *ParticipantImpl) SupportsSyncStreamID() bool {
	return p.ProtocolVersion().SupportsSyncStreamID() && !p.params.ClientInfo.isFirefox() && p.params.SyncStreams
}

func (p *ParticipantImpl) SupportsTransceiverReuse(mt types.MediaTrack) bool {
	// ONE-SHOT-SIGNALLING-MODE: the client cannot negotiate again, so the transceivers of its offer
	// are the only place for a subscribed track. This holds for every client, also for one that
	// does not re-use transceivers in regular signalling.
	if p.params.UseOneShotSignallingMode {
		return p.ProtocolVersion().SupportsTransceiverReuse()
	}

	if !p.params.ClientInfo.SupportsTransceiverReuse() {
		return false
	}

	return p.ProtocolVersion().SupportsTransceiverReuse() && !p.SupportsSyncStreamID() && (!mt.IsEncrypted() || !p.params.DisableTransceiverReuseForE2EE)
}

func (p *ParticipantImpl) SendDataMessage(kind livekit.DataPacket_Kind, data []byte, sender livekit.ParticipantID, seq uint32) error {
	if kind != livekit.DataPacket_RELIABLE {
		if p.State() != livekit.ParticipantInfo_ACTIVE {
			return ErrDataChannelUnavailable
		}
		return p.TransportManager.SendDataMessage(kind, data)
	}

	// Hold on to the message itself till the reliable data channel is writable. The data
	// message cache replayed by replayJoiningReliableMessages keeps a message only for
	// dataMessageCacheTTL, which a participant still connecting can outlast.
	p.reliableDataInfo.joiningMessageLock.Lock()
	if !p.reliableDataInfo.canWriteReliable {
		if sender != "" && seq == 0 {
			// Only server messages may consume the unsequenced join budget.
			p.reliableDataInfo.joiningMessageLock.Unlock()
			return nil
		}
		if p.reliableDataInfo.joiningClosed {
			p.reliableDataInfo.joiningMessageLock.Unlock()
			return ErrDataChannelUnavailable
		}
		if sender == "" {
			reason := ""
			switch {
			case p.reliableDataInfo.joiningUnsequencedBytes+len(data) > cMaxJoiningUnsequencedReliableBytes:
				reason = joiningDropReasonParticipantLimit
			case !p.reliableDataInfo.joiningUnsequencedBudget.acquire(data):
				reason = joiningDropReasonNodeLimit
			}
			if reason != "" {
				// lost, nothing else has it
				p.recordJoiningDropLocked(reason, 1, nil)
				p.reliableDataInfo.joiningMessageLock.Unlock()
				return ErrDataChannelUnavailable
			}

			p.reliableDataInfo.joiningMessages = append(
				p.reliableDataInfo.joiningMessages,
				joiningReliableMessage{data: data},
			)
			p.reliableDataInfo.joiningUnsequencedBytes += len(data)
			p.reliableDataInfo.joiningMessageLock.Unlock()
			return nil
		}

		// what is refused can still come from the cache, which is asked for each sender's messages from here on
		if _, ok := p.reliableDataInfo.joiningMessageFirstSeqs[sender]; !ok {
			p.reliableDataInfo.joiningMessageFirstSeqs[sender] = seq
		}
		// past the node's budget, the cache alone can fill in sequenced data, as it did before
		// messages were held
		if !p.reliableDataInfo.joiningOverflowed {
			switch {
			case p.reliableDataInfo.joiningBytes+len(data) > cMaxJoiningReliableBytes:
				p.reliableDataInfo.joiningOverflowReason = joiningDropReasonParticipantLimit
			case !p.reliableDataInfo.joiningBudget.acquire(data):
				p.reliableDataInfo.joiningOverflowReason = joiningDropReasonNodeLimit
			}
			p.reliableDataInfo.joiningOverflowed = p.reliableDataInfo.joiningOverflowReason != ""
		}
		if p.reliableDataInfo.joiningOverflowed {
			// counted at the replay, if the cache no longer has it
			refused := p.reliableDataInfo.joiningRefusedSeqs[sender]
			if refused == nil {
				refused = &joiningRefusedSeqs{}
				p.reliableDataInfo.joiningRefusedSeqs[sender] = refused
			}
			if p.reliableDataInfo.joiningRefusedKept < cMaxJoiningRefusedSeqs {
				refused.add(seq)
				p.reliableDataInfo.joiningRefusedKept++
			} else {
				refused.addUnkept(seq)
			}
			p.reliableDataInfo.joiningMessageLock.Unlock()
			return ErrDataChannelUnavailable
		}

		p.reliableDataInfo.joiningMessages = append(
			p.reliableDataInfo.joiningMessages,
			// not copied, the callers marshal data for this send and do not change it after, a
			// broadcast passes every participant the same buffer
			joiningReliableMessage{data: data, sender: sender, seq: seq},
		)
		p.reliableDataInfo.joiningBytes += len(data)
		p.reliableDataInfo.joiningMessageLock.Unlock()
		return nil
	}

	if sender == "" || seq == 0 {
		p.reliableDataInfo.joiningMessageLock.Unlock()

		if p.State() != livekit.ParticipantInfo_ACTIVE {
			return ErrDataChannelUnavailable
		}
		return p.TransportManager.SendDataMessage(kind, data)
	}

	lastWrittenSeq, ok := p.reliableDataInfo.joiningMessageLastWrittenSeqs[sender]
	if ok {
		if seq <= lastWrittenSeq {
			// already sent by replayJoiningReliableMessages
			p.reliableDataInfo.joiningMessageLock.Unlock()
			return nil
		} else {
			delete(p.reliableDataInfo.joiningMessageLastWrittenSeqs, sender)
		}
	}

	p.reliableDataInfo.joiningMessageLock.Unlock()

	return p.TransportManager.SendDataMessage(kind, data)
}

func (p *ParticipantImpl) SendDataMessageUnlabeled(data []byte, useRaw bool, sender livekit.ParticipantIdentity) error {
	if useRaw || p.params.UseOneShotSignallingMode {
		if p.State() != livekit.ParticipantInfo_ACTIVE {
			return ErrDataChannelUnavailable
		}
		return p.TransportManager.SendDataMessageUnlabeled(data)
	}

	// Unlabeled messages come from participants, including relays without a
	// sender identity, so they must not consume the server join queue.
	p.reliableDataInfo.joiningMessageLock.Lock()
	canWriteReliable := p.reliableDataInfo.canWriteReliable
	p.reliableDataInfo.joiningMessageLock.Unlock()
	if !canWriteReliable {
		return nil
	}

	dpData, err := proto.Marshal(&livekit.DataPacket{
		ParticipantIdentity: string(sender),
		Value: &livekit.DataPacket_User{
			User: &livekit.UserPacket{Payload: data},
		},
	})
	if err != nil {
		return err
	}
	return p.SendDataMessage(livekit.DataPacket_RELIABLE, dpData, "", 0)
}

func (p *ParticipantImpl) onDataSendError(err error) {
	if p.params.ReconnectOnDataChannelError {
		p.params.Logger.Infow("issuing full reconnect on data channel error", "error", err)
		p.IssueFullReconnect(types.ParticipantCloseReasonDataChannelError)
	}
}

func (p *ParticipantImpl) setupEnabledCodecs(publishEnabledCodecs []*livekit.Codec, subscribeEnabledCodecs []*livekit.Codec, disabledCodecs *livekit.DisabledCodecs) {
	shouldDisable := func(c *livekit.Codec, disabled []*livekit.Codec) bool {
		for _, disableCodec := range disabled {
			// disable codec's fmtp is empty means disable this codec entirely
			if mime.IsMimeTypeStringEqual(c.Mime, disableCodec.Mime) {
				return true
			}
		}
		return false
	}

	publishCodecsAudio := make([]*livekit.Codec, 0, len(publishEnabledCodecs))
	publishCodecsVideo := make([]*livekit.Codec, 0, len(publishEnabledCodecs))
	for _, c := range publishEnabledCodecs {
		if shouldDisable(c, disabledCodecs.GetCodecs()) || shouldDisable(c, disabledCodecs.GetPublish()) {
			continue
		}

		// sort by compatibility, since we will look for backups in these.
		if mime.IsMimeTypeStringVP8(c.Mime) {
			if len(p.enabledPublishCodecs) > 0 {
				p.enabledPublishCodecs = slices.Insert(p.enabledPublishCodecs, 0, c)
			} else {
				p.enabledPublishCodecs = append(p.enabledPublishCodecs, c)
			}
		} else if mime.IsMimeTypeStringH264(c.Mime) {
			p.enabledPublishCodecs = append(p.enabledPublishCodecs, c)
		} else {
			if mime.IsMimeTypeStringAudio(c.Mime) {
				publishCodecsAudio = append(publishCodecsAudio, c)
			} else {
				publishCodecsVideo = append(publishCodecsVideo, c)
			}
		}
	}
	// list all video first and then audio to work around a client side issue with Flutter SDK 2.4.2
	p.enabledPublishCodecs = append(p.enabledPublishCodecs, publishCodecsVideo...)
	p.enabledPublishCodecs = append(p.enabledPublishCodecs, publishCodecsAudio...)

	subscribeCodecs := make([]*livekit.Codec, 0, len(subscribeEnabledCodecs))
	for _, c := range subscribeEnabledCodecs {
		if shouldDisable(c, disabledCodecs.GetCodecs()) {
			continue
		}
		subscribeCodecs = append(subscribeCodecs, c)
	}
	p.enabledSubscribeCodecs = subscribeCodecs
	p.params.Logger.Debugw(
		"setup enabled codecs",
		"publish", logger.ProtoSlice(p.enabledPublishCodecs),
		"subscribe", logger.ProtoSlice(p.enabledSubscribeCodecs),
		"disabled", logger.Proto(disabledCodecs),
	)
}

func (p *ParticipantImpl) replayJoiningReliableMessages() {
	p.reliableDataInfo.joiningMessageLock.Lock()
	msgs, agedOut := p.joiningReplayLocked()
	p.recordJoiningDropLocked(joiningDropReasonCacheAgedOut, agedOut, nil)

	// A closed channel can trigger a synchronous reconnect. Close needs joiningMessageLock
	// too, so finish the ordered replay and release its buffers before notifying the handler.
	var channelErr error
	recordChannelError := func(err error) {
		if channelErr == nil {
			channelErr = err
		}
	}
	var numFailed int
	var firstErr error
	for _, data := range msgs {
		if err := p.TransportManager.sendDataMessage(livekit.DataPacket_RELIABLE, data, recordChannelError); err != nil {
			if numFailed == 0 {
				firstErr = err
			}
			numFailed++
		}
	}
	p.recordJoiningDropLocked(joiningDropReasonReplayWriteFailed, numFailed, firstErr, "numReplayed", len(msgs))

	p.releaseJoiningMessagesLocked()
	p.reliableDataInfo.joiningOverflowed = false
	p.reliableDataInfo.joiningOverflowReason = ""
	p.reliableDataInfo.joiningRefusedSeqs = make(map[livekit.ParticipantID]*joiningRefusedSeqs)
	p.reliableDataInfo.joiningRefusedKept = 0

	p.reliableDataInfo.joiningMessageFirstSeqs = make(map[livekit.ParticipantID]uint32)
	p.reliableDataInfo.canWriteReliable = true
	p.reliableDataInfo.joiningMessageLock.Unlock()

	if channelErr != nil && !p.IsClosed() {
		p.TransportManager.notifyDataSendError(channelErr)
	}
}

// A participant's grants may have changed since the packet was queued.
// Apply the same receive policy to both copies of a sequenced packet.
func (p *ParticipantImpl) canReplayJoiningPacket(data []byte) bool {
	if p.params.ReceiveFilter == nil {
		return true
	}
	var dp livekit.DataPacket
	return proto.Unmarshal(data, &dp) == nil && p.CanReceiveDataPacket(&dp)
}

// joiningReplayLocked returns what the replay writes, in order, and records it as written: for each
// sender, the room cache's messages from before the held ones (a migration's backlog), then the held
// messages in arrival order, then the cache's messages from after the held ones, which covers what
// was refused once the hold overflowed. It also returns how many messages the cache no longer had.
func (p *ParticipantImpl) joiningReplayLocked() ([][]byte, int) {
	// a migrating participant's receive state can come in after messages were held, it already
	// has what is below the first sequence number asked for
	hasAlready := func(msg joiningReliableMessage) bool {
		firstSeq, ok := p.reliableDataInfo.joiningMessageFirstSeqs[msg.sender]
		return msg.sender != "" && ok && msg.seq < firstSeq
	}

	held := make(map[livekit.ParticipantID]joiningSeqRange)
	for _, msg := range p.reliableDataInfo.joiningMessages {
		if msg.sender != "" && !hasAlready(msg) {
			r := held[msg.sender]
			r.add(msg.seq)
			held[msg.sender] = r
		}
	}

	var before, after [][]byte
	// the first sequence number the cache had ahead of each sender's held messages
	firstBefore := make(map[livekit.ParticipantID]uint32)
	recovered := make(map[livekit.ParticipantID]map[uint32]struct{})
	for _, msgCache := range p.helper().GetCachedReliableDataMessage(p.reliableDataInfo.joiningMessageFirstSeqs) {
		// same destination match as BroadcastDataPacketForRoom: identity or SID
		if (len(msgCache.DestIdentities) != 0 || len(msgCache.DestSIDs) != 0) &&
			!slices.Contains(msgCache.DestIdentities, p.Identity()) &&
			!slices.Contains(msgCache.DestSIDs, p.ID()) {
			continue
		}
		if !p.canReplayJoiningPacket(msgCache.Data) {
			continue
		}
		r, isHeld := held[msgCache.SenderID]
		refused, isRefused := p.reliableDataInfo.joiningRefusedSeqs[msgCache.SenderID]
		switch {
		case r.contains(msgCache.Seq):
			// held, written from the queue
			continue
		case isHeld && msgCache.Seq < r.first, !isHeld && !isRefused:
			if first, ok := firstBefore[msgCache.SenderID]; !ok || msgCache.Seq < first {
				firstBefore[msgCache.SenderID] = msgCache.Seq
			}
			before = append(before, msgCache.Data)
		default:
			if isRefused && refused.contains(msgCache.Seq) {
				if recovered[msgCache.SenderID] == nil {
					recovered[msgCache.SenderID] = make(map[uint32]struct{})
				}
				recovered[msgCache.SenderID][msgCache.Seq] = struct{}{}
			}
			after = append(after, msgCache.Data)
		}
		p.updateJoiningLastWrittenSeqLocked(msgCache.SenderID, msgCache.Seq)
	}

	agedOut := 0
	for sender, refused := range p.reliableDataInfo.joiningRefusedSeqs {
		// a migrating participant already has what is below the first sequence number asked for
		agedOut += refused.lost(p.reliableDataInfo.joiningMessageFirstSeqs[sender], recovered[sender])
	}
	// a migration's backlog: sequence numbers from the first one asked for up to the first one
	// there is, an upper bound as some of them can be for other participants
	for sender, firstSeq := range p.reliableDataInfo.joiningMessageFirstSeqs {
		first, ok := firstBefore[sender]
		if r, isHeld := held[sender]; isHeld && (!ok || r.first < first) {
			first, ok = r.first, true
		}
		if ok && first > firstSeq {
			agedOut += int(first - firstSeq)
		}
	}

	msgs := make([][]byte, 0, len(before)+len(p.reliableDataInfo.joiningMessages)+len(after))
	msgs = append(msgs, before...)
	for _, msg := range p.reliableDataInfo.joiningMessages {
		if hasAlready(msg) {
			continue
		}
		if msg.sender != "" {
			if !p.canReplayJoiningPacket(msg.data) {
				continue
			}
			p.updateJoiningLastWrittenSeqLocked(msg.sender, msg.seq)
		}
		msgs = append(msgs, msg.data)
	}
	return append(msgs, after...), agedOut
}

func (p *ParticipantImpl) releaseJoiningMessagesLocked() {
	for _, msg := range p.reliableDataInfo.joiningMessages {
		if msg.sender == "" {
			p.reliableDataInfo.joiningUnsequencedBudget.release(msg.data)
		} else {
			p.reliableDataInfo.joiningBudget.release(msg.data)
		}
	}
	p.reliableDataInfo.joiningMessages = nil
	p.reliableDataInfo.joiningBytes = 0
	p.reliableDataInfo.joiningUnsequencedBytes = 0
}

// closeJoiningData frees what is held for a participant whose data channel never opened, and
// holds nothing more
func (p *ParticipantImpl) closeJoiningData() {
	p.reliableDataInfo.joiningMessageLock.Lock()
	defer p.reliableDataInfo.joiningMessageLock.Unlock()

	p.reliableDataInfo.joiningClosed = true
	if !p.reliableDataInfo.canWriteReliable {
		lost := len(p.reliableDataInfo.joiningMessages)
		for _, refused := range p.reliableDataInfo.joiningRefusedSeqs {
			lost += refused.count
		}
		p.recordJoiningDropLocked(joiningDropReasonNeverConnected, lost, nil)
	}
	p.releaseJoiningMessagesLocked()
	clear(p.reliableDataInfo.joiningRefusedSeqs)
	p.reliableDataInfo.joiningRefusedKept = 0
}

func (p *ParticipantImpl) recordJoiningDropLocked(reason string, n int, err error, keysAndValues ...any) {
	if n <= 0 {
		return
	}
	if shouldLog, suppressed := p.reliableDataInfo.joiningBudget.recordDrop(reason, n); shouldLog {
		p.params.Logger.Warnw(
			"dropped reliable data messages for a joining participant", err,
			append([]any{"reason", reason, "numDropped", n, "logsSuppressed", suppressed}, keysAndValues...)...,
		)
	}
}

func (p *ParticipantImpl) updateJoiningLastWrittenSeqLocked(sender livekit.ParticipantID, seq uint32) {
	if lastSeq, ok := p.reliableDataInfo.joiningMessageLastWrittenSeqs[sender]; !ok || lastSeq < seq {
		p.reliableDataInfo.joiningMessageLastWrittenSeqs[sender] = seq
	}
}

func (p *ParticipantImpl) GetEnabledPublishCodecs() []*livekit.Codec {
	codecs := make([]*livekit.Codec, 0, len(p.enabledPublishCodecs))
	for _, c := range p.enabledPublishCodecs {
		if mime.IsMimeTypeStringRTX(c.Mime) {
			continue
		}
		codecs = append(codecs, c)
	}
	return codecs
}

func (p *ParticipantImpl) UpdateAudioTrack(update *livekit.UpdateLocalAudioTrack) error {
	isPending := false
	p.pendingTracksLock.Lock()
	for _, pti := range p.pendingTracks {
		for i, ti := range pti.trackInfos {
			// an update of the other kind does not match, as MediaTrackReceiver ignores it for a published track
			if ti.Sid == update.TrackSid && ti.Type == livekit.TrackType_AUDIO {
				isPending = true

				ti = proto.CloneOf(ti)
				ti.AudioFeatures = sutils.DedupeSlice(update.Features)
				ti.Stereo = false
				ti.DisableDtx = false
				for _, feature := range update.Features {
					switch feature {
					case livekit.AudioTrackFeature_TF_STEREO:
						ti.Stereo = true
					case livekit.AudioTrackFeature_TF_NO_DTX:
						ti.DisableDtx = true
					}
				}
				pti.trackInfos[i] = ti

				p.pubLogger.Debugw("updated pending track", "trackID", ti.Sid, "trackInfo", logger.Proto(ti))
			}
		}
	}
	p.pendingTracksLock.Unlock()

	// after the pending pass, so a publish that moves the track in between is still found
	if p.UpTrackManager.UpdatePublishedAudioTrack(update) != nil || isPending {
		return nil
	}

	p.pubLogger.Debugw("could not locate track", "trackID", update.TrackSid)
	p.sendRequestResponse(&livekit.RequestResponse{
		Reason: livekit.RequestResponse_NOT_FOUND,
		Request: &livekit.RequestResponse_UpdateAudioTrack{
			UpdateAudioTrack: proto.CloneOf(update),
		},
	})
	return errors.New("could not find track")
}

func (p *ParticipantImpl) UpdateVideoTrack(update *livekit.UpdateLocalVideoTrack) error {
	isPending := false
	p.pendingTracksLock.Lock()
	for _, pti := range p.pendingTracks {
		for i, ti := range pti.trackInfos {
			// an update of the other kind does not match, as MediaTrackReceiver ignores it for a published track
			if ti.Sid == update.TrackSid && ti.Type == livekit.TrackType_VIDEO {
				isPending = true

				ti = proto.CloneOf(ti)
				ti.Width = update.Width
				ti.Height = update.Height
				pti.trackInfos[i] = ti
			}
		}
	}
	p.pendingTracksLock.Unlock()

	// after the pending pass, so a publish that moves the track in between is still found
	if p.UpTrackManager.UpdatePublishedVideoTrack(update) != nil || isPending {
		return nil
	}

	p.pubLogger.Debugw("could not locate track", "trackID", update.TrackSid)
	p.sendRequestResponse(&livekit.RequestResponse{
		Reason: livekit.RequestResponse_NOT_FOUND,
		Request: &livekit.RequestResponse_UpdateVideoTrack{
			UpdateVideoTrack: proto.CloneOf(update),
		},
	})
	return errors.New("could not find track")
}

func (p *ParticipantImpl) HandleMetrics(senderParticipantID livekit.ParticipantID, metrics *livekit.MetricsBatch) error {
	if p.State() != livekit.ParticipantInfo_ACTIVE {
		return ErrDataChannelUnavailable
	}

	if !p.CanSubscribeMetrics() {
		return ErrNoSubscribeMetricsPermission
	}

	if senderParticipantID != p.ID() && !p.SubscriptionManager.IsSubscribedTo(senderParticipantID) {
		return nil
	}

	p.metricsReporter.Merge(metrics)
	return nil
}

func (p *ParticipantImpl) SupportsCodecChange() bool {
	return p.params.ClientInfo.SupportsCodecChange()
}

func (p *ParticipantImpl) SupportsMoving() error {
	if !p.ProtocolVersion().SupportsMoving() {
		return ErrMoveOldClientVersion
	}

	if kind := p.Kind(); kind == livekit.ParticipantInfo_EGRESS || kind == livekit.ParticipantInfo_AGENT || p.params.UseOneShotSignallingMode {
		return psrpc.NewErrorf(
			psrpc.FailedPrecondition,
			"%s participants cannot be moved, one-shot signaling mode: %t",
			kind.String(),
			p.params.UseOneShotSignallingMode,
		)
	}

	return nil
}

// LeaveSession takes the participant out of its session in its current room without
// closing the participant, for it to join another session (see JoinSession): its
// published tracks are reported unpublished, the session end is reported, and the
// telemetry guard and deferred resolvers are reset for the next session. `leave` runs in
// between, while the left session's guard is still in place, for the caller to report the
// leave.
func (p *ParticipantImpl) LeaveSession(leave func()) {
	for _, track := range p.GetPublishedTracks() {
		p.GetTelemetryListener().OnTrackUnpublished(
			p.ID(),
			p.Identity(),
			track.ToProto(),
			track.(types.LocalMediaTrack).Published(),
			true,
		)
	}

	p.params.Reporter.ReportEndTime(time.Now())

	if leave != nil {
		leave()
	}

	p.lock.Lock()
	p.telemetryGuard = &telemetry.ReferenceGuard{}
	p.lock.Unlock()

	p.params.LoggerResolver.Reset()
	p.params.ReporterResolver.Reset()
}

// JoinSession takes the participant, after LeaveSession, into the session its current
// room now serves: `join` runs first, for the caller to report the join, then the
// published tracks are reported published again, in that order as on a fresh join.
func (p *ParticipantImpl) JoinSession(join func()) {
	if join != nil {
		join()
	}

	for _, track := range p.GetPublishedTracks() {
		ti := track.ToProto()
		// no AddTrack on a re-report, so record a synthetic publish request to pair with the success
		p.GetTelemetryListener().OnTrackPublishRequested(p.ID(), p.Identity(), ti, false)
		p.GetTelemetryListener().OnTrackPublished(p.ID(), p.Identity(), ti, true)
	}
}

func (p *ParticipantImpl) MoveToRoom(params types.MoveToRoomParams) {
	for _, track := range p.GetPublishedTracks() {
		for _, sub := range track.GetAllSubscribers() {
			track.RemoveSubscriber(sub, false)
		}

		// clear the subscriber node max quality/audio codecs as the remote quality notify
		// from source room would not reach the moving out participant.
		track.(types.LocalMediaTrack).ClearSubscriberNodes()
	}

	for _, track := range p.UpDataTrackManager.GetPublishedDataTracks() {
		for _, sub := range track.GetAllSubscribers() {
			track.RemoveSubscriber(sub)
		}
		track.ClearSubscriberNodes()
	}

	p.LeaveSession(func() {
		p.SubscriptionManager.ClearAllSubscriptions()

		// fire onClose callback for original room
		p.lock.Lock()
		onClose := p.onClose
		p.onClose = make(map[string]func(types.LocalParticipant))
		p.lock.Unlock()
		for _, cb := range onClose {
			cb(p)
		}
	})

	p.params.Logger.Infow("move participant to new room", "newRoomName", params.RoomName, "newID", params.ParticipantID)

	p.setListener(params.Listener)
	p.setTelemetryListener(params.TelemetryListener)
	p.participantHelper.Store(params.Helper)

	p.id.Store(params.ParticipantID)

	grants := p.grants.Load().Clone()
	grants.Video.Room = string(params.RoomName)
	p.grants.Store(grants)
}

func (p *ParticipantImpl) helper() types.LocalParticipantHelper {
	return p.participantHelper.Load().(types.LocalParticipantHelper)
}

func (p *ParticipantImpl) GetLastReliableSequence(migrateOut bool) uint32 {
	if migrateOut {
		p.reliableDataInfo.stopReliableByMigrateOut.Store(true)
	}
	return p.reliableDataInfo.lastPubReliableSeq.Load()
}

func (p *ParticipantImpl) HandleUpdateSubscriptions(
	trackIDs []livekit.TrackID,
	participantTracks []*livekit.ParticipantTracks,
	subscribe bool,
) {
	p.listener().OnUpdateSubscriptions(p, trackIDs, participantTracks, subscribe)
}

func (p *ParticipantImpl) HandleUpdateSubscriptionPermission(subscriptionPermission *livekit.SubscriptionPermission) error {
	return p.listener().OnUpdateSubscriptionPermission(p, subscriptionPermission)
}

func (p *ParticipantImpl) HandleSyncState(syncState *livekit.SyncState) error {
	return p.listener().OnSyncState(p, syncState)
}

func (p *ParticipantImpl) HandleSimulateScenario(simulateScenario *livekit.SimulateScenario) error {
	return p.listener().OnSimulateScenario(p, simulateScenario)
}

func (p *ParticipantImpl) HandleLeaveRequest(reason types.ParticipantCloseReason) {
	p.listener().OnLeave(p, reason)
}

func (p *ParticipantImpl) HandleSignalMessage(msg proto.Message) error {
	return p.signalHandler.HandleMessage(msg)
}

func (p *ParticipantImpl) IsUsingSinglePeerConnection() bool {
	return p.params.UseSinglePeerConnection
}

func (p *ParticipantImpl) GetCandidateProtocol() livekit.CandidateProtocol {
	return p.params.CandidateProtocol
}

func (p *ParticipantImpl) AddTrackLocal(
	trackLocal webrtc.TrackLocal,
	params types.AddTrackParams,
) (*webrtc.RTPSender, *webrtc.RTPTransceiver, error) {
	if p.params.UseSinglePeerConnection {
		return p.TransportManager.AddTrackLocal(
			trackLocal,
			params,
			p.enabledSubscribeCodecs,
			p.params.Config.Subscriber.RTCPFeedback,
		)
	} else {
		return p.TransportManager.AddTrackLocal(trackLocal, params, nil, RTCPFeedbackConfig{})
	}
}

func (p *ParticipantImpl) AddTransceiverFromTrackLocal(
	trackLocal webrtc.TrackLocal,
	params types.AddTrackParams,
) (*webrtc.RTPSender, *webrtc.RTPTransceiver, error) {
	if p.params.UseSinglePeerConnection {
		return p.TransportManager.AddTransceiverFromTrackLocal(
			trackLocal,
			params,
			p.enabledSubscribeCodecs,
			p.params.Config.Subscriber.RTCPFeedback,
		)
	} else {
		return p.TransportManager.AddTransceiverFromTrackLocal(
			trackLocal,
			params,
			nil,
			RTCPFeedbackConfig{},
		)
	}
}

func (p *ParticipantImpl) handleIncomingRpcAck(requestId string) bool {
	p.rpcLock.Lock()
	defer p.rpcLock.Unlock()

	handler, ok := p.rpcPendingAcks[requestId]
	if !ok {
		return false
	}

	handler.Resolve()
	delete(p.rpcPendingAcks, requestId)
	return true
}

func (p *ParticipantImpl) handleIncomingRpcResponse(requestId string, payload string, err *utils.DataChannelRpcError) bool {
	p.rpcLock.Lock()
	defer p.rpcLock.Unlock()

	handler, ok := p.rpcPendingResponses[requestId]
	if !ok {
		return false
	}

	handler.Resolve(payload, err)
	delete(p.rpcPendingResponses, requestId)
	return true
}

func (p *ParticipantImpl) PerformRpc(req *livekit.PerformRpcRequest, resultCh chan string, errorCh chan error) {
	responseTimeout := req.GetResponseTimeoutMs()
	if responseTimeout <= 0 {
		responseTimeout = uint32(utils.DataChannelRpcDefaultResponseTimeout.Milliseconds())
	}

	go func() {
		if len([]byte(req.GetPayload())) > utils.DataChannelRpcMaxPayloadBytes {
			errorCh <- utils.DataChannelRpcErrorFromBuiltInCodes(utils.DataChannelRpcRequestPayloadTooLarge, "").PsrpcError()
			return
		}

		id := uuid.NewString()

		responseTimer := time.AfterFunc(time.Duration(responseTimeout)*time.Millisecond, func() {
			p.rpcLock.Lock()
			delete(p.rpcPendingResponses, id)
			p.rpcLock.Unlock()

			select {
			case errorCh <- utils.DataChannelRpcErrorFromBuiltInCodes(utils.DataChannelRpcResponseTimeout, "").PsrpcError():
			default:
			}
		})
		ackTimer := time.AfterFunc(utils.DataChannelRpcMaxRoundTripLatency, func() {
			p.rpcLock.Lock()
			delete(p.rpcPendingAcks, id)
			delete(p.rpcPendingResponses, id)
			p.rpcLock.Unlock()
			responseTimer.Stop()

			select {
			case errorCh <- utils.DataChannelRpcErrorFromBuiltInCodes(utils.DataChannelRpcConnectionTimeout, "").PsrpcError():
			default:
			}
		})

		p.lock.RLock()
		rtt := p.lastRTT
		p.lock.RUnlock()

		requestTimeout := responseTimeout
		if rtt < requestTimeout {
			requestTimeout -= rtt
		}

		rpcRequest := &livekit.DataPacket{
			Kind:                livekit.DataPacket_RELIABLE,
			ParticipantIdentity: id,
			Value: &livekit.DataPacket_RpcRequest{
				RpcRequest: &livekit.RpcRequest{
					Id:                id,
					Method:            req.GetMethod(),
					Payload:           req.GetPayload(),
					ResponseTimeoutMs: requestTimeout,
					Version:           1,
				},
			},
		}
		data, err := proto.Marshal(rpcRequest)
		if err != nil {
			ackTimer.Stop()
			responseTimer.Stop()
			errorCh <- psrpc.NewError(psrpc.Internal, err)
			return
		}

		// server-originated, so no sender; the response is matched on the RPC ID in the packet
		err = p.SendDataMessage(livekit.DataPacket_RELIABLE, data, "", 0)
		if err != nil {
			ackTimer.Stop()
			responseTimer.Stop()
			errorCh <- psrpc.NewError(psrpc.Internal, err)
			return
		}

		p.rpcLock.Lock()
		p.rpcPendingAcks[id] = &utils.DataChannelRpcPendingAckHandler{
			Resolve: func() {
				ackTimer.Stop()
			},
			ParticipantIdentity: req.GetDestinationIdentity(),
		}
		p.rpcPendingResponses[id] = &utils.DataChannelRpcPendingResponseHandler{
			Resolve: func(payload string, error *utils.DataChannelRpcError) {
				responseTimer.Stop()
				if _, ok := p.rpcPendingAcks[id]; ok {
					p.rpcPendingAcks[id].Resolve()
					ackTimer.Stop()
				}

				if error != nil {
					errorCh <- error.PsrpcError()
				} else {
					resultCh <- payload
				}
			},
			ParticipantIdentity: req.GetDestinationIdentity(),
		}
		p.rpcLock.Unlock()
	}()
}

func (p *ParticipantImpl) IsWarpEnabled() bool {
	return p.params.EnableWarp
}

// validAddTrackRequest bounds the track description retained for the lifetime of a publication.
func validAddTrackRequest(req *livekit.AddTrackRequest) bool {
	const maxLayers = int(buffer.DefaultMaxLayerSpatial) + 1
	if proto.Size(req) > limits.MaxTrackDescriptionSize ||
		len(req.Cid) > limits.MaxIdentifierLength || len(req.Sid) > limits.MaxIdentifierLength ||
		len(req.Name) > limits.MaxIdentifierLength || len(req.Stream) > limits.MaxIdentifierLength ||
		len(req.Layers) > maxLayers || len(req.SimulcastCodecs) > limits.MaxSimulcastCodecs {
		return false
	}
	for _, codec := range req.SimulcastCodecs {
		if len(codec.Cid) > limits.MaxIdentifierLength || len(codec.Codec) > limits.MaxIdentifierLength || len(codec.Layers) > maxLayers {
			return false
		}
	}
	return true
}

func validMediaTrackCodec(kind webrtc.RTPCodecType, params webrtc.RTPParameters, codec webrtc.RTPCodecParameters) bool {
	if kind != webrtc.RTPCodecTypeAudio && kind != webrtc.RTPCodecTypeVideo {
		return false
	}
	if codec.ClockRate == 0 || (kind == webrtc.RTPCodecTypeAudio && !mime.IsMimeTypeStringAudio(codec.MimeType)) || (kind == webrtc.RTPCodecTypeVideo && !mime.IsMimeTypeStringVideo(codec.MimeType)) {
		return false
	}
	for _, negotiated := range params.Codecs {
		if negotiated.PayloadType == codec.PayloadType && negotiated.ClockRate == codec.ClockRate && mime.IsMimeTypeStringEqual(negotiated.MimeType, codec.MimeType) {
			return true
		}
	}
	return false
}

func validTrackSourceKind(source livekit.TrackSource, kind livekit.TrackType) bool {
	switch source {
	case livekit.TrackSource_MICROPHONE, livekit.TrackSource_SCREEN_SHARE_AUDIO:
		return kind == livekit.TrackType_AUDIO
	case livekit.TrackSource_CAMERA, livekit.TrackSource_SCREEN_SHARE:
		return kind == livekit.TrackType_VIDEO
	default:
		return true
	}
}

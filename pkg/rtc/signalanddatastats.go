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
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/frostbyte73/core"
	"go.uber.org/atomic"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/observability/roomobs"
	"github.com/livekit/protocol/utils"
)

type BytesTrackType string

const (
	BytesTrackTypeData   BytesTrackType = "DT"
	BytesTrackTypeSignal BytesTrackType = "SG"

	BytesTrackStatsReportInterval = 5 * time.Second
)

// -------------------------------

type TrafficTotals struct {
	At           time.Time
	SendBytes    uint64
	SendMessages uint32
	RecvBytes    uint64
	RecvMessages uint32
}

// --------------------------------

// stats for signal, data channel and data tracks
type BytesTrackStats struct {
	country                              string
	pID                                  livekit.ParticipantID
	kind                                 livekit.ParticipantInfo_Kind
	kindDetails                          []livekit.ParticipantInfo_KindDetail
	trackID                              livekit.TrackID
	trackName                            string
	send, recv                           atomic.Uint64
	sendMessages, recvMessages           atomic.Uint32
	sendFrames, recvFrames               atomic.Uint32
	totalSendBytes, totalRecvBytes       atomic.Uint64
	totalSendMessages, totalRecvMessages atomic.Uint32
	telemetryListener                    func() types.ParticipantTelemetryListener
	reporter                             roomobs.TrackReporter
	group                                *types.StatsReporterGroup
	reportMu                             sync.Mutex
	lastReportAt                         time.Time
	done                                 core.Fuse
}

func NewBytesTrackStats(
	country string,
	trackID livekit.TrackID,
	trackName string,
	pID livekit.ParticipantID,
	kind livekit.ParticipantInfo_Kind,
	kindDetails []livekit.ParticipantInfo_KindDetail,
	telemetryListener func() types.ParticipantTelemetryListener,
	participantReporter roomobs.ParticipantSessionReporter,
	group *types.StatsReporterGroup,
) *BytesTrackStats {
	s := &BytesTrackStats{
		country:           country,
		pID:               pID,
		kind:              kind,
		kindDetails:       kindDetails,
		trackID:           trackID,
		trackName:         trackName,
		telemetryListener: telemetryListener,
		reporter:          participantReporter.WithTrack(trackID.String()),
		group:             group,
		lastReportAt:      time.Now(),
	}
	group.Add(s)
	return s
}

func (s *BytesTrackStats) AddBytes(bytes uint64, isSend bool) {
	if isSend {
		s.send.Add(bytes)
		s.sendMessages.Inc()
		s.totalSendBytes.Add(bytes)
		s.totalSendMessages.Inc()
	} else {
		s.recv.Add(bytes)
		s.recvMessages.Inc()
		s.totalRecvBytes.Add(bytes)
		s.totalRecvMessages.Inc()
	}
}

// AddFrame counts a data track frame. Call it for the packet that ends the frame.
func (s *BytesTrackStats) AddFrame(isSend bool) {
	if isSend {
		s.sendFrames.Inc()
	} else {
		s.recvFrames.Inc()
	}
}

func (s *BytesTrackStats) GetTrafficTotals() *TrafficTotals {
	return &TrafficTotals{
		At:           time.Now(),
		SendBytes:    s.totalSendBytes.Load(),
		SendMessages: s.totalSendMessages.Load(),
		RecvBytes:    s.totalRecvBytes.Load(),
		RecvMessages: s.totalRecvMessages.Load(),
	}
}

func (s *BytesTrackStats) Stop() {
	s.done.Once(func() {
		s.group.Remove(s)
		s.Report()
	})
}

func (s *BytesTrackStats) Report() {
	s.reportMu.Lock()
	defer s.reportMu.Unlock()

	now := time.Now()
	durationMs := min(now.Sub(s.lastReportAt).Milliseconds(), math.MaxUint16)
	s.lastReportAt = now

	// Gate on packets, not bytes: an empty message still counts as a packet.
	if packets := s.recvMessages.Swap(0); packets > 0 {
		recv := s.recv.Swap(0)
		frames := s.recvFrames.Swap(0)
		s.telemetryListener().OnTrackStats(
			telemetry.StatsKeyForData(s.country, livekit.StreamType_UPSTREAM, s.pID, s.trackID),
			&livekit.AnalyticsStat{
				Streams: []*livekit.AnalyticsStream{
					{
						PrimaryBytes:   recv,
						PrimaryPackets: packets,
					},
				},
			},
		)

		s.reporter.Tx(func(tx roomobs.TrackTx) {
			tx.ParticipantSession().ReportKindCode(roomobs.ParticipantKindCode(s.kind))
			tx.ParticipantSession().ReportKindDetailsCodes(roomobs.ParticipantKindDetailsCodes(s.kindDetails))
			tx.ReportType(roomobs.TrackTypeData)
			if strings.HasPrefix(string(s.trackID), utils.DataTrackPrefix) {
				tx.ReportName(s.trackName)
				tx.ReportKind(roomobs.TrackKindPub)
				tx.ReportDuration(uint16(durationMs))
				tx.ReportFrames(uint16(min(frames, math.MaxUint16)))
			}
			tx.ReportRecvBytes(uint32(recv))
			tx.ReportRecvPackets(packets)
		})
	}

	if packets := s.sendMessages.Swap(0); packets > 0 {
		send := s.send.Swap(0)
		frames := s.sendFrames.Swap(0)
		s.telemetryListener().OnTrackStats(
			telemetry.StatsKeyForData(s.country, livekit.StreamType_DOWNSTREAM, s.pID, s.trackID),
			&livekit.AnalyticsStat{
				Streams: []*livekit.AnalyticsStream{
					{
						PrimaryBytes:   send,
						PrimaryPackets: packets,
					},
				},
			},
		)

		s.reporter.Tx(func(tx roomobs.TrackTx) {
			tx.ParticipantSession().ReportKindCode(roomobs.ParticipantKindCode(s.kind))
			tx.ParticipantSession().ReportKindDetailsCodes(roomobs.ParticipantKindDetailsCodes(s.kindDetails))
			tx.ReportType(roomobs.TrackTypeData)
			if strings.HasPrefix(string(s.trackID), utils.DataTrackPrefix) {
				tx.ReportName(s.trackName)
				tx.ReportKind(roomobs.TrackKindSub)
				tx.ReportDuration(uint16(durationMs))
				tx.ReportFrames(uint16(min(frames, math.MaxUint16)))
			}
			tx.ReportSendBytes(uint32(send))
			tx.ReportSendPackets(packets)
		})
	}
}

// -----------------------------------------------------------------------

var _ types.ParticipantTelemetryListener = (*BytesSignalStats)(nil)

type BytesSignalStats struct {
	BytesTrackStats
	ctx context.Context

	telemetry telemetry.TelemetryService

	participantResolver roomobs.ParticipantReporterResolver
	trackResolver       roomobs.KeyResolver

	mu sync.Mutex
	ri *livekit.Room
	pi *livekit.ParticipantInfo

	types.NullParticipantTelemetryListener
}

func NewBytesSignalStats(
	ctx context.Context,
	telemetryService telemetry.TelemetryService,
	group *types.StatsReporterGroup,
) *BytesSignalStats {
	projectReporter := telemetryService.RoomProjectReporter(ctx)
	participantReporter, participantReporterResolver := roomobs.DeferredParticipantReporter(projectReporter)
	trackReporter, trackReporterResolver := participantReporter.WithDeferredTrack()
	b := &BytesSignalStats{
		ctx:                 ctx,
		telemetry:           telemetryService,
		participantResolver: participantReporterResolver,
		trackResolver:       trackReporterResolver,
	}
	b.BytesTrackStats = BytesTrackStats{
		telemetryListener: b.telemetryListener,
		reporter:          trackReporter,
		group:             group,
	}
	return b
}

func (s *BytesSignalStats) ResolveRoom(ri *livekit.Room) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolveRoomLocked(ri)
}

func (s *BytesSignalStats) resolveRoomLocked(ri *livekit.Room) {
	if s.ri == nil && ri.GetSid() != "" {
		s.ri = &livekit.Room{
			Sid:  ri.Sid,
			Name: ri.Name,
		}
		s.maybeStart()
	}
}

func (s *BytesSignalStats) ResolveParticipant(pi *livekit.ParticipantInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolveParticipantLocked(pi)
}

func (s *BytesSignalStats) resolveParticipantLocked(pi *livekit.ParticipantInfo) {
	if s.pi == nil && pi != nil {
		s.pi = &livekit.ParticipantInfo{
			Sid:         pi.Sid,
			Identity:    pi.Identity,
			Kind:        pi.Kind,
			KindDetails: pi.KindDetails,
		}
		s.kind = pi.Kind
		s.kindDetails = pi.KindDetails
		s.maybeStart()
	}
}

// Move sends the final report for the current room, and starts reporting for the next one.
func (s *BytesSignalStats) Move(ri *livekit.Room, pi *livekit.ParticipantInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.group.Remove(s)
	s.reportLocked()
	s.ri = nil
	s.pi = nil

	s.participantResolver.Reset()
	s.trackResolver.Reset()

	s.resolveRoomLocked(ri)
	s.resolveParticipantLocked(pi)
}

func (s *BytesSignalStats) maybeStart() {
	if s.ri == nil || s.pi == nil {
		return
	}

	s.pID = livekit.ParticipantID(s.pi.Sid)
	s.trackID = BytesTrackIDForParticipantID(BytesTrackTypeSignal, s.pID)

	s.participantResolver.Resolve(
		livekit.RoomName(s.ri.Name),
		livekit.RoomID(s.ri.Sid),
		livekit.ParticipantIdentity(s.pi.Identity),
		livekit.ParticipantID(s.pi.Sid),
	)
	s.trackResolver.Resolve(string(s.trackID))

	s.lastReportAt = time.Now()
	s.group.Add(s)
}

// Stop sends the final report.
func (s *BytesSignalStats) Stop() {
	s.group.Remove(s)
	s.Report()
}

func (s *BytesSignalStats) Report() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportLocked()
}

// the group can call Report once more after Remove, when the room is not known
func (s *BytesSignalStats) reportLocked() {
	if s.ri == nil || s.pi == nil {
		return
	}
	s.BytesTrackStats.Report()
}

func (s *BytesSignalStats) telemetryListener() types.ParticipantTelemetryListener {
	return s
}

func (s *BytesSignalStats) OnTrackStats(key telemetry.StatsKey, stat *livekit.AnalyticsStat) {
	stat.RoomId, stat.RoomName = s.ri.Sid, s.ri.Name
	s.telemetry.TrackStats(livekit.RoomID(s.ri.Sid), livekit.RoomName(s.ri.Name), key, stat)
}

// -----------------------------------------------------------------------

func BytesTrackIDForParticipantID(typ BytesTrackType, participantID livekit.ParticipantID) livekit.TrackID {
	return livekit.TrackID(fmt.Sprintf("%s%s%s", utils.TrackPrefix, typ, participantID))
}

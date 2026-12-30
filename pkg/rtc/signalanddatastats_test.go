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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/observability/roomobs"
)

// testTrackReporter records the values reported in each Tx. The embedded interfaces are
// nil, so a call the test does not record panics.
type testTrackReporter struct {
	roomobs.TrackReporter
	txs []*testTrackTx
}

func (r *testTrackReporter) Tx(f func(tx roomobs.TrackTx)) {
	tx := &testTrackTx{}
	f(tx)
	r.txs = append(r.txs, tx)
}

type testTrackTx struct {
	roomobs.TrackTx
	name                     string
	kind                     roomobs.TrackKind
	trackType                roomobs.TrackType
	duration                 uint16
	frames                   uint16
	sendBytes, recvBytes     uint32
	sendPackets, recvPackets uint32
}

func (t *testTrackTx) ParticipantSession() roomobs.ParticipantSessionTx {
	return &testParticipantSessionTx{}
}
func (t *testTrackTx) ReportName(v string)            { t.name = v }
func (t *testTrackTx) ReportKind(v roomobs.TrackKind) { t.kind = v }
func (t *testTrackTx) ReportType(v roomobs.TrackType) { t.trackType = v }
func (t *testTrackTx) ReportDuration(v uint16)        { t.duration = v }
func (t *testTrackTx) ReportFrames(v uint16)          { t.frames = v }
func (t *testTrackTx) ReportSendBytes(v uint32)       { t.sendBytes = v }
func (t *testTrackTx) ReportRecvBytes(v uint32)       { t.recvBytes = v }
func (t *testTrackTx) ReportSendPackets(v uint32)     { t.sendPackets = v }
func (t *testTrackTx) ReportRecvPackets(v uint32)     { t.recvPackets = v }

type testParticipantSessionTx struct {
	roomobs.ParticipantSessionTx
}

func (t *testParticipantSessionTx) ReportKindCode(v int32)           {}
func (t *testParticipantSessionTx) ReportKindDetailsCodes(v []int32) {}

func newTestBytesTrackStats(trackID livekit.TrackID, trackName string) (*BytesTrackStats, *testTrackReporter) {
	reporter := &testTrackReporter{}
	return &BytesTrackStats{
		trackID:   trackID,
		trackName: trackName,
		telemetryListener: func() types.ParticipantTelemetryListener {
			return &typesfakes.FakeParticipantTelemetryListener{}
		},
		reporter:     reporter,
		lastReportAt: time.Now().Add(-5 * time.Second),
	}, reporter
}

func TestBytesTrackStatsReportsPublishedDataTrack(t *testing.T) {
	s, reporter := newTestBytesTrackStats("DTR_test", "depth_stats")

	// two frames: one in a single packet, one split across two packets
	s.AddBytes(100, false)
	s.AddFrame(false)
	s.AddBytes(1200, false)
	s.AddBytes(300, false)
	s.AddFrame(false)
	s.Report()

	require.Len(t, reporter.txs, 1)
	tx := reporter.txs[0]
	require.Equal(t, "depth_stats", tx.name)
	require.Equal(t, roomobs.TrackKindPub, tx.kind)
	require.Equal(t, roomobs.TrackTypeData, tx.trackType)
	require.EqualValues(t, 2, tx.frames)
	require.EqualValues(t, 1600, tx.recvBytes)
	require.EqualValues(t, 3, tx.recvPackets)
	require.InDelta(t, 5000, int(tx.duration), 100)
}

func TestBytesTrackStatsReportsSubscribedDataTrack(t *testing.T) {
	s, reporter := newTestBytesTrackStats("DTR_test", "depth_stats")

	s.AddBytes(100, true)
	s.AddFrame(true)
	s.Report()

	require.Len(t, reporter.txs, 1)
	tx := reporter.txs[0]
	require.Equal(t, "depth_stats", tx.name)
	require.Equal(t, roomobs.TrackKindSub, tx.kind)
	require.EqualValues(t, 1, tx.frames)
	require.EqualValues(t, 100, tx.sendBytes)
	require.EqualValues(t, 1, tx.sendPackets)
}

func TestBytesTrackStatsReportsSignalWithoutTrackDetails(t *testing.T) {
	s, reporter := newTestBytesTrackStats(BytesTrackIDForParticipantID(BytesTrackTypeSignal, "PA_test"), "")

	s.AddBytes(100, true)
	s.AddBytes(200, false)
	s.Report()

	require.Len(t, reporter.txs, 2)
	for _, tx := range reporter.txs {
		require.Equal(t, roomobs.TrackTypeData, tx.trackType)
		require.Empty(t, tx.name)
		require.Empty(t, tx.kind)
		require.Zero(t, tx.duration)
		require.Zero(t, tx.frames)
	}
	require.EqualValues(t, 200, reporter.txs[0].recvBytes)
	require.EqualValues(t, 100, reporter.txs[1].sendBytes)
}

func TestBytesTrackStatsReportsNothingWithoutTraffic(t *testing.T) {
	s, reporter := newTestBytesTrackStats("DTR_test", "depth_stats")

	s.Report()

	require.Empty(t, reporter.txs)
}

func TestBytesTrackStatsReportsEmptyMessages(t *testing.T) {
	s, reporter := newTestBytesTrackStats(BytesTrackIDForParticipantID(BytesTrackTypeData, "PA_test"), "")

	s.AddBytes(0, false)
	s.AddBytes(0, true)
	s.Report()

	require.Len(t, reporter.txs, 2)
	require.EqualValues(t, 1, reporter.txs[0].recvPackets)
	require.Zero(t, reporter.txs[0].recvBytes)
	require.EqualValues(t, 1, reporter.txs[1].sendPackets)
	require.Zero(t, reporter.txs[1].sendBytes)
}

func TestBytesTrackStatsStopReportsOnceAndLeavesGroup(t *testing.T) {
	group := types.NewStatsReporterGroup(time.Hour)
	defer group.Stop()

	s, reporter := newTestBytesTrackStats("DTR_test", "depth_stats")
	s.group = group
	group.Add(s)

	s.AddBytes(100, true)
	s.Stop()
	s.Stop()

	require.Len(t, reporter.txs, 1)
	require.EqualValues(t, 100, reporter.txs[0].sendBytes)
}

func TestBytesSignalStatsStopBeforeJoinDoesNotReport(t *testing.T) {
	ts := &telemetryfakes.FakeTelemetryService{}
	ts.RoomProjectReporterReturns(roomobs.NewNoopProjectReporter())
	s := NewBytesSignalStats(context.Background(), ts, nil)

	s.AddBytes(100, true)
	s.Stop()

	require.Zero(t, ts.TrackStatsCallCount())
}

func TestBytesSignalStatsRoomMove(t *testing.T) {
	ts := &telemetryfakes.FakeTelemetryService{}
	ts.RoomProjectReporterReturns(roomobs.NewNoopProjectReporter())
	group := types.NewStatsReporterGroup(time.Hour)
	defer group.Stop()
	s := NewBytesSignalStats(context.Background(), ts, group)

	s.ResolveRoom(&livekit.Room{Sid: "RM_1"})
	s.ResolveParticipant(&livekit.ParticipantInfo{Sid: "PA_1"})
	s.AddBytes(100, true)

	// the next room is not known yet, a report that was already running does nothing
	s.Move(&livekit.Room{}, &livekit.ParticipantInfo{Sid: "PA_2"})
	s.AddBytes(200, true)
	s.Report()
	s.ResolveRoom(&livekit.Room{Sid: "RM_2"})

	s.Move(&livekit.Room{Sid: "RM_3"}, &livekit.ParticipantInfo{Sid: "PA_3"})
	s.AddBytes(300, true)
	s.Stop()

	require.Equal(t, 3, ts.TrackStatsCallCount())
	for i, expected := range []struct {
		roomID livekit.RoomID
		bytes  uint64
	}{{"RM_1", 100}, {"RM_2", 200}, {"RM_3", 300}} {
		roomID, _, _, stat := ts.TrackStatsArgsForCall(i)
		require.Equal(t, expected.roomID, roomID)
		require.Equal(t, expected.bytes, stat.Streams[0].PrimaryBytes)
	}
}

func TestBytesTrackStatsStopDuringTicksReportsAllBytes(t *testing.T) {
	group := types.NewStatsReporterGroup(time.Millisecond)
	defer group.Stop()

	s, reporter := newTestBytesTrackStats("DTR_test", "depth_stats")
	s.group = group
	group.Add(s)

	for range 50 {
		s.AddBytes(10, true)
		time.Sleep(100 * time.Microsecond)
	}
	s.Stop()

	var sent uint32
	for _, tx := range reporter.txs {
		sent += tx.sendBytes
	}
	require.EqualValues(t, 500, sent)
}

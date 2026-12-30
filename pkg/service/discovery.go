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
	"slices"
	"sync"
	"time"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/telemetry"
)

// bounds the memory used by one signal connection
const maxKnownParticipants = 1000

type knownParticipant struct {
	id     livekit.ParticipantID
	tracks []livekit.TrackID
}

// discoveryTracker finds the participants and tracks a client is told about for the first time
// on a signal connection, and reports them with its group. A nil tracker does nothing.
type discoveryTracker struct {
	onReport func(telemetry.DiscoveryReport)
	group    *types.StatsReporterGroup

	mu       sync.Mutex
	next     telemetry.DiscoveryReport
	identity livekit.ParticipantIdentity

	// by identity, as a client may not be told that an older session of the same identity ended
	known map[livekit.ParticipantIdentity]knownParticipant

	truncatedReported bool
}

func newDiscoveryTracker(
	onReport func(telemetry.DiscoveryReport),
	group *types.StatsReporterGroup,
	connection telemetry.DiscoveryReport,
	identity livekit.ParticipantIdentity,
) *discoveryTracker {
	if onReport == nil {
		return nil
	}

	d := &discoveryTracker{
		onReport: onReport,
		group:    group,
		next:     connection,
		identity: identity,
		known:    make(map[livekit.ParticipantIdentity]knownParticipant),
	}
	group.Add(d)
	return d
}

// Stop sends the final report.
func (d *discoveryTracker) Stop() {
	if d == nil {
		return
	}

	d.group.Remove(d)

	d.mu.Lock()
	defer d.mu.Unlock()
	d.report(true)
}

// ResponseSent should be called after a response has been written to the client.
func (d *discoveryTracker) ResponseSent(res *livekit.SignalResponse) {
	if d == nil {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	switch m := res.Message.(type) {
	case *livekit.SignalResponse_Join:
		d.enterRoom(m.Join.GetRoom(), m.Join.GetParticipant())
		d.update(m.Join.GetOtherParticipants())

	case *livekit.SignalResponse_RoomMoved:
		d.enterRoom(m.RoomMoved.GetRoom(), m.RoomMoved.GetParticipant())
		d.update(m.RoomMoved.GetOtherParticipants())

	case *livekit.SignalResponse_RoomUpdate:
		// a client that reconnects learns the room only from this
		if roomID := livekit.RoomID(m.RoomUpdate.GetRoom().GetSid()); roomID != "" {
			d.next.RoomID = roomID
		}

	case *livekit.SignalResponse_Update:
		d.update(m.Update.GetParticipants())
	}
}

// Report passes on what was collected since the last report.
func (d *discoveryTracker) Report() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.report(false)
}

func (d *discoveryTracker) report(final bool) {
	if !final && len(d.next.Discoveries) == 0 && d.next.Truncated == d.truncatedReported {
		return
	}

	d.next.Number++
	report := d.next
	report.Final = final
	d.onReport(report)
	d.next.Discoveries = nil
	d.truncatedReported = d.next.Truncated
}

func (d *discoveryTracker) enterRoom(room *livekit.Room, participant *livekit.ParticipantInfo) {
	d.report(false)

	d.next.RoomID = livekit.RoomID(room.GetSid())
	d.next.ParticipantID = livekit.ParticipantID(participant.GetSid())
	d.identity = livekit.ParticipantIdentity(participant.GetIdentity())
	clear(d.known)
	d.next.Truncated = false
	d.truncatedReported = false
}

func (d *discoveryTracker) update(participants []*livekit.ParticipantInfo) {
	discovery := telemetry.Discovery{At: time.Now()}

	for _, pi := range participants {
		id := livekit.ParticipantID(pi.Sid)
		identity := livekit.ParticipantIdentity(pi.Identity)
		if identity == d.identity {
			continue
		}

		p, ok := d.known[identity]
		if pi.State == livekit.ParticipantInfo_DISCONNECTED {
			if p.id == id {
				delete(d.known, identity)
			}
			continue
		}
		// once one is left out, no more are added, as a later update would give it a wrong time
		if !ok && (d.next.Truncated || len(d.known) >= maxKnownParticipants) {
			d.next.Truncated = true
			continue
		}

		changed := false
		if p.id != id {
			p = knownParticipant{id: id}
			discovery.Participants = append(discovery.Participants, id)
			changed = true
		}
		for _, ti := range pi.Tracks {
			if trackID := livekit.TrackID(ti.Sid); !slices.Contains(p.tracks, trackID) {
				discovery.Tracks = append(discovery.Tracks, trackID)
				changed = true
			}
		}
		if changed || len(pi.Tracks) != len(p.tracks) {
			p.tracks = make([]livekit.TrackID, 0, len(pi.Tracks))
			for _, ti := range pi.Tracks {
				p.tracks = append(p.tracks, livekit.TrackID(ti.Sid))
			}
			d.known[identity] = p
		}
	}

	if len(discovery.Participants) != 0 || len(discovery.Tracks) != 0 {
		d.next.Discoveries = append(d.next.Discoveries, discovery)
	}
}

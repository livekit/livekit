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
	"errors"

	"github.com/livekit/livekit-server/pkg/telemetry"
	"github.com/livekit/protocol/egress"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/webhook"
)

type EgressLauncher interface {
	StartEgress(context.Context, *rpc.StartEgressRequest) (*livekit.EgressInfo, error)
	StopEgress(context.Context, *livekit.StopEgressRequest) (*livekit.EgressInfo, error)
}

// StartAutoEgress starts an auto-egress request and sends an egress failed webhook if it cannot be started
func StartAutoEgress(
	ctx context.Context,
	launcher EgressLauncher,
	ts telemetry.TelemetryService,
	req *rpc.StartEgressRequest,
	roomName livekit.RoomName,
	roomID livekit.RoomID,
) error {
	req.RoomId = string(roomID)

	err := errors.New("egress launcher not found")
	if launcher != nil {
		_, err = launcher.StartEgress(ctx, req)
	}
	if err == nil {
		return nil
	}

	info := &livekit.EgressInfo{
		RoomId:   string(roomID),
		RoomName: string(roomName),
		Status:   livekit.EgressStatus_EGRESS_FAILED,
		Error:    err.Error(),
	}
	switch r := req.Request.(type) {
	case *rpc.StartEgressRequest_Egress:
		egress.RedactStartEgressRequest(r.Egress)
		info.Request = &livekit.EgressInfo_Egress{Egress: r.Egress}
	case *rpc.StartEgressRequest_Participant:
		egress.RedactEncodedOutputs(r.Participant)
		info.Request = &livekit.EgressInfo_Participant{Participant: r.Participant}
	case *rpc.StartEgressRequest_Track:
		egress.RedactDirectOutputs(r.Track)
		info.Request = &livekit.EgressInfo_Track{Track: r.Track}
	}
	ts.NotifyEgressEvent(ctx, webhook.EventEgressEnded, info)
	return err
}

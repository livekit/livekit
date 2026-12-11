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

package rtc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/webhook"

	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

func TestStartAutoEgressFailureWebhook(t *testing.T) {
	t.Run("v2 request", func(t *testing.T) {
		ts := &telemetryfakes.FakeTelemetryService{}
		req := &rpc.StartEgressRequest{Request: &rpc.StartEgressRequest_Egress{Egress: &livekit.StartEgressRequest{
			RoomName: "room",
			Outputs:  []*livekit.Output{{Config: &livekit.Output_File{File: &livekit.FileOutput{}}}},
			Storage: &livekit.StorageConfig{Provider: &livekit.StorageConfig_S3{S3: &livekit.S3Upload{
				AccessKey: "AKIA",
				Secret:    "s3cret",
			}}},
		}}}

		require.Error(t, StartAutoEgress(context.Background(), nil, ts, req, "room", "RM_id"))

		require.Equal(t, 1, ts.NotifyEgressEventCallCount())
		_, event, info := ts.NotifyEgressEventArgsForCall(0)
		require.Equal(t, webhook.EventEgressEnded, event)
		require.Equal(t, livekit.EgressStatus_EGRESS_FAILED, info.Status)
		require.Equal(t, "RM_id", info.RoomId)
		s3 := info.GetEgress().GetStorage().GetS3()
		require.NotNil(t, s3)
		require.NotEqual(t, "AKIA", s3.AccessKey)
		require.NotEqual(t, "s3cret", s3.Secret)
	})

	t.Run("v1 participant request", func(t *testing.T) {
		ts := &telemetryfakes.FakeTelemetryService{}
		req := &rpc.StartEgressRequest{Request: &rpc.StartEgressRequest_Participant{Participant: &livekit.ParticipantEgressRequest{
			RoomName: "room",
			Identity: "alice",
			FileOutputs: []*livekit.EncodedFileOutput{{Output: &livekit.EncodedFileOutput_S3{S3: &livekit.S3Upload{
				AccessKey: "AKIA",
				Secret:    "s3cret",
			}}}},
		}}}

		require.Error(t, StartAutoEgress(context.Background(), nil, ts, req, "room", "RM_id"))

		_, _, info := ts.NotifyEgressEventArgsForCall(0)
		s3 := info.GetParticipant().GetFileOutputs()[0].GetS3()
		require.NotNil(t, s3)
		require.NotEqual(t, "AKIA", s3.AccessKey)
		require.NotEqual(t, "s3cret", s3.Secret)
	})
}

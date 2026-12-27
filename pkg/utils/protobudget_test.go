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

package utils

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/utils/decodebudget"
	"github.com/livekit/protocol/utils/protojson"
)

const testSignalSizeLimit = 2 << 20

func TestDecodeBudgetScalesWithSizeLimit(t *testing.T) {
	require.Equal(t, decodebudget.Proto{MaxFields: 262144, MaxDepth: 32, MaxDecodedBytes: 32 << 20}, DecodeBudget(testSignalSizeLimit))
	require.Equal(t, DecodeBudget(testSignalSizeLimit), DecodeBudget(0), "a path without a size limit uses the default signal budget")
	require.Equal(t, 10*DecodeBudget(1<<20).MaxFields, DecodeBudget(10<<20).MaxFields)
}

// The largest realistic messages pass the budget with half of it to spare, as
// binary and as JSON, and decode unchanged.
func TestDecodeBudgetAcceptsLargeRealisticMessages(t *testing.T) {
	sdp := strings.Repeat("a=candidate:1 1 udp 2122260223 192.0.2.1 61764 typ host generation 0\r\n", (testSignalSizeLimit-4096)/72)
	sids := make([]string, 100000)
	for i := range sids {
		sids[i] = fmt.Sprintf("TR_%012d", i)
	}
	tracks := make([]*livekit.ParticipantTracks, 2000)
	for i := range tracks {
		tracks[i] = &livekit.ParticipantTracks{ParticipantSid: fmt.Sprintf("PA_%012d", i), TrackSids: sids[i*6 : i*6+6]}
	}
	for name, msg := range map[string]*livekit.SignalRequest{
		"offer with a 2 MiB SDP":      {Message: &livekit.SignalRequest_Offer{Offer: &livekit.SessionDescription{Type: "offer", Sdp: sdp}}},
		"subscription to 100k tracks": {Message: &livekit.SignalRequest_Subscription{Subscription: &livekit.UpdateSubscription{TrackSids: sids, Subscribe: true}}},
		"sync state for 12k tracks": {Message: &livekit.SignalRequest_SyncState{SyncState: &livekit.SyncState{
			Subscription:      &livekit.UpdateSubscription{TrackSids: sids[:12000], Subscribe: true, ParticipantTracks: tracks},
			TrackSidsDisabled: sids[:2000],
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := proto.Marshal(msg)
			require.NoError(t, err)
			require.Less(t, len(data), testSignalSizeLimit)
			var decoded livekit.SignalRequest
			require.NoError(t, UnmarshalProtoBounded(data, &decoded, testSignalSizeLimit))
			require.True(t, proto.Equal(msg, &decoded))

			js, err := protojson.Marshal(msg)
			require.NoError(t, err)
			require.NoError(t, ValidateProtoJSONBounded(js, msg.ProtoReflect().Descriptor(), testSignalSizeLimit))

			// half the budget still accepts it
			half := DecodeBudget(testSignalSizeLimit)
			half.MaxFields /= 2
			half.MaxDecodedBytes /= 2
			require.NoError(t, half.Validate(data, msg.ProtoReflect().Descriptor()))
			require.NoError(t, half.ValidateProtoJSON(js, msg.ProtoReflect().Descriptor()))
		})
	}
}

// Empty repeated messages cost 2 bytes each on the wire, but decode to a
// struct each. The message is rejected before any of it is decoded.
func TestDecodeBudgetRejectsEmptyMessageAmplification(t *testing.T) {
	pub := make([]*livekit.TrackPublishedResponse, testSignalSizeLimit/2-8)
	for i := range pub {
		pub[i] = &livekit.TrackPublishedResponse{}
	}
	data, err := proto.Marshal(&livekit.SignalRequest{Message: &livekit.SignalRequest_SyncState{SyncState: &livekit.SyncState{PublishTracks: pub}}})
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), testSignalSizeLimit)
	var decoded livekit.SignalRequest
	require.ErrorIs(t, UnmarshalProtoBounded(data, &decoded, testSignalSizeLimit), ErrMessageComplexity)
	require.Nil(t, decoded.Message)
}

// Newer clients send fields this server does not know. Binary decoding keeps
// them, and JSON validation leaves unknown keys to the decoder, as before.
func TestDecodeBudgetKeepsUnknownFields(t *testing.T) {
	data, err := proto.Marshal(&livekit.SignalRequest{Message: &livekit.SignalRequest_Leave{Leave: &livekit.LeaveRequest{}}})
	require.NoError(t, err)
	data = protowire.AppendTag(data, 10000, protowire.BytesType)
	data = protowire.AppendString(data, "from a newer client")
	var decoded livekit.SignalRequest
	require.NoError(t, UnmarshalProtoBounded(data, &decoded, testSignalSizeLimit))
	require.NotNil(t, decoded.GetLeave())
	require.NotEmpty(t, decoded.ProtoReflect().GetUnknown())

	js := []byte(`{"leave":{"canReconnect":true,"futureField":{"nested":[1,2,3]}},"futureMessage":"x"}`)
	require.NoError(t, ValidateProtoJSONBounded(js, decoded.ProtoReflect().Descriptor(), testSignalSizeLimit))
	var fromJSON livekit.SignalRequest
	require.NoError(t, protojson.Unmarshal(js, &fromJSON))
	require.True(t, fromJSON.GetLeave().GetCanReconnect())
}

// API callers and JSON signal clients can send protojson in any form that
// protojson accepts. The budget check accepts each of them.
func TestDecodeBudgetAcceptsProtoJSONVariants(t *testing.T) {
	msgs := []proto.Message{
		&livekit.CreateRoomRequest{
			Name: "room", EmptyTimeout: 300, MaxParticipants: 50, Metadata: `{"k":"v"}`,
			Egress:      &livekit.RoomEgress{Room: &livekit.RoomCompositeEgressRequest{RoomName: "room", Layout: "grid", FileOutputs: []*livekit.EncodedFileOutput{{Filepath: "out.mp4"}}}},
			Agents:      []*livekit.RoomAgentDispatch{{AgentName: "agent", Metadata: "m"}},
			SyncStreams: true,
		},
		&livekit.UpdateParticipantRequest{Room: "room", Identity: "user", Attributes: map[string]string{"a": "1", "b": "2"}, Permission: &livekit.ParticipantPermission{CanPublish: true, CanPublishSources: []livekit.TrackSource{livekit.TrackSource_CAMERA, livekit.TrackSource_MICROPHONE}}},
		&livekit.SendDataRequest{Room: "room", Data: []byte("payload"), Kind: livekit.DataPacket_LOSSY, DestinationIdentities: []string{"a", "b"}},
		&livekit.SignalRequest{Message: &livekit.SignalRequest_AddTrack{AddTrack: &livekit.AddTrackRequest{Cid: "c", Type: livekit.TrackType_VIDEO, Width: 1280, Height: 720, Source: livekit.TrackSource_CAMERA, AudioFeatures: []livekit.AudioTrackFeature{livekit.AudioTrackFeature_TF_STEREO}}}},
		&livekit.SignalRequest{Message: &livekit.SignalRequest_Ping{Ping: 1700000000000}},
	}
	variants := map[string]protojson.MarshalOptions{
		"camelCase":     {},
		"proto names":   {UseProtoNames: true},
		"enum numbers":  {UseEnumNumbers: true},
		"with defaults": {EmitUnpopulated: true},
		"all of them":   {UseProtoNames: true, UseEnumNumbers: true, EmitUnpopulated: true},
	}
	for _, msg := range msgs {
		for name, opts := range variants {
			js, err := opts.Marshal(msg)
			require.NoError(t, err)
			require.NoError(t, ValidateProtoJSONBounded(js, msg.ProtoReflect().Descriptor(), testSignalSizeLimit), "%T %s: %s", msg, name, js)
		}
	}
	desc := (&livekit.CreateRoomRequest{}).ProtoReflect().Descriptor()
	for _, js := range []string{`{}`, `{"name":null,"agents":null,"egress":null}`, `{"emptyTimeout":"300","maxParticipants":50}`} {
		require.NoError(t, ValidateProtoJSONBounded([]byte(js), desc, testSignalSizeLimit), js)
	}
}

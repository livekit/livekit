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

package videolayerselector

import (
	"testing"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/livekit-server/pkg/sfu/buffer"
)

func TestVP9SelectsPacketThatStartsStream(t *testing.T) {
	v := NewVP9(logger.GetLogger())
	v.SetMax(buffer.VideoLayer{Spatial: 1, Temporal: 1})
	v.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 1})

	selectPacket := func(isKeyFrame bool) VideoLayerSelectorResult {
		return v.Select(&buffer.ExtPacket{
			Packet:     &rtp.Packet{},
			IsKeyFrame: isKeyFrame,
			VideoLayer: buffer.VideoLayer{Spatial: 0, Temporal: 0},
			VP9:        &codecs.VP9Packet{B: true, P: !isKeyFrame},
		}, 0)
	}

	require.False(t, selectPacket(false).IsSelected)

	result := selectPacket(true)
	require.True(t, result.IsSelected)
	require.True(t, result.IsSwitching)
	require.True(t, result.IsResuming)
}

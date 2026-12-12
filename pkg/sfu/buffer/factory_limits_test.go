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

package buffer

import (
	"testing"

	"github.com/pion/transport/v5/packetio"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/limits"
)

func TestFactoryBudgetSupportsNegotiatedMediaSections(t *testing.T) {
	f := NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()
	for i := range limits.MaxSDPMediaSections {
		// A subscriber needs RTCP readers for both the primary and RTX SSRC.
		require.IsType(t, &RTCPReader{}, f.GetOrNew(packetio.RTCPBufferPacket, uint32(2*i)))
		require.IsType(t, &RTCPReader{}, f.GetOrNew(packetio.RTCPBufferPacket, uint32(2*i+1)))
		// Leave capacity for a publisher's RTP and RTCP buffer per section too.
		ssrc := uint32(2*limits.MaxSDPMediaSections + i)
		require.IsType(t, &Buffer{}, f.GetOrNew(packetio.RTPBufferPacket, ssrc))
		require.IsType(t, &RTCPReader{}, f.GetOrNew(packetio.RTCPBufferPacket, ssrc))
	}
	for _, b := range f.rtpBuffers {
		require.NoError(t, b.Close())
	}
	for _, b := range f.rtcpReaders {
		require.NoError(t, b.Close())
	}
}

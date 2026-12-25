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

package limits

// Bounds on remote session descriptions, ICE candidates, and media buffers.
// Descriptions and fragments over a bound are rejected. Trickled candidates
// over MaxICECandidates are ignored.
const (
	// MaxPendingRemoteDescriptions bounds remote descriptions that wait in the
	// transport event queue.
	MaxPendingRemoteDescriptions = 4

	// MaxRemoteSDPSize bounds a remote SDP, an ICE fragment, and the SDP that
	// results when a fragment is applied.
	MaxRemoteSDPSize = 2 * 1024 * 1024

	// MaxSDPMediaSections bounds media sections in a remote description.
	MaxSDPMediaSections = 1028

	// MaxMediaBuffers bounds RTP and RTCP buffers in a participant's shared buffer
	// factory. It allows 4 buffers per media section: two subscriber RTCP readers
	// (primary and RTX) and a publisher RTP/RTCP pair. Over the bound, all
	// transports that share the factory are closed, because SRTP also keeps state
	// for unknown SSRCs.
	MaxMediaBuffers = MaxSDPMediaSections * 4

	// MaxSDPFormats bounds payload formats in one media section.
	MaxSDPFormats = 128

	// MaxSDPAttributesPerSection bounds attributes at session level and in each
	// media section.
	MaxSDPAttributesPerSection = 1024

	// MaxICECandidates bounds remote ICE candidates. It is one bound for all paths
	// that accept remote candidates: a remote description, an ICE fragment, and
	// trickled candidates. Trickled candidates count toward it until the next ICE
	// restart.
	MaxICECandidates = 256
)

// Bounds on what a remote peer can hold open on one transport. When the peer
// goes over a bound, the server fails the transport.
const (
	// MaxRemoteDataChannels bounds data channels that the remote peer has open
	// at one time.
	MaxRemoteDataChannels = 32

	// MaxDataChannelBufferedAmount bounds bytes queued to send on one data
	// channel. It applies even when the configurable
	// rtc.data_channel_max_buffered_amount is not set. The server fails the
	// transport instead of dropping reliable data.
	MaxDataChannelBufferedAmount = 16 * 1024 * 1024
)

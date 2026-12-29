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

package utils

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
)

// Do a fuzzy find for a codec in the list of codecs
// Used for lookup up a codec in an existing list to find a match
func CodecParametersFuzzySearch(needle webrtc.RTPCodecParameters, haystack []webrtc.RTPCodecParameters) (webrtc.RTPCodecParameters, error) {
	// First attempt to match on MimeType + SDPFmtpLine
	for _, c := range haystack {
		if mime.IsMimeTypeStringEqual(c.RTPCodecCapability.MimeType, needle.RTPCodecCapability.MimeType) &&
			c.RTPCodecCapability.SDPFmtpLine == needle.RTPCodecCapability.SDPFmtpLine {
			return c, nil
		}
	}

	// Fallback to just MimeType
	for _, c := range haystack {
		if mime.IsMimeTypeStringEqual(c.RTPCodecCapability.MimeType, needle.RTPCodecCapability.MimeType) {
			return c, nil
		}
	}

	return webrtc.RTPCodecParameters{}, webrtc.ErrCodecNotFound
}

// Given a CodecParameters find the RTX CodecParameters if one exists.
// The RTX fmtp line can carry other parameters next to apt, for example
// "apt=96;rtx-time=3000" (RFC 4588), so only the apt value is compared.
func FindRTXPayloadType(needle webrtc.PayloadType, haystack []webrtc.RTPCodecParameters) webrtc.PayloadType {
	aptStr := strconv.Itoa(int(needle))
	for _, c := range haystack {
		for param := range strings.SplitSeq(c.SDPFmtpLine, ";") {
			key, value, found := strings.Cut(param, "=")
			if found && strings.EqualFold(strings.TrimSpace(key), "apt") && strings.TrimSpace(value) == aptStr {
				return c.PayloadType
			}
		}
	}

	return webrtc.PayloadType(0)
}

// matches useinbandfec=1 as one fmtp parameter, ignoring case and spaces around the parameter and the "="
var fecEnabledRegex = regexp.MustCompile(`(?i)(^|;)\s*useinbandfec\s*=\s*1\s*(;|$)`)

// IsFECEnabled reports whether codec carries opus in-band FEC. For RED, it checks the opus codec in codecs.
func IsFECEnabled(codec webrtc.RTPCodecParameters, codecs []webrtc.RTPCodecParameters) bool {
	switch {
	case mime.IsMimeTypeStringRED(codec.MimeType):
		for _, c := range codecs {
			if mime.IsMimeTypeStringOpus(c.MimeType) {
				return fecEnabledRegex.MatchString(c.SDPFmtpLine)
			}
		}
		return false

	case mime.IsMimeTypeStringAudio(codec.MimeType):
		return fecEnabledRegex.MatchString(codec.SDPFmtpLine)

	default:
		return false
	}
}

// GetHeaderExtensionID returns the ID of a header extension, or 0 if not found
func GetHeaderExtensionID(extensions []interceptor.RTPHeaderExtension, extension webrtc.RTPHeaderExtensionCapability) int {
	for _, h := range extensions {
		if extension.URI == h.URI {
			return h.ID
		}
	}
	return 0
}

var (
	ErrInvalidRTPVersion      = errors.New("invalid RTP version")
	ErrRTPPayloadTypeMismatch = errors.New("RTP payload type mismatch")
	ErrRTPSSRCMismatch        = errors.New("RTP SSRC mismatch")
)

// ValidateRTPPacket checks for a valid RTP packet and returns an error if fields are incorrect
func ValidateRTPPacket(pkt *rtp.Packet, expectedPayloadType uint8, expectedSSRC uint32) error {
	if pkt.Version != 2 {
		return fmt.Errorf("%w, expected: 2, actual: %d", ErrInvalidRTPVersion, pkt.Version)
	}

	if expectedPayloadType != 0 && pkt.PayloadType != expectedPayloadType {
		return fmt.Errorf("%w, expected: %d, actual: %d", ErrRTPPayloadTypeMismatch, expectedPayloadType, pkt.PayloadType)
	}

	if expectedSSRC != 0 && pkt.SSRC != expectedSSRC {
		return fmt.Errorf("%w, expected: %d, actual: %d", ErrRTPSSRCMismatch, expectedSSRC, pkt.SSRC)
	}

	return nil
}

// SetRTPHeaderExtension sets a header extension, using the two-byte format when
// the ID or the payload does not fit the one-byte one. rtp.Header.SetExtension
// picks the format from the size of the first payload only, so an ID above 14
// overflows its 4 bits and makes every extension in the packet unreadable.
func SetRTPHeaderExtension(hdr *rtp.Header, id uint8, payload []byte) error {
	if id <= 14 && len(payload) <= 16 {
		return hdr.SetExtension(id, payload)
	}

	if !hdr.Extension {
		hdr.Extension = true
		hdr.ExtensionProfile = rtp.ExtensionProfileTwoByte
	}
	return hdr.SetExtensionWithProfile(id, payload, rtp.ExtensionProfileTwoByte)
}

func IsSimulcastMode(m livekit.VideoLayer_Mode) bool {
	return m == livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM || m == livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM_INCOMPLETE_RTCP_SR
}

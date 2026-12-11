package rtc

import (
	"errors"

	"github.com/pion/sdp/v3"

	"github.com/livekit/livekit-server/pkg/limits"
	lksdp "github.com/livekit/protocol/sdp"
)

var ErrRemoteDescriptionLimit = errors.New("remote description exceeds transport limits")

func validateICEFragment(f *lksdp.SDPFragment) error {
	if len(f.Candidates()) > limits.MaxICECandidates {
		return ErrInvalidSDPFragment
	}
	return nil
}

func validateRemoteSDP(parsed *sdp.SessionDescription) error {
	if len(parsed.MediaDescriptions) > limits.MaxSDPMediaSections || len(parsed.Attributes) > limits.MaxSDPAttributesPerSection {
		return ErrRemoteDescriptionLimit
	}
	numCandidates := 0
	countCandidates := func(attrs []sdp.Attribute) {
		for _, a := range attrs {
			if a.IsICECandidate() {
				numCandidates++
			}
		}
	}
	countCandidates(parsed.Attributes)
	for _, md := range parsed.MediaDescriptions {
		if len(md.MediaName.Formats) > limits.MaxSDPFormats || len(md.Attributes) > limits.MaxSDPAttributesPerSection {
			return ErrRemoteDescriptionLimit
		}
		countCandidates(md.Attributes)
	}
	if numCandidates > limits.MaxICECandidates {
		return ErrRemoteDescriptionLimit
	}
	return nil
}

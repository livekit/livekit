package rtc

import (
	"errors"

	"github.com/pion/sdp/v3"

	lksdp "github.com/livekit/protocol/sdp"
)

const (
	maxRemoteSDPSize           = 2 * 1024 * 1024
	maxSDPMediaSections        = 1028
	maxSDPFormats              = 128
	maxSDPAttributesPerSection = 1024
	maxSDPICECandidates        = 256
)

var ErrRemoteDescriptionLimit = errors.New("remote description exceeds transport limits")

func validateICEFragment(f *lksdp.SDPFragment) error {
	if len(f.Candidates()) > maxSDPICECandidates {
		return ErrInvalidSDPFragment
	}
	return nil
}

func validateRemoteSDP(parsed *sdp.SessionDescription) error {
	if len(parsed.MediaDescriptions) > maxSDPMediaSections || len(parsed.Attributes) > maxSDPAttributesPerSection {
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
		if len(md.MediaName.Formats) > maxSDPFormats || len(md.Attributes) > maxSDPAttributesPerSection {
			return ErrRemoteDescriptionLimit
		}
		countCandidates(md.Attributes)
	}
	if numCandidates > maxSDPICECandidates {
		return ErrRemoteDescriptionLimit
	}
	return nil
}

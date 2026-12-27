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

package agent

import (
	"fmt"
	"slices"
	"strings"

	protoagent "github.com/livekit/protocol/agent"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
)

// jobTokenKinds are the participant kinds a job token may carry.
var jobTokenKinds = []string{
	"",
	strings.ToLower(livekit.ParticipantInfo_STANDARD.String()),
	strings.ToLower(livekit.ParticipantInfo_AGENT.String()),
}

// authorizeJobToken is the JobTokenAuthorizer of a worker's own requests. A
// job may ask for every claim but the ones refusedJobTokenClaim names: a job
// calls the server APIs and joins other rooms with these tokens, so they are
// not limited to its room. Its participant kind is limited to the kinds of a
// job's participants, and it may ask only for the kind details the server puts
// on its join token.
func (w *Worker) authorizeJobToken(_ *livekit.Job, grants *auth.ClaimGrants) (*auth.ClaimGrants, error) {
	if claim := refusedJobTokenClaim(grants); claim != "" {
		return nil, fmt.Errorf("%w: %s", protoagent.ErrClaimNotAllowed, claim)
	}
	// a token's kind is read without regard to case
	if !slices.Contains(jobTokenKinds, strings.ToLower(grants.Kind)) {
		return nil, fmt.Errorf("%w: kind %q", protoagent.ErrClaimNotAllowed, grants.Kind)
	}
	for _, d := range grants.KindDetails {
		// read the way the server reads kind details from a token
		v, ok := livekit.ParticipantInfo_KindDetail_value[strings.ToUpper(d)]
		if !ok || !slices.Contains(w.KindDetails, livekit.ParticipantInfo_KindDetail(v)) {
			return nil, fmt.Errorf("%w: kindDetails %q", protoagent.ErrClaimNotAllowed, d)
		}
	}
	return grants, nil
}

// refusedJobTokenClaim returns the first claim of g that a job token never
// carries, or "" when it has none. sha256 and video.agent are refused when the
// claims are parsed.
func refusedJobTokenClaim(g *auth.ClaimGrants) string {
	switch {
	// marks the egress recorder, which a room treats as no participant
	case g.Video != nil && g.Video.Recorder:
		return "video.recorder"
	case g.SIP != nil && g.SIP.Admin:
		return "sip.admin"
	case g.Agent != nil && g.Agent.Admin:
		return "agent.admin"
	case g.Agent != nil && g.Agent.SimulationAdmin:
		return "agent.simulationAdmin"
	// every thread and scope
	case g.AgentThread != nil && g.AgentThread.All:
		return "agentThread.all"
	// not bound to a database; access to named databases is allowed
	case g.AgentDatabase != nil && g.AgentDatabase.Create:
		return "agentDatabase.create"
	case g.AgentDatabase != nil && g.AgentDatabase.List:
		return "agentDatabase.list"
	}
	return ""
}

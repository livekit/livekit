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
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"
)

func TestNominationFollower(t *testing.T) {
	host := func(network string, port int) ice.Candidate {
		c, err := ice.NewCandidateHost(&ice.CandidateHostConfig{Network: network, Address: "10.0.0.1", Port: port, Component: 1})
		require.NoError(t, err)
		return c
	}
	webrtcPair := func(proto webrtc.ICEProtocol, localPort, remotePort uint16) *webrtc.ICECandidatePair {
		return &webrtc.ICECandidatePair{
			Local:  &webrtc.ICECandidate{Protocol: proto, Address: "10.0.0.1", Port: localPort},
			Remote: &webrtc.ICECandidate{Protocol: proto, Address: "10.0.0.1", Port: remotePort},
		}
	}
	useCandidate := stun.MustBuild(stun.BindingRequest, ice.UseCandidate())
	plain := stun.MustBuild(stun.BindingRequest)

	udpLocal, udpRemote := host("udp", 1000), host("udp", 2000)
	tcpLocal, tcpRemote := host("tcp", 1001), host("tcp", 2001)

	setup := func() (*nominationFollower, *ice.CandidatePair, *ice.CandidatePair, *time.Time) {
		now := time.Now()
		f := newNominationFollower(logger.GetLogger())
		f.now = func() time.Time { return now }

		udp := &ice.CandidatePair{Local: udpLocal, Remote: udpRemote}
		udp.UpdateRequestReceived()
		require.False(t, f.handleBindingRequest(useCandidate, udpLocal, udpRemote, udp))
		f.setSelectedPair(webrtcPair(webrtc.ICEProtocolUDP, 1000, 2000))

		tcp := &ice.CandidatePair{Local: tcpLocal, Remote: tcpRemote}
		tcp.UpdateRoundTripTime(time.Millisecond)
		now = udp.LastRequestReceivedAt()
		return f, udp, tcp, &now
	}

	t.Run("follows nomination once the selected pair is idle", func(t *testing.T) {
		f, _, tcp, now := setup()
		*now = now.Add(nominationFollowStaleAfter)
		require.True(t, f.handleBindingRequest(useCandidate, tcpLocal, tcpRemote, tcp))
	})

	t.Run("follows once while pion reports the selection", func(t *testing.T) {
		f, _, tcp, now := setup()
		*now = now.Add(nominationFollowStaleAfter)
		require.True(t, f.handleBindingRequest(useCandidate, tcpLocal, tcpRemote, tcp))
		require.False(t, f.handleBindingRequest(useCandidate, tcpLocal, tcpRemote, tcp))
	})

	t.Run("keeps the selected pair across delayed selection reports", func(t *testing.T) {
		f, _, tcp, now := setup()
		udp2Local, udp2Remote := host("udp", 1002), host("udp", 2002)
		udp2 := &ice.CandidatePair{Local: udp2Local, Remote: udp2Remote}
		udp2.UpdateRequestReceived()
		*now = udp2.LastRequestReceivedAt()
		require.False(t, f.handleBindingRequest(useCandidate, udp2Local, udp2Remote, udp2))
		f.setSelectedPair(webrtcPair(webrtc.ICEProtocolUDP, 1000, 2000))
		f.setSelectedPair(webrtcPair(webrtc.ICEProtocolUDP, 1002, 2002))

		*now = now.Add(nominationFollowStaleAfter)
		require.True(t, f.handleBindingRequest(useCandidate, tcpLocal, tcpRemote, tcp))
	})

	t.Run("forgets idle pairs other than the selected one", func(t *testing.T) {
		f, udp, tcp, now := setup()
		udp2Local, udp2Remote := host("udp", 1002), host("udp", 2002)
		udp2 := &ice.CandidatePair{Local: udp2Local, Remote: udp2Remote}
		udp2.UpdateRequestReceived()
		*now = udp2.LastRequestReceivedAt()
		require.False(t, f.handleBindingRequest(plain, udp2Local, udp2Remote, udp2))
		require.Len(t, f.pairs, 2)

		*now = now.Add(nominationFollowForgetAfter + time.Second)
		require.False(t, f.handleBindingRequest(plain, tcpLocal, tcpRemote, tcp))
		require.Len(t, f.pairs, 2)
		require.Same(t, udp, f.pairs[f.selected])
		require.Same(t, tcp, f.pairs[iceCandidatePairKey(tcpLocal, tcpRemote)])
	})

	t.Run("keeps an active selected pair", func(t *testing.T) {
		f, _, tcp, now := setup()
		*now = now.Add(nominationFollowStaleAfter - time.Millisecond)
		require.False(t, f.handleBindingRequest(useCandidate, tcpLocal, tcpRemote, tcp))
	})

	t.Run("needs USE-CANDIDATE", func(t *testing.T) {
		f, _, tcp, now := setup()
		*now = now.Add(time.Minute)
		require.False(t, f.handleBindingRequest(plain, tcpLocal, tcpRemote, tcp))
	})

	t.Run("needs a pair with a check response", func(t *testing.T) {
		f, _, _, now := setup()
		*now = now.Add(time.Minute)
		unchecked := &ice.CandidatePair{Local: tcpLocal, Remote: tcpRemote}
		require.False(t, f.handleBindingRequest(useCandidate, tcpLocal, tcpRemote, unchecked))
	})

	t.Run("ignores the selected pair itself", func(t *testing.T) {
		f, udp, _, now := setup()
		*now = now.Add(time.Minute)
		require.False(t, f.handleBindingRequest(useCandidate, udpLocal, udpRemote, udp))
	})
}

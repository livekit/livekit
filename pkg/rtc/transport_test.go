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

package rtc

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/dtls/v4/pkg/protocol/handshake"
	"github.com/pion/sdp/v3"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5/packetio"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/livekit-server/pkg/rtc/transport"
	"github.com/livekit/livekit-server/pkg/rtc/transport/transportfakes"
	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	"github.com/livekit/livekit-server/pkg/sfu/datachannel"
	"github.com/livekit/livekit-server/pkg/testutils"
	"github.com/livekit/protocol/codecs/mime"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/logger/zaputil"
	lksdp "github.com/livekit/protocol/sdp"
)

func TestMissingAnswerDuringICERestart(t *testing.T) {
	params := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
	}

	paramsA := params
	handlerA := &transportfakes.FakeHandler{}
	paramsA.Handler = handlerA
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	paramsB := params
	handlerB := &transportfakes.FakeHandler{}
	paramsB.Handler = handlerB
	paramsB.IsOfferer = false
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)

	// exchange ICE
	handleICEExchange(t, transportA, transportB, handlerA, handlerB)

	connectTransports(t, transportA, transportB, handlerA, handlerB, false, 1, 1)
	require.True(t, iceConnected(transportA.pc))
	require.True(t, iceConnected(transportB.pc))

	var negotiationState atomic.Value
	transportA.OnNegotiationStateChanged(func(state transport.NegotiationState) {
		negotiationState.Store(state)
	})

	// offer again, but missed
	var offerReceived atomic.Bool
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, _offerId uint32, _midToTrackID map[string]string) error {
		require.Equal(t, webrtc.SignalingStateHaveLocalOffer, transportA.pc.SignalingState())
		require.Equal(t, transport.NegotiationStateRemote, negotiationState.Load().(transport.NegotiationState))
		offerReceived.Store(true)
		return nil
	})
	transportA.Negotiate(true)
	require.Eventually(t, func() bool {
		return offerReceived.Load()
	}, 10*time.Second, time.Millisecond*10, "transportA offer not received")

	connectTransports(t, transportA, transportB, handlerA, handlerB, true, 1, 1)
	require.True(t, iceConnected(transportA.pc))
	require.True(t, iceConnected(transportB.pc))

	transportA.Close()
	transportB.Close()
}

func TestNegotiationTiming(t *testing.T) {
	params := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
	}

	paramsA := params
	handlerA := &transportfakes.FakeHandler{}
	paramsA.Handler = handlerA
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	_, err = transportA.pc.CreateDataChannel(LossyDataChannel, nil)
	require.NoError(t, err)

	paramsB := params
	handlerB := &transportfakes.FakeHandler{}
	paramsB.Handler = handlerB
	paramsB.IsOfferer = false
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)

	require.False(t, transportA.IsEstablished())
	require.False(t, transportB.IsEstablished())

	handleICEExchange(t, transportA, transportB, handlerA, handlerB)
	firstOffer := atomic.Value{}
	firstOfferId := atomic.Uint32{}
	secondOffer := atomic.Value{}
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		if _, ok := firstOffer.Load().(*webrtc.SessionDescription); !ok {
			firstOffer.Store(&sd)
			firstOfferId.Store(offerId)
		} else {
			secondOffer.Store(&sd)
		}
		return nil
	})

	var negotiationState atomic.Value
	transportA.OnNegotiationStateChanged(func(state transport.NegotiationState) {
		negotiationState.Store(state)
	})

	// initial offer
	transportA.Negotiate(true)
	require.Eventually(t, func() bool {
		state, ok := negotiationState.Load().(transport.NegotiationState)
		if !ok {
			return false
		}

		return state == transport.NegotiationStateRemote
	}, 10*time.Second, 10*time.Millisecond, "negotiation state does not match NegotiateStateRemote")

	// second try, should've flipped transport status to retry
	transportA.Negotiate(true)
	require.Eventually(t, func() bool {
		state, ok := negotiationState.Load().(transport.NegotiationState)
		if !ok {
			return false
		}

		return state == transport.NegotiationStateRetry
	}, 10*time.Second, 10*time.Millisecond, "negotiation state does not match NegotiateStateRetry")

	// third try, should've stayed at retry
	transportA.Negotiate(true)
	time.Sleep(100 * time.Millisecond) // some time to process the negotiate event
	require.Eventually(t, func() bool {
		state, ok := negotiationState.Load().(transport.NegotiationState)
		if !ok {
			return false
		}

		return state == transport.NegotiationStateRetry
	}, 10*time.Second, 10*time.Millisecond, "negotiation state does not match NegotiateStateRetry")

	require.Eventually(t, func() bool {
		_, ok := firstOffer.Load().(*webrtc.SessionDescription)
		if !ok {
			return false
		}
		if firstOfferId.Load() == 0 {
			return false
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "first offer not received yet")

	handlerB.OnAnswerCalls(func(answer webrtc.SessionDescription, answerId uint32, _midToTrackID map[string]string) error {
		transportA.HandleRemoteDescription(answer, answerId)
		return nil
	})
	transportB.HandleRemoteDescription(*firstOffer.Load().(*webrtc.SessionDescription), firstOfferId.Load())

	require.Eventually(t, func() bool {
		return transportA.IsEstablished()
	}, 10*time.Second, time.Millisecond*10, "transportA is not established")
	require.Eventually(t, func() bool {
		return transportB.IsEstablished()
	}, 10*time.Second, time.Millisecond*10, "transportB is not established")

	// offerer should send another offer after processing the answer
	// as there were forced negotiations a couple of time above
	require.Eventually(t, func() bool {
		state, ok := negotiationState.Load().(transport.NegotiationState)
		if !ok {
			return false
		}

		return state == transport.NegotiationStateRemote
	}, 10*time.Second, 10*time.Millisecond, "negotiation state does not match NegotiateStateRemote")
	_, ok := secondOffer.Load().(*webrtc.SessionDescription)
	require.True(t, ok)

	transportA.Close()
	transportB.Close()
}

func TestFirstNegotiationUsesFastDebounce(t *testing.T) {
	offered := make(chan string, 2)
	newOfferer := func(name string) *PCTransport {
		handler := &transportfakes.FakeHandler{}
		handler.OnOfferCalls(func(webrtc.SessionDescription, uint32, map[string]string) error {
			select {
			case offered <- name:
			default:
			}
			return nil
		})
		transport, err := NewPCTransport(TransportParams{
			Config:    &WebRTCConfig{},
			IsOfferer: true,
			Handler:   handler,
		})
		require.NoError(t, err)
		t.Cleanup(transport.Close)
		_, err = transport.pc.CreateDataChannel(ReliableDataChannel, nil)
		require.NoError(t, err)
		return transport
	}

	// a transport that negotiated just now waits for the full debounce
	recent := newOfferer("recent")
	recent.lock.Lock()
	recent.updateLastNegotiateLocked()
	recent.lock.Unlock()
	recent.Negotiate(false)

	// a new transport starts later, but its first offer uses the fast debounce and goes out first
	time.Sleep(20 * time.Millisecond)
	newOfferer("fresh").Negotiate(false)

	for _, want := range []string{"fresh", "recent"} {
		select {
		case got := <-offered:
			require.Equal(t, want, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("no offer from %s", want)
		}
	}
}

func TestDTLSHandshakeSkipsHelloVerify(t *testing.T) {
	// the SFU offers as on the subscriber connection, and a plain pion peer answers active like a browser,
	// so the SFU is the DTLS server and only the peer sends ClientHello
	handler := &transportfakes.FakeHandler{}
	sfu, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, IsOfferer: true, Handler: handler})
	require.NoError(t, err)
	defer sfu.Close()
	_, err = sfu.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	var clientHellos atomic.Int32
	se := webrtc.SettingEngine{}
	require.NoError(t, se.SetAnsweringDTLSRole(webrtc.DTLSRoleClient))
	se.SetDTLSClientHelloMessageHook(func(m handshake.MessageClientHello) handshake.Message {
		clientHellos.Inc()
		return &m
	})
	client, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()

	var lock sync.Mutex
	var pending []webrtc.ICECandidateInit
	hasOffer := false
	handler.OnICECandidateCalls(func(c *webrtc.ICECandidate, _ livekit.SignalTarget) error {
		if c == nil {
			return nil
		}
		lock.Lock()
		defer lock.Unlock()
		if !hasOffer {
			pending = append(pending, c.ToJSON())
			return nil
		}
		return client.AddICECandidate(c.ToJSON())
	})
	client.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			sfu.AddICECandidate(c.ToJSON())
		}
	})
	handler.OnOfferCalls(func(offer webrtc.SessionDescription, offerId uint32, _ map[string]string) error {
		lock.Lock()
		if err := client.SetRemoteDescription(offer); err != nil {
			lock.Unlock()
			return err
		}
		hasOffer = true
		for _, c := range pending {
			_ = client.AddICECandidate(c)
		}
		lock.Unlock()

		answer, err := client.CreateAnswer(nil)
		if err != nil {
			return err
		}
		if err := client.SetLocalDescription(answer); err != nil {
			return err
		}
		return sfu.HandleRemoteDescription(answer, offerId)
	})
	sfu.Negotiate(true)

	require.Eventually(t, func() bool {
		return sfu.IsEstablished() && client.ConnectionState() == webrtc.PeerConnectionStateConnected
	}, 10*time.Second, 10*time.Millisecond, "transports did not connect")

	// a HelloVerifyRequest from the SFU makes the peer send its ClientHello a second time, with the cookie
	require.Equal(t, int32(1), clientHellos.Load())
}

func TestFirstOfferMissedDuringICERestart(t *testing.T) {
	params := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
	}

	paramsA := params
	handlerA := &transportfakes.FakeHandler{}
	paramsA.Handler = handlerA
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	paramsB := params
	handlerB := &transportfakes.FakeHandler{}
	paramsB.Handler = handlerB
	paramsB.IsOfferer = false
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)

	// exchange ICE
	handleICEExchange(t, transportA, transportB, handlerA, handlerB)

	// first offer missed
	var firstOfferReceived atomic.Bool
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, _offerId uint32, _midToTrackID map[string]string) error {
		firstOfferReceived.Store(true)
		return nil
	})
	transportA.Negotiate(true)
	require.Eventually(t, func() bool {
		return firstOfferReceived.Load()
	}, 10*time.Second, 10*time.Millisecond, "first offer not received")

	// set offer/answer with restart ICE, will negotiate twice,
	// first one is recover from missed offer
	// second one is restartICE
	handlerB.OnAnswerCalls(func(answer webrtc.SessionDescription, answerId uint32, _midToTrackID map[string]string) error {
		transportA.HandleRemoteDescription(answer, answerId)
		return nil
	})

	var offerCount atomic.Int32
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		offerCount.Inc()

		// the second offer is a ice restart offer, so we wait transportB complete the ice gathering
		if transportB.pc.ICEGatheringState() == webrtc.ICEGatheringStateGathering {
			require.Eventually(t, func() bool {
				return transportB.pc.ICEGatheringState() == webrtc.ICEGatheringStateComplete
			}, 10*time.Second, time.Millisecond*10)
		}

		transportB.HandleRemoteDescription(sd, offerId)
		return nil
	})

	// first establish connection
	transportA.ICERestart()

	// ensure we are connected
	require.Eventually(t, func() bool {
		return iceConnected(transportA.pc) &&
			iceConnected(transportB.pc) &&
			offerCount.Load() == 2
	}, testutils.ConnectTimeout, 10*time.Millisecond, "transport did not connect")

	transportA.Close()
	transportB.Close()
}

func TestFirstAnswerMissedDuringICERestart(t *testing.T) {
	params := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
	}

	paramsA := params
	handlerA := &transportfakes.FakeHandler{}
	paramsA.Handler = handlerA
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	_, err = transportA.pc.CreateDataChannel(LossyDataChannel, nil)
	require.NoError(t, err)

	paramsB := params
	handlerB := &transportfakes.FakeHandler{}
	paramsB.Handler = handlerB
	paramsB.IsOfferer = false
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)

	// exchange ICE
	handleICEExchange(t, transportA, transportB, handlerA, handlerB)

	// first answer missed
	var firstAnswerReceived atomic.Bool
	handlerB.OnAnswerCalls(func(sd webrtc.SessionDescription, answerId uint32, _midToTrackID map[string]string) error {
		if firstAnswerReceived.Load() {
			transportA.HandleRemoteDescription(sd, answerId)
		} else {
			// do not send first answer so that remote misses the first answer
			firstAnswerReceived.Store(true)
		}
		return nil
	})
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		transportB.HandleRemoteDescription(sd, offerId)
		return nil
	})

	transportA.Negotiate(true)
	require.Eventually(t, func() bool {
		return transportB.pc.SignalingState() == webrtc.SignalingStateStable && firstAnswerReceived.Load()
	}, time.Second, 10*time.Millisecond, "transportB signaling state did not go to stable")

	// set offer/answer with restart ICE, will negotiate twice,
	// first one is recover from missed offer
	// second one is restartICE
	var offerCount atomic.Int32
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		offerCount.Inc()

		// the second offer is a ice restart offer, so we wait for transportB to complete ICE gathering
		if transportB.pc.ICEGatheringState() == webrtc.ICEGatheringStateGathering {
			require.Eventually(t, func() bool {
				return transportB.pc.ICEGatheringState() == webrtc.ICEGatheringStateComplete
			}, 10*time.Second, time.Millisecond*10)
		}

		transportB.HandleRemoteDescription(sd, offerId)
		return nil
	})

	// first establish connection
	transportA.ICERestart()

	// ensure we are connected
	require.Eventually(t, func() bool {
		return iceConnected(transportA.pc) &&
			iceConnected(transportB.pc) &&
			offerCount.Load() == 2
	}, testutils.ConnectTimeout, 10*time.Millisecond, "transport did not connect")

	transportA.Close()
	transportB.Close()
}

func TestRestartOfferAnsweredWhileGathering(t *testing.T) {
	// a STUN server that never answers keeps the server reflexive gathering of the answerer
	// running until it times out, as for a server that gathers against STUN servers
	stunConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer stunConn.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := stunConn.ReadFrom(buf); err != nil {
				return
			}
		}
	}()

	handlerA := &transportfakes.FakeHandler{}
	transportA, err := NewPCTransport(TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
		Handler:   handlerA,
	})
	require.NoError(t, err)
	defer transportA.Close()
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	configB := &WebRTCConfig{}
	configB.Configuration.ICEServers = []webrtc.ICEServer{{URLs: []string{"stun:" + stunConn.LocalAddr().String()}}}
	handlerB := &transportfakes.FakeHandler{}
	transportB, err := NewPCTransport(TransportParams{
		Config:    configB,
		IsOfferer: false,
		Handler:   handlerB,
	})
	require.NoError(t, err)
	defer transportB.Close()

	handleICEExchange(t, transportA, transportB, handlerA, handlerB)

	var answerCount atomic.Int32
	handlerB.OnAnswerCalls(func(answer webrtc.SessionDescription, answerId uint32, _midToTrackID map[string]string) error {
		answerCount.Inc()
		transportA.HandleRemoteDescription(answer, answerId)
		return nil
	})
	var offerCount atomic.Int32
	var gatheringAtRestartOffer atomic.Value
	handlerA.OnOfferCalls(func(offer webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		if offerCount.Inc() == 2 {
			gatheringAtRestartOffer.Store(transportB.pc.ICEGatheringState())
		}
		transportB.HandleRemoteDescription(offer, offerId)
		return nil
	})

	transportA.Negotiate(true)
	require.Eventually(t, func() bool {
		return answerCount.Load() == 1 && iceConnected(transportA.pc) && iceConnected(transportB.pc)
	}, testutils.ConnectTimeout, 10*time.Millisecond, "transports did not connect")

	// restart while the answerer is still gathering, it should answer without waiting for gathering to complete
	require.NoError(t, transportA.ICERestart())
	require.Eventually(t, func() bool {
		return answerCount.Load() == 2
	}, 2*time.Second, 10*time.Millisecond, "ICE restart offer not answered while gathering")
	require.Equal(t, webrtc.ICEGatheringStateGathering, gatheringAtRestartOffer.Load(), "restart offer did not arrive while gathering")

	require.Eventually(t, func() bool {
		return iceConnected(transportA.pc) && iceConnected(transportB.pc)
	}, testutils.ConnectTimeout, 10*time.Millisecond, "transports did not reconnect after ICE restart")
}

func TestNegotiationFailed(t *testing.T) {
	t.Parallel()
	params := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
	}

	paramsA := params
	handlerA := &transportfakes.FakeHandler{}
	paramsA.Handler = handlerA
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	paramsB := params
	handlerB := &transportfakes.FakeHandler{}
	paramsB.Handler = handlerB
	paramsB.IsOfferer = false
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)

	// exchange ICE
	handleICEExchange(t, transportA, transportB, handlerA, handlerB)

	// wait for transport to be connected before maiming the signalling channel
	connectTransports(t, transportA, transportB, handlerA, handlerB, false, 1, 1)

	// reset OnOffer to force a negotiation failure
	offerSent := make(chan struct{}, 1)
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		select {
		case offerSent <- struct{}{}:
		default:
		}
		return nil
	})
	var failed atomic.Int32
	handlerA.OnNegotiationFailedCalls(func() {
		failed.Inc()
	})

	// Capture a stale timeout version from the already-completed initial offer.
	transportA.signalStateCheckTimerMu.Lock()
	staleVersion := transportA.negotiateCounter - 1
	transportA.signalStateCheckTimerMu.Unlock()
	transportA.postEvent(event{signal: signalNegotiationTimeout, data: staleVersion})
	handled := make(chan struct{})
	transportA.eventsQueue.Enqueue(func(event) { close(handled) }, event{})
	<-handled
	require.Zero(t, failed.Load())

	transportA.Negotiate(true)
	<-offerSent

	// A stale timeout from an earlier offer must neither fail the new offer nor cancel its timer.
	transportA.postEvent(event{signal: signalNegotiationTimeout, data: staleVersion})
	handled = make(chan struct{})
	transportA.eventsQueue.Enqueue(func(event) { close(handled) }, event{})
	<-handled
	require.Zero(t, failed.Load())

	require.Eventually(t, func() bool {
		return failed.Load() == 1
	}, negotiationFailedTimeout+time.Second, 10*time.Millisecond, "negotiation failed")

	transportA.Close()
	transportB.Close()
}

func TestFilteringCandidates(t *testing.T) {
	params := TransportParams{
		Config: &WebRTCConfig{},
		EnabledPublishCodecs: []*livekit.Codec{
			{Mime: mime.MimeTypeOpus.String()},
			{Mime: mime.MimeTypeVP8.String()},
			{Mime: mime.MimeTypeH264.String()},
		},
		Handler: &transportfakes.FakeHandler{},
	}
	transport, err := NewPCTransport(params)
	require.NoError(t, err)

	_, err = transport.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	_, err = transport.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
	require.NoError(t, err)

	_, err = transport.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo)
	require.NoError(t, err)

	offer, err := transport.pc.CreateOffer(nil)
	require.NoError(t, err)

	offerGatheringComplete := webrtc.GatheringCompletePromise(transport.pc)
	require.NoError(t, transport.pc.SetLocalDescription(offer))
	<-offerGatheringComplete

	// should not filter out UDP candidates if TCP is not preferred
	offer = *transport.pc.LocalDescription()
	filteredOffer := transport.filterCandidates(offer, false, true)
	require.EqualValues(t, offer.SDP, filteredOffer.SDP)

	parsed, err := offer.Unmarshal()
	require.NoError(t, err)

	// add a couple of TCP candidates
	done := false
	for _, m := range parsed.MediaDescriptions {
		for _, a := range m.Attributes {
			if a.Key == sdp.AttrKeyCandidate {
				for idx, aa := range m.Attributes {
					if aa.Key == sdp.AttrKeyEndOfCandidates {
						modifiedAttributes := make([]sdp.Attribute, idx)
						copy(modifiedAttributes, m.Attributes[:idx])
						modifiedAttributes = append(modifiedAttributes, []sdp.Attribute{
							{
								Key:   sdp.AttrKeyCandidate,
								Value: "054225987 1 tcp 2124414975 159.203.70.248 7881 typ host tcptype passive",
							},
							{
								Key:   sdp.AttrKeyCandidate,
								Value: "054225987 2 tcp 2124414975 159.203.70.248 7881 typ host tcptype passive",
							},
						}...)
						m.Attributes = append(modifiedAttributes, m.Attributes[idx:]...)
						done = true
						break
					}
				}
			}
			if done {
				break
			}
		}
		if done {
			break
		}
	}
	bytes, err := parsed.Marshal()
	require.NoError(t, err)
	offer.SDP = string(bytes)

	parsed, err = offer.Unmarshal()
	require.NoError(t, err)

	getNumTransportTypeCandidates := func(sd *sdp.SessionDescription) (int, int) {
		numUDPCandidates := 0
		numTCPCandidates := 0
		for _, a := range sd.Attributes {
			if a.Key == sdp.AttrKeyCandidate {
				if strings.Contains(a.Value, "udp") {
					numUDPCandidates++
				}
				if strings.Contains(a.Value, "tcp") {
					numTCPCandidates++
				}
			}
		}
		for _, m := range sd.MediaDescriptions {
			for _, a := range m.Attributes {
				if a.Key == sdp.AttrKeyCandidate {
					if strings.Contains(a.Value, "udp") {
						numUDPCandidates++
					}
					if strings.Contains(a.Value, "tcp") {
						numTCPCandidates++
					}
				}
			}
		}
		return numUDPCandidates, numTCPCandidates
	}
	udp, tcp := getNumTransportTypeCandidates(parsed)
	require.NotZero(t, udp)
	require.Equal(t, 2, tcp)

	transport.SetPreferTCP(true)
	filteredOffer = transport.filterCandidates(offer, true, true)
	parsed, err = filteredOffer.Unmarshal()
	require.NoError(t, err)
	udp, tcp = getNumTransportTypeCandidates(parsed)
	require.Zero(t, udp)
	require.Equal(t, 2, tcp)

	transport.Close()
}

// iceConnected reports whether a peer connection's ICE has established. The
// controlling agent (the offerer) advances Connected -> Completed once its
// connectivity checks finish, so asserting exactly Connected races the poll
// against that transition; both states mean the transport is up.
func iceConnected(pc *webrtc.PeerConnection) bool {
	s := pc.ICEConnectionState()
	return s == webrtc.ICEConnectionStateConnected || s == webrtc.ICEConnectionStateCompleted
}

func handleICEExchange(t *testing.T, a, b *PCTransport, ah, bh *transportfakes.FakeHandler) {
	ah.OnICECandidateCalls(func(candidate *webrtc.ICECandidate, target livekit.SignalTarget) error {
		if candidate == nil {
			return nil
		}
		t.Logf("got ICE candidate from A: %v", candidate)
		b.AddICECandidate(candidate.ToJSON())
		return nil
	})
	bh.OnICECandidateCalls(func(candidate *webrtc.ICECandidate, target livekit.SignalTarget) error {
		if candidate == nil {
			return nil
		}
		t.Logf("got ICE candidate from B: %v", candidate)
		a.AddICECandidate(candidate.ToJSON())
		return nil
	})
}

func connectTransports(t *testing.T, offerer, answerer *PCTransport, offererHandler, answererHandler *transportfakes.FakeHandler, isICERestart bool, expectedOfferCount int32, expectedAnswerCount int32) {
	var offerCount atomic.Int32
	var answerCount atomic.Int32
	answererHandler.OnAnswerCalls(func(answer webrtc.SessionDescription, answerId uint32, _midToTrackID map[string]string) error {
		answerCount.Inc()
		offerer.HandleRemoteDescription(answer, answerId)
		return nil
	})

	offererHandler.OnOfferCalls(func(offer webrtc.SessionDescription, offerId uint32, _midToTrackID map[string]string) error {
		offerCount.Inc()
		answerer.HandleRemoteDescription(offer, offerId)
		return nil
	})

	if isICERestart {
		offerer.ICERestart()
	} else {
		offerer.Negotiate(true)
	}

	require.Eventually(t, func() bool {
		return offerCount.Load() == expectedOfferCount
	}, 10*time.Second, time.Millisecond*10, fmt.Sprintf("offer count mismatch, expected: %d, actual: %d", expectedOfferCount, offerCount.Load()))

	require.Eventually(t, func() bool {
		return iceConnected(offerer.pc)
	}, 10*time.Second, time.Millisecond*10, "offerer did not become connected")

	require.Eventually(t, func() bool {
		return answerCount.Load() == expectedAnswerCount
	}, 10*time.Second, time.Millisecond*10, fmt.Sprintf("answer count mismatch, expected: %d, actual: %d", expectedAnswerCount, answerCount.Load()))

	require.Eventually(t, func() bool {
		return iceConnected(answerer.pc)
	}, 10*time.Second, time.Millisecond*10, "answerer did not become connected")

	transportsConnected := untilTransportsConnected(offererHandler, answererHandler)
	transportsConnected.Wait()
}

func untilTransportsConnected(transports ...*transportfakes.FakeHandler) *sync.WaitGroup {
	var triggered sync.WaitGroup
	triggered.Add(len(transports))

	for _, t := range transports {
		var done atomic.Bool
		hdlr := func() {
			if done.CompareAndSwap(false, true) {
				triggered.Done()
			}
		}

		// register before checking the count, so a call in between is not missed
		t.OnInitialConnectedCalls(hdlr)
		if t.OnInitialConnectedCallCount() != 0 {
			hdlr()
		}
	}
	return &triggered
}

func TestConfigureAudioTransceiver(t *testing.T) {
	for _, testcase := range []struct {
		nack   bool
		stereo bool
	}{
		{false, false},
		{true, false},
		{false, true},
		{true, true},
	} {
		t.Run(fmt.Sprintf("nack=%v,stereo=%v", testcase.nack, testcase.stereo), func(t *testing.T) {
			var me webrtc.MediaEngine
			registerCodecs(&me, []*livekit.Codec{{Mime: mime.MimeTypeOpus.String()}}, RTCPFeedbackConfig{Audio: []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBNACK}}}, false)
			pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&me)).NewPeerConnection(webrtc.Configuration{})
			require.NoError(t, err)
			defer pc.Close()
			tr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
			require.NoError(t, err)

			configureSenderAudio(tr, testcase.stereo, testcase.nack, nil)
			codecs := tr.Sender().GetParameters().Codecs
			for _, codec := range codecs {
				if mime.IsMimeTypeStringOpus(codec.MimeType) {
					require.Equal(t, testcase.stereo, strings.Contains(codec.SDPFmtpLine, "sprop-stereo=1"))
					var nackEnabled bool
					for _, fb := range codec.RTCPFeedback {
						if fb.Type == webrtc.TypeRTCPFBNACK {
							nackEnabled = true
							break
						}
					}
					require.Equal(t, testcase.nack, nackEnabled)
				}
			}
		})
	}
}

func TestConfigureReceiverCodecsKeepsPreferredRTX(t *testing.T) {
	for _, comply := range []bool{true, false} {
		t.Run(fmt.Sprintf("complies=%v", comply), func(t *testing.T) {
			var me webrtc.MediaEngine
			require.NoError(t, registerCodecs(&me, []*livekit.Codec{
				{Mime: mime.MimeTypeVP8.String()},
				{Mime: mime.MimeTypeH264.String()},
				{Mime: mime.MimeTypeRTX.String()},
			}, RTCPFeedbackConfig{}, false))
			pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&me)).NewPeerConnection(webrtc.Configuration{})
			require.NoError(t, err)
			defer pc.Close()
			tr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
			require.NoError(t, err)

			configureReceiverCodecs(tr, mime.MimeTypeVP8.String(), comply)

			var vp8PT webrtc.PayloadType
			var hasH264, hasVP8RTX bool
			for _, c := range tr.Receiver().GetParameters().Codecs {
				switch {
				case mime.IsMimeTypeStringVP8(c.MimeType):
					vp8PT = c.PayloadType
				case mime.IsMimeTypeStringH264(c.MimeType):
					hasH264 = true
				}
			}
			for _, c := range tr.Receiver().GetParameters().Codecs {
				if mime.IsMimeTypeStringRTX(c.MimeType) && c.SDPFmtpLine == fmt.Sprintf("apt=%d", vp8PT) {
					hasVP8RTX = true
				}
			}
			require.NotZero(t, vp8PT)
			require.True(t, hasVP8RTX, "RTX of the preferred codec")
			require.Equal(t, comply, hasH264, "other codecs only when the client follows the answer order")
		})
	}
}

// the trimmed answer must keep the RTX of the preferred codec at the payload types the client offered
func TestTrimmedPublisherAnswerKeepsOfferedRTX(t *testing.T) {
	publishCodecs := []*livekit.Codec{
		{Mime: mime.MimeTypeVP8.String()},
		{Mime: mime.MimeTypeH264.String()},
		{Mime: mime.MimeTypeRTX.String()},
	}

	handler := &transportfakes.FakeHandler{}
	server, err := NewPCTransport(TransportParams{
		Config:               &WebRTCConfig{BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()},
		EnabledPublishCodecs: publishCodecs,
		Handler:              handler,
	})
	require.NoError(t, err)
	defer server.Close()

	// client payload types differ from the server's registration
	var clientME webrtc.MediaEngine
	for _, c := range []webrtc.RTPCodecParameters{
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 120},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=120"}, PayloadType: 124},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}, PayloadType: 126},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=126"}, PayloadType: 127},
	} {
		require.NoError(t, clientME.RegisterCodec(c, webrtc.RTPCodecTypeVideo))
	}
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&clientME)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()

	_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)
	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, client.SetLocalDescription(offer))

	// as the publisher does on the remote offer, for a client that does not follow the answer's codec order
	handler.OnSetRemoteDescriptionOfferCalls(func() {
		for _, tr := range server.pc.GetTransceivers() {
			if tr.Kind() == webrtc.RTPCodecTypeVideo {
				configureReceiverCodecs(tr, mime.MimeTypeVP8.String(), false)
			}
		}
	})
	var answer atomic.Pointer[webrtc.SessionDescription]
	handler.OnAnswerCalls(func(sd webrtc.SessionDescription, _ uint32, _ map[string]string) error {
		answer.Store(&sd)
		return nil
	})
	require.NoError(t, server.HandleRemoteDescription(*client.LocalDescription(), 1))

	require.Eventually(t, func() bool {
		return answer.Load() != nil
	}, 5*time.Second, 10*time.Millisecond, "server did not produce answer")

	parsed, err := answer.Load().Unmarshal()
	require.NoError(t, err)

	var payloads, rtpmaps, fmtps []string
	for _, m := range parsed.MediaDescriptions {
		if m.MediaName.Media != "video" {
			continue
		}
		payloads = append(payloads, m.MediaName.Formats...)
		for _, a := range m.Attributes {
			switch a.Key {
			case "rtpmap":
				rtpmaps = append(rtpmaps, a.Value)
			case "fmtp":
				fmtps = append(fmtps, a.Value)
			}
		}
	}
	require.ElementsMatch(t, []string{"120", "124"}, payloads, "video m-line must list only VP8 and its RTX")
	require.Contains(t, rtpmaps, "120 VP8/90000")
	require.Contains(t, rtpmaps, "124 rtx/90000")
	require.Contains(t, fmtps, "124 apt=120")
	for _, r := range rtpmaps {
		require.NotContains(t, r, "H264/", "answer must be trimmed to the preferred codec")
	}
	require.NotContains(t, fmtps, "127 apt=126", "RTX of a dropped codec must not stay")
}

// When answering a subscriber offer, the sender's audio payload type must echo
// the payload type the offer assigned (RFC 3264), otherwise Firefox decodes no
// audio. See https://github.com/livekit/livekit/issues/4599.
func TestConfigureAudioTransceiverEchoesOfferPayloadType(t *testing.T) {
	var me webrtc.MediaEngine
	registerCodecs(&me, []*livekit.Codec{{Mime: mime.MimeTypeOpus.String()}}, RTCPFeedbackConfig{Audio: []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBNACK}}}, false)
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&me)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer pc.Close()
	tr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	require.NoError(t, err)

	// offer mapped Opus to a payload type different from the server MediaEngine's.
	const offeredOpusPT = webrtc.PayloadType(109)
	configureSenderAudio(tr, false, true, map[mime.MimeType]webrtc.PayloadType{mime.MimeTypeOpus: offeredOpusPT})

	var found bool
	for _, codec := range tr.Sender().GetParameters().Codecs {
		if mime.IsMimeTypeStringOpus(codec.MimeType) {
			require.Equal(t, offeredOpusPT, codec.PayloadType)
			found = true
		}
	}
	require.True(t, found, "opus codec must be present in sender preferences")
}

// In single-PC mode the publisher PC carries both publish and subscribe
// directions. If the MediaEngine were built only from the publish codec list,
// the SDP offer would not advertise some codecs in the m-section even though
// the subscribe direction is supposed to support it. This regression-tests
// the union behavior in newPeerConnection: build the MediaEngine from publish +
// subscribe codec lists.
func TestSinglePCMediaEngineUnionsCodecs(t *testing.T) {
	videoMSectionCodecs := func(transport *PCTransport) []string {
		_, err := transport.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo)
		require.NoError(t, err)
		offer, err := transport.pc.CreateOffer(nil)
		require.NoError(t, err)
		parsed, err := offer.Unmarshal()
		require.NoError(t, err)
		var rtpmaps []string
		for _, m := range parsed.MediaDescriptions {
			if m.MediaName.Media != "video" {
				continue
			}
			for _, a := range m.Attributes {
				if a.Key == "rtpmap" {
					rtpmaps = append(rtpmaps, a.Value)
				}
			}
		}
		return rtpmaps
	}

	sdpHasH264 := func(rtpmaps []string) bool {
		for _, r := range rtpmaps {
			if strings.Contains(r, "H264/") {
				return true
			}
		}
		return false
	}

	publishOnly := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
	}
	subscribeOnly := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
		{Mime: mime.MimeTypeH264.String()},
	}

	// Control: only publish codecs set (dual-PC publisher PC). H.264 absent.
	dualPC, err := NewPCTransport(TransportParams{
		Config:               &WebRTCConfig{},
		EnabledPublishCodecs: publishOnly,
		Handler:              &transportfakes.FakeHandler{},
	})
	require.NoError(t, err)
	require.False(t, sdpHasH264(videoMSectionCodecs(dualPC)),
		"dual-PC publisher must not advertise H.264 when it's stripped from the publish list")

	// Single-PC publisher PC: both lists set. H.264 must appear.
	singlePC, err := NewPCTransport(TransportParams{
		Config:                 &WebRTCConfig{},
		EnabledPublishCodecs:   publishOnly,
		EnabledSubscribeCodecs: subscribeOnly,
		IsSendSide:             true,
		Handler:                &transportfakes.FakeHandler{},
	})
	require.NoError(t, err)
	require.True(t, sdpHasH264(videoMSectionCodecs(singlePC)),
		"single-PC publisher must advertise H.264 from the subscribe list even when it's stripped from the publish list")
}

// Regression test for restrictReceiverCodecsToPublishList: subscribe-only
// codecs (e.g., H.264) registered for subscriptions must not leak into the
// recv-side m-section of an answer, or the peer could publish them.
func TestSinglePCAnswerStripsSubscribeOnlyCodecsFromRecvSide(t *testing.T) {
	publishCodecs := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
	}
	subscribeCodecs := []*livekit.Codec{
		{Mime: mime.MimeTypeOpus.String()},
		{Mime: mime.MimeTypeVP8.String()},
		{Mime: mime.MimeTypeH264.String()},
	}

	handler := &transportfakes.FakeHandler{}
	server, err := NewPCTransport(TransportParams{
		Config:                 &WebRTCConfig{},
		EnabledPublishCodecs:   publishCodecs,
		EnabledSubscribeCodecs: subscribeCodecs,
		IsSendSide:             true,
		Handler:                handler,
	})
	require.NoError(t, err)
	defer server.Close()

	var clientME webrtc.MediaEngine
	require.NoError(t, registerCodecs(&clientME, subscribeCodecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&clientME)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()

	_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	require.NoError(t, err)
	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	require.Contains(t, offer.SDP, "H264/", "offer must advertise H.264")
	require.NoError(t, client.SetLocalDescription(offer))

	var answer atomic.Pointer[webrtc.SessionDescription]
	handler.OnAnswerCalls(func(sd webrtc.SessionDescription, _ uint32, _ map[string]string) error {
		answer.Store(&sd)
		return nil
	})
	require.NoError(t, server.HandleRemoteDescription(*client.LocalDescription(), 1))

	require.Eventually(t, func() bool {
		return answer.Load() != nil
	}, 5*time.Second, 10*time.Millisecond, "server did not produce answer")

	parsed, err := answer.Load().Unmarshal()
	require.NoError(t, err)

	var videoSection *sdp.MediaDescription
	for _, m := range parsed.MediaDescriptions {
		if m.MediaName.Media == "video" {
			videoSection = m
			break
		}
	}
	require.NotNil(t, videoSection, "answer missing video m-section")

	for _, a := range videoSection.Attributes {
		if a.Key != "rtpmap" {
			continue
		}
		require.NotContains(t, a.Value, "H264/",
			"answer must not advertise H.264 in recv-side m-section: %s", a.Value)
	}
}

// the parsed remote offer kept by the transport must follow every accepted offer
// and survive an offer that does not parse
func TestRemoteOfferParsedTracksOffers(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: mime.MimeTypeVP8.String()}}
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{
		Config: &WebRTCConfig{
			// offers from a real client carry RTX pairs that the transport registers here
			BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory(),
		},
		EnabledPublishCodecs: codecs,
		IsOfferer:            false,
		Handler:              handler,
	})
	require.NoError(t, err)
	defer tr.Close()

	var clientME webrtc.MediaEngine
	require.NoError(t, registerCodecs(&clientME, codecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&clientME)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()

	handler.OnAnswerCalls(func(sd webrtc.SessionDescription, _ uint32, _ map[string]string) error {
		return client.SetRemoteDescription(sd)
	})

	mids := func(parsed *sdp.SessionDescription) []string {
		var out []string
		for _, m := range parsed.MediaDescriptions {
			mid, _ := m.Attribute(sdp.AttrKeyMID)
			out = append(out, mid)
		}
		return out
	}

	var offerId uint32
	sendOffer := func(numSections int) {
		_, err := client.AddTransceiverFromKind(
			webrtc.RTPCodecTypeVideo,
			webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly},
		)
		require.NoError(t, err)
		offer, err := client.CreateOffer(nil)
		require.NoError(t, err)
		require.NoError(t, client.SetLocalDescription(offer))

		offerId++
		setCalls := handler.OnSetRemoteDescriptionOfferCallCount()
		require.NoError(t, tr.HandleRemoteDescription(offer, offerId))
		require.Eventually(t, func() bool {
			return handler.OnSetRemoteDescriptionOfferCallCount() > setCalls
		}, 5*time.Second, 10*time.Millisecond)

		parsed := tr.RemoteOfferParsed()
		require.NotNil(t, parsed)
		require.Len(t, parsed.MediaDescriptions, numSections)
		var want []string
		for _, tc := range client.GetTransceivers() {
			want = append(want, tc.Mid())
		}
		require.Equal(t, want, mids(parsed))

		// wait for the answer so that the client can offer again
		require.Eventually(t, func() bool {
			return client.SignalingState() == webrtc.SignalingStateStable
		}, 5*time.Second, 10*time.Millisecond)
	}

	sendOffer(1)
	sendOffer(2)

	// an offer that does not parse fails the negotiation and leaves the last parse alone
	before := tr.RemoteOfferParsed()
	failures := handler.OnNegotiationFailedCallCount()
	require.NoError(t, tr.HandleRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "not an sdp"}, offerId+1))
	require.Eventually(t, func() bool {
		return handler.OnNegotiationFailedCallCount() > failures
	}, 5*time.Second, 10*time.Millisecond)
	require.Same(t, before, tr.RemoteOfferParsed())
}

// in one-shot signalling mode an ICE restart arrives as an SDP fragment that is patched into
// the remote offer and set on pion directly, the stored parse must follow it
func TestRemoteOfferParsedFollowsICERestartFragment(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: mime.MimeTypeVP8.String()}}
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{
		Config: &WebRTCConfig{
			BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory(),
		},
		EnabledPublishCodecs:     codecs,
		IsOfferer:                false,
		UseOneShotSignallingMode: true,
		Handler:                  handler,
	})
	require.NoError(t, err)
	defer tr.Close()

	var clientME webrtc.MediaEngine
	require.NoError(t, registerCodecs(&clientME, codecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&clientME)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()

	_, err = client.AddTransceiverFromKind(
		webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly},
	)
	require.NoError(t, err)
	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, client.SetLocalDescription(offer))

	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	before := tr.RemoteOfferParsed()
	require.NotNil(t, before)
	ufrag, _, err := lksdp.ExtractICECredential(before)
	require.NoError(t, err)
	require.NotEqual(t, "restartUfrag", ufrag)

	_, _, err = tr.GetAnswer()
	require.NoError(t, err)

	mid := client.GetTransceivers()[0].Mid()
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\n" +
		"a=mid:" + mid + "\r\n" +
		"a=ice-ufrag:restartUfrag\r\n" +
		"a=ice-pwd:restartPwd0123456789abcdef\r\n" +
		"a=candidate:1 1 udp 2122260223 192.0.2.1 61764 typ host generation 0\r\n"
	answer, err := tr.HandleICERestartSDPFragment(fragment)
	require.NoError(t, err)
	require.NotEmpty(t, answer)

	after := tr.RemoteOfferParsed()
	require.NotSame(t, before, after)
	ufrag, pwd, err := lksdp.ExtractICECredential(after)
	require.NoError(t, err)
	require.Equal(t, "restartUfrag", ufrag)
	require.Equal(t, "restartPwd0123456789abcdef", pwd)
}

// in an ICE restart offer, libwebrtc gives a rejected section (port 0, outside BUNDLE) its own credentials
func TestICERestartOfferWithRejectedSection(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: mime.MimeTypeOpus.String()}, {Mime: mime.MimeTypeVP8.String()}}
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{
		Config: &WebRTCConfig{
			BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory(),
		},
		EnabledPublishCodecs: codecs,
		IsOfferer:            false,
		Handler:              handler,
	})
	require.NoError(t, err)
	defer tr.Close()

	var clientME webrtc.MediaEngine
	require.NoError(t, registerCodecs(&clientME, codecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&clientME)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()

	_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	require.NoError(t, err)
	video, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	require.NoError(t, err)

	handler.OnAnswerCalls(func(sd webrtc.SessionDescription, _ uint32, _ map[string]string) error {
		return client.SetRemoteDescription(sd)
	})
	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, client.SetLocalDescription(offer))
	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	require.Eventually(t, func() bool {
		return client.SignalingState() == webrtc.SignalingStateStable
	}, 5*time.Second, 10*time.Millisecond)

	// the restart offer the client would send after stopping its video transceiver
	restart, err := client.CreateOffer(&webrtc.OfferOptions{ICERestart: true})
	require.NoError(t, err)
	parsed, err := restart.Unmarshal()
	require.NoError(t, err)
	var bundle []string
	var restartUfrag string
	for _, m := range parsed.MediaDescriptions {
		mid := lksdp.GetMidValue(m)
		if mid != video.Mid() {
			bundle = append(bundle, mid)
			if restartUfrag == "" {
				restartUfrag, _ = m.Attribute("ice-ufrag")
			}
			continue
		}
		m.MediaName.Port.Value = 0
		for i, a := range m.Attributes {
			switch a.Key {
			case "ice-ufrag":
				m.Attributes[i].Value = "rejectedUfrag"
			case "ice-pwd":
				m.Attributes[i].Value = "rejectedPwd0123456789abcd"
			case webrtc.RTPTransceiverDirectionSendonly.String():
				m.Attributes[i].Key = webrtc.RTPTransceiverDirectionInactive.String()
			}
		}
	}
	for i, a := range parsed.Attributes {
		if a.Key == sdp.AttrKeyGroup {
			parsed.Attributes[i].Value = "BUNDLE " + strings.Join(bundle, " ")
		}
	}
	require.NotEmpty(t, restartUfrag)
	restartSDP, err := parsed.Marshal()
	require.NoError(t, err)

	answers := handler.OnAnswerCallCount()
	handler.OnAnswerCalls(func(webrtc.SessionDescription, uint32, map[string]string) error { return nil })
	require.NoError(t, tr.HandleRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: string(restartSDP)}, 2))
	require.Eventually(t, func() bool {
		return handler.OnAnswerCallCount() > answers || handler.OnNegotiationFailedCallCount() > 0
	}, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, handler.OnNegotiationFailedCallCount())

	ufrag, _, err := lksdp.ExtractICECredential(tr.RemoteOfferParsed())
	require.NoError(t, err)
	require.Equal(t, restartUfrag, ufrag)
}

func TestAnsweringDTLSRole(t *testing.T) {
	sdkInfo := func(sdk livekit.ClientInfo_SDK) ClientInfo {
		return ClientInfo{ClientInfo: &livekit.ClientInfo{Sdk: sdk}}
	}
	cases := []struct {
		name       string
		clientInfo ClientInfo
		expected   sdp.ConnectionRole
	}{
		{name: "js", clientInfo: sdkInfo(livekit.ClientInfo_JS), expected: sdp.ConnectionRolePassive},
		{name: "unknown sdk", clientInfo: ClientInfo{}, expected: sdp.ConnectionRoleActive},
		{name: "esp32", clientInfo: sdkInfo(livekit.ClientInfo_ESP32), expected: sdp.ConnectionRoleActive},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conf := &WebRTCConfig{}
			answerer, err := NewPCTransport(TransportParams{
				Config:          conf,
				ProtocolVersion: 16,
				ClientInfo:      c.clientInfo,
				Handler:         &transportfakes.FakeHandler{},
			})
			require.NoError(t, err)
			defer answerer.Close()

			offerer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
			require.NoError(t, err)
			defer offerer.Close()
			_, err = offerer.CreateDataChannel("test", nil)
			require.NoError(t, err)
			offer, err := offerer.CreateOffer(nil)
			require.NoError(t, err)

			require.NoError(t, answerer.pc.SetRemoteDescription(offer))
			answer, err := answerer.pc.CreateAnswer(nil)
			require.NoError(t, err)

			parsed, err := answer.Unmarshal()
			require.NoError(t, err)
			setup, ok := parsed.MediaDescriptions[0].Attribute(sdp.AttrKeyConnectionSetup)
			require.True(t, ok)
			require.Equal(t, c.expected.String(), setup)
		})
	}
}

func TestICELitePlacement(t *testing.T) {
	js := ClientInfo{ClientInfo: &livekit.ClientInfo{Sdk: livekit.ClientInfo_JS}}
	cases := []struct {
		name       string
		configLite bool // server use_ice_lite
		isOfferer  bool // true = subscriber (SFU offers); false = publisher (SFU answers)
		migration  bool
		expectLite bool
	}{
		{name: "subscriber honors lite", configLite: true, isOfferer: true, expectLite: true},
		{name: "subscriber full when off", configLite: false, isOfferer: true, expectLite: false},
		{name: "publisher stays full despite lite", configLite: true, isOfferer: false, expectLite: false},
		{name: "publisher full when off", configLite: false, isOfferer: false, expectLite: false},
		{name: "migrated publisher honors lite", configLite: true, isOfferer: false, migration: true, expectLite: true},
		{name: "migrated publisher lite when off", configLite: false, isOfferer: false, migration: true, expectLite: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conf := &WebRTCConfig{}
			conf.SettingEngine.SetLite(c.configLite)
			tr, err := NewPCTransport(TransportParams{
				Config:          conf,
				ProtocolVersion: 16,
				ClientInfo:      js,
				IsOfferer:       c.isOfferer,
				Migration:       c.migration,
				Handler:         &transportfakes.FakeHandler{},
			})
			require.NoError(t, err)
			defer tr.Close()

			var desc webrtc.SessionDescription
			if c.isOfferer {
				_, err = tr.pc.CreateDataChannel("test", nil)
				require.NoError(t, err)
				desc, err = tr.pc.CreateOffer(nil)
				require.NoError(t, err)
			} else {
				offerer, err2 := webrtc.NewPeerConnection(webrtc.Configuration{})
				require.NoError(t, err2)
				defer offerer.Close()
				_, err2 = offerer.CreateDataChannel("test", nil)
				require.NoError(t, err2)
				offer, err2 := offerer.CreateOffer(nil)
				require.NoError(t, err2)
				require.NoError(t, tr.pc.SetRemoteDescription(offer))
				desc, err = tr.pc.CreateAnswer(nil)
				require.NoError(t, err)
			}

			parsed, err := desc.Unmarshal()
			require.NoError(t, err)
			_, hasLite := parsed.Attribute(sdp.AttrKeyICELite)
			require.Equal(t, c.expectLite, hasLite, "a=ice-lite presence")
		})
	}
}

func TestShutdownICE(t *testing.T) {
	params := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
	}

	handlerA := &transportfakes.FakeHandler{}
	paramsA := params
	paramsA.Handler = handlerA
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	defer transportA.Close()
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	handlerB := &transportfakes.FakeHandler{}
	paramsB := params
	paramsB.Handler = handlerB
	paramsB.IsOfferer = false
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)
	defer transportB.Close()

	handleICEExchange(t, transportA, transportB, handlerA, handlerB)
	connectTransports(t, transportA, transportB, handlerA, handlerB, false, 1, 1)

	pair, err := transportB.iceTransport.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.NotNil(t, pair)
	bAddr := &net.UDPAddr{IP: net.ParseIP(pair.Local.Address), Port: int(pair.Local.Port)}
	blocalSDPParsed, err := transportB.pc.LocalDescription().Unmarshal()
	require.NoError(t, err)
	bUfrag, bPwd, err := lksdp.ExtractICECredential(blocalSDPParsed)
	require.NoError(t, err)
	alocalSDPParsed, err := transportA.pc.LocalDescription().Unmarshal()
	require.NoError(t, err)
	aUfrag, _, err := lksdp.ExtractICECredential(alocalSDPParsed)
	require.NoError(t, err)

	// a check from A's ufrag at a new address, as a remote would send on a new pair to this node
	conn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	defer conn.Close()
	probe := func() bool {
		req, err := stun.Build(
			stun.BindingRequest,
			stun.TransactionID,
			stun.NewUsername(bUfrag+":"+aUfrag),
			stun.RawAttribute{Type: stun.AttrPriority, Value: []byte{0x6e, 0x00, 0x00, 0xff}},
			stun.NewShortTermIntegrity(bPwd),
			stun.Fingerprint,
		)
		require.NoError(t, err)
		if _, err := conn.WriteToUDP(req.Raw, bAddr); err != nil {
			return false
		}

		buf := make([]byte, 1500)
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return false
			}
			res := &stun.Message{Raw: append([]byte{}, buf[:n]...)}
			if res.Decode() == nil && res.Type == stun.BindingSuccess && res.TransactionID == req.TransactionID {
				return true
			}
		}
	}
	require.Eventually(t, probe, 5*time.Second, 10*time.Millisecond, "check not answered before shutdown")

	candidateCount := handlerB.OnICECandidateCallCount()
	answerCount := handlerB.OnAnswerCallCount()

	transportB.ShutdownICE()
	require.Eventually(t, func() bool { return !probe() }, 5*time.Second, 10*time.Millisecond, "check still answered after shutdown")
	require.Never(t, probe, 2*time.Second, 100*time.Millisecond, "check answered after shutdown")

	// the restart's offer and candidates are dropped, and the stalled ICE is not reported
	require.Equal(t, candidateCount, handlerB.OnICECandidateCallCount())
	require.Equal(t, answerCount, handlerB.OnAnswerCallCount())
	require.Zero(t, handlerB.OnOfferCallCount())
	require.Zero(t, handlerB.OnFailedCallCount())
}

func TestConnectionInterruption(t *testing.T) {
	handlerA := &transportfakes.FakeHandler{}
	transportA, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, IsOfferer: true, Handler: handlerA})
	require.NoError(t, err)
	defer transportA.Close()
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	handlerB := &transportfakes.FakeHandler{}
	transportB, err := NewPCTransport(TransportParams{
		Config:    &WebRTCConfig{},
		Handler:   handlerB,
		Transport: livekit.SignalTarget_SUBSCRIBER,
	})
	require.NoError(t, err)
	defer transportB.Close()

	handleICEExchange(t, transportA, transportB, handlerA, handlerB)
	connectTransports(t, transportA, transportB, handlerA, handlerB, false, 1, 1)
	require.Zero(t, handlerA.OnRecoveredCallCount())
	require.Zero(t, handlerB.OnRecoveredCallCount())

	// a resume that does not restart ICE
	resumedAt := time.Now()
	transportA.SetResumedAt(resumedAt)
	transportB.SetResumedAt(resumedAt)
	_, ok := transportB.EndInterruption()
	require.False(t, ok)

	// packets came in after the first resume, it counts only if it restarted ICE
	for _, isICERestart := range []bool{true, false} {
		firstResumedAt := resumedAt.Add(-time.Hour)
		transportB.SetResumedAt(firstResumedAt)
		transportB.StartInterruption(isICERestart)
		transportB.SetResumedAt(resumedAt)
		interruption, ok := transportB.EndInterruption()
		require.True(t, ok)
		if isICERestart {
			require.Equal(t, firstResumedAt, interruption.ResumedAt)
		} else {
			require.Equal(t, resumedAt, interruption.ResumedAt)
		}
	}

	// recovered by an ICE restart, both on the side that offers it and on the side that answers it
	transportB.SetResumedAt(resumedAt)
	require.NoError(t, transportA.ICERestart())
	for _, handler := range []*transportfakes.FakeHandler{handlerA, handlerB} {
		require.Eventually(t, func() bool {
			return handler.OnRecoveredCallCount() == 1
		}, testutils.ConnectTimeout, 10*time.Millisecond, "recovery not reported")
		interruption := handler.OnRecoveredArgsForCall(0)
		require.False(t, interruption.LastReceivedAt.IsZero())
		require.True(t, interruption.ConnectedAt.After(interruption.LastReceivedAt))
		require.Equal(t, resumedAt, interruption.ResumedAt)
	}
	require.Equal(t, livekit.SignalTarget_SUBSCRIBER, handlerB.OnRecoveredArgsForCall(0).Transport)

	// never connected again
	transportB.ShutdownICE()
	interruption, ok := transportB.EndInterruption()
	require.True(t, ok)
	require.False(t, interruption.LastReceivedAt.IsZero())
	require.True(t, interruption.ResumedAt.IsZero())
	require.True(t, interruption.ConnectedAt.IsZero())
	require.Equal(t, 1, handlerB.OnRecoveredCallCount())
}

func TestOneShotICERestartInterruption(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: mime.MimeTypeVP8.String()}}
	conf := &WebRTCConfig{BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()}
	var clientSettings webrtc.SettingEngine
	for _, settings := range []*webrtc.SettingEngine{&conf.SettingEngine, &clientSettings} {
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	}
	tr, err := NewPCTransport(TransportParams{
		Config:               conf,
		EnabledPublishCodecs: codecs, UseOneShotSignallingMode: true, Handler: &transportfakes.FakeHandler{},
	})
	require.NoError(t, err)
	defer tr.Close()
	var me webrtc.MediaEngine
	require.NoError(t, registerCodecs(&me, codecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&me), webrtc.WithSettingEngine(clientSettings)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()
	_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	require.NoError(t, err)

	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(client)
	require.NoError(t, client.SetLocalDescription(offer))
	<-gathered
	require.NoError(t, tr.HandleRemoteDescription(*client.LocalDescription(), 1))
	answer, _, err := tr.GetAnswer()
	require.NoError(t, err)
	require.NoError(t, client.SetRemoteDescription(answer))
	require.Eventually(t, tr.PeerConnectionHasEverConnected, testutils.ConnectTimeout, 10*time.Millisecond, "client did not connect")

	restart := func(ufrag string, pwd string) {
		_, err := tr.HandleICERestartSDPFragment(
			"m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + client.GetTransceivers()[0].Mid() + "\r\na=ice-ufrag:" + ufrag + "\r\na=ice-pwd:" + pwd + "\r\n",
		)
		require.NoError(t, err)
	}

	parsed, err := client.LocalDescription().Unmarshal()
	require.NoError(t, err)
	ufrag, pwd, err := lksdp.ExtractICECredential(parsed)
	require.NoError(t, err)
	restart(ufrag, pwd)
	_, ok := tr.EndInterruption()
	require.False(t, ok, "same credentials do not restart ICE")

	restart("restartUfrag", "restartPwd0123456789abcdef")
	interruption, ok := tr.EndInterruption()
	require.True(t, ok)
	require.False(t, interruption.LastReceivedAt.IsZero())
}

func TestConcurrentOneShotICEFragments(t *testing.T) {
	codecs := []*livekit.Codec{{Mime: mime.MimeTypeVP8.String()}}
	tr, err := NewPCTransport(TransportParams{
		Config:               &WebRTCConfig{BufferFactory: buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()},
		EnabledPublishCodecs: codecs, UseOneShotSignallingMode: true, Handler: &transportfakes.FakeHandler{},
	})
	require.NoError(t, err)
	defer tr.Close()
	var me webrtc.MediaEngine
	require.NoError(t, registerCodecs(&me, codecs, RTCPFeedbackConfig{}, false))
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(&me)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer client.Close()
	_, err = client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	require.NoError(t, err)
	offer, err := client.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, client.SetLocalDescription(offer))
	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	_, _, err = tr.GetAnswer()
	require.NoError(t, err)
	mid := client.GetTransceivers()[0].Mid()
	fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + mid + "\r\na=ice-ufrag:restartUfrag\r\na=ice-pwd:restartPwd0123456789abcdef\r\na=candidate:1 1 udp 2122260223 192.0.2.1 61764 typ host\r\n"
	errs := make(chan error, 12)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() { _, err := tr.HandleICERestartSDPFragment(fragment); errs <- err })
		wg.Go(func() { _ = tr.HandleICETrickleSDPFragment(fragment) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestBufferFactoryOverflowClosesOwningTransport(t *testing.T) {
	factory := buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory()
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{BufferFactory: factory}, Handler: handler})
	require.NoError(t, err)
	defer tr.Close()
	handler.OnNegotiationFailedCalls(func() { tr.Close() })
	for i := range limits.MaxMediaBuffers + 1 {
		factory.GetOrNew(packetio.RTCPBufferPacket, uint32(i))
	}
	require.Eventually(t, func() bool { return tr.pc.ConnectionState() == webrtc.PeerConnectionStateClosed }, time.Second, time.Millisecond)
	require.Equal(t, 1, handler.OnNegotiationFailedCallCount())
}

func TestBufferFactoryOverflowNotifiesOnceWithoutSDPs(t *testing.T) {
	for _, mode := range []string{"standalone", "dual", "single", "one-shot"} {
		t.Run(mode, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			lgr, err := logger.NewZapLogger(&logger.Config{Level: "warn"}, logger.WithTee(zaputil.NewTee(func(zapcore.LevelEnabler) zapcore.Core { return core })))
			require.NoError(t, err)
			conf := &WebRTCConfig{}
			conf.SetBufferFactory(buffer.NewFactoryOfBufferFactory(500, 200).CreateBufferFactory())
			publisherHandler := &transportfakes.FakeHandler{}
			subscriberHandler := &transportfakes.FakeHandler{}
			var transports []*PCTransport
			if mode == "standalone" {
				tr, err := NewPCTransport(TransportParams{Config: conf, Handler: publisherHandler, Logger: lgr})
				require.NoError(t, err)
				defer tr.Close()
				transports = append(transports, tr)
			} else {
				manager, err := NewTransportManager(TransportManagerParams{
					Config: conf, Logger: lgr,
					PublisherHandler: publisherHandler, SubscriberHandler: subscriberHandler,
					UseSinglePeerConnection: mode == "single", UseOneShotSignallingMode: mode == "one-shot",
				})
				require.NoError(t, err)
				defer manager.Close()
				transports = append(transports, manager.publisher)
				if manager.subscriber != nil {
					transports = append(transports, manager.subscriber)
				}
			}

			// Factory callbacks for both owners may run at the same time.
			var wg sync.WaitGroup
			for _, tr := range transports {
				wg.Go(tr.onBufferFactoryOverflow)
			}
			wg.Wait()
			require.Equal(t, 1, publisherHandler.OnNegotiationFailedCallCount()+subscriberHandler.OnNegotiationFailedCallCount())
			entries := logs.All()
			require.Len(t, entries, 1)
			for _, key := range []string{"localCurrent", "localPending", "remoteCurrent", "remotePending"} {
				require.NotContains(t, entries[0].ContextMap(), key)
			}
		})
	}
}

func TestOneShotICEFragmentsWithConcurrentPionCandidate(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			tr, offer := newOneShotMediaSectionsOffer(t, 1)
			require.NoError(t, tr.HandleRemoteDescription(offer, 1))
			_, _, err := tr.GetAnswer()
			require.NoError(t, err)
			ufrag, pwd, err := lksdp.ExtractICECredential(tr.RemoteOfferParsed())
			require.NoError(t, err)
			fragment := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + tr.pc.GetTransceivers()[0].Mid() +
				"\r\na=ice-ufrag:" + ufrag + "\r\na=ice-pwd:" + pwd + "\r\n"

			// The ufrag extension makes Pion read its cached remote parse while
			// the fragment handler parses the same description.
			candidate := webrtc.ICECandidateInit{Candidate: "candidate:1 1 udp 2122260223 192.0.2.1 61764 typ host ufrag " + ufrag}
			stop := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				for {
					select {
					case <-stop:
						done <- nil
						return
					default:
					}
					if err := tr.pc.AddICECandidate(candidate); err != nil {
						done <- err
						return
					}
				}
			}()
			t.Cleanup(func() {
				close(stop)
				require.NoError(t, <-done)
			})
			for range 20 {
				if restart {
					_, err = tr.HandleICERestartSDPFragment(fragment)
				} else {
					err = tr.HandleICETrickleSDPFragment(fragment)
				}
				require.NoError(t, err)
			}
		})
	}
}

func TestRemoteDescriptionQueueBound(t *testing.T) {
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: handler})
	require.NoError(t, err)
	gate := make(chan struct{})
	started := make(chan struct{})
	tr.eventsQueue.Enqueue(func(event) { close(started); <-gate }, event{})
	<-started
	t.Cleanup(func() { close(gate); tr.Close() })
	offer := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"}
	for i := range limits.MaxPendingRemoteDescriptions {
		require.NoError(t, tr.HandleRemoteDescription(offer, uint32(i+1)))
	}
	require.ErrorIs(t, tr.HandleRemoteDescription(offer, 20), ErrRemoteDescriptionQueueFull)
	require.EqualValues(t, limits.MaxPendingRemoteDescriptions, tr.pendingRemoteDescriptions.Load())
}

func TestDataChannelAdmissionBound(t *testing.T) {
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: handler})
	require.NoError(t, err)
	defer tr.Close()
	for i := range limits.MaxRemoteDataChannels + 1 {
		dc, err := tr.pc.CreateDataChannel(fmt.Sprintf("custom-%d", i), nil)
		require.NoError(t, err)
		tr.onDataChannel(dc)
		if i == limits.MaxRemoteDataChannels {
			require.Equal(t, webrtc.DataChannelStateClosing, dc.ReadyState())
		}
	}
	tr.lock.RLock()
	require.Equal(t, limits.MaxRemoteDataChannels, tr.numDataChannels)
	tr.lock.RUnlock()
	require.Eventually(t, func() bool { return handler.OnNegotiationFailedCallCount() == 1 }, time.Second, time.Millisecond)
}

func TestICECandidateAdmissionBound(t *testing.T) {
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: handler})
	require.NoError(t, err)
	defer tr.Close()
	for i := range limits.MaxICECandidates + 1 {
		tr.AddICECandidate(webrtc.ICECandidateInit{Candidate: fmt.Sprintf("candidate:%d 1 udp 1 192.0.2.1 %d typ host", i, 10000+i)})
	}
	require.Eventually(t, func() bool { return len(tr.connectionDetails.GetInfo().Remote) == limits.MaxICECandidates }, time.Second, time.Millisecond)
	// candidates over the bound are ignored; the transport stays up
	time.Sleep(50 * time.Millisecond)
	require.Len(t, tr.connectionDetails.GetInfo().Remote, limits.MaxICECandidates)
	require.Zero(t, handler.OnNegotiationFailedCallCount())
}

func TestICETrickleFragmentCandidateBound(t *testing.T) {
	tr, offer := newOneShotMediaSectionsOffer(t, 1)
	require.NoError(t, tr.HandleRemoteDescription(offer, 1))
	_, _, err := tr.GetAnswer()
	require.NoError(t, err)
	ufrag, pwd, err := lksdp.ExtractICECredential(tr.RemoteOfferParsed())
	require.NoError(t, err)
	header := "m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:" + tr.pc.GetTransceivers()[0].Mid() +
		"\r\na=ice-ufrag:" + ufrag + "\r\na=ice-pwd:" + pwd + "\r\n"
	port := 10000
	fragment := func(n int) string {
		f := header
		for range n {
			f += fmt.Sprintf("a=candidate:%d 1 udp 2122260223 192.0.2.1 %d typ host\r\n", port, port)
			port++
		}
		return f
	}
	before := len(tr.connectionDetails.GetInfo().Remote)

	// the second fragment fills the budget and its extra candidates are ignored
	require.NoError(t, tr.HandleICETrickleSDPFragment(fragment(200)))
	require.NoError(t, tr.HandleICETrickleSDPFragment(fragment(200)))
	require.Len(t, tr.connectionDetails.GetInfo().Remote, before+limits.MaxICECandidates)

	// a later fragment is accepted but adds nothing
	require.NoError(t, tr.HandleICETrickleSDPFragment(fragment(1)))
	require.Len(t, tr.connectionDetails.GetInfo().Remote, before+limits.MaxICECandidates)
}

func TestRejectedDataTrackChannelsReleaseAdmissionSlots(t *testing.T) {
	handlerA := &transportfakes.FakeHandler{}
	transportA, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, IsOfferer: true, Handler: handlerA})
	require.NoError(t, err)
	defer transportA.Close()
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	handlerB := &transportfakes.FakeHandler{}
	transportB, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: handlerB, EnableDataTracks: false})
	require.NoError(t, err)
	defer transportB.Close()

	handleICEExchange(t, transportA, transportB, handlerA, handlerB)
	connectTransports(t, transportA, transportB, handlerA, handlerB, false, 1, 1)

	// Each rejected channel is fully closed before the next is opened, so at most two are ever open at once.
	for i := range limits.MaxRemoteDataChannels + 8 {
		dc, err := transportA.pc.CreateDataChannel(DataTrackDataChannel, nil)
		require.NoError(t, err)
		closed := make(chan struct{})
		dc.OnOpen(func() {
			raw, err := dc.Detach()
			if err != nil {
				close(closed)
				return
			}
			go func() {
				defer close(closed)
				buf := make([]byte, 1500)
				for {
					if _, err := raw.Read(buf); err != nil {
						return
					}
				}
			}()
		})
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatalf("server did not close rejected data track channel %d", i)
		}
	}

	time.Sleep(200 * time.Millisecond)
	require.Zero(t, handlerB.OnNegotiationFailedCallCount(), "transport failed after %d sequential rejected data track channels", limits.MaxRemoteDataChannels+8)
}

func TestDataChannelBufferLimitFailsConnection(t *testing.T) {
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: handler})
	require.NoError(t, err)
	defer tr.Close()
	dc, err := tr.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)
	writer := datachannel.NewDataChannelWriterReliable(dc, nil, 0)
	require.ErrorIs(t, tr.sendDataMessage(writer, make([]byte, limits.MaxDataChannelBufferedAmount+1)), ErrDataChannelBufferFull)
	require.Eventually(t, func() bool { return handler.OnNegotiationFailedCallCount() == 1 }, time.Second, time.Millisecond)
}

func TestSignalStateCheckTimerDataRace(t *testing.T) {
	handler := &transportfakes.FakeHandler{}
	tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: handler})
	require.NoError(t, err)
	defer tr.Close()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		<-start
		for range 200 {
			tr.setupSignalStateCheckTimer()
		}
	}()

	go func() {
		defer wg.Done()
		<-start
		for range 200 {
			tr.clearSignalStateCheckTimer()
		}
	}()

	close(start)
	wg.Wait()
	tr.clearSignalStateCheckTimer()
}

func TestNegotiationTimeoutSuppressedAfterFailedAnswer(t *testing.T) {
	paramsA := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: true,
		Handler:   &transportfakes.FakeHandler{},
	}
	handlerA := paramsA.Handler.(*transportfakes.FakeHandler)
	transportA, err := NewPCTransport(paramsA)
	require.NoError(t, err)
	defer transportA.Close()
	_, err = transportA.pc.CreateDataChannel(ReliableDataChannel, nil)
	require.NoError(t, err)

	paramsB := TransportParams{
		Config:    &WebRTCConfig{},
		IsOfferer: false,
		Handler:   &transportfakes.FakeHandler{},
	}
	handlerB := paramsB.Handler.(*transportfakes.FakeHandler)
	transportB, err := NewPCTransport(paramsB)
	require.NoError(t, err)
	defer transportB.Close()

	handleICEExchange(t, transportA, transportB, handlerA, handlerB)
	connectTransports(t, transportA, transportB, handlerA, handlerB, false, 1, 1)

	type offerMsg struct {
		sdp webrtc.SessionDescription
		id  uint32
	}
	offers := make(chan offerMsg, 1)
	handlerA.OnOfferCalls(func(sd webrtc.SessionDescription, offerId uint32, _ map[string]string) error {
		offers <- offerMsg{sd, offerId}
		return nil
	})
	var failed atomic.Int32
	handlerA.OnNegotiationFailedCalls(func() {
		failed.Inc()
	})

	transportA.Negotiate(true)
	offered := <-offers

	// Capture the active timer generation before the answer clears it.
	transportA.signalStateCheckTimerMu.Lock()
	offerVersion := transportA.negotiateCounter
	transportA.signalStateCheckTimerMu.Unlock()

	// Deliver a syntactically valid SDP answer whose SetRemoteDescription fails
	// (leaving negotiationState non-none after clearSignalStateCheckTimer runs).
	badAnswer := webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n",
	}
	require.NoError(t, transportA.HandleRemoteDescription(badAnswer, offered.id))
	require.Eventually(t, func() bool {
		return failed.Load() == 1
	}, time.Second, 5*time.Millisecond, "expected failed answer to trigger negotiation failure once")

	// A timeout queued for the same offer version right before clearSignalStateCheckTimer
	// must not trigger a second negotiation failure.
	transportA.postEvent(event{signal: signalNegotiationTimeout, data: offerVersion})
	handled := make(chan struct{})
	transportA.eventsQueue.Enqueue(func(event) { close(handled) }, event{})
	<-handled
	require.Equal(t, int32(1), failed.Load())
}

// TestNegotiationTimeoutAnswerRace exercises real negotiationFailedTimeout expiry
// concurrently with HandleRemoteDescription through public PCTransport entries.
// It avoids testing/synctest because CI replaces sync.Mutex with go-deadlock,
// whose global timer pool panics when synctest tests share a binary with normal tests.
func TestNegotiationTimeoutAnswerRace(t *testing.T) {
	t.Parallel()
	se := webrtc.SettingEngine{}
	se.SetInterfaceFilter(func(string) bool { return false })

	type offerMessage struct {
		sdp webrtc.SessionDescription
		id  uint32
	}
	type entry struct {
		tr       *PCTransport
		answer   webrtc.SessionDescription
		offerID  uint32
		deadline time.Time
		retry    bool
		err      error
		sigState webrtc.SignalingState
	}

	const count = 32
	entries := make([]entry, count)
	for i := range count {
		h := &transportfakes.FakeHandler{}
		offers := make(chan offerMessage, 2)
		h.OnOfferCalls(func(sd webrtc.SessionDescription, id uint32, _ map[string]string) error {
			offers <- offerMessage{sd, id}
			return nil
		})
		cfg := &WebRTCConfig{}
		cfg.SettingEngine = se
		tr, err := NewPCTransport(TransportParams{Config: cfg, IsOfferer: true, Handler: h})
		require.NoError(t, err)
		t.Cleanup(tr.Close)
		require.NoError(t, tr.CreateDataChannel(ReliableDataChannel, nil))

		tr.Negotiate(true)
		offered := <-offers
		deadline := time.Now().Add(negotiationFailedTimeout)

		client, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		require.NoError(t, client.SetRemoteDescription(offered.sdp))
		answer, err := client.CreateAnswer(nil)
		require.NoError(t, err)

		retry := i%2 == 1
		if retry {
			tr.Negotiate(true)
		}
		entries[i] = entry{
			tr:       tr,
			answer:   answer,
			offerID:  offered.id,
			deadline: deadline,
			retry:    retry,
		}
	}

	var wg sync.WaitGroup
	for i := range entries {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			e := &entries[i]
			// Spread answer arrivals across the deadline window from -3ms to +3ms.
			offset := -3*time.Millisecond + time.Duration(i)*200*time.Microsecond
			time.Sleep(time.Until(e.deadline.Add(offset)))
			e.err = e.tr.HandleRemoteDescription(e.answer, e.offerID)
			handled := make(chan struct{})
			e.tr.eventsQueue.Enqueue(func(event) { close(handled) }, event{})
			<-handled
			e.sigState = e.tr.pc.SignalingState()
		}(i)
	}
	wg.Wait()
	for _, e := range entries {
		require.NoError(t, e.err)
		if !e.retry {
			require.Equal(t, webrtc.SignalingStateStable, e.sigState)
		}
	}
	time.Sleep(20 * time.Millisecond)
}

func TestSinglePeerConnectionIgnoresRTCPCandidates(t *testing.T) {
	for _, delivery := range []string{"in_offer", "trickle_before_offer", "trickle_after_offer", "one_shot"} {
		t.Run(delivery, func(t *testing.T) {
			clientSE := webrtc.SettingEngine{}
			clientSE.SetIncludeLoopbackCandidate(true)
			clientSE.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() && ip.To4() != nil })
			clientME := &webrtc.MediaEngine{}
			require.NoError(t, clientME.RegisterDefaultCodecs())
			clientAPI := webrtc.NewAPI(webrtc.WithSettingEngine(clientSE), webrtc.WithMediaEngine(clientME))
			clientPC, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
			require.NoError(t, err)
			t.Cleanup(func() { _ = clientPC.Close() })

			_, err = clientPC.CreateDataChannel(ReliableDataChannel, nil)
			require.NoError(t, err)
			_, err = clientPC.CreateDataChannel(LossyDataChannel, nil)
			require.NoError(t, err)
			_, err = clientPC.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio)
			require.NoError(t, err)

			offer, err := clientPC.CreateOffer(nil)
			require.NoError(t, err)
			gatherDone := webrtc.GatheringCompletePromise(clientPC)
			require.NoError(t, clientPC.SetLocalDescription(offer))
			<-gatherDone

			offerWithCandidates := *clientPC.LocalDescription()
			parsedOffer, err := offerWithCandidates.Unmarshal()
			require.NoError(t, err)
			clientUfrag, clientPwd, err := lksdp.ExtractICECredential(parsedOffer)
			require.NoError(t, err)

			serverSE := webrtc.SettingEngine{}
			serverSE.SetIncludeLoopbackCandidate(true)
			serverSE.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() && ip.To4() != nil })
			conf := &WebRTCConfig{}
			conf.SettingEngine = serverSE
			handler := &transportfakes.FakeHandler{}

			oneShot := delivery == "one_shot"
			tr, err := NewPCTransport(TransportParams{
				Config:                   conf,
				IsOfferer:                false,
				UseOneShotSignallingMode: oneShot,
				EnabledPublishCodecs: []*livekit.Codec{
					{Mime: mime.MimeTypeOpus.String()},
				},
				Handler: handler,
			})
			require.NoError(t, err)
			t.Cleanup(tr.Close)

			// Simulate Firefox's component 2 (RTCP) UDP socket: it answers STUN checks and
			// nominates the pair before the answer disables component 2, then drops DTLS/RTP.
			rtcpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			require.NoError(t, err)
			t.Cleanup(func() { _ = rtcpConn.Close() })
			rtcpPort := rtcpConn.LocalAddr().(*net.UDPAddr).Port

			var rtcpChecks atomic.Int32
			go func() {
				buf := make([]byte, 1500)
				for {
					n, remoteAddr, readErr := rtcpConn.ReadFromUDP(buf)
					if readErr != nil {
						return
					}
					msg := &stun.Message{Raw: append([]byte(nil), buf[:n]...)}
					if msg.Decode() != nil || msg.Type != stun.BindingRequest {
						continue
					}
					rtcpChecks.Inc()

					var username stun.Username
					_ = username.GetFrom(msg)
					parts := strings.SplitN(string(username), ":", 2)

					res, buildErr := stun.Build(
						stun.NewType(stun.MethodBinding, stun.ClassSuccessResponse),
						stun.NewTransactionIDSetter(msg.TransactionID),
						&stun.XORMappedAddress{IP: remoteAddr.IP, Port: remoteAddr.Port},
						stun.NewShortTermIntegrity(clientPwd),
						stun.Fingerprint,
					)
					if buildErr == nil {
						_, _ = rtcpConn.WriteToUDP(res.Raw, remoteAddr)
					}

					// Nominate component 2 once we have the server's ufrag/pwd from local description.
					if len(parts) == 2 {
						if ld := tr.CurrentLocalDescription(); ld != nil {
							if parsedLD, uErr := ld.Unmarshal(); uErr == nil {
								if srvUfrag, srvPwd, eErr := lksdp.ExtractICECredential(parsedLD); eErr == nil {
									nom, nErr := stun.Build(
										stun.BindingRequest,
										stun.TransactionID,
										stun.NewUsername(srvUfrag+":"+clientUfrag),
										stun.RawAttribute{Type: stun.AttrPriority, Value: []byte{0x7e, 0x7f, 0x00, 0xfe}},
										stun.RawAttribute{Type: stun.AttrICEControlling, Value: []byte{1, 2, 3, 4, 5, 6, 7, 8}},
										stun.RawAttribute{Type: stun.AttrUseCandidate},
										stun.NewShortTermIntegrity(srvPwd),
										stun.Fingerprint,
									)
									if nErr == nil {
										_, _ = rtcpConn.WriteToUDP(nom.Raw, remoteAddr)
									}
								}
							}
						}
					}
				}
			}()

			rtcpCandAttr := fmt.Sprintf("999999 2 udp 2122260222 127.0.0.1 %d typ host", rtcpPort)
			rtcpCandInit := webrtc.ICECandidateInit{Candidate: "candidate:" + rtcpCandAttr}

			// Advertise an unreachable address for component 1 in the offer so clientPC's
			// real 127.0.0.1 RTP socket is discovered as peer-reflexive (lower priority than
			// component 2's host candidate), reproducing the Docker bridge topology in #5433.
			for i, m := range parsedOffer.MediaDescriptions {
				filtered := m.Attributes[:0]
				for _, a := range m.Attributes {
					if a.IsICECandidate() {
						continue
					}
					filtered = append(filtered, a)
				}
				filtered = append(filtered, sdp.Attribute{
					Key:   sdp.AttrKeyCandidate,
					Value: "111111 1 udp 2122260223 192.0.2.1 50000 typ host",
				})
				if i == 0 && (delivery == "in_offer" || oneShot) {
					filtered = append(filtered, sdp.Attribute{
						Key:   sdp.AttrKeyCandidate,
						Value: rtcpCandAttr,
					})
				}
				m.Attributes = filtered
			}
			rawOffer, err := parsedOffer.Marshal()
			require.NoError(t, err)
			modifiedOffer := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: string(rawOffer)}

			var candMu sync.Mutex
			var pendingServerCands []webrtc.ICECandidateInit
			answerApplied := false
			answers := make(chan webrtc.SessionDescription, 1)
			handler.OnAnswerCalls(func(sd webrtc.SessionDescription, _ uint32, _ map[string]string) error {
				answers <- sd
				return nil
			})
			handler.OnICECandidateCalls(func(c *webrtc.ICECandidate, _ livekit.SignalTarget) error {
				if c != nil {
					candMu.Lock()
					defer candMu.Unlock()
					if !answerApplied {
						pendingServerCands = append(pendingServerCands, c.ToJSON())
						return nil
					}
					_ = clientPC.AddICECandidate(c.ToJSON())
				}
				return nil
			})

			if delivery == "trickle_before_offer" {
				tr.AddICECandidate(rtcpCandInit)
			}

			require.NoError(t, tr.HandleRemoteDescription(modifiedOffer, 1))

			if delivery == "trickle_after_offer" {
				tr.AddICECandidate(rtcpCandInit)
			}

			var answer webrtc.SessionDescription
			if oneShot {
				answer, _, err = tr.GetAnswer()
				require.NoError(t, err)
				bundleMid, ok := lksdp.GetBundleMid(tr.RemoteOfferParsed())
				require.True(t, ok)
				frag := fmt.Sprintf(
					"m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=mid:%s\r\na=ice-ufrag:%s\r\na=ice-pwd:%s\r\na=candidate:%s\r\n",
					bundleMid, clientUfrag, clientPwd, rtcpCandAttr,
				)
				require.NoError(t, tr.HandleICETrickleSDPFragment(frag))
			} else {
				select {
				case answer = <-answers:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for answer")
				}
			}

			candMu.Lock()
			require.NoError(t, clientPC.SetRemoteDescription(answer))
			answerApplied = true
			for _, c := range pendingServerCands {
				require.NoError(t, clientPC.AddICECandidate(c))
			}
			candMu.Unlock()

			connected := false
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if clientPC.ConnectionState() == webrtc.PeerConnectionStateConnected &&
					tr.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
					connected = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !connected {
				pair, _ := tr.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
				cpair, _ := clientPC.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
				t.Fatalf("failed connect: rtcpChecks=%d rtcpPort=%d trICE=%s trDTLS=%s trPC=%s trPair=%+v | clientICE=%s clientDTLS=%s clientPC=%s clientPair=%+v",
					rtcpChecks.Load(), rtcpPort,
					tr.pc.ICEConnectionState(), tr.pc.SCTP().Transport().State(), tr.pc.ConnectionState(), pair,
					clientPC.ICEConnectionState(), clientPC.SCTP().Transport().State(), clientPC.ConnectionState(), cpair)
			}

			pair, err := tr.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
			require.NoError(t, err)
			require.NotNil(t, pair)
			require.Equal(t, uint16(1), pair.Remote.Component)
			require.NotEqual(t, uint16(rtcpPort), pair.Remote.Port)
			require.Zero(t, rtcpChecks.Load(), "server should not send STUN checks to component 2 when rtcp-mux is agreed")

			var sawFilteredRTCP bool
			for _, rc := range tr.connectionDetails.GetInfo().Remote {
				if rc.Candidate != nil && rc.Candidate.Component == 2 && int(rc.Candidate.Port) == rtcpPort {
					sawFilteredRTCP = true
					require.True(t, rc.Filtered, "component 2 candidate should be recorded as filtered")
				}
			}
			require.True(t, sawFilteredRTCP, "expected component 2 candidate in connection details")
		})
	}
}

func TestFilterCandidatesRemoteRTCPMux(t *testing.T) {
	const (
		rtpCand  = "111111 1 udp 2122260223 192.0.2.1 50000 typ host"
		rtcpCand = "111111 2 udp 2122260222 192.0.2.1 50001 typ host"
	)

	makeSDP := func(audioMux bool, includeRejectedVideoNoMux bool) webrtc.SessionDescription {
		audioMuxLine := ""
		if audioMux {
			audioMuxLine = "a=rtcp-mux\r\n"
		}
		videoSection := ""
		if includeRejectedVideoNoMux {
			videoSection = "m=video 0 UDP/TLS/RTP/SAVPF 96\r\nc=IN IP4 0.0.0.0\r\na=mid:1\r\n"
		}
		raw := "v=0\r\n" +
			"o=- 1 1 IN IP4 127.0.0.1\r\n" +
			"s=-\r\n" +
			"t=0 0\r\n" +
			"a=group:BUNDLE 0\r\n" +
			"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
			"c=IN IP4 0.0.0.0\r\n" +
			"a=mid:0\r\n" +
			"a=ice-ufrag:ufrag1\r\n" +
			"a=ice-pwd:passwordpasswordpassword1\r\n" +
			audioMuxLine +
			"a=candidate:" + rtpCand + "\r\n" +
			"a=candidate:" + rtcpCand + "\r\n" +
			"m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n" +
			"c=IN IP4 0.0.0.0\r\n" +
			"a=mid:2\r\n" +
			videoSection
		return webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: raw}
	}

	t.Run("strips component 2 when rtcp-mux agreed", func(t *testing.T) {
		tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: &transportfakes.FakeHandler{}})
		require.NoError(t, err)
		t.Cleanup(tr.Close)

		filtered := tr.filterCandidates(makeSDP(true, true), false, false)
		require.Contains(t, filtered.SDP, rtpCand)
		require.NotContains(t, filtered.SDP, rtcpCand)
	})

	t.Run("preserves component 2 when active RTP media lacks rtcp-mux", func(t *testing.T) {
		tr, err := NewPCTransport(TransportParams{Config: &WebRTCConfig{}, Handler: &transportfakes.FakeHandler{}})
		require.NoError(t, err)
		t.Cleanup(tr.Close)

		filtered := tr.filterCandidates(makeSDP(false, false), false, false)
		require.Contains(t, filtered.SDP, rtpCand)
		require.Contains(t, filtered.SDP, rtcpCand)
	})
}

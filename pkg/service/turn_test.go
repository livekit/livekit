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

package service

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"

	"github.com/jxskiss/base62"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"

	"github.com/livekit/livekit-server/pkg/config"
)

const (
	turnTestAPIKey    = "APITestKey"
	turnTestAPISecret = "TestSecret"
)

func newTestTurnAuthHandler() *TURNAuthHandler {
	return NewTURNAuthHandler(auth.NewSimpleKeyProvider(turnTestAPIKey, turnTestAPISecret))
}

func mustAuthCreds(t *testing.T, h *TURNAuthHandler, pID livekit.ParticipantID, ttlSeconds int) (username string, key []byte) {
	t.Helper()
	username, expiry := h.CreateUsername(turnTestAPIKey, pID, ttlSeconds)
	password, err := h.CreatePassword(turnTestAPIKey, pID, expiry)
	require.NoError(t, err)
	return username, turn.GenerateAuthKey(username, LivekitRealm, password)
}

func TestTURNAuthHandler_HandleAuth_ValidCredentials(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_valid")
	username, expectedKey := mustAuthCreds(t, h, pID, 300)

	for _, method := range []stun.Method{
		stun.MethodAllocate,
		stun.MethodRefresh,
		stun.MethodCreatePermission,
		stun.MethodChannelBind,
		stun.MethodSend,
	} {
		t.Run(method.String(), func(t *testing.T) {
			userID, key, ok := h.HandleAuth(&turn.RequestAttributes{
				Username: username,
				Realm:    LivekitRealm,
				SrcAddr:  &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234},
				Method:   method,
			})
			require.True(t, ok)
			require.Equal(t, string(pID), userID)
			require.Equal(t, expectedKey, key)
		})
	}
}

func TestTURNAuthHandler_HandleAuth_ExpiredAllocateRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_expired_alloc")

	expiry := time.Now().Add(-time.Minute).Unix()
	username := base62.EncodeToString(fmt.Appendf(nil, "%s|%s|%d", turnTestAPIKey, pID, expiry))
	_, _, ok := h.HandleAuth(&turn.RequestAttributes{
		Username: username,
		Realm:    LivekitRealm,
		SrcAddr:  &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234},
		Method:   stun.MethodAllocate,
	})
	require.False(t, ok, "Allocate request with expired credentials must be rejected")
}

func TestTURNAuthHandler_HandleAuth_ExpiredNonAllocateAllowed(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_expired_refresh")

	expiry := time.Now().Add(-time.Minute).Unix()
	username := base62.EncodeToString(fmt.Appendf(nil, "%s|%s|%d", turnTestAPIKey, pID, expiry))

	// CreatePassword still enforces ErrExpired on its own, but the server hands
	// the same key it generated at allocation time — reproduce that by directly
	// hashing without going through CreatePassword's expiry guard.
	password, err := h.computePassword(turnTestAPIKey, pID, expiry)
	require.NoError(t, err)
	expectedKey := turn.GenerateAuthKey(username, LivekitRealm, password)

	for _, method := range []stun.Method{
		stun.MethodRefresh,
		stun.MethodCreatePermission,
		stun.MethodChannelBind,
		stun.MethodSend,
	} {
		t.Run(method.String(), func(t *testing.T) {
			userID, key, ok := h.HandleAuth(&turn.RequestAttributes{
				Username: username,
				Realm:    LivekitRealm,
				SrcAddr:  &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234},
				Method:   method,
			})
			require.True(t, ok, "Non-allocate request with expired credentials must succeed")
			require.Equal(t, string(pID), userID)
			require.Equal(t, expectedKey, key)
		})
	}
}

func TestTURNAuthHandler_HandleAuth_WrongUsernameRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	_, _, ok := h.HandleAuth(&turn.RequestAttributes{
		Username: "not-base62!!!",
		Realm:    LivekitRealm,
		SrcAddr:  &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234},
		Method:   stun.MethodRefresh,
	})
	require.False(t, ok)
}

func TestTURNAuthHandler_HandleAuth_TwoPartUsernameRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_two_part")

	username := base62.EncodeToString(fmt.Appendf(nil, "%s|%s", turnTestAPIKey, pID))

	for _, method := range []stun.Method{
		stun.MethodAllocate,
		stun.MethodRefresh,
		stun.MethodCreatePermission,
		stun.MethodChannelBind,
		stun.MethodSend,
	} {
		t.Run(method.String(), func(t *testing.T) {
			_, _, ok := h.HandleAuth(&turn.RequestAttributes{
				Username: username,
				Realm:    LivekitRealm,
				SrcAddr:  &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234},
				Method:   method,
			})
			require.False(t, ok, "Two-part username must be rejected")
		})
	}
}

func TestTURNAuthHandler_HandleAuth_ZeroExpiryRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_zero_expiry")

	username := base62.EncodeToString(fmt.Appendf(nil, "%s|%s|%d", turnTestAPIKey, pID, 0))

	for _, method := range []stun.Method{
		stun.MethodAllocate,
		stun.MethodRefresh,
		stun.MethodCreatePermission,
		stun.MethodChannelBind,
		stun.MethodSend,
	} {
		t.Run(method.String(), func(t *testing.T) {
			_, _, ok := h.HandleAuth(&turn.RequestAttributes{
				Username: username,
				Realm:    LivekitRealm,
				SrcAddr:  &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1234},
				Method:   method,
			})
			require.False(t, ok, "Username with expiry=0 must be rejected")
		})
	}
}

func TestTURNAuthHandler_ParseUsername_TwoPartRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_parse_two_part")

	username := base62.EncodeToString(fmt.Appendf(nil, "%s|%s", turnTestAPIKey, pID))

	_, _, _, err := h.ParseUsername(username)
	require.Error(t, err)
}

func TestTURNAuthHandler_ParseUsername_ZeroExpiryRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_parse_zero_expiry")

	username := base62.EncodeToString(fmt.Appendf(nil, "%s|%s|%d", turnTestAPIKey, pID, 0))

	_, _, _, err := h.ParseUsername(username)
	require.ErrorIs(t, err, ErrExpired)
}

func TestTURNAuthHandler_CreatePassword_ZeroExpiryRejected(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_password_zero_expiry")

	_, err := h.CreatePassword(turnTestAPIKey, pID, 0)
	require.ErrorIs(t, err, ErrExpired)
}

func TestParsePeerCIDRs(t *testing.T) {
	t.Run("valid entries are compiled", func(t *testing.T) {
		nets, err := parsePeerCIDRs("turn.deny_peer_cidrs", []string{"203.0.113.0/24", "10.0.0.0/8"})
		require.NoError(t, err)
		require.Len(t, nets, 2)
		require.True(t, nets[0].Contains(net.ParseIP("203.0.113.5")))
		require.False(t, nets[0].Contains(net.ParseIP("203.0.114.5")))
	})

	t.Run("empty list is fine", func(t *testing.T) {
		nets, err := parsePeerCIDRs("turn.deny_peer_cidrs", nil)
		require.NoError(t, err)
		require.Empty(t, nets)
	})

	t.Run("invalid entry is rejected with field context", func(t *testing.T) {
		_, err := parsePeerCIDRs("turn.deny_peer_cidrs", []string{"203.0.113.0/33"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "turn.deny_peer_cidrs")
		require.Contains(t, err.Error(), "203.0.113.0/33")
	})
}

func TestNewTurnServer_InvalidPeerCIDRFailsStartup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mutID func(c *config.Config)
		field string
	}{
		{
			name:  "invalid deny cidr",
			mutID: func(c *config.Config) { c.TURN.DenyPeerCIDRs = []string{"203.0.113.0/33"} },
			field: "turn.deny_peer_cidrs",
		},
		{
			name:  "invalid allow cidr",
			mutID: func(c *config.Config) { c.TURN.AllowRestrictedPeerCIDRs = []string{"not-a-cidr"} },
			field: "turn.allow_restricted_peer_cidrs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &config.Config{}
			conf.TURN.Enabled = true
			conf.TURN.UDPPort = 3478
			tc.mutID(conf)

			_, err := NewTurnServer(conf, nil, false)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.field)
		})
	}
}

func TestNewTurnServer_UDPUseDomainRequiresValidDomain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		domain string
	}{
		{name: "missing domain"},
		{name: "invalid domain", domain: "not a domain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &config.Config{}
			conf.TURN.Enabled = true
			conf.TURN.UDPPort = 3478
			conf.TURN.UDPUseDomain = true
			conf.TURN.Domain = tc.domain

			_, err := NewTurnServer(conf, nil, false)
			require.Error(t, err)
		})
	}
}

func TestTURNAuthHandler_CreateUsername_TTLClamped(t *testing.T) {
	h := newTestTurnAuthHandler()
	pID := livekit.ParticipantID("PA_ttl_clamp")

	// An overflowing TTL must not wrap into a past expiry; it clamps to the max.
	_, overflowExpiry := h.CreateUsername(turnTestAPIKey, pID, 1<<62+1)
	require.Greater(t, overflowExpiry, time.Now().Unix())
	require.LessOrEqual(t, overflowExpiry, time.Now().Unix()+int64(config.TURNMaxTTLSeconds)+1)

	// A non-positive TTL falls back to the default rather than producing a past/wrapped expiry.
	_, negativeExpiry := h.CreateUsername(turnTestAPIKey, pID, -1<<40)
	require.InDelta(t, time.Now().Unix()+int64(config.DefaultTURNTTLSeconds), negativeExpiry, 2)
}

func proxyProtocolTURNConfig(trustedCIDRs ...string) config.TURNConfig {
	return config.TURNConfig{ExternalTLS: true, ProxyProtocol: true, ProxyProtocolTrustedCIDRs: trustedCIDRs}
}

func TestNewTURNTCPListener_ProxyProtocol(t *testing.T) {
	listener, err := newTURNTCPListener(proxyProtocolTURNConfig("127.0.0.0/8"), "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	accepted := make(chan net.Addr, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			accepted <- nil
			return
		}
		defer conn.Close()
		// the PROXY header is consumed lazily, on the first read
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
		accepted <- conn.RemoteAddr()
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("PROXY TCP4 203.0.113.9 127.0.0.1 40123 443\r\nx"))
	require.NoError(t, err)

	select {
	case addr := <-accepted:
		require.NotNil(t, addr)
		require.Equal(t, "203.0.113.9:40123", addr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the accepted connection")
	}
}

func TestNewTURNTCPListener_ProxyProtocolRejectsBareConnection(t *testing.T) {
	listener, err := newTURNTCPListener(proxyProtocolTURNConfig("127.0.0.0/8"), "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	result := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		buf := make([]byte, 1)
		_, err = conn.Read(buf)
		result <- err
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("not a proxy header\r\n"))
	require.NoError(t, err)

	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the rejected connection")
	}
}

func TestNewTURNTCPListener_WithoutProxyProtocol(t *testing.T) {
	listener, err := newTURNTCPListener(config.TURNConfig{ExternalTLS: true}, "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	accepted := make(chan net.Addr, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			accepted <- nil
			return
		}
		defer conn.Close()
		accepted <- conn.RemoteAddr()
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	select {
	case addr := <-accepted:
		require.NotNil(t, addr)
		require.Equal(t, conn.LocalAddr().String(), addr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the accepted connection")
	}
}

func TestNewTURNTCPListener_ProxyProtocolClosesUntrustedProxy(t *testing.T) {
	listener, err := newTURNTCPListener(proxyProtocolTURNConfig("203.0.113.0/24"), "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	accepted := make(chan struct{}, 1)
	go func() {
		if conn, err := listener.Accept(); err == nil {
			conn.Close()
			accepted <- struct{}{}
		}
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, _ = conn.Write([]byte("PROXY TCP4 203.0.113.9 127.0.0.1 40123 443\r\nx"))

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err, "the listener should have closed the connection")

	select {
	case <-accepted:
		t.Fatal("connection from an untrusted proxy must not be accepted")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestNewTURNTCPListener_ProxyProtocolRequiresTrustedCIDRs(t *testing.T) {
	_, err := newTURNTCPListener(proxyProtocolTURNConfig(), "127.0.0.1:0")
	require.Error(t, err)

	_, err = newTURNTCPListener(proxyProtocolTURNConfig("not-a-cidr"), "127.0.0.1:0")
	require.Error(t, err)
}

// allocateTURNRelay allocates a UDP relay on the TURN server at address the way
// a browser does, without REQUESTED-ADDRESS-FAMILY.
func allocateTURNRelay(t *testing.T, h *TURNAuthHandler, address string) (net.Addr, error) {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	require.NoError(t, err)
	defer conn.Close()

	pID := livekit.ParticipantID("PA_" + address)
	username, expiry := h.CreateUsername(turnTestAPIKey, pID, 60)
	password, err := h.CreatePassword(turnTestAPIKey, pID, expiry)
	require.NoError(t, err)

	client, err := turn.NewClient(&turn.ClientConfig{
		Conn:     turn.NewSTUNConn(conn),
		Username: username,
		Password: password,
		Realm:    LivekitRealm,
		// the client sends REQUESTED-ADDRESS-FAMILY only for IPv6, so this
		// keeps it from inferring IPv6 from an IPv6 connection
		RequestedAddressFamily: turn.RequestedAddressFamilyIPv4,
	})
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Listen())

	relay, err := client.Allocate()
	if err != nil {
		return nil, err
	}
	defer relay.Close()
	return relay.LocalAddr(), nil
}

func TestNewTurnServer_RelayAddressFamily(t *testing.T) {
	if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skip("IPv6 loopback not available")
	} else {
		_ = l.Close()
	}

	for _, tc := range []struct {
		name          string
		bindAddress   string
		clientHost    string
		expectedRelay string
	}{
		// an IPv4-only node must relay an IPv6 client over IPv4, not refuse it
		{name: "IPv4 bind, IPv4 client", bindAddress: "0.0.0.0", clientHost: "127.0.0.1", expectedRelay: "127.0.0.1"},
		{name: "IPv4 bind, IPv6 client", bindAddress: "0.0.0.0", clientHost: "::1", expectedRelay: "127.0.0.1"},
		// a node with an IPv6 bind address keeps relaying IPv6 clients over IPv6
		{name: "IPv6 bind, IPv6 client", bindAddress: "::", clientHost: "::1", expectedRelay: "::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", ":0")
			require.NoError(t, err)
			port := l.Addr().(*net.TCPAddr).Port
			require.NoError(t, l.Close())

			conf := &config.Config{}
			conf.TURN.Enabled = true
			conf.TURN.Domain = "turn.example.com"
			conf.TURN.TLSPort = port
			conf.TURN.ExternalTLS = true
			conf.TURN.BindAddresses = []string{tc.bindAddress}
			conf.TURN.RelayPortRangeStart = 30000
			conf.TURN.RelayPortRangeEnd = 40000
			conf.RTC.NodeIP.V4 = "127.0.0.1"
			conf.RTC.NodeIP.V6 = "::1"
			h := newTestTurnAuthHandler()

			server, err := NewTurnServer(conf, h.HandleAuth, true)
			require.NoError(t, err)
			defer server.Close()

			relayAddr, err := allocateTURNRelay(t, h, net.JoinHostPort(tc.clientHost, fmt.Sprint(port)))
			require.NoError(t, err)
			require.Equal(t, tc.expectedRelay, relayAddr.(*net.UDPAddr).IP.String())
		})
	}
}

func TestHasIPv6BindAddress(t *testing.T) {
	require.False(t, hasIPv6BindAddress(nil))
	require.False(t, hasIPv6BindAddress([]string{"0.0.0.0"}))
	require.False(t, hasIPv6BindAddress([]string{"0.0.0.0", "10.0.0.1"}))
	require.True(t, hasIPv6BindAddress([]string{"::"}))
	require.True(t, hasIPv6BindAddress([]string{"0.0.0.0", "2001:db8::1"}))
}

func TestTURNPermissionBudgetLifecycle(t *testing.T) {
	q := newTURNPermissionBudget(2)
	src := udpAddr(t, 5000)
	dstA := udpAddr(t, 3478)
	dstB := udpAddr(t, 5349)
	peerA := net.IPv4(203, 0, 113, 1)
	peerB := net.IPv4(203, 0, 113, 2)
	peerC := net.IPv4(203, 0, 113, 3)
	// Unknown sources cannot populate bookkeeping before authentication.
	require.False(t, q.Allow(src, peerA))
	require.Empty(t, q.clients)
	q.OnCreated(src, dstA)
	require.True(t, q.Allow(src, peerA))
	require.True(t, q.Allow(src, peerA.To16()))
	require.True(t, q.Allow(src, peerB))
	require.False(t, q.Allow(src, peerC))
	q.OnCreated(src, dstB)
	q.OnDeleted(src, dstA)
	require.False(t, q.Allow(src, peerC), "source collisions conservatively share budget")
	q.OnDeleted(src, dstB)
	require.Empty(t, q.clients)
	require.False(t, q.Allow(src, peerA))
	q.OnCreated(src, dstA)
	require.True(t, q.Allow(src, peerC), "new allocation regains full budget")
	q.OnDeleted(src, dstA)
}

func TestNewTurnServerPermissionBudget(t *testing.T) {
	port := listenUDP(t)
	portNumber := port.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, port.Close())
	conf := &config.Config{
		RTC:  config.RTCConfig{RTCConfig: rtcconfig.RTCConfig{NodeIP: rtcconfig.NodeIP{V4: "127.0.0.1"}}},
		TURN: config.TURNConfig{Enabled: true, UDPPort: portNumber, BindAddresses: []string{"127.0.0.1"}, RelayPortRangeStart: 41000, RelayPortRangeEnd: 41200, AllowRestrictedPeerCIDRs: []string{"127.0.0.0/8"}, PerUserRelayAllocationLimit: 1, PerAllocationPermissionLimit: 1},
	}
	h := newTestTurnAuthHandler()
	server, err := NewTurnServer(conf, h.HandleAuth, true)
	require.NoError(t, err)
	defer server.Close()
	username, expiry := h.CreateUsername(turnTestAPIKey, "principal", 300)
	password, err := h.CreatePassword(turnTestAPIKey, "principal", expiry)
	require.NoError(t, err)
	addr := net.JoinHostPort("127.0.0.1", fmt.Sprint(portNumber))
	client, err := turn.NewClient(&turn.ClientConfig{STUNServerAddr: addr, TURNServerAddr: addr, Username: username, Password: password, Realm: LivekitRealm, Conn: listenUDP(t)})
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Listen())
	relay, err := client.Allocate()
	require.NoError(t, err)
	defer relay.Close()
	require.NoError(t, client.CreatePermission(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5000}))
	require.NoError(t, client.CreatePermission(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 6000}), "same peer IP may refresh across ports")
	require.Error(t, client.CreatePermission(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5000}), "new peer IP exceeds configured budget")
}

func TestTURNPermissionBudgetReplacementBeforeDelete(t *testing.T) {
	q := newTURNPermissionBudget(1)
	src, dst := udpAddr(t, 5000), udpAddr(t, 3478)
	q.OnCreated(src, dst)
	// Pion can publish the replacement before reporting old allocation deletion.
	q.OnCreated(src, dst)
	q.OnDeleted(src, dst)
	require.True(t, q.Allow(src, net.IPv4(203, 0, 113, 1)))
	q.OnDeleted(src, dst)
	require.Empty(t, q.clients)
}

func TestTURNQuotaPrincipalStableAndScoped(t *testing.T) {
	principal := turnQuotaPrincipal(turnTestAPIKey, "room", "alice")
	require.Equal(t, principal, turnQuotaPrincipal(turnTestAPIKey, "room", "alice"))
	require.NotEqual(t, principal, turnQuotaPrincipal("other-key", "room", "alice"))
	require.NotEqual(t, principal, turnQuotaPrincipal(turnTestAPIKey, "other-room", "alice"))
	require.NotEqual(t, principal, turnQuotaPrincipal(turnTestAPIKey, "room", "bob"))
	require.NotEqual(t, turnQuotaPrincipal(turnTestAPIKey, "a", "bc"), turnQuotaPrincipal(turnTestAPIKey, "ab", "c"))
	h := newTestTurnAuthHandler()
	username, _ := mustAuthCreds(t, h, principal, 300)
	userID, _, ok := h.HandleAuth(&turn.RequestAttributes{Username: username, Realm: LivekitRealm, Method: stun.MethodAllocate})
	require.True(t, ok)
	require.Equal(t, string(principal), userID)
	q := newTURNAllocationQuota(1)
	require.True(t, q.Allow(userID, LivekitRealm, udpAddr(t, 5000)))
	// A fresh credential after rejoin resolves to the same quota principal.
	secondUsername, _ := mustAuthCreds(t, h, turnQuotaPrincipal(turnTestAPIKey, "room", "alice"), 300)
	secondID, _, ok := h.HandleAuth(&turn.RequestAttributes{Username: secondUsername, Realm: LivekitRealm, Method: stun.MethodAllocate})
	require.True(t, ok)
	require.False(t, q.Allow(secondID, LivekitRealm, udpAddr(t, 5001)))
}

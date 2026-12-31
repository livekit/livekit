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
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing/routingfakes"
)

// newStoppingServer returns a server with no rooms whose RTC service holds one signaling
// connection, as a node does when it only relays signaling to rooms on other nodes. It is not
// running, so Stop returns right after its wait.
func newStoppingServer(waitOnShutdown bool) (*LivekitServer, *websocket.Conn, *routingfakes.FakeRouter) {
	conn := &websocket.Conn{}
	router := &routingfakes.FakeRouter{}
	conf := &config.Config{SignalRelay: config.SignalRelayConfig{WaitOnShutdown: waitOnShutdown}}
	return &LivekitServer{
		config:      conf,
		router:      router,
		roomManager: &RoomManager{},
		rtcService:  &RTCService{connections: map[*websocket.Conn]struct{}{conn: {}}},
	}, conn, router
}

func setShutdownPollInterval(t *testing.T, d time.Duration) {
	prev := shutdownPollInterval
	shutdownPollInterval = d
	t.Cleanup(func() { shutdownPollInterval = prev })
}

func stopAsync(s *LivekitServer, force bool) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		s.Stop(force)
		close(done)
	}()
	return done
}

func TestHasActiveSessions(t *testing.T) {
	for _, c := range []struct {
		name           string
		waitOnShutdown bool
		connected      bool
		want           bool
	}{
		{"idle", true, false, false},
		{"signaling, option off", false, true, false},
		{"signaling, option on", true, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, conn, _ := newStoppingServer(c.waitOnShutdown)
			if !c.connected {
				delete(s.rtcService.connections, conn)
			}
			require.Equal(t, c.want, s.hasActiveSessions())
		})
	}
}

func TestStopWaitsForSignalingConnections(t *testing.T) {
	setShutdownPollInterval(t, 10*time.Millisecond)
	s, conn, router := newStoppingServer(true)

	done := stopAsync(s, false)
	require.Never(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, 100*time.Millisecond, 10*time.Millisecond)
	require.Equal(t, 1, router.DrainCallCount())

	s.rtcService.mu.Lock()
	delete(s.rtcService.connections, conn)
	s.rtcService.mu.Unlock()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return after the last signaling connection closed")
	}
}

func TestStopDoesNotWaitForSignalingConnections(t *testing.T) {
	setShutdownPollInterval(t, 10*time.Millisecond)
	for _, c := range []struct {
		name           string
		waitOnShutdown bool
		force          bool
	}{
		{"option off", false, false},
		{"forced", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, router := newStoppingServer(c.waitOnShutdown)
			select {
			case <-stopAsync(s, c.force):
			case <-time.After(time.Second):
				t.Fatal("Stop waited for a signaling connection")
			}
			require.Equal(t, 1, router.DrainCallCount())
		})
	}
}

func TestUsesSingleUDPPort(t *testing.T) {
	for _, c := range []struct {
		name   string
		numCPU int
		update func(conf *config.Config)
		want   bool
	}{
		{"single port", 4, func(conf *config.Config) {}, true},
		{"single port, one CPU", 1, func(conf *config.Config) {}, false},
		{"port range", 4, func(conf *config.Config) { conf.RTC.UDPPort.End = 7883 }, false},
		{"development", 4, func(conf *config.Config) { conf.Development = true }, false},
		{"force TCP", 4, func(conf *config.Config) { conf.RTC.ForceTCP = true }, false},
		{"no UDP port", 4, func(conf *config.Config) { conf.RTC.UDPPort = rtcconfig.PortRange{} }, false},
		{"ICE port range", 4, func(conf *config.Config) {
			conf.RTC.ICEPortRangeStart, conf.RTC.ICEPortRangeEnd = 50000, 60000
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			conf := &config.Config{}
			conf.RTC.UDPPort = rtcconfig.PortRange{Start: 7882}
			c.update(conf)
			require.Equal(t, c.want, usesSingleUDPPort(conf, c.numCPU))
		})
	}
}

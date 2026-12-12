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
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/logger"
)

// An upgrade type-asserts the ResponseWriter to http3.Settingser and
// http3.HTTPStreamer without checking, so it must reach the one net/http handed
// in. Every negroni chain wraps it.
func TestUnwrapResponseWriterReachesTheOriginal(t *testing.T) {
	original := httptest.NewRecorder()

	var seen http.ResponseWriter
	chain := negroni.New()
	chain.UseHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seen = w
	}))
	chain.ServeHTTP(original, httptest.NewRequest(http.MethodGet, "/agent", nil))

	_, wrapped := seen.(interface{ Unwrap() http.ResponseWriter })
	require.True(t, wrapped, "negroni no longer wraps; this test no longer covers anything")
	require.Same(t, original, unwrapResponseWriter(seen))
}

func TestUnwrapResponseWriterPassesThroughUnwrapped(t *testing.T) {
	original := httptest.NewRecorder()
	require.Same(t, original, unwrapResponseWriter(original))
}

type unreadBody struct{ reads int }

func (b *unreadBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (*unreadBody) Close() error               { return nil }
func TestAgentWTDoesNotParseMultipartBodies(t *testing.T) {
	for _, tc := range []struct {
		method string
		code   int
	}{
		{http.MethodPost, http.StatusMethodNotAllowed},
		// CONNECT passes the method check and fails the upgrade without an HTTP/3 server.
		{http.MethodConnect, http.StatusOK},
	} {
		t.Run(tc.method, func(t *testing.T) {
			body := &unreadBody{}
			req := httptest.NewRequest(tc.method, "/agent?protocol=1", nil)
			req.Body = body
			req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
			req = req.WithContext(WithGrants(req.Context(), &auth.ClaimGrants{Video: &auth.VideoGrant{Agent: true}}, "key"))
			response := httptest.NewRecorder()
			_, _, ok := UpgradeAgentWebTransport(response, req, logger.GetLogger())
			require.False(t, ok)
			require.Equal(t, tc.code, response.Code)
			require.Zero(t, body.reads)
		})
	}
}

func TestWorkerReceiveCreditReservesControlStream(t *testing.T) {
	server := NewWebTransportServer(&tls.Config{})
	server.ConfigureReceiveWindows(2)
	conf := server.H3.QUICConfig
	require.Equal(t, uint64(256<<10), conf.MaxStreamReceiveWindow)
	require.Equal(t, uint64(4*(256<<10)), conf.MaxConnectionReceiveWindow)
	server.ConfigureReceiveWindows(^uint32(0))
	maxBudget := (uint64(limits.MaxWorkerSessionStreams) + 1) * (256 << 10)
	require.Equal(t, (maxBudget*4+2)/3, server.H3.QUICConfig.MaxConnectionReceiveWindow)
}

func TestWorkerReceiveCreditAfterStreamWindowUpdates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tlsConf, err := WebTransportTLS("", "", true)
	require.NoError(t, err)
	server := NewWebTransportServer(tlsConf)
	const maxStreams = 4
	server.ConfigureReceiveWindows(maxStreams)
	listener, err := quic.ListenAddr("127.0.0.1:0", tlsConf, server.H3.QUICConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	worker, err := quic.DialAddr(ctx, listener.Addr().String(), &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // loopback-only self-signed test certificate
		NextProtos:         tlsConf.NextProtos,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.CloseWithError(0, "test cleanup") })
	node, err := listener.Accept(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.CloseWithError(0, "test cleanup") })
	openStream := func() (*quic.Stream, *quic.Stream) {
		t.Helper()
		receiver, err := node.OpenStreamSync(ctx)
		require.NoError(t, err)
		deadline, _ := ctx.Deadline()
		require.NoError(t, receiver.SetDeadline(deadline))
		_, err = receiver.Write([]byte{0}) // make the node-opened stream visible to the worker
		require.NoError(t, err)
		sender, err := worker.AcceptStream(ctx)
		require.NoError(t, err)
		return receiver, sender
	}
	controlReceiver, controlSender := openStream()
	window := make([]byte, int(server.H3.QUICConfig.MaxStreamReceiveWindow))
	for range maxStreams {
		receiver, sender := openStream()
		require.NoError(t, sender.TryWriteAll(window))
		// Reading a quarter replenishes the stream window, but the aggregate
		// reads remain below the larger connection's MAX_DATA update threshold.
		_, err = io.CopyN(io.Discard, receiver, int64(len(window)/4))
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return sender.TryWriteAll(window[:len(window)/4]) == nil
		}, time.Second, time.Millisecond, "worker must receive the replenished stream credit")
	}
	// TryWriteAll reserves send credit immediately, so every endpoint's credit
	// is already accounted for even if its last packet is still in flight.
	require.NoError(t, controlSender.TryWriteAll(window), "endpoint traffic must leave a full control-stream window")
	_, err = io.CopyN(io.Discard, controlReceiver, int64(len(window)))
	require.NoError(t, err)
}

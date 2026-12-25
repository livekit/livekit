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

package service_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/livekit/livekit-server/pkg/agent/endpoint/wire"
	"github.com/livekit/protocol/livekit"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/service"
)

// a listener stopped before it has served anything must not race its own accept
// loop: under -race this is what catches webtransport.Server.Serve running
// concurrently with Server.Close.
func TestWebTransportStopBeforeFirstConnection(t *testing.T) {
	for range 20 {
		wt := service.NewWebTransportServer(selfSignedTLS(t))
		wt.H3.Handler = service.NewWebTransportHandler(nil, nil, wt, http.NewServeMux())
		_, err := wt.Listen([]string{"127.0.0.1"}, 0)
		require.NoError(t, err)
		require.NoError(t, wt.Shutdown(context.Background()))
	}
}

func TestAcceptAgentControlStreamDrainsUnexpectedWorkerStreams(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	serverDone := make(chan struct{})
	serverErrors := make(chan error, 1)
	wt := service.NewWebTransportServer(selfSignedTLS(t))
	// Repeatedly exceed the initial stream allowance. A one-shot drain would
	// leave later streams queued and would not return their reset to the worker.
	wt.H3.QUICConfig = &quic.Config{MaxIncomingStreams: 8, MaxIncomingUniStreams: 8}
	mux := http.NewServeMux()
	mux.HandleFunc("/agent", func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		sess, err := service.UpgradeWebTransport(w, r)
		if err != nil {
			serverErrors <- err
			return
		}
		signal, _, ok := service.AcceptAgentControlStream(sess, 0)
		if !ok {
			serverErrors <- fmt.Errorf("control stream was not accepted")
			return
		}
		// The legitimate first stream must survive both drain loops. Exchange a
		// framed message before the unwanted streams and another afterwards.
		for range 2 {
			msg, _, err := signal.ReadWorkerMessage()
			if err != nil {
				serverErrors <- err
				return
			}
			_, err = signal.WriteServerMessage(&livekit.ServerMessage{Message: &livekit.ServerMessage_Register{
				Register: &livekit.RegisterWorkerResponse{WorkerId: msg.GetRegister().GetAgentName()},
			}})
			if err != nil {
				serverErrors <- err
				return
			}
		}
		<-sess.Context().Done()
	})
	wt.H3.Handler = service.NewWebTransportHandler(nil, nil, wt, mux)
	bound, err := wt.Listen([]string{"127.0.0.1"}, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdown, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		require.NoError(t, wt.Shutdown(shutdown))
	})

	transport := &webtransport.Transport{TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // loopback-only self-signed test certificate
	}}
	_, sess, err := transport.Dial(ctx, "https://"+bound[0].String()+"/agent", nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sess.CloseWithError(0, "test cleanup")
		_ = transport.Close()
	})
	control, err := sess.OpenStreamSync(ctx)
	require.NoError(t, err)
	exchange := func(name string) {
		t.Helper()
		require.NoError(t, control.SetDeadline(time.Now().Add(3*time.Second)))
		require.NoError(t, wire.WriteControlMessage(control, &livekit.WorkerMessage{Message: &livekit.WorkerMessage_Register{
			Register: &livekit.RegisterWorkerRequest{AgentName: name},
		}}))
		var response livekit.ServerMessage
		require.NoError(t, wire.ReadControlMessage(control, &response))
		require.Equal(t, name, response.GetRegister().GetWorkerId())
		require.NoError(t, control.SetDeadline(time.Time{}))
	}
	exchange("before-drain")
	reset := &webtransport.StreamError{Remote: true, ErrorCode: wire.StreamCode(livekit.AgentHttp_HSR_PROTOCOL)}
	for i := range 24 {
		stream, err := sess.OpenStreamSync(ctx)
		require.NoError(t, err, "bidirectional stream %d", i)
		require.NoError(t, stream.SetDeadline(time.Now().Add(3*time.Second)))
		if _, err = stream.Write([]byte{1}); err != nil {
			require.ErrorIs(t, err, reset)
		}
		var b [1]byte
		_, err = stream.Read(b[:])
		require.ErrorIs(t, err, reset, "server must cancel the outgoing side of bidirectional stream %d", i)
		select {
		case <-stream.Context().Done():
		case <-ctx.Done():
			t.Fatal("server did not cancel the incoming side of a bidirectional stream")
		}
		_, err = stream.Write([]byte{2})
		require.ErrorIs(t, err, reset)

		uni, err := sess.OpenUniStreamSync(ctx)
		require.NoError(t, err, "unidirectional stream %d", i)
		require.NoError(t, uni.SetWriteDeadline(time.Now().Add(3*time.Second)))
		if _, err = uni.Write([]byte{1}); err != nil {
			require.ErrorIs(t, err, reset)
		}
		select {
		case <-uni.Context().Done():
		case <-ctx.Done():
			t.Fatal("server did not cancel an unexpected unidirectional stream")
		}
		_, err = uni.Write([]byte{2})
		require.ErrorIs(t, err, reset)
	}
	exchange("after-drain")
	require.NoError(t, sess.CloseWithError(0, "worker stopped"))
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("server session did not terminate after the worker disconnected")
	}
	select {
	case err := <-serverErrors:
		require.NoError(t, err)
	default:
	}
}

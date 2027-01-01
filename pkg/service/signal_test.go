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

package service_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/service/servicefakes"
	"github.com/livekit/livekit-server/pkg/telemetry/prometheus"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils/protojson"
	"github.com/livekit/psrpc"
)

func init() {
	prometheus.Init("node", livekit.NodeType_CONTROLLER)
}

func TestSignal(t *testing.T) {
	cfg := config.SignalRelayConfig{
		RetryTimeout:     30 * time.Second,
		MinRetryInterval: 500 * time.Millisecond,
		MaxRetryInterval: 5 * time.Second,
		StreamBufferSize: 1000,
	}

	t.Run("messages are delivered", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		reqMessageIn := &livekit.SignalRequest{
			Message: &livekit.SignalRequest_Ping{Ping: 123},
		}
		resMessageIn := &livekit.SignalResponse{
			Message: &livekit.SignalResponse_Pong{Pong: 321},
		}

		var reqMessageOut proto.Message
		var resErr error
		done := make(chan struct{})

		client, err := routing.NewSignalClient(livekit.NodeID("node0"), bus, cfg)
		require.NoError(t, err)

		handler := &servicefakes.FakeSessionHandler{
			LoggerStub: func(context.Context) logger.Logger { return logger.GetLogger() },
			HandleSessionStub: func(
				ctx context.Context,
				pi routing.ParticipantInit,
				connectionID livekit.ConnectionID,
				requestSource routing.MessageSource,
				responseSink routing.MessageSink,
			) error {
				go func() {
					reqMessageOut = <-requestSource.ReadChan()
					resErr = responseSink.WriteMessage(resMessageIn)
					responseSink.Close()
					close(done)
				}()
				return nil
			},
		}
		server, err := service.NewSignalServer(livekit.NodeID("node1"), "region", bus, cfg, handler)
		require.NoError(t, err)

		err = server.Start()
		require.NoError(t, err)

		connID, reqSink, resSource, err := client.StartParticipantSignal(
			context.Background(),
			livekit.RoomName("room1"),
			routing.ParticipantInit{ConnectionID: "CO_1"},
			livekit.NodeID("node1"),
		)
		require.NoError(t, err)
		require.Equal(t, livekit.ConnectionID("CO_1"), connID)

		err = reqSink.WriteMessage(reqMessageIn)
		require.NoError(t, err)

		<-done
		require.True(t, proto.Equal(reqMessageIn, reqMessageOut), "req message should match %s %s", protojson.Format(reqMessageIn), protojson.Format(reqMessageOut))
		require.NoError(t, resErr)

		resMessageOut := <-resSource.ReadChan()
		require.True(t, proto.Equal(resMessageIn, resMessageOut), "res message should match %s %s", protojson.Format(resMessageIn), protojson.Format(resMessageOut))
	})

	t.Run("messages are delivered when session handler fails", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		resMessageIn := &livekit.SignalResponse{
			Message: &livekit.SignalResponse_Pong{Pong: 321},
		}

		var resErr error
		done := make(chan struct{})

		client, err := routing.NewSignalClient(livekit.NodeID("node0"), bus, cfg)
		require.NoError(t, err)

		handler := &servicefakes.FakeSessionHandler{
			LoggerStub: func(context.Context) logger.Logger { return logger.GetLogger() },
			HandleSessionStub: func(
				ctx context.Context,
				pi routing.ParticipantInit,
				connectionID livekit.ConnectionID,
				requestSource routing.MessageSource,
				responseSink routing.MessageSink,
			) error {
				defer close(done)
				resErr = responseSink.WriteMessage(resMessageIn)
				return errors.New("start session failed")
			},
		}
		server, err := service.NewSignalServer(livekit.NodeID("node1"), "region", bus, cfg, handler)
		require.NoError(t, err)

		err = server.Start()
		require.NoError(t, err)

		_, _, resSource, err := client.StartParticipantSignal(
			context.Background(),
			livekit.RoomName("room1"),
			routing.ParticipantInit{},
			livekit.NodeID("node1"),
		)
		require.NoError(t, err)

		<-done
		require.NoError(t, resErr)

		resMessageOut := <-resSource.ReadChan()
		require.True(t, proto.Equal(resMessageIn, resMessageOut), "res message should match %s %s", protojson.Format(resMessageIn), protojson.Format(resMessageOut))
	})

	t.Run("client is disconnected when requests overflow", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		client, err := routing.NewSignalClient(livekit.NodeID("node0"), bus, cfg)
		require.NoError(t, err)

		handler := &servicefakes.FakeSessionHandler{
			LoggerStub: func(context.Context) logger.Logger { return logger.GetLogger() },
		}
		server, err := service.NewSignalServer(livekit.NodeID("node1"), "region", bus, cfg, handler)
		require.NoError(t, err)
		t.Cleanup(server.Stop)
		require.NoError(t, server.Start())

		_, reqSink, resSource, err := client.StartParticipantSignal(
			context.Background(),
			livekit.RoomName("room1"),
			routing.ParticipantInit{},
			livekit.NodeID("node1"),
		)
		require.NoError(t, err)

		// the session does not read its requests
		for range routing.DefaultMessageChannelSize + 1 {
			err = reqSink.WriteMessage(&livekit.SignalRequest{
				Message: &livekit.SignalRequest_Ping{Ping: 123},
			})
			require.NoError(t, err)
		}

		select {
		case _, ok := <-resSource.ReadChan():
			require.False(t, ok, "no response expected")
		case <-time.After(5 * time.Second):
			t.Fatal("client was not disconnected")
		}
		require.True(t, reqSink.IsClosed())
	})

	t.Run("responses are delivered after the session stops reading requests", func(t *testing.T) {
		bus := psrpc.NewLocalMessageBus()

		resMessageIn := &livekit.SignalResponse{
			Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{}},
		}

		client, err := routing.NewSignalClient(livekit.NodeID("node0"), bus, cfg)
		require.NoError(t, err)

		sinks := make(chan routing.MessageSink, 1)
		handler := &servicefakes.FakeSessionHandler{
			LoggerStub: func(context.Context) logger.Logger { return logger.GetLogger() },
			HandleSessionStub: func(
				ctx context.Context,
				pi routing.ParticipantInit,
				connectionID livekit.ConnectionID,
				requestSource routing.MessageSource,
				responseSink routing.MessageSink,
			) error {
				requestSource.Close()
				sinks <- responseSink
				return nil
			},
		}
		server, err := service.NewSignalServer(livekit.NodeID("node1"), "region", bus, cfg, handler)
		require.NoError(t, err)
		t.Cleanup(server.Stop)
		require.NoError(t, server.Start())

		_, reqSink, resSource, err := client.StartParticipantSignal(
			context.Background(),
			livekit.RoomName("room1"),
			routing.ParticipantInit{},
			livekit.NodeID("node1"),
		)
		require.NoError(t, err)

		responseSink := <-sinks
		require.NoError(t, reqSink.WriteMessage(&livekit.SignalRequest{
			Message: &livekit.SignalRequest_Ping{Ping: 123},
		}))
		require.Never(t, responseSink.IsClosed, 200*time.Millisecond, 10*time.Millisecond)

		require.NoError(t, responseSink.WriteMessage(resMessageIn))
		responseSink.Close()

		resMessageOut := <-resSource.ReadChan()
		require.True(t, proto.Equal(resMessageIn, resMessageOut), "res message should match %s %s", protojson.Format(resMessageIn), protojson.Format(resMessageOut))
	})
}

func TestSignalStartSessionAckOrdering(t *testing.T) {
	for _, test := range []struct {
		name             string
		responses        []*livekit.SignalResponse
		cancelOnResponse bool
		expireOnResponse bool
		failStartPublish bool
		otherPeerError   bool
		wantStartupError bool
	}{
		{
			name: "parting responses arrive before start acknowledgement",
			responses: []*livekit.SignalResponse{
				{Message: &livekit.SignalResponse_Pong{Pong: 321}},
				{Message: &livekit.SignalResponse_Pong{Pong: 654}},
			},
		},
		{name: "close without a response", wantStartupError: true},
		{
			name:             "empty response is not establishment",
			responses:        []*livekit.SignalResponse{{}},
			wantStartupError: true,
		},
		{
			name:             "caller cancels after receiving a response",
			responses:        []*livekit.SignalResponse{{Message: &livekit.SignalResponse_Pong{Pong: 321}}},
			cancelOnResponse: true,
			wantStartupError: true,
		},
		{
			name:             "caller deadline expires after receiving a response",
			responses:        []*livekit.SignalResponse{{Message: &livekit.SignalResponse_Pong{Pong: 321}}},
			expireOnResponse: true,
			wantStartupError: true,
		},
		{name: "initial publish fails", failStartPublish: true, wantStartupError: true},
		{
			name:             "other peer errors retain their error despite a response",
			responses:        []*livekit.SignalResponse{{Message: &livekit.SignalResponse_Pong{Pong: 321}}},
			otherPeerError:   true,
			wantStartupError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			timeout := 5 * time.Second
			if test.expireOnResponse {
				timeout = 250 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			bus := &signalStartAckBus{MessageBus: psrpc.NewLocalMessageBus()}
			if test.cancelOnResponse {
				bus.onResponseAck = cancel
			} else if test.expireOnResponse {
				bus.onResponseAck = func() { <-ctx.Done() }
			}
			if test.failStartPublish {
				bus.startPublishError = errors.New("start publish failed")
			}
			if test.otherPeerError {
				bus.closeError = psrpc.NewErrorf(psrpc.PermissionDenied, "session denied")
			}
			cfg := config.SignalRelayConfig{
				RetryTimeout: time.Second, MinRetryInterval: 20 * time.Millisecond,
				MaxRetryInterval: 20 * time.Millisecond, StreamBufferSize: 16,
			}
			client, err := routing.NewSignalClient("node0", bus, cfg)
			require.NoError(t, err)
			handler := &servicefakes.FakeSessionHandler{
				LoggerStub: func(context.Context) logger.Logger { return logger.GetLogger() },
				HandleSessionStub: func(
					_ context.Context, _ routing.ParticipantInit, _ livekit.ConnectionID,
					_ routing.MessageSource, responseSink routing.MessageSink,
				) error {
					for _, response := range test.responses {
						if err := responseSink.WriteMessage(response); err != nil {
							return err
						}
					}
					return errors.New("start session failed")
				},
			}
			server, err := service.NewSignalServer("node1", "region", bus, cfg, handler)
			require.NoError(t, err)
			t.Cleanup(server.Stop)
			require.NoError(t, server.Start())

			_, reqSink, resSource, err := client.StartParticipantSignal(ctx, "room1", routing.ParticipantInit{}, "node1")
			// Cancellation can return before the server attempts its start ACK.
			if !test.failStartPublish && !test.cancelOnResponse && !test.expireOnResponse {
				require.True(t, bus.droppedStartAck())
			}
			if test.wantStartupError {
				require.Error(t, err)
				require.Nil(t, reqSink)
				require.Nil(t, resSource)
				if test.cancelOnResponse {
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				} else if test.expireOnResponse {
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				} else if test.failStartPublish {
					require.ErrorContains(t, err, "start publish failed")
				} else if test.otherPeerError {
					require.ErrorContains(t, err, "session denied")
					require.ErrorIs(t, err, psrpc.PermissionDenied)
				} else {
					require.Equal(t, psrpc.ErrStreamClosed.Error(), err.Error())
				}
				return
			}
			require.NoError(t, err)
			require.True(t, reqSink.IsClosed())
			reqSink.Close()
			require.True(t, resSource.IsClosed())
			for _, want := range test.responses {
				select {
				case got := <-resSource.ReadChan():
					require.True(t, proto.Equal(want, got), "response order and payload must be preserved")
				case <-ctx.Done():
					t.Fatal("parting response was not delivered")
				}
			}
			_, ok := <-resSource.ReadChan()
			require.False(t, ok, "no duplicate responses should remain")
		})
	}
}

// Withhold only the StartSession acknowledgement. Response acknowledgements
// still pass through, allowing an immediately failing handler to drain and close
// before the initial Send completes. Reflection avoids importing psrpc internals.
type signalStartAckBus struct {
	psrpc.MessageBus
	mu                sync.Mutex
	startRequestID    string
	startAckDropped   bool
	startPublishError error
	closeError        psrpc.Error
	onResponseAck     func()
	responseAckOnce   sync.Once
}

func (b *signalStartAckBus) Publish(ctx context.Context, channel psrpc.Channel, msg proto.Message) error {
	m := msg.ProtoReflect()
	fields := m.Descriptor().Fields()
	messageField, ackField := fields.ByName("message"), fields.ByName("ack")
	if messageField == nil || ackField == nil {
		return b.MessageBus.Publish(ctx, channel, msg)
	}
	requestID := m.Get(fields.ByName("request_id")).String()
	b.mu.Lock()
	isStart := m.Has(messageField) && b.startRequestID == ""
	if isStart {
		b.startRequestID = requestID
	}
	dropAck := m.Has(ackField) && requestID == b.startRequestID
	if dropAck {
		b.startAckDropped = true
	}
	responseAck := m.Has(ackField) && b.startRequestID != "" && !dropAck
	b.mu.Unlock()
	if isStart && b.startPublishError != nil {
		return b.startPublishError
	}
	if dropAck {
		return nil
	}
	if responseAck && b.onResponseAck != nil {
		b.responseAckOnce.Do(b.onResponseAck)
	}
	if closeField := fields.ByName("close"); b.closeError != nil && m.Has(closeField) {
		msg = proto.Clone(msg)
		closeMessage := msg.ProtoReflect().Get(closeField).Message()
		closeFields := closeMessage.Descriptor().Fields()
		closeMessage.Set(closeFields.ByName("code"), protoreflect.ValueOfString(string(b.closeError.Code())))
		closeMessage.Set(closeFields.ByName("error"), protoreflect.ValueOfString(b.closeError.Error()))
	}
	return b.MessageBus.Publish(ctx, channel, msg)
}

func (b *signalStartAckBus) droppedStartAck() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.startAckDropped
}

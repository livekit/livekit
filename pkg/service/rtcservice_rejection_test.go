package service

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/routing"
	"github.com/livekit/livekit-server/pkg/rtc"
	"github.com/livekit/psrpc"
)

type closeErrSource struct {
	*routing.MessageChannel
	err error
}

func (s *closeErrSource) CloseError() error { return s.err }

func TestReadInitialResponseCloseError(t *testing.T) {
	t.Run("plain close keeps today's error", func(t *testing.T) {
		src := routing.NewMessageChannel("CO_test", 1)
		src.Close()
		_, err := readInitialResponse(src, time.Second)
		require.EqualError(t, err, "connection closed by media")
		require.False(t, isJoinRejection(err))
	})

	t.Run("room full is reported as 429 and not retried", func(t *testing.T) {
		src := &closeErrSource{
			MessageChannel: routing.NewMessageChannel("CO_test", 1),
			err:            psrpc.NewError(psrpc.ResourceExhausted, rtc.ErrMaxParticipantsExceeded),
		}
		src.Close()
		_, err := readInitialResponse(src, time.Second)
		require.ErrorContains(t, err, "room has exceeded its max participants")
		require.True(t, isJoinRejection(err))

		var psrpcErr psrpc.Error
		require.True(t, errors.As(err, &psrpcErr))
		require.Equal(t, http.StatusTooManyRequests, psrpcErr.ToHttp())
	})

	t.Run("server-side failures are still retried", func(t *testing.T) {
		require.False(t, isJoinRejection(psrpc.NewErrorf(psrpc.Unavailable, "node draining")))
		require.False(t, isJoinRejection(errors.New("timed out while waiting for signal response")))
		require.False(t, isJoinRejection(psrpc.NewError(psrpc.Aborted, rtc.ErrRoomClosed)), "a closed room can reopen on retry")
	})
}

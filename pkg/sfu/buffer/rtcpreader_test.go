package buffer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRTCPReaderCloseWithoutOnClose(t *testing.T) {
	r := NewRTCPReader(1234)

	require.NotPanics(t, func() {
		require.NoError(t, r.Close())
	})
	require.True(t, r.closed.Load())
}

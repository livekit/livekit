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

package types

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProtocolVersionMetricLabel(t *testing.T) {
	require.Equal(t, strconv.Itoa(CurrentProtocol), ProtocolVersion(CurrentProtocol).MetricLabel())
	require.Equal(t, strconv.Itoa(MaxProtocolVersion-1), ProtocolVersion(MaxProtocolVersion-1).MetricLabel()) // newer client
	for _, v := range []ProtocolVersion{-1, MaxProtocolVersion, 1 << 30} {
		require.Equal(t, "unknown", v.MetricLabel(), "version %d", v)
	}
}

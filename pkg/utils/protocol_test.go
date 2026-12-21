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

package utils

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
)

func TestEnumBound(t *testing.T) {
	require.Equal(t, livekit.TrackSource_SCREEN_SHARE_AUDIO+32, EnumBound[livekit.TrackSource](livekit.TrackSource_name))
	require.Equal(t, livekit.ClientInfo_SDK(42), EnumBound[livekit.ClientInfo_SDK](map[int32]string{0: "a", 10: "b", 3: "c"}))
}

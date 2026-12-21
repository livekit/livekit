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

	"github.com/stretchr/testify/require"
)

func TestParseEgressEnded(t *testing.T) {
	for _, roomName := range []string{"", "room", "team|standup", "a||b|", "|"} {
		gotRoom, gotEndedAt, err := parseEgressEnded(egressEndedValue(roomName, 1234567890123))
		require.NoError(t, err, roomName)
		require.Equal(t, roomName, gotRoom)
		require.Equal(t, int64(1234567890123), gotEndedAt)
	}

	for _, value := range []string{"", "room", "room|", "room|abc", "room|12|"} {
		_, _, err := parseEgressEnded(value)
		require.Error(t, err, value)
	}
}

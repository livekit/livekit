/*
 * Copyright 2023 LiveKit, Inc
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package utils

import (
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
)

func ClientInfoWithoutAddress(c *livekit.ClientInfo) *livekit.ClientInfo {
	if c == nil {
		return nil
	}
	clone := proto.CloneOf(c)
	clone.Address = ""
	return clone
}

// EnumBound returns an exclusive bound for client-sent values of a protobuf
// enum: 32 above the highest value that this server knows. Values below it can
// come from newer clients and pass through; clients are not expected to be
// further ahead.
func EnumBound[T ~int32](names map[int32]string) T {
	var highest int32
	for v := range names {
		highest = max(highest, v)
	}
	return T(highest + 32)
}

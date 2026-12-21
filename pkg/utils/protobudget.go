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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/livekit/livekit-server/pkg/limits"
	"github.com/livekit/protocol/utils/decodebudget"
)

// ErrMessageComplexity indicates that a message is over its decode budget.
var ErrMessageComplexity = decodebudget.ErrMessageComplexity

// defaultDecodeSizeLimit sizes the budget of a path that has no size limit. It
// matches the default signal message size limit.
const defaultDecodeSizeLimit = 2 << 20

// DecodeBudget returns the decode budget for a path that accepts messages of up
// to sizeLimit bytes. A sizeLimit of 0 or less means that the path has no limit,
// and the path gets the budget of defaultDecodeSizeLimit.
func DecodeBudget(sizeLimit int64) decodebudget.Proto {
	if sizeLimit <= 0 {
		sizeLimit = defaultDecodeSizeLimit
	}
	return decodebudget.Proto{
		MaxFields:       int(sizeLimit / limits.DecodeBytesPerField),
		MaxDepth:        limits.MaxDecodeDepth,
		MaxDecodedBytes: int(sizeLimit * limits.DecodeAllocPerByte),
	}
}

// UnmarshalProtoBounded checks a binary message against the decode budget, then
// decodes it with proto.Unmarshal, which keeps unknown fields.
func UnmarshalProtoBounded(data []byte, msg proto.Message, sizeLimit int64) error {
	if err := DecodeBudget(sizeLimit).Validate(data, msg.ProtoReflect().Descriptor()); err != nil {
		return err
	}
	return proto.Unmarshal(data, msg)
}

// ValidateProtoJSONBounded checks a protojson message against the decode
// budget. The caller decodes it with its own options.
func ValidateProtoJSONBounded(data []byte, desc protoreflect.MessageDescriptor, sizeLimit int64) error {
	return DecodeBudget(sizeLimit).ValidateProtoJSON(data, desc)
}

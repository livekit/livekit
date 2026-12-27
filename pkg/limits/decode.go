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

package limits

// Decode budgets bound the work and memory of decoding one client message, in
// proportion to the size limit of the path that accepts it. A message over its
// budget is rejected before it is decoded.
//
// The budgets are generous. The largest realistic messages, such as a 2 MiB SDP
// offer or a subscription to 100k tracks, use less than half of each budget.
// A message made of many empty repeated messages, which decodes to over 50
// times its size, is rejected.
const (
	// DecodeBytesPerField sets the field budget to one field for each this many
	// bytes of the size limit. Messages that grow near the size limit, such as
	// lists of track SIDs, use 16 or more bytes for each field, so a full-size
	// realistic message uses at most half of the budget. Denser messages, such as
	// small attribute maps, are bounded by their own limits far below the budget.
	DecodeBytesPerField = 8

	// DecodeAllocPerByte sets the allocation budget to this many decoded bytes
	// for each byte of the size limit. Realistic messages decode to at most 8
	// times their size, also as JSON, so a full-size realistic message uses at
	// most half of the budget.
	DecodeAllocPerByte = 16

	// MaxDecodeDepth bounds message nesting. The messages that clients and API
	// callers send nest at most 10 levels, about a third of the bound.
	MaxDecodeDepth = 32
)

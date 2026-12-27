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

// Bounds on the path templates that an agent worker registers for its
// endpoints. Parsing rejects a template over a bound.
const (
	// MaxPathTemplateLength bounds the bytes of one path template, and so the
	// memory to parse it.
	MaxPathTemplateLength = 8 << 10

	// MaxPathTemplateParams bounds the parameters of one path template, and so
	// the recursion of the route matcher and builder, also for a short request
	// path.
	MaxPathTemplateParams = 128
)

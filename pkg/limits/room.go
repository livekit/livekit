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

const (
	// MaxSubscriptionEntries bounds the media and data track subscription entries
	// that one participant keeps, including settings received before a subscribe.
	// A new entry over the bound is not created.
	MaxSubscriptionEntries = 4096

	// MaxSimulatedSpeakerUpdateSeconds bounds the duration of a simulated speaker
	// update. A longer request is rejected.
	MaxSimulatedSpeakerUpdateSeconds = 60
)

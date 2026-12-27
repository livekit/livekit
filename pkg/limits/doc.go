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

// Package limits holds the fixed bounds that protect the server from client input.
//
// A bound belongs here when it caps memory, CPU, or log and metric volume that a
// client can drive, and operators do not need to change it. Other values go elsewhere:
//   - a limit that an operator may want to change goes in config.LimitConfig
//   - a value that a wire format defines stays next to its codec or protocol code
//   - a tuning value (timeouts, intervals, estimator settings) stays where it is used
//
// Each bound documents what it bounds and what happens to input over it. A bound
// that derives from another is written as an expression of that bound.
//
// This package imports only the standard library (enforced by depguard), so that
// any package can use it and packages that cannot import each other, such as rtc
// and sfu, can share a bound.
package limits

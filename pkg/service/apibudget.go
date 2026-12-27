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
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/twitchtv/twirp"
	"github.com/urfave/negroni/v3"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/livekit/livekit-server/pkg/utils"
)

// newAPIDecodeGuard checks a Twirp request body against the decode budget
// before Twirp decodes it. Only a body over the budget is rejected. Every other
// request, including a malformed or unauthenticated one, reaches Twirp
// unchanged, so its response does not change.
func newAPIDecodeGuard(sizeLimit int64) negroni.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		input := twirpMethodInput(r)
		if input == nil {
			next(w, r)
			return
		}

		// Twirp selects the decoder by media type, so the check does too.
		header := r.Header.Get("Content-Type")
		if i := strings.Index(header, ";"); i != -1 {
			header = header[:i]
		}
		var validate func([]byte) error
		switch strings.TrimSpace(strings.ToLower(header)) {
		case "application/protobuf":
			validate = func(data []byte) error { return utils.DecodeBudget(sizeLimit).Validate(data, input) }
		case "application/json":
			validate = func(data []byte) error { return utils.ValidateProtoJSONBounded(data, input, sizeLimit) }
		default:
			next(w, r)
			return
		}

		data, err := io.ReadAll(r.Body)
		if err != nil {
			// Twirp reports the read error, as it did before.
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data), &errorReader{err: err}))
			next(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		if err := validate(data); errors.Is(err, utils.ErrMessageComplexity) {
			_ = twirp.WriteError(w, twirp.NewError(twirp.Malformed, err.Error()))
			return
		}
		next(w, r)
	}
}

// twirpMethodInput returns the input message of the Twirp method that r calls,
// or nil when r does not call a known method. Like Twirp, it takes the service
// and method from the last two path segments, so every path that Twirp serves
// is checked.
func twirpMethodInput(r *http.Request) protoreflect.MessageDescriptor {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/twirp/") {
		return nil
	}
	parts := strings.Split(r.URL.Path, "/")
	descriptor, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(parts[len(parts)-2]))
	if err != nil {
		return nil
	}
	service, ok := descriptor.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}
	method := service.Methods().ByName(protoreflect.Name(parts[len(parts)-1]))
	if method == nil {
		return nil
	}
	return method.Input()
}

type errorReader struct{ err error }

func (e *errorReader) Read([]byte) (int, error) { return 0, e.err }

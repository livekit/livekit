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

package endpoint

import (
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
)

// The FrontParams.NoBrowserContent policy: a front serves data to clients, never
// pages to a browser that navigates to it.

const (
	// does not affect a page that fetches the response
	noBrowserContentPolicy = "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; sandbox"

	opaqueContentType = "application/octet-stream"
)

// browserHeaders reach past the one response that carries them.
var browserHeaders = []string{
	// state the browser keeps for the domain
	"Alt-Svc",
	"Clear-Site-Data",
	"Nel",
	"Report-To",
	"Set-Cookie",
	"Strict-Transport-Security",
	// a link to the domain that lands elsewhere, as Location is on a redirect
	"Refresh",
	// a password prompt on the domain
	"Www-Authenticate",
}

// dataContentTypes are media types no browser executes. Audio, video and
// +json types are allowed as families.
var dataContentTypes = []string{
	"application/json",
	"application/jsonl",
	"application/x-ndjson",
	"image/gif",
	"image/jpeg",
	"image/png",
	"image/webp",
	"text/csv",
	"text/event-stream",
	"text/markdown",
	"text/plain",
}

// stripBrowserContent applies the policy to a worker's response head,
// informational and protocol switch heads included.
func stripBrowserContent(h http.Header, status int) {
	// first, or a Connection header could name the ones set here for removal
	removeHopByHopHeaders(h)
	maps.DeleteFunc(h, func(name string, _ []string) bool {
		return slices.Contains(browserHeaders, name)
	})
	if status < 200 {
		return
	}
	if status >= 300 && status < 400 {
		h.Del("Location")
	}
	// always set: net/http sniffs a missing type from the body, which finds HTML
	if status != http.StatusNoContent && status != http.StatusNotModified {
		h.Set("Content-Type", dataContentType(h.Values("Content-Type")))
	}
	h.Set("Content-Security-Policy", noBrowserContentPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	// the URL may carry an access_token
	h.Set("Referrer-Policy", "no-referrer")
}

// dataContentType keeps an allowed type as sent. Any other is delivered as
// opaque bytes, which a client can still read and a browser will not render.
func dataContentType(values []string) string {
	if len(values) != 1 {
		return opaqueContentType
	}
	mediaType, _, err := mime.ParseMediaType(values[0])
	if err != nil {
		return opaqueContentType
	}
	if slices.Contains(dataContentTypes, mediaType) ||
		strings.HasPrefix(mediaType, "audio/") ||
		strings.HasPrefix(mediaType, "video/") ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json")) {
		return values[0]
	}
	return opaqueContentType
}

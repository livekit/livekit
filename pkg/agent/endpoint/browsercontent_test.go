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

package endpoint_test

import (
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/agent/endpoint"
	"github.com/livekit/protocol/livekit"
)

const htmlPage = "<html><script>alert(1)</script></html>"

func startNoBrowserContentFront(t *testing.T, app http.Handler) string {
	routes := []*livekit.AgentHttp_AgentEndpoint{{Path: "/r", Methods: []string{"GET"}, Public: true}}
	_, base := startWSFront(t, app, routes, func(p *endpoint.FrontParams) { p.NoBrowserContent = true })
	return base + "/r"
}

func getResponse(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()
	// a redirect that got through must be seen, not followed
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res, string(b)
}

func newGet(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	return req
}

func TestNoBrowserContentResponseHeaders(t *testing.T) {
	kept := map[string]string{
		"A2a-Extensions":              "https://livekit.io/a2a",
		"Access-Control-Allow-Origin": "https://app.example.com",
		"Cache-Control":               "no-cache",
		"Content-Type":                "application/json",
		"Etag":                        `"v1"`,
		"Mcp-Session-Id":              "s-1",
		"X-Ratelimit-Remaining":       "7",
	}
	dropped := map[string]string{
		"Alt-Svc":                   `h3="other.example.com:443"`,
		"Clear-Site-Data":           `"*"`,
		"Location":                  "https://other.example.com",
		"Nel":                       `{"report_to":"other"}`,
		"Refresh":                   "0; url=https://other.example.com",
		"Report-To":                 `{"group":"other"}`,
		"Set-Cookie":                "session=1; Domain=example.com",
		"Strict-Transport-Security": "max-age=0",
		"Www-Authenticate":          `Bearer, Basic realm="x"`,
	}
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range kept {
			w.Header().Set(k, v)
		}
		for k, v := range dropped {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Security-Policy", "default-src *")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "{}")
	}))

	res, body := getResponse(t, newGet(t, url))

	require.Equal(t, http.StatusFound, res.StatusCode)
	require.Equal(t, "{}", body)
	for k, v := range kept {
		require.Equal(t, []string{v}, res.Header.Values(k), k)
	}
	for k := range dropped {
		require.Empty(t, res.Header.Values(k), k)
	}
	require.Len(t, res.Header.Values("Content-Security-Policy"), 1)
	require.Contains(t, res.Header.Get("Content-Security-Policy"), "sandbox")
	require.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
	require.Equal(t, "no-referrer", res.Header.Get("Referrer-Policy"))
}

func TestNoBrowserContentContentTypes(t *testing.T) {
	base := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a nil value stops the worker's own server from sniffing one
		w.Header()["Content-Type"] = nil
		if ct := r.URL.Query().Get("type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		_, _ = io.WriteString(w, htmlPage)
	}))

	const opaque = "application/octet-stream"
	for sent, want := range map[string]string{
		"application/json":            "application/json",
		"application/a2a+json":        "application/a2a+json",
		"text/event-stream":           "text/event-stream",
		"text/plain; charset=utf-8":   "text/plain; charset=utf-8",
		"text/markdown":               "text/markdown",
		"audio/wav":                   "audio/wav",
		"image/png":                   "image/png",
		"":                            opaque,
		"text/html":                   opaque,
		"TEXT/HTML; charset=utf-8":    opaque,
		"application/xhtml+xml":       opaque,
		"image/svg+xml":               opaque,
		"text/javascript":             opaque,
		"multipart/x-mixed-replace":   opaque,
		"application/json, text/html": opaque,
	} {
		t.Run(sent, func(t *testing.T) {
			res, body := getResponse(t, newGet(t, base+"?type="+url.QueryEscape(sent)))

			require.Equal(t, []string{want}, res.Header.Values("Content-Type"))
			require.Equal(t, htmlPage, body)
		})
	}
}

// Connection names headers for a proxy to remove, which must not reach the ones
// the policy set.
func TestNoBrowserContentSurvivesConnectionHeader(t *testing.T) {
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "Content-Type, Content-Security-Policy, X-Content-Type-Options, Referrer-Policy, X-Hop")
		w.Header().Set("X-Hop", "1")
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, htmlPage)
	}))

	res, body := getResponse(t, newGet(t, url))

	require.Equal(t, htmlPage, body)
	require.Equal(t, "application/octet-stream", res.Header.Get("Content-Type"))
	require.NotEmpty(t, res.Header.Get("Content-Security-Policy"))
	require.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
	require.Equal(t, "no-referrer", res.Header.Get("Referrer-Policy"))
	require.Empty(t, res.Header.Values("X-Hop"))
}

// Only a 3xx makes a browser follow Location; elsewhere it names a resource.
func TestNoBrowserContentKeepsLocationOfCreatedResource(t *testing.T) {
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/tasks/1")
		w.WriteHeader(http.StatusCreated)
	}))

	res, _ := getResponse(t, newGet(t, url))

	require.Equal(t, http.StatusCreated, res.StatusCode)
	require.Equal(t, "/tasks/1", res.Header.Get("Location"))
}

func TestNoBrowserContentAddsNoTypeWithoutABody(t *testing.T) {
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	res, _ := getResponse(t, newGet(t, url))

	require.Equal(t, http.StatusNoContent, res.StatusCode)
	require.Empty(t, res.Header.Values("Content-Type"))
}

func TestNoBrowserContentDropsRequestCookies(t *testing.T) {
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "cookie="+r.Header.Get("Cookie")+" authorization="+r.Header.Get("Authorization"))
	}))
	req := newGet(t, url)
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Authorization", "Bearer token")

	_, body := getResponse(t, req)

	require.Equal(t, "cookie= authorization=Bearer token", body)
}

func TestNoBrowserContentInformationalHeads(t *testing.T) {
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "session=1")
		w.WriteHeader(http.StatusEarlyHints)
		_, _ = io.WriteString(w, "done")
	}))
	var hints []textproto.MIMEHeader
	req := newGet(t, url)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(_ int, h textproto.MIMEHeader) error {
			hints = append(hints, h)
			return nil
		},
	}))

	_, body := getResponse(t, req)

	require.Equal(t, "done", body)
	require.Len(t, hints, 1)
	require.Empty(t, hints[0].Values("Set-Cookie"))
}

// A browser honors the cookies a WebSocket handshake sets.
func TestNoBrowserContentWebSocketHandshake(t *testing.T) {
	up := websocket.Upgrader{Subprotocols: []string{"chat"}}
	url := startNoBrowserContentFront(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, http.Header{"Set-Cookie": {"session=1"}})
		if err != nil {
			return
		}
		defer c.Close()
		mt, msg, err := c.ReadMessage()
		if err == nil {
			_ = c.WriteMessage(mt, msg)
		}
	}))

	c, res, err := (&websocket.Dialer{Subprotocols: []string{"chat"}}).Dial(wsURL(url), nil)
	require.NoError(t, err)
	defer c.Close()

	require.Empty(t, res.Header.Values("Set-Cookie"))
	require.Equal(t, "chat", c.Subprotocol())
	require.NoError(t, c.WriteMessage(websocket.TextMessage, []byte("ping")))
	_, msg, err := c.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "ping", string(msg))
}

// Without NoBrowserContent a worker may serve pages.
func TestFrontServesPagesByDefault(t *testing.T) {
	routes := []*livekit.AgentHttp_AgentEndpoint{{Path: "/r", Methods: []string{"GET"}, Public: true}}
	_, base := startWSFront(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Set-Cookie", "session="+r.Header.Get("Cookie"))
		_, _ = io.WriteString(w, htmlPage)
	}), routes, nil)
	req := newGet(t, base+"/r")
	req.Header.Set("Cookie", "a=1")

	res, body := getResponse(t, req)

	require.Equal(t, htmlPage, body)
	require.Equal(t, "text/html", res.Header.Get("Content-Type"))
	require.Equal(t, "session=a=1", res.Header.Get("Set-Cookie"))
	require.Empty(t, res.Header.Values("Content-Security-Policy"))
}

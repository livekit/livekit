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

package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/service"
	"github.com/livekit/livekit-server/pkg/service/servicefakes"
	"github.com/livekit/livekit-server/pkg/telemetry/telemetryfakes"
)

func TestCreateURLPullIngressScheme(t *testing.T) {
	newService := func(enableUDP bool) (*service.IngressService, *servicefakes.FakeIngressLauncher) {
		launcher := &servicefakes.FakeIngressLauncher{}
		launcher.LaunchPullIngressCalls(func(_ context.Context, info *livekit.IngressInfo) (*livekit.IngressInfo, error) {
			return info, nil
		})

		svc := service.NewIngressServiceWithIngressLauncher(
			&config.IngressConfig{EnableUDPURLPull: enableUDP},
			config.LimitConfig{},
			"nodeID",
			nil,
			nil,
			&servicefakes.FakeIngressStore{},
			nil,
			nil,
			launcher,
		)
		return svc, launcher
	}

	adminCtx := func() context.Context {
		return service.WithGrants(context.Background(), &auth.ClaimGrants{Video: &auth.VideoGrant{IngressAdmin: true}}, "")
	}

	createReq := func(url string) *livekit.CreateIngressRequest {
		return &livekit.CreateIngressRequest{
			InputType:           livekit.IngressInput_URL_INPUT,
			Url:                 url,
			RoomName:            "testroom",
			ParticipantIdentity: "ingress",
		}
	}

	t.Run("udp rejected when disabled", func(t *testing.T) {
		svc, launcher := newService(false)

		_, err := svc.CreateIngress(adminCtx(), createReq("udp://1.2.3.4:1234"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "udp url pull is not enabled")
		require.Zero(t, launcher.LaunchPullIngressCallCount())
	})

	t.Run("udp accepted when enabled", func(t *testing.T) {
		svc, launcher := newService(true)

		info, err := svc.CreateIngress(adminCtx(), createReq("udp://1.2.3.4:1234"))
		require.NoError(t, err)
		require.Equal(t, "udp://1.2.3.4:1234", info.Url)
		require.Equal(t, 1, launcher.LaunchPullIngressCallCount())
	})

	t.Run("other schemes unaffected by the udp option", func(t *testing.T) {
		for _, url := range []string{"http://example.com/live", "https://example.com/live", "srt://1.2.3.4:1234"} {
			svc, _ := newService(false)

			info, err := svc.CreateIngress(adminCtx(), createReq(url))
			require.NoError(t, err, url)
			require.Equal(t, url, info.Url)
		}

		svc, _ := newService(true)
		_, err := svc.CreateIngress(adminCtx(), createReq("rtsp://1.2.3.4/live"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid url scheme rtsp")
	})
}

// unusedIngressClient is a non-nil rpc.IngressClient for handlers that must not
// reach the ingress service: any call on it panics on the nil embedded interfaces.
type unusedIngressClient struct {
	rpc.IngressInternalClient
	rpc.IngressHandlerClient
}

func (unusedIngressClient) Close() {}

// LoadIngress reads the ingress info and its state from separate keys and
// returns the info with a nil State when the state key is missing (a concurrent
// DeleteIngress, or a create whose state write failed). The API handlers must
// treat that as an empty state instead of panicking, like
// IOInfoService.UpdateIngressState does.
func TestIngressAPIWithNilState(t *testing.T) {
	newService := func() (*service.IngressService, *servicefakes.FakeIngressStore) {
		store := &servicefakes.FakeIngressStore{}
		store.LoadIngressReturns(&livekit.IngressInfo{
			IngressId:           "IN_test",
			StreamKey:           "sk",
			RoomName:            "testroom",
			ParticipantIdentity: "ingress",
			Reusable:            true,
		}, nil)

		svc := service.NewIngressServiceWithIngressLauncher(
			&config.IngressConfig{},
			config.LimitConfig{},
			"nodeID",
			nil,
			unusedIngressClient{},
			store,
			&servicefakes.FakeIOClient{},
			&telemetryfakes.FakeTelemetryService{},
			&servicefakes.FakeIngressLauncher{},
		)
		return svc, store
	}

	adminCtx := service.WithGrants(context.Background(), &auth.ClaimGrants{Video: &auth.VideoGrant{IngressAdmin: true}}, "")

	t.Run("UpdateIngress", func(t *testing.T) {
		svc, store := newService()

		info, err := svc.UpdateIngress(adminCtx, &livekit.UpdateIngressRequest{IngressId: "IN_test", Name: "renamed"})
		require.NoError(t, err)
		require.Equal(t, "renamed", info.Name)
		require.Equal(t, 1, store.UpdateIngressCallCount())
	})

	t.Run("DeleteIngress", func(t *testing.T) {
		svc, store := newService()

		info, err := svc.DeleteIngress(adminCtx, &livekit.DeleteIngressRequest{IngressId: "IN_test"})
		require.NoError(t, err)
		require.Equal(t, livekit.IngressState_ENDPOINT_INACTIVE, info.State.Status)
		require.Equal(t, 1, store.DeleteIngressCallCount())
	})
}

// The ingress joins the room with a token holding the ingress' room name, identity, name
// and metadata, and the join path checks those against the limits. The API must reject
// values the ingress could never join with, as CreateRoom and UpdateParticipant do.
func TestIngressLimits(t *testing.T) {
	limits := config.LimitConfig{
		MaxRoomNameLength:            8,
		MaxParticipantIdentityLength: 8,
		MaxParticipantNameLength:     8,
		MaxMetadataSize:              8,
	}
	adminCtx := service.WithGrants(context.Background(), &auth.ClaimGrants{Video: &auth.VideoGrant{IngressAdmin: true}}, "")
	long := strings.Repeat("a", 9)

	over := map[string]func(*livekit.CreateIngressRequest){
		"room name": func(r *livekit.CreateIngressRequest) { r.RoomName = long },
		"identity":  func(r *livekit.CreateIngressRequest) { r.ParticipantIdentity = long },
		"name":      func(r *livekit.CreateIngressRequest) { r.ParticipantName = long },
		"metadata":  func(r *livekit.CreateIngressRequest) { r.ParticipantMetadata = long },
	}

	t.Run("CreateIngress", func(t *testing.T) {
		launcher := &servicefakes.FakeIngressLauncher{}
		launcher.LaunchPullIngressCalls(func(_ context.Context, info *livekit.IngressInfo) (*livekit.IngressInfo, error) {
			return info, nil
		})
		svc := service.NewIngressServiceWithIngressLauncher(
			&config.IngressConfig{}, limits, "nodeID", nil, nil, &servicefakes.FakeIngressStore{}, nil, nil, launcher,
		)
		newReq := func() *livekit.CreateIngressRequest {
			return &livekit.CreateIngressRequest{
				InputType:           livekit.IngressInput_URL_INPUT,
				Url:                 "https://example.com/live",
				RoomName:            "room",
				ParticipantIdentity: "ingress",
				ParticipantName:     "name",
				ParticipantMetadata: "meta",
			}
		}

		for field, set := range over {
			req := newReq()
			set(req)
			_, err := svc.CreateIngress(adminCtx, req)
			require.Error(t, err, field)
		}
		require.Zero(t, launcher.LaunchPullIngressCallCount())

		_, err := svc.CreateIngress(adminCtx, newReq())
		require.NoError(t, err)
		require.Equal(t, 1, launcher.LaunchPullIngressCallCount())
	})

	t.Run("UpdateIngress", func(t *testing.T) {
		store := &servicefakes.FakeIngressStore{}
		store.LoadIngressReturns(&livekit.IngressInfo{
			IngressId:           "IN_test",
			StreamKey:           "sk",
			RoomName:            "room",
			ParticipantIdentity: "ingress",
			Reusable:            true,
			State:               &livekit.IngressState{},
		}, nil)
		svc := service.NewIngressServiceWithIngressLauncher(
			&config.IngressConfig{}, limits, "nodeID", nil, unusedIngressClient{}, store,
			&servicefakes.FakeIOClient{}, &telemetryfakes.FakeTelemetryService{}, &servicefakes.FakeIngressLauncher{},
		)

		for field, req := range map[string]*livekit.UpdateIngressRequest{
			"room name": {IngressId: "IN_test", RoomName: long},
			"identity":  {IngressId: "IN_test", ParticipantIdentity: long},
			"name":      {IngressId: "IN_test", ParticipantName: long},
			"metadata":  {IngressId: "IN_test", ParticipantMetadata: long},
		} {
			_, err := svc.UpdateIngress(adminCtx, req)
			require.Error(t, err, field)
		}
		require.Zero(t, store.UpdateIngressCallCount())

		_, err := svc.UpdateIngress(adminCtx, &livekit.UpdateIngressRequest{IngressId: "IN_test", ParticipantName: "renamed"})
		require.NoError(t, err)
		require.Equal(t, 1, store.UpdateIngressCallCount())
	})
}

// Without redis there is no ingress store (see getIngressStore), but there is an
// ingress client, on the local message bus. Every ingress API must answer
// ErrIngressNotConnected there instead of reaching for the store.
func TestIngressAPIWithoutStore(t *testing.T) {
	svc := service.NewIngressServiceWithIngressLauncher(
		&config.IngressConfig{},
		config.LimitConfig{},
		"nodeID",
		nil,
		unusedIngressClient{},
		nil,
		&servicefakes.FakeIOClient{},
		&telemetryfakes.FakeTelemetryService{},
		&servicefakes.FakeIngressLauncher{},
	)

	adminCtx := service.WithGrants(context.Background(), &auth.ClaimGrants{Video: &auth.VideoGrant{IngressAdmin: true}}, "")

	t.Run("CreateIngress", func(t *testing.T) {
		_, err := svc.CreateIngress(adminCtx, &livekit.CreateIngressRequest{InputType: livekit.IngressInput_RTMP_INPUT})
		require.ErrorIs(t, err, service.ErrIngressNotConnected)
	})

	t.Run("ListIngress", func(t *testing.T) {
		_, err := svc.ListIngress(adminCtx, &livekit.ListIngressRequest{})
		require.ErrorIs(t, err, service.ErrIngressNotConnected)
	})

	t.Run("UpdateIngress", func(t *testing.T) {
		_, err := svc.UpdateIngress(adminCtx, &livekit.UpdateIngressRequest{IngressId: "IN_test"})
		require.ErrorIs(t, err, service.ErrIngressNotConnected)
	})

	t.Run("DeleteIngress", func(t *testing.T) {
		_, err := svc.DeleteIngress(adminCtx, &livekit.DeleteIngressRequest{IngressId: "IN_test"})
		require.ErrorIs(t, err, service.ErrIngressNotConnected)
	})
}

func TestIngressMalformedURLDoesNotExposeCredentials(t *testing.T) {
	svc := service.NewIngressServiceWithIngressLauncher(&config.IngressConfig{}, config.LimitConfig{}, "node", nil, nil, &servicefakes.FakeIngressStore{}, nil, nil, nil)
	ctx := service.WithGrants(context.Background(), &auth.ClaimGrants{Video: &auth.VideoGrant{IngressAdmin: true}}, "")
	_, err := svc.CreateIngressWithUrl(ctx, "", &livekit.CreateIngressRequest{InputType: livekit.IngressInput_URL_INPUT, Url: "https://fake-user:fake-pass@example.invalid/%zz"})
	require.ErrorContains(t, err, "invalid source URL")
	require.NotContains(t, err.Error(), "fake-user")
	require.NotContains(t, err.Error(), "fake-pass")
}

func TestCreateIngressRepeatedRequestID(t *testing.T) {
	newService := func() (*service.IngressService, *servicefakes.FakeIngressLauncher) {
		launcher := &servicefakes.FakeIngressLauncher{}
		launcher.LaunchPullIngressCalls(func(_ context.Context, info *livekit.IngressInfo) (*livekit.IngressInfo, error) {
			return info, nil
		})
		svc := service.NewIngressServiceWithIngressLauncher(
			&config.IngressConfig{}, config.LimitConfig{}, "nodeID", nil, nil,
			&servicefakes.FakeIngressStore{}, &servicefakes.FakeIOClient{}, &telemetryfakes.FakeTelemetryService{}, launcher,
		)
		return svc, launcher
	}

	ctx := service.WithRequestID(
		service.WithGrants(context.Background(), &auth.ClaimGrants{Video: &auth.VideoGrant{IngressAdmin: true}}, ""),
		"req_repeated",
	)

	createTwice := func(t *testing.T, urlStr string, req *livekit.CreateIngressRequest) (string, string) {
		svc, _ := newService()
		first, err := svc.CreateIngressWithUrl(ctx, urlStr, req)
		require.NoError(t, err)
		second, err := svc.CreateIngressWithUrl(ctx, urlStr, req)
		require.NoError(t, err)
		return first.IngressId, second.IngressId
	}

	t.Run("url pull gets a new ingress per create", func(t *testing.T) {
		a, b := createTwice(t, "", &livekit.CreateIngressRequest{
			InputType:           livekit.IngressInput_URL_INPUT,
			Url:                 "https://example.invalid/stream.m3u8",
			RoomName:            "room",
			ParticipantIdentity: "ingress",
		})
		require.NotEqual(t, a, b, "URL pull creates with one request ID must not share an ingress ID")
	})

	t.Run("rtmp retry keeps the same ingress", func(t *testing.T) {
		a, b := createTwice(t, "rtmp://example.invalid/live", &livekit.CreateIngressRequest{
			InputType:           livekit.IngressInput_RTMP_INPUT,
			RoomName:            "room",
			ParticipantIdentity: "ingress",
		})
		require.Equal(t, a, b, "RTMP creates with one request ID must resolve to one ingress ID")
	})
}

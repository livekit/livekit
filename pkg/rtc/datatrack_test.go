// Copyright 2023 LiveKit, Inc.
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

package rtc

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/livekit/livekit-server/pkg/rtc/types"
	"github.com/livekit/livekit-server/pkg/rtc/types/typesfakes"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/observability/roomobs"
)

func newTestDataTrackSubscriber(id livekit.ParticipantID, identity livekit.ParticipantIdentity, isRecorder bool) *typesfakes.FakeLocalParticipant {
	sub := &typesfakes.FakeLocalParticipant{}
	sub.IDReturns(id)
	sub.IdentityReturns(identity)
	sub.IsRecorderReturns(isRecorder)
	sub.GetLoggerReturns(logger.GetLogger())
	sub.GetNextSubscribedDataTrackHandleReturns(1)
	sub.GetReporterReturns(roomobs.NewNoopParticipantSessionReporter())
	sub.GetTelemetryListenerReturns(&typesfakes.FakeParticipantTelemetryListener{})
	return sub
}

func TestDataTrackRevokeDisallowedSubscribers(t *testing.T) {
	dt := NewDataTrack(
		DataTrackParams{
			Logger:              logger.GetLogger(),
			ParticipantID:       func() livekit.ParticipantID { return "pubID" },
			ParticipantIdentity: "pub",
		},
		&livekit.DataTrackInfo{
			PubHandle: 1,
			Sid:       "DTR_test",
			Name:      "test",
		},
	)
	defer dt.Close(false)

	allowed := newTestDataTrackSubscriber("allowedID", "allowed", false)
	disallowed := newTestDataTrackSubscriber("disallowedID", "disallowed", false)
	recorder := newTestDataTrackSubscriber("recorderID", "recorder", true)

	for _, sub := range []*typesfakes.FakeLocalParticipant{allowed, disallowed, recorder} {
		_, err := dt.AddSubscriber(sub)
		require.NoError(t, err)
		require.True(t, dt.IsSubscriber(sub.ID()))
	}

	revoked := dt.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{"allowed"})
	require.Equal(t, []livekit.ParticipantIdentity{"disallowed"}, revoked)

	// disallowed subscriber is removed, allowed and permission exempt (recorder) subscribers are kept
	require.True(t, dt.IsSubscriber(allowed.ID()))
	require.False(t, dt.IsSubscriber(disallowed.ID()))
	require.True(t, dt.IsSubscriber(recorder.ID()))
}

type benchDataTrackParticipant struct {
	types.LocalParticipant
	id       livekit.ParticipantID
	identity livekit.ParticipantIdentity
}

func (p *benchDataTrackParticipant) ID() livekit.ParticipantID             { return p.id }
func (p *benchDataTrackParticipant) Identity() livekit.ParticipantIdentity { return p.identity }
func (p *benchDataTrackParticipant) IsRecorder() bool                      { return false }

func newTestRevokeDataTrack(sid, name string) *DataTrack {
	return NewDataTrack(
		DataTrackParams{
			Logger:              logger.GetLogger(),
			ParticipantID:       func() livekit.ParticipantID { return "pubID" },
			ParticipantIdentity: "pub",
		},
		&livekit.DataTrackInfo{
			PubHandle: 1,
			Sid:       sid,
			Name:      name,
		},
	)
}

func newTestDataTrackAllowedIdentities(n int) []livekit.ParticipantIdentity {
	allowed := make([]livekit.ParticipantIdentity, 0, n)
	for i := range n {
		allowed = append(allowed, livekit.ParticipantIdentity(fmt.Sprintf("sub_%04d", i)))
	}
	return allowed
}

func addTestDataTrackSubscribers(t *testing.T, dt *DataTrack, n int, includeRecorder bool) {
	t.Helper()
	for i := range n {
		id := livekit.ParticipantID(fmt.Sprintf("PA_%04d", i))
		identity := livekit.ParticipantIdentity(fmt.Sprintf("sub_%04d", i))
		_, err := dt.AddSubscriber(newTestDataTrackSubscriber(id, identity, false))
		require.NoError(t, err)
	}
	if includeRecorder {
		_, err := dt.AddSubscriber(newTestDataTrackSubscriber("PA_rec", "rec", true))
		require.NoError(t, err)
	}
}

func TestDataTrackRevokeDisallowedSubscribersLargeAllowlist(t *testing.T) {
	t.Run("empty subscribers", func(t *testing.T) {
		dt := newTestRevokeDataTrack("DTR_empty", "empty")
		defer dt.Close(false)
		require.Empty(t, dt.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{"sub_0000"}))
	})

	t.Run("single subscriber with large allowlist", func(t *testing.T) {
		dt := newTestRevokeDataTrack("DTR_single", "single")
		defer dt.Close(false)
		addTestDataTrackSubscribers(t, dt, 1, false)

		allowed := newTestDataTrackAllowedIdentities(15)
		require.Empty(t, dt.RevokeDisallowedSubscribers(allowed))
		require.True(t, dt.IsSubscriber("PA_0000"))

		revoked := dt.RevokeDisallowedSubscribers(allowed[1:])
		require.Equal(t, []livekit.ParticipantIdentity{"sub_0000"}, revoked)
		require.False(t, dt.IsSubscriber("PA_0000"))
	})

	t.Run("non-nil empty allowlist revokes all non-exempt", func(t *testing.T) {
		dt := newTestRevokeDataTrack("DTR_empty_allow", "empty_allow")
		defer dt.Close(false)
		addTestDataTrackSubscribers(t, dt, 3, true)

		revoked := dt.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{})
		require.ElementsMatch(t, []livekit.ParticipantIdentity{"sub_0000", "sub_0001", "sub_0002"}, revoked)
		require.True(t, dt.IsSubscriber("PA_rec"))
		require.Empty(t, dt.RevokeDisallowedSubscribers([]livekit.ParticipantIdentity{}))
	})

	t.Run("threshold boundary and large allowlist", func(t *testing.T) {
		dt := newTestRevokeDataTrack("DTR_test", "test")
		defer dt.Close(false)
		addTestDataTrackSubscribers(t, dt, 20, true)

		revoked := dt.RevokeDisallowedSubscribers(newTestDataTrackAllowedIdentities(15))
		expected := []livekit.ParticipantIdentity{"sub_0015", "sub_0016", "sub_0017", "sub_0018", "sub_0019"}
		require.ElementsMatch(t, expected, revoked)
		require.Empty(t, dt.RevokeDisallowedSubscribers(newTestDataTrackAllowedIdentities(15)))

		revokedBoundary := dt.RevokeDisallowedSubscribers(newTestDataTrackAllowedIdentities(allowedSubscribersMapThreshold))
		require.Len(t, revokedBoundary, 15-allowedSubscribersMapThreshold)

		for i := range allowedSubscribersMapThreshold {
			require.True(t, dt.IsSubscriber(livekit.ParticipantID(fmt.Sprintf("PA_%04d", i))))
		}
		for i := allowedSubscribersMapThreshold; i < 20; i++ {
			require.False(t, dt.IsSubscriber(livekit.ParticipantID(fmt.Sprintf("PA_%04d", i))))
		}
		require.True(t, dt.IsSubscriber("PA_rec"))
	})
}

func TestDataTrackRevokeDisallowedSubscribersConcurrent(t *testing.T) {
	dt := newTestRevokeDataTrack("DTR_conc", "conc")
	defer dt.Close(false)

	_, err := dt.AddSubscriber(newTestDataTrackSubscriber("PA_rec", "rec", true))
	require.NoError(t, err)

	allowlists := [][]livekit.ParticipantIdentity{
		newTestDataTrackAllowedIdentities(20),
		newTestDataTrackAllowedIdentities(allowedSubscribersMapThreshold),
		{},
	}

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 30 {
				idx := (worker*7 + i) % 24
				id := livekit.ParticipantID(fmt.Sprintf("PA_%04d", idx))
				identity := livekit.ParticipantIdentity(fmt.Sprintf("sub_%04d", idx))
				_, _ = dt.AddSubscriber(newTestDataTrackSubscriber(id, identity, false))
				if i%3 == 0 {
					dt.RemoveSubscriber(id)
				}
			}
		}(w)
	}

	for r := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 40 {
				_ = dt.RevokeDisallowedSubscribers(allowlists[(worker+i)%len(allowlists)])
			}
		}(r)
	}
	wg.Wait()

	require.True(t, dt.IsSubscriber("PA_rec"))
}

func BenchmarkDataTrackRevokeDisallowedSubscribers(b *testing.B) {
	for _, size := range []int{100, 500, 1000} {
		b.Run(fmt.Sprintf("subscribers_%d", size), func(b *testing.B) {
			dt := newTestRevokeDataTrack("DTR_bench", "bench")
			defer dt.Close(false)

			for i := range size {
				id := livekit.ParticipantID(fmt.Sprintf("PA_%04d", i))
				identity := livekit.ParticipantIdentity(fmt.Sprintf("sub_%04d", i))
				dt.subscribedTracks[id] = subscribedDataTrack{
					subscriber: &benchDataTrackParticipant{id: id, identity: identity},
				}
			}
			allowed := newTestDataTrackAllowedIdentities(size)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_ = dt.RevokeDisallowedSubscribers(allowed)
			}
		})
	}
}

func TestDataTrackHandleExhaustion(t *testing.T) {
	p := &ParticipantImpl{nextSubscribedDataTrackHandle: 65534}
	require.EqualValues(t, 65535, p.GetNextSubscribedDataTrackHandle())
	require.Zero(t, p.GetNextSubscribedDataTrackHandle())
	require.Zero(t, p.GetNextSubscribedDataTrackHandle())
	dt := NewDataTrack(DataTrackParams{Logger: logger.GetLogger(), ParticipantID: func() livekit.ParticipantID { return "pub" }}, &livekit.DataTrackInfo{Sid: "DTR_test"})
	defer dt.Close(false)
	sub := &typesfakes.FakeLocalParticipant{}
	sub.IDReturns("sub")
	_, err := dt.AddSubscriber(sub)
	require.ErrorContains(t, err, "handles exhausted")
	require.False(t, dt.IsSubscriber("sub"))
}

func TestDataTrackManagerAdmissionAndClose(t *testing.T) {
	listener := &typesfakes.FakeLocalParticipantListener{}
	p := &typesfakes.FakeParticipant{}
	p.GetParticipantListenerReturns(listener)
	limitConfig := config.DefaultConfig.Limit
	manager := NewUpDataTrackManager(UpDataTrackManagerParams{Logger: logger.GetLogger(), Participant: p, LimitConfig: limitConfig})
	track := func(handle uint16, name string) *typesfakes.FakeDataTrack {
		dt := &typesfakes.FakeDataTrack{}
		dt.PubHandleReturns(handle)
		dt.NameReturns(name)
		return dt
	}
	first := track(1, "first")
	require.Equal(t, livekit.RequestResponse_OK, manager.AddPublishedDataTrack(first))
	duplicate := track(1, "duplicate")
	require.Equal(t, livekit.RequestResponse_DUPLICATE_HANDLE, manager.AddPublishedDataTrack(duplicate))
	require.Equal(t, 1, duplicate.CloseCallCount())
	for i := 2; i <= limitConfig.MaxDataTracksPerParticipant; i++ {
		require.Equal(t, livekit.RequestResponse_OK, manager.AddPublishedDataTrack(track(uint16(i), fmt.Sprint(i))))
	}
	overflow := track(30, "overflow")
	require.Equal(t, livekit.RequestResponse_LIMIT_EXCEEDED, manager.AddPublishedDataTrack(overflow))
	require.Equal(t, 1, overflow.CloseCallCount())
	manager.Close(false)
	require.Empty(t, manager.GetPublishedDataTracks())
	late := track(31, "late")
	require.Equal(t, livekit.RequestResponse_NOT_ALLOWED, manager.AddPublishedDataTrack(late))
	require.Equal(t, 1, late.CloseCallCount())
}

func TestDataTrackManagerConcurrentDuplicate(t *testing.T) {
	listener := &typesfakes.FakeLocalParticipantListener{}
	p := &typesfakes.FakeParticipant{}
	p.GetParticipantListenerReturns(listener)
	manager := NewUpDataTrackManager(UpDataTrackManagerParams{Participant: p})
	defer manager.Close(false)
	var wg sync.WaitGroup
	results := make(chan livekit.RequestResponse_Reason, 16)
	for range 16 {
		wg.Go(func() {
			dt := &typesfakes.FakeDataTrack{}
			dt.PubHandleReturns(1)
			dt.NameReturns("same")
			results <- manager.AddPublishedDataTrack(dt)
		})
	}
	wg.Wait()
	close(results)
	accepted := 0
	for reason := range results {
		if reason == livekit.RequestResponse_OK {
			accepted++
		}
	}
	require.Equal(t, 1, accepted)
	require.Len(t, manager.GetPublishedDataTracks(), 1)
}

func TestDataTrackPublicationNotificationRacesClose(t *testing.T) {
	listener := &typesfakes.FakeLocalParticipantListener{}
	p := &typesfakes.FakeParticipant{}
	p.GetParticipantListenerReturns(listener)
	manager := NewUpDataTrackManager(UpDataTrackManagerParams{Participant: p})
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var lock sync.Mutex
	lastEvent := ""
	listener.OnDataTrackPublishedCalls(func(types.Participant, types.DataTrack) {
		close(entered)
		<-release
		lock.Lock()
		lastEvent = "published"
		lock.Unlock()
	})
	listener.OnDataTrackUnpublishedCalls(func(types.Participant, types.DataTrack) { lock.Lock(); lastEvent = "unpublished"; lock.Unlock() })
	dt := &typesfakes.FakeDataTrack{}
	dt.PubHandleReturns(1)
	dt.NameReturns("test")
	go func() { defer close(done); manager.AddPublishedDataTrack(dt) }()
	<-entered
	manager.Close(false)
	close(release)
	<-done
	require.Empty(t, manager.GetPublishedDataTracks())
	lock.Lock()
	defer lock.Unlock()
	require.Equal(t, "unpublished", lastEvent)
}

func TestDataTrackCloseNotifiesUnpublish(t *testing.T) {
	listener := &typesfakes.FakeLocalParticipantListener{}
	p := &typesfakes.FakeParticipant{}
	p.GetParticipantListenerReturns(listener)
	manager := NewUpDataTrackManager(UpDataTrackManagerParams{Participant: p})
	dt := &typesfakes.FakeDataTrack{}
	dt.PubHandleReturns(1)
	dt.NameReturns("track")
	manager.AddPublishedDataTrack(dt)
	manager.Close(false)
	manager.Close(false)
	require.Equal(t, 1, dt.CloseCallCount())
	require.Equal(t, 1, listener.OnDataTrackUnpublishedCallCount())
	require.Empty(t, manager.GetPublishedDataTracks())
}
func TestDataTrackDemand(t *testing.T) {
	var (
		lock     sync.Mutex
		reported []bool
	)
	requireReported := func(expected ...bool) {
		require.Eventually(t, func() bool {
			lock.Lock()
			defer lock.Unlock()
			return slices.Equal(expected, reported)
		}, time.Second, 10*time.Millisecond)
	}

	dt := NewDataTrack(
		DataTrackParams{
			Logger:              logger.GetLogger(),
			ParticipantID:       func() livekit.ParticipantID { return "pubID" },
			ParticipantIdentity: "pub",
			OnDemandChanged: func(hasSubscribers bool) {
				lock.Lock()
				reported = append(reported, hasSubscribers)
				lock.Unlock()
			},
		},
		&livekit.DataTrackInfo{
			PubHandle: 1,
			Sid:       "DTR_test",
			Name:      "test",
		},
	)
	defer dt.Close(false)

	sub := newTestDataTrackSubscriber("subID", "sub", false)
	_, err := dt.AddSubscriber(sub)
	require.NoError(t, err)
	dt.RemoveSubscriber(sub.ID())

	dt.StartDemandUpdates()
	requireReported(false)

	_, err = dt.AddSubscriber(sub)
	require.NoError(t, err)
	dt.NotifySubscriptionNode("nodeB", true)
	dt.RemoveSubscriber(sub.ID())
	requireReported(false, true)

	dt.NotifySubscriptionNode("nodeB", false)
	requireReported(false, true, false)

	dt.NotifySubscriptionNode("nodeB", true)
	dt.NotifySubscriptionNode("nodeC", true)
	requireReported(false, true, false, true)
	dt.ClearSubscriberNodes()
	requireReported(false, true, false, true, false)
}

func TestDataTrackGetAllSubscribers(t *testing.T) {
	dt := NewDataTrack(
		DataTrackParams{
			Logger:              logger.GetLogger(),
			ParticipantID:       func() livekit.ParticipantID { return "pubID" },
			ParticipantIdentity: "pub",
		},
		&livekit.DataTrackInfo{
			PubHandle: 1,
			Sid:       "DTR_test",
			Name:      "test",
		},
	)
	defer dt.Close(false)

	require.Empty(t, dt.GetAllSubscribers())

	subA := newTestDataTrackSubscriber("subA", "a", false)
	subB := newTestDataTrackSubscriber("subB", "b", false)
	for _, sub := range []*typesfakes.FakeLocalParticipant{subA, subB} {
		_, err := dt.AddSubscriber(sub)
		require.NoError(t, err)
	}
	require.ElementsMatch(t, []livekit.ParticipantID{subA.ID(), subB.ID()}, dt.GetAllSubscribers())

	dt.RemoveSubscriber(subA.ID())
	require.Equal(t, []livekit.ParticipantID{subB.ID()}, dt.GetAllSubscribers())
}

func newDemandRecordingDataTrack(t *testing.T, offDelay time.Duration) (*DataTrack, func() []bool) {
	var (
		lock     sync.Mutex
		reported []bool
	)
	dt := NewDataTrack(
		DataTrackParams{
			Logger:              logger.GetLogger(),
			ParticipantID:       func() livekit.ParticipantID { return "pubID" },
			ParticipantIdentity: "pub",
			OnDemandChanged: func(hasSubscribers bool) {
				lock.Lock()
				reported = append(reported, hasSubscribers)
				lock.Unlock()
			},
			DynacastPauseDelay: offDelay,
		},
		&livekit.DataTrackInfo{PubHandle: 1, Sid: "DTR_test", Name: "test"},
	)
	t.Cleanup(func() { dt.Close(false) })
	return dt, func() []bool {
		lock.Lock()
		defer lock.Unlock()
		return slices.Clone(reported)
	}
}

// The publisher is told the track has no subscribers only once it has had none for the
// off delay, so a subscriber that leaves and comes back does not stop the data.
func TestDataTrackDemandOffDelay(t *testing.T) {
	const offDelay = 200 * time.Millisecond
	dt, reported := newDemandRecordingDataTrack(t, offDelay)
	dt.StartDemandUpdates()
	sub := newTestDataTrackSubscriber("subID", "sub", false)

	_, err := dt.AddSubscriber(sub)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return slices.Equal([]bool{false, true}, reported()) }, time.Second, 5*time.Millisecond)

	// leaves and comes back within the delay: nothing reported
	dt.RemoveSubscriber(sub.ID())
	time.Sleep(offDelay / 2)
	_, err = dt.AddSubscriber(sub)
	require.NoError(t, err)
	time.Sleep(offDelay)
	require.Equal(t, []bool{false, true}, reported())

	// a subscriber on another node also keeps the data flowing
	dt.NotifySubscriptionNode("nodeB", true)
	dt.RemoveSubscriber(sub.ID())
	time.Sleep(offDelay * 3 / 2)
	require.Equal(t, []bool{false, true}, reported())

	// gone for longer than the delay: reported once
	start := time.Now()
	dt.NotifySubscriptionNode("nodeB", false)
	require.Eventually(t, func() bool { return slices.Equal([]bool{false, true, false}, reported()) }, time.Second, 5*time.Millisecond)
	require.GreaterOrEqual(t, time.Since(start), offDelay)
}

// After a migration, the publisher keeps sending until the subscriber nodes report again,
// and stops only if none does within the wait.
func TestDataTrackDemandAfterMigration(t *testing.T) {
	const wait = 200 * time.Millisecond

	t.Run("a subscriber node reports within the wait", func(t *testing.T) {
		dt, reported := newDemandRecordingDataTrack(t, 0)
		dt.StartDemandUpdatesDeferred(wait)
		require.Eventually(t, func() bool { return slices.Equal([]bool{true}, reported()) }, time.Second, 5*time.Millisecond)

		dt.NotifySubscriptionNode("nodeB", true)
		time.Sleep(wait * 3 / 2)
		require.Equal(t, []bool{true}, reported())

		// later changes follow the normal rules
		dt.NotifySubscriptionNode("nodeB", false)
		require.Eventually(t, func() bool { return slices.Equal([]bool{true, false}, reported()) }, time.Second, 5*time.Millisecond)
	})

	t.Run("no subscriber node reports", func(t *testing.T) {
		dt, reported := newDemandRecordingDataTrack(t, 0)
		start := time.Now()
		dt.StartDemandUpdatesDeferred(wait)
		require.Eventually(t, func() bool { return slices.Equal([]bool{true, false}, reported()) }, time.Second, 5*time.Millisecond)
		require.GreaterOrEqual(t, time.Since(start), wait)
	})

	t.Run("a node that reports no subscribers does not cut the wait short", func(t *testing.T) {
		dt, reported := newDemandRecordingDataTrack(t, 0)
		dt.StartDemandUpdatesDeferred(wait)
		dt.NotifySubscriptionNode("nodeB", false)
		time.Sleep(wait / 2)
		require.Equal(t, []bool{true}, reported())

		// another node, slower to report, still finds the track on
		dt.NotifySubscriptionNode("nodeC", true)
		time.Sleep(wait)
		require.Equal(t, []bool{true}, reported())
	})

	t.Run("already has a local subscriber", func(t *testing.T) {
		dt, reported := newDemandRecordingDataTrack(t, 0)
		_, err := dt.AddSubscriber(newTestDataTrackSubscriber("subID", "sub", false))
		require.NoError(t, err)
		dt.StartDemandUpdatesDeferred(wait)
		time.Sleep(wait * 3 / 2)
		require.Equal(t, []bool{true}, reported())
	})
}

func TestDataTrackResendDemand(t *testing.T) {
	dt, reported := newDemandRecordingDataTrack(t, time.Hour)

	// nothing to resend before demand updates start
	dt.ResendDemand()
	time.Sleep(20 * time.Millisecond)
	require.Empty(t, reported())

	dt.StartDemandUpdates()
	dt.NotifySubscriptionNode("nodeB", true)
	dt.ResendDemand()
	require.Eventually(t, func() bool { return slices.Equal([]bool{false, true, true}, reported()) }, time.Second, 5*time.Millisecond)

	// while the off delay runs, the publisher was last told there are subscribers
	dt.NotifySubscriptionNode("nodeB", false)
	dt.ResendDemand()
	require.Eventually(t, func() bool { return slices.Equal([]bool{false, true, true, true}, reported()) }, time.Second, 5*time.Millisecond)
}

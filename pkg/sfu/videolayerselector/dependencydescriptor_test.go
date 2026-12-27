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

package videolayerselector

import (
	"encoding/hex"
	"slices"
	"testing"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"

	"github.com/livekit/livekit-server/pkg/sfu/buffer"
	dd "github.com/livekit/livekit-server/pkg/sfu/rtpextension/dependencydescriptor"
	"github.com/livekit/livekit-server/pkg/sfu/utils"
	"github.com/livekit/protocol/logger"
)

func TestDecodeTarget(t *testing.T) {
	target := buffer.DependencyDescriptorDecodeTarget{
		Target: 1,
		Layer:  buffer.VideoLayer{Spatial: 1, Temporal: 2},
	}

	t.Run("No Chain", func(t *testing.T) {
		dt := NewDecodeTarget(target, nil)
		require.True(t, dt.Valid())
		// no indication found
		_, err := dt.OnFrame(1, &dd.FrameDependencyTemplate{
			DecodeTargetIndications: []dd.DecodeTargetIndication{},
		})
		require.Error(t, err)

		ret, err := dt.OnFrame(1, &dd.FrameDependencyTemplate{
			DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetRequired},
		})
		require.NoError(t, err)
		require.True(t, ret.TargetValid)
		require.Equal(t, dd.DecodeTargetRequired, ret.DTI)
	})

	t.Run("With Chain", func(t *testing.T) {
		decisions := NewSelectorDecisionCache(256, 80)
		chain := NewFrameChain(decisions, 1, logger.GetLogger())
		dt := NewDecodeTarget(target, chain)
		chain.BeginUpdateActive()
		dt.UpdateActive(1 << dt.Target)
		chain.EndUpdateActive()
		require.True(t, dt.Active())
		require.False(t, dt.Valid())

		// chain intact
		frame := &dd.FrameDependencyTemplate{
			DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetRequired},
			ChainDiffs:              []int{0, 0},
		}
		chain.OnFrame(1, frame)
		require.True(t, dt.Valid())
		ret, err := dt.OnFrame(1, frame)
		require.NoError(t, err)
		require.True(t, ret.TargetValid)
		require.Equal(t, dd.DecodeTargetRequired, ret.DTI)

	})
}

func TestFrameChain(t *testing.T) {
	decisions := NewSelectorDecisionCache(256, 3)
	chain := NewFrameChain(decisions, 0, logger.GetLogger())
	require.True(t, chain.Broken())

	// chain intact
	frameNoDiff := &dd.FrameDependencyTemplate{
		ChainDiffs: []int{0},
	}
	// not active
	require.False(t, chain.OnFrame(1, frameNoDiff))

	chain.BeginUpdateActive()
	chain.UpdateActive(true)
	chain.EndUpdateActive()

	require.True(t, chain.OnFrame(1, frameNoDiff))
	decisions.AddForwarded(1)

	frameDiff1 := &dd.FrameDependencyTemplate{
		ChainDiffs: []int{1},
	}

	require.True(t, chain.OnFrame(2, frameDiff1))
	decisions.AddForwarded(2)

	// frame 5 arrives first , but frame 4 can be recovered by NACK
	require.True(t, chain.OnFrame(5, frameDiff1))
	decisions.AddForwarded(5)

	// frame 4 arrives, chain remains intact
	require.True(t, chain.OnFrame(4, frameDiff1))
	decisions.AddForwarded(4)

	// frame 3 missed by out of nack range, chain broken
	decisions.AddForwarded(7)
	require.True(t, chain.Broken())

	// recovery by non-diff frame
	require.True(t, chain.OnFrame(1000, frameNoDiff))
	require.False(t, chain.Broken())
	decisions.AddForwarded(1000)

	// broken by dropped frame
	require.True(t, chain.OnFrame(1002, frameDiff1))
	decisions.AddDropped(1001)
	require.True(t, chain.Broken())

	// recovery by non-diff frame
	require.True(t, chain.OnFrame(2000, frameNoDiff))
	decisions.AddForwarded(2000)
	decisions.AddDropped(2001)
	require.False(t, chain.OnFrame(2002, frameDiff1))
	require.True(t, chain.Broken())
}

func TestDependencyDescriptor(t *testing.T) {
	ddSelector := NewDependencyDescriptor(logger.GetLogger())
	targetLayer := buffer.VideoLayer{Spatial: 1, Temporal: 2}
	ddSelector.SetTarget(targetLayer)
	ddSelector.SetRequestSpatial(1)

	// no dd ext, dropped
	ret := ddSelector.Select(&buffer.ExtPacket{Packet: &rtp.Packet{}}, 0)
	require.False(t, ret.IsSelected)
	require.False(t, ret.IsRelevant)

	// non key frame, dropped
	ret = ddSelector.Select(&buffer.ExtPacket{
		IsKeyFrame: false,
		DependencyDescriptor: &buffer.ExtDependencyDescriptor{
			Descriptor: &dd.DependencyDescriptor{
				FrameNumber: 1,
				FrameDependencies: &dd.FrameDependencyTemplate{
					SpatialId:  int(targetLayer.Spatial),
					TemporalId: int(targetLayer.Temporal),
				},
			},
		},
		Packet: &rtp.Packet{},
	}, 0)
	require.False(t, ret.IsSelected)
	require.False(t, ret.IsRelevant)

	frames := createDDFrames(buffer.VideoLayer{Spatial: 2, Temporal: 2}, 3)
	// key frame, update structure and decode targets
	ret = ddSelector.Select(frames[0], 0)
	require.True(t, ret.IsSelected)
	require.Equal(t, ddSelector.GetCurrent(), ddSelector.GetTarget())
	sync, _ := ddSelector.CheckSync()
	require.True(t, sync)

	// forward frame belongs to target layer
	// drop frame exceeds target layer (not present in target layer or lower layer)
	// forward frame not present in target layer but present in lower layer
	var (
		belongTargetCase bool
		exceedTargetCase bool
		lowerTargetCase  bool
	)
	idx := 1
	var frameForwarded, frameDropped []*buffer.ExtPacket
	for ; idx < len(frames); idx++ {
		fd := frames[idx].DependencyDescriptor.Descriptor.FrameDependencies
		ret = ddSelector.Select(frames[idx], 0)
		switch {
		case fd.SpatialId == int(targetLayer.Spatial) && fd.TemporalId == int(targetLayer.Temporal):
			require.True(t, ret.IsSelected)
			belongTargetCase = true
			frameForwarded = append(frameForwarded, frames[idx])
		case fd.SpatialId < int(targetLayer.Spatial) && fd.TemporalId == 0:
			require.True(t, ret.IsSelected)
			lowerTargetCase = true
			frameForwarded = append(frameForwarded, frames[idx])
		case fd.SpatialId > int(targetLayer.Spatial) || fd.TemporalId > int(targetLayer.Temporal):
			require.False(t, ret.IsSelected)
			exceedTargetCase = true
			frameDropped = append(frameDropped, frames[idx])
		}

		if belongTargetCase && exceedTargetCase && lowerTargetCase {
			break
		}
	}

	require.True(t, belongTargetCase && exceedTargetCase && lowerTargetCase)

	// select frame already forwarded
	ret = ddSelector.Select(frameForwarded[0], 0)
	require.True(t, ret.IsSelected)

	// drop frame already dropped
	ret = ddSelector.Select(frameDropped[0], 0)
	require.False(t, ret.IsSelected)

	// drop frame present but not decodable (dependency frame missed)
	idx++
	for ; idx < len(frames); idx++ {
		fd := frames[idx].DependencyDescriptor.Descriptor.FrameDependencies
		ret = ddSelector.Select(frames[idx], 0)
		if fd.SpatialId == int(targetLayer.Spatial) && fd.TemporalId == int(targetLayer.Temporal) {
			break
		}
	}
	notDecodableFrame := frames[idx]
	notDecodableFrame.DependencyDescriptor.Descriptor.FrameDependencies.FrameDiffs = []int{
		int(notDecodableFrame.DependencyDescriptor.Descriptor.FrameNumber - frameDropped[0].DependencyDescriptor.Descriptor.FrameNumber),
	}
	ret = ddSelector.Select(notDecodableFrame, 0)
	require.False(t, ret.IsSelected)

	// target layer broken
	idx++
	for ; idx < len(frames); idx++ {
		fd := frames[idx].DependencyDescriptor.Descriptor.FrameDependencies
		ret = ddSelector.Select(frames[idx], 0)
		if fd.SpatialId == int(targetLayer.Spatial) && fd.TemporalId == int(targetLayer.Temporal) {
			break
		}
	}
	brokenFrame := frames[idx]
	brokenFrame.DependencyDescriptor.Descriptor.FrameDependencies.ChainDiffs[targetLayer.Spatial] =
		int(notDecodableFrame.DependencyDescriptor.Descriptor.FrameNumber - frameDropped[0].DependencyDescriptor.Descriptor.FrameNumber)
	ret = ddSelector.Select(brokenFrame, 0)
	require.False(t, ret.IsSelected)

	// switch to lower layer, forward frame
	idx++
	var switchToLower bool
	for ; idx < len(frames); idx++ {
		ret = ddSelector.Select(frames[idx], 0)
		if ret.IsSelected {
			require.True(t, targetLayer.GreaterThan(ddSelector.GetCurrent()))
			switchToLower = true
			break
		}
	}
	require.True(t, switchToLower)

	// not sync with requested layer
	ddSelector.SetRequestSpatial(targetLayer.Spatial)
	locked, layer := ddSelector.CheckSync()
	require.False(t, locked)
	require.Equal(t, targetLayer.Spatial, layer)
	// request to current layer, sync
	ddSelector.SetRequestSpatial(ddSelector.GetCurrent().Spatial)
	locked, _ = ddSelector.CheckSync()
	require.True(t, locked)

	// should drop frame that relies on a keyframe is not present in current selection
	framesPrevious := createDDFrames(buffer.VideoLayer{Spatial: 2, Temporal: 2}, 1000)
	ret = ddSelector.Select(framesPrevious[1], 0)
	require.False(t, ret.IsSelected)
	// keyframe lost, out of sync
	locked, _ = ddSelector.CheckSync()
	require.False(t, locked)
}

func createDDFrames(maxLayer buffer.VideoLayer, startFrameNumber uint16) []*buffer.ExtPacket {
	var frames []*buffer.ExtPacket
	var activeBitMask uint32
	var decodeTargets []buffer.DependencyDescriptorDecodeTarget
	var decodeTargetsProtectByChain []int
	for i := 0; i <= int(maxLayer.Spatial); i++ {
		for j := 0; j <= int(maxLayer.Temporal); j++ {
			decodeTargets = append(decodeTargets, buffer.DependencyDescriptorDecodeTarget{
				Target: i*int(maxLayer.Temporal+1) + j,
				Layer:  buffer.VideoLayer{Spatial: int32(i), Temporal: int32(j)},
			})
			decodeTargetsProtectByChain = append(decodeTargetsProtectByChain, i)
			activeBitMask |= 1 << uint(i*int(maxLayer.Temporal+1)+j)
		}
	}
	slices.SortFunc(decodeTargets, func(a, b buffer.DependencyDescriptorDecodeTarget) int {
		if a.Layer.GreaterThan(b.Layer) {
			return -1
		}
		if b.Layer.GreaterThan(a.Layer) {
			return 1
		}
		return 0
	})

	chainDiffs := make([]int, int(maxLayer.Spatial)+1)
	dtis := make([]dd.DecodeTargetIndication, len(decodeTargets))
	for _, dt := range decodeTargets {
		dtis[dt.Target] = dd.DecodeTargetSwitch
	}

	templates := make([]*dd.FrameDependencyTemplate, len(decodeTargets))

	for _, dt := range decodeTargets {
		templates[dt.Target] = &dd.FrameDependencyTemplate{
			SpatialId:               int(dt.Layer.Spatial),
			TemporalId:              int(dt.Layer.Temporal),
			ChainDiffs:              chainDiffs,
			DecodeTargetIndications: dtis,
		}
	}
	keyFrame := &buffer.ExtPacket{
		IsKeyFrame: true,
		DependencyDescriptor: &buffer.ExtDependencyDescriptor{
			Descriptor: &dd.DependencyDescriptor{
				FrameNumber: startFrameNumber,
				FrameDependencies: &dd.FrameDependencyTemplate{
					SpatialId:               0,
					TemporalId:              0,
					ChainDiffs:              chainDiffs,
					DecodeTargetIndications: dtis,
				},
				AttachedStructure: &dd.FrameDependencyStructure{
					NumDecodeTargets:             int((maxLayer.Spatial + 1) * (maxLayer.Temporal + 1)),
					NumChains:                    int(maxLayer.Spatial) + 1,
					DecodeTargetProtectedByChain: decodeTargetsProtectByChain,
					Templates:                    templates,
				},
				ActiveDecodeTargetsBitmask: &activeBitMask,
			},
			DecodeTargets:              decodeTargets,
			StructureUpdated:           true,
			ActiveDecodeTargetsUpdated: true,
			Integrity:                  true,
			ExtFrameNum:                uint64(startFrameNumber),
			ExtKeyFrameNum:             uint64(startFrameNumber),
		},
		Packet: &rtp.Packet{
			Header: rtp.Header{
				SSRC: 1234,
			},
		},
	}

	frames = append(frames, keyFrame)

	chainPrevFrame := make(map[int]int)
	for i := 0; i <= int(maxLayer.Spatial); i++ {
		chainPrevFrame[i] = int(startFrameNumber)
	}
	startFrameNumber++
	for i := 0; i < 10; i++ {
		for j := len(decodeTargets) - 1; j >= 0; j-- {
			dt := decodeTargets[j]
			frameChainDiffs := make([]int, len(chainDiffs))
			for i := range frameChainDiffs {
				frameChainDiffs[i] = int(startFrameNumber) - chainPrevFrame[i]
			}

			frameDtis := make([]dd.DecodeTargetIndication, len(dtis))
			for k := range frameDtis {
				if k >= dt.Target {
					if dt.Layer.Temporal == 0 {
						frameDtis[k] = dd.DecodeTargetRequired
					} else {
						frameDtis[k] = dd.DecodeTargetDiscardable
					}
				} else {
					frameDtis[k] = dd.DecodeTargetNotPresent
				}
			}

			frame := &buffer.ExtPacket{
				DependencyDescriptor: &buffer.ExtDependencyDescriptor{
					Descriptor: &dd.DependencyDescriptor{
						FrameNumber: startFrameNumber,
						FrameDependencies: &dd.FrameDependencyTemplate{
							SpatialId:               int(dt.Layer.Spatial),
							TemporalId:              int(dt.Layer.Temporal),
							ChainDiffs:              frameChainDiffs,
							DecodeTargetIndications: frameDtis,
						},
					},
					DecodeTargets:  decodeTargets,
					Integrity:      true,
					ExtFrameNum:    uint64(startFrameNumber),
					ExtKeyFrameNum: keyFrame.DependencyDescriptor.ExtFrameNum,
				},
				Packet: &rtp.Packet{
					Header: rtp.Header{
						SSRC: 1234,
					},
				},
			}

			startFrameNumber++

			if dt.Layer.Temporal == 0 {
				chainPrevFrame[int(dt.Layer.Spatial)] = int(startFrameNumber)
			}

			frames = append(frames, frame)
		}
	}

	return frames
}

// same capture as the dependency descriptor package's marshal fixture, an L3T3
// key frame descriptor with the full dependency structure attached
const dependencyDescriptorFixture = "c1017280081485214eafffaaaa863cf0430c10c302afc0aaa0063c00430010c002a000a80006000040001d954926e082b04a0941b820ac1282503157f974000ca864330e222222eca8655304224230eca877530077004200ef008601df010d"

func TestVideoLayerSelectorResultDependencyDescriptor(t *testing.T) {
	raw, err := hex.DecodeString(dependencyDescriptorFixture)
	require.NoError(t, err)

	descriptor := dd.DependencyDescriptor{}
	_, err = (&dd.DependencyDescriptorExtension{Descriptor: &descriptor}).Unmarshal(raw)
	require.NoError(t, err)
	require.NotNil(t, descriptor.AttachedStructure)
	structure := descriptor.AttachedStructure

	// a key frame descriptor carries the full structure and spills to the heap
	keyFrame := VideoLayerSelectorResult{}
	require.NoError(t, keyFrame.marshalDependencyDescriptorExtension(&dd.DependencyDescriptorExtension{
		Descriptor: &descriptor,
		Structure:  structure,
	}))
	require.Zero(t, keyFrame.DDBytesLen)
	require.Greater(t, len(keyFrame.DDBytesSpill), dd.MaxInlineExtensionSize)

	// a per-packet descriptor is held inline, byte for byte what Marshal returns
	perPacket := descriptor
	perPacket.AttachedStructure = nil
	perPacket.ActiveDecodeTargetsBitmask = nil
	ddExtension := &dd.DependencyDescriptorExtension{Descriptor: &perPacket, Structure: structure}

	result := VideoLayerSelectorResult{}
	require.NoError(t, result.marshalDependencyDescriptorExtension(ddExtension))
	require.Nil(t, result.DDBytesSpill)
	require.NotZero(t, result.DDBytesLen)
	require.LessOrEqual(t, result.DDBytesLen, dd.MaxInlineExtensionSize)

	want, err := ddExtension.Marshal()
	require.NoError(t, err)
	require.Equal(t, want, result.DDBytes[:result.DDBytesLen])
}

func TestDependencyDescriptorSelectAllocations(t *testing.T) {
	for _, rewriteFrameNumber := range []bool{false, true} {
		selector := NewDependencyDescriptor(logger.GetLogger())
		selector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
		selector.SetRequestSpatial(0)
		frames := createDDFrames(buffer.VideoLayer{Spatial: 0, Temporal: 0}, 100)
		require.True(t, selector.Select(frames[0], 0).IsSelected)
		require.NotNil(t, selector.activeDecodeTargetsBitmask)
		if rewriteFrameNumber {
			selector.fnWrapper.offset = 6000
		}
		packet := frames[1]
		packet.DependencyDescriptor.ExtFrameNum--
		packet.DependencyDescriptor.Descriptor.FrameNumber--

		selected := true
		allocs := testing.AllocsPerRun(1000, func() {
			packet.DependencyDescriptor.ExtFrameNum++
			packet.DependencyDescriptor.Descriptor.FrameNumber++
			selected = selected && selector.Select(packet, 0).IsSelected
		})
		require.True(t, selected)
		if !utils.RaceEnabled {
			require.Equal(t, 0.0, allocs, "allocations per selected packet, rewriteFrameNumber=%v", rewriteFrameNumber)
		}
	}
}

func TestDDSelectorAppliesStructureFromPreviouslyDroppedFrame(t *testing.T) {
	fixture := newDDForwarderTest(t)
	selector := NewDependencyDescriptor(logger.GetLogger())
	selector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
	selector.SetRequestSpatial(0)
	selector.decisions.AddDropped(10)
	key := fixture.packet(1, 10, true, 0)
	key.DependencyDescriptor.ExtKeyFrameNum = 10
	key.DependencyDescriptor.StructureUpdated = true
	key.DependencyDescriptor.ActiveDecodeTargetsUpdated = true
	mask := uint32(7)
	key.DependencyDescriptor.Descriptor.ActiveDecodeTargetsBitmask = &mask
	require.False(t, selector.Select(key, 0).IsSelected)
	next := fixture.packet(1, 11, false, 0)
	next.DependencyDescriptor.ExtKeyFrameNum = 10
	next.DependencyDescriptor.Integrity = true
	require.True(t, selector.Select(next, 0).IsSelected)
}

func TestFrameChainRepeatedPacketsShareExpectation(t *testing.T) {
	decisions := NewSelectorDecisionCache(256, 80)
	decisions.AddForwarded(1)
	chain := NewFrameChain(decisions, 0, logger.GetLogger())
	chain.active = true
	require.True(t, chain.OnFrame(1, &dd.FrameDependencyTemplate{ChainDiffs: []int{0}}))
	for range 10000 {
		require.True(t, chain.OnFrame(3, &dd.FrameDependencyTemplate{ChainDiffs: []int{1}}))
	}
	require.Len(t, chain.expectFrames, 1)
	require.Len(t, decisions.onExpectEntityChanged[2], 1)
	decisions.AddDropped(2)
	require.True(t, chain.Broken())
	require.Empty(t, chain.expectFrames)
	require.Empty(t, decisions.onExpectEntityChanged)
}

func TestDependencyDescriptorSpatialSwitchUpInKeyFrame(t *testing.T) {
	decodeTargets := []buffer.DependencyDescriptorDecodeTarget{
		{Target: 1, Layer: buffer.VideoLayer{Spatial: 1}},
		{Target: 0, Layer: buffer.VideoLayer{Spatial: 0}},
	}
	activeBitmask := uint32(0b11)
	keyDtis := []dd.DecodeTargetIndication{dd.DecodeTargetSwitch, dd.DecodeTargetSwitch}
	upperDtis := []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetSwitch}
	lowerDtis := []dd.DecodeTargetIndication{dd.DecodeTargetRequired, dd.DecodeTargetNotPresent}
	lowerKeyDtis := []dd.DecodeTargetIndication{dd.DecodeTargetSwitch, dd.DecodeTargetNotPresent}
	structure := &dd.FrameDependencyStructure{
		NumDecodeTargets:             2,
		NumChains:                    2,
		DecodeTargetProtectedByChain: []int{0, 1},
		Templates: []*dd.FrameDependencyTemplate{
			{SpatialId: 0, ChainDiffs: []int{0, 0}, DecodeTargetIndications: keyDtis},
			{SpatialId: 1, ChainDiffs: []int{1, 1}, DecodeTargetIndications: upperDtis},
		},
	}
	type frame struct {
		fn, keyFn  uint64
		ts         uint64
		spatial    int
		chainDiffs []int
		dtis       []dd.DecodeTargetIndication
	}
	// one packet of a two spatial layer stream, structure rides the first packet of the key frame
	packet := func(f frame, first bool, last bool) *buffer.ExtPacket {
		descriptor := &dd.DependencyDescriptor{
			FirstPacketInFrame: first,
			LastPacketInFrame:  last,
			FrameNumber:        uint16(f.fn),
			FrameDependencies: &dd.FrameDependencyTemplate{
				SpatialId:               f.spatial,
				ChainDiffs:              f.chainDiffs,
				DecodeTargetIndications: f.dtis,
			},
		}
		ext := &buffer.ExtDependencyDescriptor{
			Descriptor:     descriptor,
			DecodeTargets:  decodeTargets,
			Integrity:      true,
			ExtFrameNum:    f.fn,
			ExtKeyFrameNum: f.keyFn,
		}
		if f.fn == f.keyFn && first {
			descriptor.AttachedStructure = structure
			descriptor.ActiveDecodeTargetsBitmask = &activeBitmask
			ext.StructureUpdated = true
			ext.ActiveDecodeTargetsUpdated = true
		}
		return &buffer.ExtPacket{
			IsKeyFrame:           f.fn == f.keyFn,
			ExtTimestamp:         f.ts,
			DependencyDescriptor: ext,
			Packet:               &rtp.Packet{Header: rtp.Header{SSRC: 1234, Timestamp: uint32(f.ts)}},
		}
	}
	// key frame temporal unit, the upper layer refers to the lower layer
	keyLower := frame{fn: 100, keyFn: 100, ts: 3000, spatial: 0, chainDiffs: []int{0, 0}, dtis: keyDtis}
	keyUpper := frame{fn: 101, keyFn: 100, ts: 3000, spatial: 1, chainDiffs: []int{1, 1}, dtis: upperDtis}
	newSelector := func() *DependencyDescriptor {
		selector := NewDependencyDescriptor(logger.GetLogger())
		selector.SetTarget(buffer.VideoLayer{Spatial: 0})
		selector.SetRequestSpatial(0)
		return selector
	}
	raiseTarget := func(selector *DependencyDescriptor) {
		selector.SetTarget(buffer.VideoLayer{Spatial: 1})
		selector.SetRequestSpatial(1)
	}

	t.Run("target raised after the lower layer waits for the next key frame", func(t *testing.T) {
		selector := newSelector()
		ret := selector.Select(packet(keyLower, true, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)

		raiseTarget(selector)

		// the temporal unit ended with the lower layer
		ret = selector.Select(packet(keyUpper, true, true), 0)
		require.False(t, ret.IsSelected)
		require.Equal(t, int32(0), selector.GetCurrent().Spatial)

		ret = selector.Select(packet(frame{fn: 102, keyFn: 100, ts: 6000, spatial: 0, chainDiffs: []int{2, 1}, dtis: lowerDtis}, true, true), 0)
		require.True(t, ret.IsSelected)
		require.False(t, ret.IsSwitching)
		require.True(t, ret.RTPMarker)
		locked, layer := selector.CheckSync()
		require.False(t, locked)
		require.Equal(t, int32(1), layer)

		ret = selector.Select(packet(frame{fn: 104, keyFn: 104, ts: 9000, spatial: 0, chainDiffs: []int{0, 0}, dtis: keyDtis}, true, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.False(t, ret.RTPMarker)
		ret = selector.Select(packet(frame{fn: 105, keyFn: 104, ts: 9000, spatial: 1, chainDiffs: []int{1, 1}, dtis: upperDtis}, true, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)
		locked, _ = selector.CheckSync()
		require.True(t, locked)
	})

	t.Run("target raised inside the lower layer switches in the same key frame", func(t *testing.T) {
		selector := newSelector()
		ret := selector.Select(packet(keyLower, true, false), 0)
		require.True(t, ret.IsSelected)
		require.False(t, ret.RTPMarker)

		raiseTarget(selector)

		ret = selector.Select(packet(keyLower, false, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.False(t, ret.RTPMarker)
		ret = selector.Select(packet(keyUpper, true, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)
		require.Equal(t, int32(1), selector.GetCurrent().Spatial)
	})

	t.Run("upper layer ahead of the last lower packet switches in the same key frame", func(t *testing.T) {
		selector := newSelector()
		require.True(t, selector.Select(packet(keyLower, true, false), 0).IsSelected)

		raiseTarget(selector)

		ret := selector.Select(packet(keyUpper, true, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.True(t, ret.RTPMarker)
		ret = selector.Select(packet(keyLower, false, true), 0)
		require.True(t, ret.IsSelected)
		require.False(t, ret.RTPMarker)
	})

	t.Run("upper layer after the marker of a later temporal unit waits for the next key frame", func(t *testing.T) {
		selector := newSelector()
		require.True(t, selector.Select(packet(keyLower, true, true), 0).RTPMarker)
		require.True(t, selector.Select(packet(frame{fn: 102, keyFn: 100, ts: 6000, spatial: 0, chainDiffs: []int{2, 1}, dtis: lowerDtis}, true, true), 0).RTPMarker)

		raiseTarget(selector)

		ret := selector.Select(packet(keyUpper, true, true), 0)
		require.False(t, ret.IsSelected)
		require.Equal(t, int32(0), selector.GetCurrent().Spatial)
	})

	t.Run("independent upper layer switches on its own key frame", func(t *testing.T) {
		selector := newSelector()
		require.True(t, selector.Select(packet(frame{fn: 100, keyFn: 100, ts: 3000, spatial: 0, chainDiffs: []int{0, 0}, dtis: lowerKeyDtis}, true, true), 0).IsSelected)
		require.False(t, selector.Select(packet(frame{fn: 101, keyFn: 100, ts: 3000, spatial: 1, chainDiffs: []int{1, 0}, dtis: upperDtis}, true, true), 0).IsSelected)

		raiseTarget(selector)

		// the lower layer is not part of the upper decode target, no marker goes out in this temporal unit
		require.False(t, selector.Select(packet(frame{fn: 104, keyFn: 104, ts: 9000, spatial: 0, chainDiffs: []int{0, 0}, dtis: lowerKeyDtis}, true, true), 0).IsSelected)
		ret := selector.Select(packet(frame{fn: 105, keyFn: 104, ts: 9000, spatial: 1, chainDiffs: []int{1, 0}, dtis: upperDtis}, true, true), 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.True(t, ret.RTPMarker)
		require.Equal(t, int32(1), selector.GetCurrent().Spatial)
	})
}

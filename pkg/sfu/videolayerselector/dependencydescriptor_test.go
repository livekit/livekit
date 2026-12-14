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

func TestDependencyDescriptorSwitchUpInsideEndedTemporalUnit(t *testing.T) {
	t.Run("switch up after the marker to a layer never sent waits for the next key frame", func(t *testing.T) {
		stream := newKSVCStream(100, 90000)
		ddSelector := NewDependencyDescriptor(logger.GetLogger())
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
		ddSelector.SetRequestSpatial(0)

		key := stream.keyFrame()
		ret := ddSelector.Select(key[0], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsResuming)
		// the lowest layer is the highest forwarded layer, the temporal unit ends with it
		require.True(t, ret.RTPMarker)

		// target raised after the temporal unit's marker went out, before its higher layer arrived
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 0})
		ddSelector.SetRequestSpatial(1)

		// the higher layer of the ended temporal unit is not forwarded, no switch
		ret = ddSelector.Select(key[1], 0)
		require.False(t, ret.IsSelected)
		require.False(t, ret.IsSwitching)
		require.Equal(t, buffer.VideoLayer{Spatial: 0, Temporal: 0}, ddSelector.GetCurrent())

		// next temporal unit: the higher layer's chain is broken, stay on the current layer
		delta := stream.deltaFrame()
		ret = ddSelector.Select(delta[0], 0)
		require.True(t, ret.IsSelected)
		require.False(t, ret.IsSwitching)
		require.True(t, ret.RTPMarker)
		ret = ddSelector.Select(delta[1], 0)
		require.False(t, ret.IsSelected)
		require.Equal(t, buffer.VideoLayer{Spatial: 0, Temporal: 0}, ddSelector.GetCurrent())

		// requested layer is not locked, so the key frame requester asks for a key frame
		locked, layer := ddSelector.CheckSync()
		require.False(t, locked)
		require.Equal(t, int32(1), layer)

		// next key frame: switch up at its lowest layer, before the marker
		key = stream.keyFrame()
		ret = ddSelector.Select(key[0], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.False(t, ret.RTPMarker)
		require.Equal(t, buffer.VideoLayer{Spatial: 1, Temporal: 0}, ddSelector.GetCurrent())
		ret = ddSelector.Select(key[1], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)

		locked, _ = ddSelector.CheckSync()
		require.True(t, locked)

		// and stays there, the lower layer's delta frames are not needed by the higher layer
		delta = stream.deltaFrame()
		ret = ddSelector.Select(delta[0], 0)
		require.False(t, ret.IsSelected)
		ret = ddSelector.Select(delta[1], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)
	})

	t.Run("switch up before the marker of the temporal unit is immediate", func(t *testing.T) {
		stream := newKSVCStream(100, 90000)
		ddSelector := NewDependencyDescriptor(logger.GetLogger())
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
		ddSelector.SetRequestSpatial(0)

		key := stream.keyFrame()
		first, last := splitFrame(key[0])
		ret := ddSelector.Select(first, 0)
		require.True(t, ret.IsSelected)
		require.False(t, ret.RTPMarker)

		// target raised while the lowest layer of the key frame is still arriving
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 0})
		ddSelector.SetRequestSpatial(1)

		ret = ddSelector.Select(last, 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		// the temporal unit does not end with the lowest layer any more
		require.False(t, ret.RTPMarker)
		require.Equal(t, buffer.VideoLayer{Spatial: 1, Temporal: 0}, ddSelector.GetCurrent())

		ret = ddSelector.Select(key[1], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)
	})

	t.Run("late packet of a forwarded layer in an ended temporal unit does not switch", func(t *testing.T) {
		stream := newKSVCStream(100, 90000)
		ddSelector := NewDependencyDescriptor(logger.GetLogger())
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
		ddSelector.SetRequestSpatial(0)

		key := stream.keyFrame()
		first, middle, last := splitFrameInThree(key[0])
		require.True(t, ddSelector.Select(first, 0).IsSelected)
		ret := ddSelector.Select(last, 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)

		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 0})
		ddSelector.SetRequestSpatial(1)

		// out of order packet of the lowest layer, forwarded at the current layer
		ret = ddSelector.Select(middle, 0)
		require.True(t, ret.IsSelected)
		require.False(t, ret.IsSwitching)
		require.False(t, ret.RTPMarker)
		require.Equal(t, buffer.VideoLayer{Spatial: 0, Temporal: 0}, ddSelector.GetCurrent())

		ret = ddSelector.Select(key[1], 0)
		require.False(t, ret.IsSelected)
		require.Equal(t, buffer.VideoLayer{Spatial: 0, Temporal: 0}, ddSelector.GetCurrent())
	})

	t.Run("switch up after the marker to a layer sent before is immediate", func(t *testing.T) {
		stream := newKSVCStream(100, 90000)
		ddSelector := NewDependencyDescriptor(logger.GetLogger())
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 0})
		ddSelector.SetRequestSpatial(1)

		// the subscriber is sent both layers
		key := stream.keyFrame()
		ret := ddSelector.Select(key[0], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsResuming)
		require.False(t, ret.RTPMarker)
		ret = ddSelector.Select(key[1], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)

		// then the lower layer only
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
		ddSelector.SetRequestSpatial(0)
		delta := stream.deltaFrame()
		ret = ddSelector.Select(delta[0], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.True(t, ret.RTPMarker)
		ret = ddSelector.Select(delta[1], 0)
		require.False(t, ret.IsSelected)
		require.Equal(t, buffer.VideoLayer{Spatial: 0, Temporal: 0}, ddSelector.GetCurrent())

		// target raised after the marker of a temporal unit whose higher layer refers to its lower layer
		key = stream.keyFrame()
		ret = ddSelector.Select(key[0], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.RTPMarker)
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 0})
		ddSelector.SetRequestSpatial(1)

		// the receiver has decoded the higher layer before: switch, as without the hold
		ret = ddSelector.Select(key[1], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ret.IsSwitching)
		require.True(t, ret.RTPMarker)
		require.Equal(t, buffer.VideoLayer{Spatial: 1, Temporal: 0}, ddSelector.GetCurrent())
	})

	t.Run("a rolled back first frame of a layer does not count as sent", func(t *testing.T) {
		stream := newKSVCStream(100, 90000)
		ddSelector := NewDependencyDescriptor(logger.GetLogger())
		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 0, Temporal: 0})
		ddSelector.SetRequestSpatial(0)

		key := stream.keyFrame()
		require.True(t, ddSelector.Select(key[0], 0).IsSelected)
		require.False(t, ddSelector.Select(key[1], 0).IsSelected)
		require.True(t, ddSelector.forwardedSpatial.has(0))
		require.False(t, ddSelector.forwardedSpatial.has(1))

		ddSelector.SetTarget(buffer.VideoLayer{Spatial: 1, Temporal: 0})
		ddSelector.SetRequestSpatial(1)
		key = stream.keyFrame()
		require.True(t, ddSelector.Select(key[0], 0).IsSwitching)
		ret := ddSelector.Select(key[1], 0)
		require.True(t, ret.IsSelected)
		require.True(t, ddSelector.forwardedSpatial.has(1))
		ddSelector.Rollback()
		require.False(t, ddSelector.forwardedSpatial.has(1))
		require.True(t, ddSelector.forwardedSpatial.has(0))
	})
}

func TestForwardedSpatial(t *testing.T) {
	f := newForwardedSpatial()
	require.False(t, f.has(0))

	f.update(0)
	require.True(t, f.has(0))
	require.False(t, f.has(1))

	// rollback of the update of the last Select
	f.updatedByLast = false
	f.update(1)
	require.True(t, f.has(1))
	f.rollback()
	require.False(t, f.has(1))
	require.True(t, f.has(0))

	// a lower layer does not update, nothing to roll back
	f.updatedByLast = false
	f.update(0)
	f.rollback()
	require.True(t, f.has(0))
}

func TestEndedTemporalUnit(t *testing.T) {
	var e endedTemporalUnit
	require.False(t, e.has(0))

	e.update(3000)
	require.True(t, e.has(3000))
	require.False(t, e.has(6000))

	// rollback of the update of the last Select
	e.update(6000)
	e.rollback()
	require.True(t, e.has(3000))
	require.False(t, e.has(6000))

	// nothing to roll back if the last Select did not update
	e.updatedByLast = false
	e.rollback()
	require.True(t, e.has(3000))
}

// ksvcStream generates a two spatial layer K-SVC stream (like L2T1_KEY): the temporal unit of a key frame has the
// key frame on spatial layer 0 and a frame on spatial layer 1 predicted from it, every other temporal unit has one
// frame per spatial layer predicted only from the previous frame of the same layer. Each frame is one packet, the
// RTP marker is on the last packet of the highest layer.
type ksvcStream struct {
	decodeTargets []buffer.DependencyDescriptorDecodeTarget
	structure     *dd.FrameDependencyStructure
	activeBitmask uint32

	frameNumber    uint16
	sequenceNumber uint16
	extTimestamp   uint64
	keyFrameNum    uint64
	lastFrame      [2]uint16
}

func newKSVCStream(startFrameNumber uint16, startTimestamp uint64) *ksvcStream {
	s := &ksvcStream{
		// sorted from high to low
		decodeTargets: []buffer.DependencyDescriptorDecodeTarget{
			{Target: 1, Layer: buffer.VideoLayer{Spatial: 1, Temporal: 0}},
			{Target: 0, Layer: buffer.VideoLayer{Spatial: 0, Temporal: 0}},
		},
		activeBitmask: 0b11,
		frameNumber:   startFrameNumber,
		extTimestamp:  startTimestamp,
	}
	dtis := []dd.DecodeTargetIndication{dd.DecodeTargetSwitch, dd.DecodeTargetSwitch}
	s.structure = &dd.FrameDependencyStructure{
		NumDecodeTargets:             2,
		NumChains:                    2,
		DecodeTargetProtectedByChain: []int{0, 1},
		Templates: []*dd.FrameDependencyTemplate{
			{SpatialId: 0, TemporalId: 0, ChainDiffs: []int{0, 0}, DecodeTargetIndications: dtis},
			{SpatialId: 1, TemporalId: 0, ChainDiffs: []int{0, 0}, DecodeTargetIndications: dtis},
		},
	}
	return s
}

func (s *ksvcStream) frame(fd *dd.FrameDependencyTemplate, isKeyFrame bool, marker bool) *buffer.ExtPacket {
	descriptor := &dd.DependencyDescriptor{
		FirstPacketInFrame: true,
		LastPacketInFrame:  true,
		FrameNumber:        s.frameNumber,
		FrameDependencies:  fd,
	}
	ext := &buffer.ExtDependencyDescriptor{
		Descriptor:     descriptor,
		DecodeTargets:  s.decodeTargets,
		Integrity:      true,
		ExtFrameNum:    uint64(s.frameNumber),
		ExtKeyFrameNum: s.keyFrameNum,
	}
	if isKeyFrame {
		activeBitmask := s.activeBitmask
		descriptor.AttachedStructure = s.structure
		descriptor.ActiveDecodeTargetsBitmask = &activeBitmask
		ext.StructureUpdated = true
		ext.ActiveDecodeTargetsUpdated = true
	}
	pkt := &buffer.ExtPacket{
		VideoLayer:           buffer.VideoLayer{Spatial: int32(fd.SpatialId), Temporal: int32(fd.TemporalId)},
		IsKeyFrame:           isKeyFrame,
		ExtSequenceNumber:    uint64(s.sequenceNumber),
		ExtTimestamp:         s.extTimestamp,
		DependencyDescriptor: ext,
		Packet: &rtp.Packet{
			Header: rtp.Header{
				SSRC:           1234,
				Marker:         marker,
				SequenceNumber: s.sequenceNumber,
				Timestamp:      uint32(s.extTimestamp),
			},
		},
	}
	s.lastFrame[fd.SpatialId] = s.frameNumber
	s.frameNumber++
	s.sequenceNumber += 3
	return pkt
}

// keyFrame returns the two frames of a key frame's temporal unit
func (s *ksvcStream) keyFrame() []*buffer.ExtPacket {
	s.keyFrameNum = uint64(s.frameNumber)
	key := s.frame(&dd.FrameDependencyTemplate{
		SpatialId:               0,
		DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetSwitch, dd.DecodeTargetSwitch},
		ChainDiffs:              []int{0, 0},
	}, true, false)
	upper := s.frame(&dd.FrameDependencyTemplate{
		SpatialId:               1,
		DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetSwitch},
		FrameDiffs:              []int{1},
		ChainDiffs:              []int{1, 1},
	}, false, true)
	s.extTimestamp += 3000
	return []*buffer.ExtPacket{key, upper}
}

// deltaFrame returns the two frames of a temporal unit after the key frame
func (s *ksvcStream) deltaFrame() []*buffer.ExtPacket {
	lower := s.frame(&dd.FrameDependencyTemplate{
		SpatialId:               0,
		DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetRequired, dd.DecodeTargetNotPresent},
		FrameDiffs:              []int{int(s.frameNumber - s.lastFrame[0])},
		ChainDiffs:              []int{int(s.frameNumber - s.lastFrame[0]), int(s.frameNumber - s.lastFrame[1])},
	}, false, false)
	upper := s.frame(&dd.FrameDependencyTemplate{
		SpatialId:               1,
		DecodeTargetIndications: []dd.DecodeTargetIndication{dd.DecodeTargetNotPresent, dd.DecodeTargetRequired},
		FrameDiffs:              []int{int(s.frameNumber - s.lastFrame[1])},
		ChainDiffs:              []int{int(s.frameNumber - s.lastFrame[0]), int(s.frameNumber - s.lastFrame[1])},
	}, false, true)
	s.extTimestamp += 3000
	return []*buffer.ExtPacket{lower, upper}
}

// framePacket returns a packet of the frame of pkt, at a sequence number offset from it
func framePacket(pkt *buffer.ExtPacket, snOffset int, first bool, last bool) *buffer.ExtPacket {
	descriptor := *pkt.DependencyDescriptor.Descriptor
	descriptor.FirstPacketInFrame = first
	descriptor.LastPacketInFrame = last
	if !first {
		descriptor.AttachedStructure = nil
		descriptor.ActiveDecodeTargetsBitmask = nil
	}
	ext := *pkt.DependencyDescriptor
	ext.Descriptor = &descriptor
	if !first {
		ext.StructureUpdated = false
		ext.ActiveDecodeTargetsUpdated = false
	}
	header := pkt.Packet.Header
	header.SequenceNumber = uint16(int(header.SequenceNumber) + snOffset)
	header.Marker = pkt.Packet.Header.Marker && last
	clone := *pkt
	clone.ExtSequenceNumber = uint64(int(pkt.ExtSequenceNumber) + snOffset)
	clone.DependencyDescriptor = &ext
	clone.Packet = &rtp.Packet{Header: header}
	return &clone
}

func splitFrame(pkt *buffer.ExtPacket) (*buffer.ExtPacket, *buffer.ExtPacket) {
	return framePacket(pkt, 0, true, false), framePacket(pkt, 1, false, true)
}

func splitFrameInThree(pkt *buffer.ExtPacket) (*buffer.ExtPacket, *buffer.ExtPacket, *buffer.ExtPacket) {
	return framePacket(pkt, 0, true, false), framePacket(pkt, 1, false, false), framePacket(pkt, 2, false, true)
}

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

package dependencydescriptor

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDependencyDescriptorUnmarshal(t *testing.T) {

	// hex bytes from traffic capture
	hexes := []string{
		"c1017280081485214eafffaaaa863cf0430c10c302afc0aaa0063c00430010c002a000a80006000040001d954926e082b04a0941b820ac1282503157f974000ca864330e222222eca8655304224230eca877530077004200ef008601df010d",
		"86017340fc",
		"46017340fc",
		"c3017540fc",
		"88017640fc",
		"48017640fc",
		"c2017840fc",
		//
		"c1017280081485214eafffaaaa863cf0430c10c302afc0aaa0063c00430010c002a000a80006000040001d954926e082b04a0941b820ac1282503157f974000ca864330e222222eca8655304224230eca877530077004200ef008601df010d",
		"860173",
		"460173",
		"8b0174",
		"0b0174",
		"0b0174",
		"c30175",
	}

	var structure *FrameDependencyStructure

	for _, h := range hexes {
		buf, err := hex.DecodeString(h)
		if err != nil {
			t.Fatal(err)
		}

		var ddVal DependencyDescriptor
		var d = DependencyDescriptorExtension{
			Structure:  structure,
			Descriptor: &ddVal,
		}
		if _, err := d.Unmarshal(buf); err != nil {
			t.Fatal(err)
		}
		if ddVal.AttachedStructure != nil {
			structure = ddVal.AttachedStructure
		}

		t.Log(ddVal.String())
	}
}

// Unmarshal into a descriptor whose FrameDependencies and Resolution are set writes into that
// storage, gives the same result as a fresh descriptor, and leaves the structure's templates intact
func TestDependencyDescriptorUnmarshalIntoStorage(t *testing.T) {
	hexes := []string{
		"c1017280081485214eafffaaaa863cf0430c10c302afc0aaa0063c00430010c002a000a80006000040001d954926e082b04a0941b820ac1282503157f974000ca864330e222222eca8655304224230eca877530077004200ef008601df010d",
		"86017340fc",
		"46017340fc",
		"c3017540fc",
		"88017640fc",
		"48017640fc",
		"c2017840fc",
	}

	var structure *FrameDependencyStructure
	var fd FrameDependencyTemplate
	var res RenderResolution
	for _, h := range hexes {
		buf, err := hex.DecodeString(h)
		require.NoError(t, err)

		var fresh DependencyDescriptor
		_, err = (&DependencyDescriptorExtension{Structure: structure, Descriptor: &fresh}).Unmarshal(buf)
		require.NoError(t, err)

		reused := DependencyDescriptor{FrameDependencies: &fd, Resolution: &res}
		_, err = (&DependencyDescriptorExtension{Structure: structure, Descriptor: &reused}).Unmarshal(buf)
		require.NoError(t, err)

		require.Same(t, &fd, reused.FrameDependencies)
		require.Equal(t, fresh.FrameDependencies, reused.FrameDependencies)
		require.Equal(t, fresh.Resolution, reused.Resolution)
		require.Equal(t, fresh.String(), reused.String())

		if fresh.AttachedStructure != nil {
			structure = fresh.AttachedStructure
		}
	}

	// the templates are copied out, not shared
	for _, template := range structure.Templates {
		require.NotSame(t, template, &fd)
	}
}

func TestDependencyDescriptorMarshalMissingChainDiffs(t *testing.T) {
	structure := newDependencyDescriptorMarshalFixture(t).Structure
	require.Positive(t, structure.NumChains)

	// chain diffs parsed against a structure with fewer chains
	custom := structure.Templates[0].Clone()
	custom.ChainDiffs = custom.ChainDiffs[:structure.NumChains-1]

	require.NotPanics(t, func() {
		_, err := (&DependencyDescriptorExtension{
			Descriptor: &DependencyDescriptor{FrameNumber: 7, FrameDependencies: custom},
			Structure:  structure,
		}).Marshal()
		require.Error(t, err)
	})
}

// a caller may hand Unmarshal a descriptor that still points at one of the structure's templates,
// custom fields of the packet must not change that template
func TestDependencyDescriptorUnmarshalDoesNotWriteIntoTemplate(t *testing.T) {
	fixture := newDependencyDescriptorMarshalFixture(t)
	structure := fixture.Structure

	// a per-packet descriptor using a template with frame diffs, with one custom diff
	var template *FrameDependencyTemplate
	for _, tmpl := range structure.Templates {
		if len(tmpl.FrameDiffs) > 0 {
			template = tmpl
			break
		}
	}
	require.NotNil(t, template)
	want := append([]int(nil), template.FrameDiffs...)

	custom := template.Clone()
	custom.FrameDiffs[0] += 2
	buf, err := (&DependencyDescriptorExtension{
		Descriptor: &DependencyDescriptor{FrameNumber: 7, FrameDependencies: custom},
		Structure:  structure,
	}).Marshal()
	require.NoError(t, err)

	parsed := DependencyDescriptor{FrameDependencies: template}
	_, err = (&DependencyDescriptorExtension{Structure: structure, Descriptor: &parsed}).Unmarshal(buf)
	require.NoError(t, err)
	require.Equal(t, custom.FrameDiffs, parsed.FrameDependencies.FrameDiffs)
	require.NotSame(t, template, parsed.FrameDependencies)
	require.Equal(t, want, template.FrameDiffs)
}

// the best template is chosen from those with the frame's spatial and temporal id.
func TestDependencyDescriptorMarshalTemplateOfFrameLayer(t *testing.T) {
	all := []DecodeTargetIndication{DecodeTargetSwitch, DecodeTargetSwitch}
	upper := []DecodeTargetIndication{DecodeTargetNotPresent, DecodeTargetSwitch}
	structure := &FrameDependencyStructure{
		NumDecodeTargets: 2,
		Templates: []*FrameDependencyTemplate{
			{SpatialId: 0, TemporalId: 0, DecodeTargetIndications: all},
			{SpatialId: 0, TemporalId: 1, DecodeTargetIndications: all, FrameDiffs: []int{1}},
			{SpatialId: 1, TemporalId: 0, DecodeTargetIndications: upper, FrameDiffs: []int{1}},
			{SpatialId: 1, TemporalId: 0, DecodeTargetIndications: upper, FrameDiffs: []int{2}},
		},
	}

	for _, frame := range []*FrameDependencyTemplate{
		// only the S0T1 template matches
		{SpatialId: 0, TemporalId: 0, DecodeTargetIndications: all, FrameDiffs: []int{1}},
		// only the S1T0 template matches
		{SpatialId: 0, TemporalId: 1, DecodeTargetIndications: upper, FrameDiffs: []int{1}},
	} {
		buf, err := (&DependencyDescriptorExtension{
			Descriptor: &DependencyDescriptor{FrameDependencies: frame},
			Structure:  structure,
		}).Marshal()
		require.NoError(t, err)

		var parsed DependencyDescriptor
		_, err = (&DependencyDescriptorExtension{Structure: structure, Descriptor: &parsed}).Unmarshal(buf)
		require.NoError(t, err)
		require.Equal(t, frame.SpatialId, parsed.FrameDependencies.SpatialId)
		require.Equal(t, frame.TemporalId, parsed.FrameDependencies.TemporalId)
	}

	// the last layer's second template matches, so only the mandatory fields are written
	buf, err := (&DependencyDescriptorExtension{
		Descriptor: &DependencyDescriptor{FrameDependencies: &FrameDependencyTemplate{SpatialId: 1, TemporalId: 0, DecodeTargetIndications: upper, FrameDiffs: []int{2}}},
		Structure:  structure,
	}).Marshal()
	require.NoError(t, err)
	require.Len(t, buf, 3)
}

func TestWriterRejectsMissingActiveChainDiffs(t *testing.T) {
	template := &FrameDependencyTemplate{DecodeTargetIndications: []DecodeTargetIndication{DecodeTargetRequired}, ChainDiffs: []int{0}}
	structure := &FrameDependencyStructure{NumChains: 1, NumDecodeTargets: 1, Templates: []*FrameDependencyTemplate{template}}
	descriptor := &DependencyDescriptor{FrameDependencies: &FrameDependencyTemplate{DecodeTargetIndications: []DecodeTargetIndication{DecodeTargetRequired}}}
	ext := DependencyDescriptorExtension{Structure: structure, Descriptor: descriptor}
	_, err := ext.Marshal()
	require.ErrorContains(t, err, "no chain diff for chain")
	// An inactive chain is serialized as zero and requires no diff from the frame.
	_, err = ext.MarshalWithActiveChains(0)
	require.NoError(t, err)
	descriptor.FrameDependencies.ChainDiffs = []int{1}
	_, err = ext.Marshal()
	require.NoError(t, err)
}

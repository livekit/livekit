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

package buffer

import (
	"io"
	"sync"

	"github.com/pion/transport/v5/packetio"

	"github.com/livekit/livekit-server/pkg/limits"
)

type rejectedPacketBuffer struct{}

func (rejectedPacketBuffer) Read([]byte) (int, error)  { return 0, io.EOF }
func (rejectedPacketBuffer) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (rejectedPacketBuffer) Close() error              { return nil }

type FactoryOfBufferFactory struct {
	trackingPacketsVideo int
	trackingPacketsAudio int
	flexFECEnabled       bool
}

func NewFactoryOfBufferFactory(trackingPacketsVideo int, trackingPacketsAudio int) *FactoryOfBufferFactory {
	return &FactoryOfBufferFactory{
		trackingPacketsVideo: trackingPacketsVideo,
		trackingPacketsAudio: trackingPacketsAudio,
	}
}

// WithFlexFEC permits upstream FlexFEC in the buffers of created factories.
func (f *FactoryOfBufferFactory) WithFlexFEC(enabled bool) *FactoryOfBufferFactory {
	f.flexFECEnabled = enabled
	return f
}

func (f *FactoryOfBufferFactory) CreateBufferFactory() *Factory {
	return &Factory{
		trackingPacketsVideo: f.trackingPacketsVideo,
		trackingPacketsAudio: f.trackingPacketsAudio,
		flexFECEnabled:       f.flexFECEnabled,
		rtpBuffers:           make(map[uint32]*Buffer),
		rtcpReaders:          make(map[uint32]*RTCPReader),
		rtxPair:              make(map[uint32]uint32),
		fecPair:              make(map[uint32]uint32),
	}
}

type Factory struct {
	sync.RWMutex
	trackingPacketsVideo int
	trackingPacketsAudio int
	flexFECEnabled       bool
	rtpBuffers           map[uint32]*Buffer
	rtcpReaders          map[uint32]*RTCPReader
	rtxPair              map[uint32]uint32 // repair -> base
	fecPair              map[uint32]uint32 // fec -> base
	overflowed           bool
	onOverflow           []func()
}

// OnOverflow registers transport cleanup. All transports sharing the factory
// must terminate on overflow; capping these maps alone would leave SRTP stream
// state retained outside this package. Callbacks run outside the factory lock.
func (f *Factory) OnOverflow(fn func()) {
	if fn == nil {
		return
	}
	f.Lock()
	if f.overflowed {
		f.Unlock()
		go fn()
		return
	}
	f.onOverflow = append(f.onOverflow, fn)
	f.Unlock()
}

func (f *Factory) rejectNewBufferLocked() bool {
	if !f.overflowed && len(f.rtpBuffers)+len(f.rtcpReaders) < limits.MaxMediaBuffers {
		return false
	}
	if !f.overflowed {
		f.overflowed = true
		for _, fn := range f.onOverflow {
			go fn()
		}
		f.onOverflow = nil
	}
	return true
}

// SetFlexFECEnabled permits upstream FlexFEC in the buffers this factory creates
// from now on, for example with a session's own setting. Buffers already
// created keep theirs, see BufferBase.SetFlexFECEnabled.
func (f *Factory) SetFlexFECEnabled(enabled bool) {
	f.Lock()
	f.flexFECEnabled = enabled
	f.Unlock()
}

// IsFlexFECEnabled reports whether buffers created from now on permit upstream FlexFEC.
func (f *Factory) IsFlexFECEnabled() bool {
	f.RLock()
	defer f.RUnlock()
	return f.flexFECEnabled
}

func (f *Factory) GetOrNew(packetType packetio.BufferPacketType, ssrc uint32) io.ReadWriteCloser {
	f.Lock()
	defer f.Unlock()
	switch packetType {
	case packetio.RTCPBufferPacket:
		if reader, ok := f.rtcpReaders[ssrc]; ok {
			return reader
		}
		if f.rejectNewBufferLocked() {
			return rejectedPacketBuffer{}
		}
		reader := NewRTCPReader(ssrc)
		f.rtcpReaders[ssrc] = reader
		reader.OnClose(func() {
			f.Lock()
			delete(f.rtcpReaders, ssrc)
			f.Unlock()
		})
		return reader
	case packetio.RTPBufferPacket:
		if reader, ok := f.rtpBuffers[ssrc]; ok {
			return reader
		}
		if f.rejectNewBufferLocked() {
			return rejectedPacketBuffer{}
		}
		buffer := NewBuffer(ssrc, f.trackingPacketsVideo, f.trackingPacketsAudio)
		buffer.SetFlexFECEnabled(f.flexFECEnabled)
		f.rtpBuffers[ssrc] = buffer
		for repair, base := range f.rtxPair {
			if repair == ssrc {
				baseBuffer, ok := f.rtpBuffers[base]
				if ok {
					buffer.SetPrimaryBufferForRTX(baseBuffer)
				}
				break
			} else if base == ssrc {
				repairBuffer, ok := f.rtpBuffers[repair]
				if ok {
					repairBuffer.SetPrimaryBufferForRTX(buffer)
				}
				break
			}
		}
		for fec, base := range f.fecPair {
			if fec == ssrc {
				buffer.setFECRepairBufferLimit()
				baseBuffer, ok := f.rtpBuffers[base]
				if ok {
					buffer.SetPrimaryBufferForFEC(baseBuffer)
				}
				break
			} else if base == ssrc {
				fecBuffer, ok := f.rtpBuffers[fec]
				if ok {
					fecBuffer.SetPrimaryBufferForFEC(buffer)
				}
				break
			}
		}
		buffer.OnClose(func() {
			f.Lock()
			delete(f.rtpBuffers, ssrc)
			delete(f.rtxPair, ssrc)
			delete(f.fecPair, ssrc)
			f.Unlock()
		})
		return buffer
	}
	return nil
}

func (f *Factory) GetBufferPair(ssrc uint32) (*Buffer, *RTCPReader) {
	f.RLock()
	defer f.RUnlock()
	return f.rtpBuffers[ssrc], f.rtcpReaders[ssrc]
}

func (f *Factory) GetBuffer(ssrc uint32) *Buffer {
	f.RLock()
	defer f.RUnlock()
	return f.rtpBuffers[ssrc]
}

func (f *Factory) GetRTCPReader(ssrc uint32) *RTCPReader {
	f.RLock()
	defer f.RUnlock()
	return f.rtcpReaders[ssrc]
}

// SetStreamInfoProbe installs probe on the buffer of ssrc, reporting whether that
// buffer exists. False means the stream can never be identified.
func (f *Factory) SetStreamInfoProbe(ssrc uint32, probe *StreamInfoProbe) bool {
	f.RLock()
	buffer := f.rtpBuffers[ssrc]
	f.RUnlock()

	if buffer == nil {
		return false
	}

	buffer.SetStreamInfoProbe(probe)
	return true
}

func (f *Factory) SetRTXPair(repair, base uint32, rsid string) {
	f.Lock()
	repairBuffer, baseBuffer := f.rtpBuffers[repair], f.rtpBuffers[base]
	if repairBuffer == nil || baseBuffer == nil {
		f.rtxPair[repair] = base
	}
	f.Unlock()
	if repairBuffer != nil && baseBuffer != nil {
		repairBuffer.SetPrimaryBufferForRTX(baseBuffer)
		if rsid != "" {
			baseBuffer.NotifyRTX(base, repair, rsid)
		}
	}
}

func (f *Factory) SetFECPair(fec, base uint32) {
	f.Lock()
	fecBuffer, baseBuffer := f.rtpBuffers[fec], f.rtpBuffers[base]
	if fecBuffer == nil || baseBuffer == nil {
		f.fecPair[fec] = base
	}
	f.Unlock()
	if fecBuffer != nil && baseBuffer == nil {
		fecBuffer.setFECRepairBufferLimit()
	}
	if fecBuffer != nil && baseBuffer != nil {
		fecBuffer.SetPrimaryBufferForFEC(baseBuffer)
	}
}

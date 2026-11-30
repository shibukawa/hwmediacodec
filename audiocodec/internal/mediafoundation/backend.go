//go:build windows && (amd64 || arm64)

package mediafoundation

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/shibukawa/hwmediacodec/audiocodec/internal/codec"
	"github.com/shibukawa/hwmediacodec/audiocodec/internal/mediafoundation/sys"
)

// Name is the backend name in Capability.Backend.
const Name = "mediafoundation"

// Backend is the audio side of Media Foundation: the system's AAC and
// Opus transforms.
type Backend struct{}

// Name implements codec.AudioBackend.
func (Backend) Name() string { return Name }

// hnsPerSecond is the unit of Media Foundation sample times (100 ns).
const hnsPerSecond = 10_000_000

func backendErr(op string, hr sys.HRESULT) error {
	return &codec.BackendError{Backend: Name, Op: op, Status: int64(hr), Message: hr.String()}
}

// candidate is one MFT returned by MFTEnumEx.
type candidate struct {
	activate *sys.IMFActivate
	name     string
	flags    uint32
	vendor   string // "VEN_1002" for a hardware MFT, empty otherwise
}

func enumerate(category sys.GUID, flags uint32, in, out *sys.MFT_REGISTER_TYPE_INFO) ([]candidate, error) {
	var arr **sys.IMFActivate
	var n uint32
	if hr := sys.MFTEnumEx(category, flags, in, out, &arr, &n); hr.Failed() {
		return nil, backendErr("MFTEnumEx", hr)
	}
	if arr == nil || n == 0 {
		return nil, nil
	}
	defer sys.CoTaskMemFree(unsafe.Pointer(arr))
	cands := make([]candidate, 0, n)
	for _, a := range unsafe.Slice(arr, n) {
		c := candidate{activate: a}
		c.name, _ = a.Attributes().String(&sys.MFT_FRIENDLY_NAME_Attribute)
		if c.name == "" {
			c.name = "unnamed MFT"
		}
		c.flags, _ = a.Attributes().UINT32(&sys.MF_TRANSFORM_FLAGS_Attribute)
		c.vendor, _ = a.Attributes().String(&sys.MFT_ENUM_HARDWARE_VENDOR_ID_Attribute)
		cands = append(cands, c)
	}
	return cands, nil
}

func releaseCandidates(cands []candidate) {
	for _, c := range cands {
		c.activate.Release()
	}
}

// newInputSample wraps one access unit in a sample with the given time.
func newInputSample(data []byte, hns int64) (*sys.IMFSample, error) {
	if uint64(len(data)) > math.MaxUint32 {
		return nil, fmt.Errorf("mediafoundation: a sample of %d bytes does not fit a media buffer: %w", len(data), codec.ErrInvalidData)
	}
	var buf *sys.IMFMediaBuffer
	if hr := sys.MFCreateMemoryBuffer(uint32(len(data)), &buf); hr.Failed() {
		return nil, backendErr("MFCreateMemoryBuffer", hr)
	}
	defer buf.Release()
	var p *byte
	var maxLen, curLen uint32
	if hr := buf.Lock(&p, &maxLen, &curLen); hr.Failed() {
		return nil, backendErr("IMFMediaBuffer::Lock", hr)
	}
	if p == nil || uint64(maxLen) < uint64(len(data)) {
		buf.Unlock()
		return nil, &codec.BackendError{Backend: Name, Op: "IMFMediaBuffer::Lock", Message: fmt.Sprintf("a buffer of %d bytes for a %d byte sample", maxLen, len(data))}
	}
	copy(unsafe.Slice(p, len(data)), data)
	buf.Unlock()
	buf.SetCurrentLength(uint32(len(data)))

	var sample *sys.IMFSample
	if hr := sys.MFCreateSample(&sample); hr.Failed() {
		return nil, backendErr("MFCreateSample", hr)
	}
	if hr := sample.AddBuffer(buf); hr.Failed() {
		sample.Release()
		return nil, backendErr("IMFSample::AddBuffer", hr)
	}
	sample.SetSampleTime(hns)
	return sample, nil
}

// usable reports whether the MFT uses the synchronous processing model this
// backend drives.
func (c candidate) usable() bool {
	if c.flags == 0 {
		return true // attribute absent: assume a plain synchronous MFT
	}
	return c.flags&sys.MFT_ENUM_FLAG_SYNCMFT != 0 && c.flags&sys.MFT_ENUM_FLAG_HARDWARE == 0
}

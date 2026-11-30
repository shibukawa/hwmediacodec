package aac

// ConfigFromESDescriptor returns the AudioSpecificConfig inside an MPEG-4
// ES_Descriptor (ISO/IEC 14496-1, section 7.2.6.5), or nil when there is
// none. The descriptor is the payload of an MP4 esds box, the magic cookie
// of an AudioToolbox AAC converter and what Safari hands out as the
// description of an AAC stream.
func ConfigFromESDescriptor(b []byte) []byte {
	_, asc := ParseESDescriptor(b)
	return asc
}

// ParseESDescriptor returns the objectTypeIndication of the
// DecoderConfigDescriptor inside an MPEG-4 ES_Descriptor (0x40 for MPEG-4
// audio, see ObjectTypeIndicationAudio) and the AudioSpecificConfig of its
// DecoderSpecificInfo. Both are zero when the descriptor holds none.
func ParseESDescriptor(b []byte) (objectType byte, asc []byte) {
	for len(b) >= 2 {
		tag := b[0]
		b = b[1:]
		size := 0
		complete := false
		for i := 0; i < 4 && len(b) > 0; i++ {
			c := b[0]
			b = b[1:]
			size = size<<7 | int(c&0x7F)
			if c&0x80 == 0 {
				complete = true
				break
			}
		}
		if !complete || size > len(b) {
			return objectType, nil
		}
		body := b[:size]
		switch tag {
		case 0x03: // ES_Descriptor
			// Descend past ES_ID and the flags with their optional fields.
			if size < 3 {
				return objectType, nil
			}
			skip := 3
			flags := body[2]
			if flags&0x80 != 0 {
				skip += 2
			}
			if flags&0x40 != 0 {
				if skip >= len(body) {
					return objectType, nil
				}
				skip += 1 + int(body[skip])
			}
			if flags&0x20 != 0 {
				skip += 2
			}
			if skip > len(body) {
				return objectType, nil
			}
			b = body[skip:]
		case 0x04: // DecoderConfigDescriptor
			if size < 13 {
				return objectType, nil
			}
			objectType = body[0]
			b = body[13:]
		case 0x05: // DecoderSpecificInfo
			return objectType, append([]byte(nil), b[:size]...)
		default:
			b = b[size:]
		}
	}
	return objectType, nil
}

// ObjectTypeIndicationAudio is the objectTypeIndication of MPEG-4 audio
// (AAC) in a DecoderConfigDescriptor.
const ObjectTypeIndicationAudio = 0x40

// ESDescriptor builds the MPEG-4 ES_Descriptor of an AAC stream with the
// given AudioSpecificConfig: the payload of an MP4 esds box after its
// version and flags. avgBitrate may be 0 when it is not known.
func ESDescriptor(asc []byte, avgBitrate uint32) []byte {
	dsi := appendDescriptor(nil, 0x05, asc)
	dcd := []byte{
		ObjectTypeIndicationAudio,
		0x15,    // streamType 5 (audio) << 2, upStream 0, reserved 1
		0, 0, 0, // bufferSizeDB
		byte(avgBitrate >> 24), byte(avgBitrate >> 16), byte(avgBitrate >> 8), byte(avgBitrate), // maxBitrate
		byte(avgBitrate >> 24), byte(avgBitrate >> 16), byte(avgBitrate >> 8), byte(avgBitrate), // avgBitrate
	}
	dcd = append(dcd, dsi...)
	es := []byte{0, 1, 0} // ES_ID 1, no dependency, URL or OCR stream
	es = appendDescriptor(es, 0x04, dcd)
	es = appendDescriptor(es, 0x06, []byte{0x02}) // SLConfigDescriptor, predefined MP4
	return appendDescriptor(nil, 0x03, es)
}

// appendDescriptor appends a descriptor with the size in the four-byte
// form most writers use.
func appendDescriptor(dst []byte, tag byte, body []byte) []byte {
	n := len(body)
	dst = append(dst, tag, byte(n>>21)&0x7F|0x80, byte(n>>14)&0x7F|0x80, byte(n>>7)&0x7F|0x80, byte(n)&0x7F)
	return append(dst, body...)
}

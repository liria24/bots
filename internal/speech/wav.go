package speech

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	ExpectedSampleRate    = 48000
	ExpectedChannels      = 2
	ExpectedBitsPerSample = 16
)

// ParsePCM48kStereoWAV parses a RIFF/WAVE payload and verifies it contains uncompressed
// 48 kHz 16-bit stereo PCM audio, returning the raw PCM sample bytes.
func ParsePCM48kStereoWAV(wav []byte) ([]byte, error) {
	if len(wav) < 44 {
		return nil, errors.New("wav: payload too short")
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errors.New("wav: missing RIFF/WAVE header")
	}

	var (
		hasFmt       bool
		audioFormat  uint16
		numChannels  uint16
		sampleRate   uint32
		bitsPerSmpl  uint16
		pcmData      []byte
	)

	offset := 12
	for offset+8 <= len(wav) {
		chunkID := string(wav[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(wav[offset+4 : offset+8]))
		dataStart := offset + 8
		dataEnd := dataStart + chunkSize
		if dataEnd > len(wav) {
			if chunkID == "data" {
				// Streaming WAV writers may leave chunk size at 0xFFFFFFFF or slightly truncated; clamp if valid start.
				dataEnd = len(wav)
			} else {
				return nil, fmt.Errorf("wav: chunk %q exceeds payload length", chunkID)
			}
		}

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 {
				return nil, errors.New("wav: fmt chunk too short")
			}
			audioFormat = binary.LittleEndian.Uint16(wav[dataStart : dataStart+2])
			numChannels = binary.LittleEndian.Uint16(wav[dataStart+2 : dataStart+4])
			sampleRate = binary.LittleEndian.Uint32(wav[dataStart+4 : dataStart+8])
			bitsPerSmpl = binary.LittleEndian.Uint16(wav[dataStart+14 : dataStart+16])
			hasFmt = true
		case "data":
			pcmData = wav[dataStart:dataEnd]
		}

		// RIFF chunks are padded to even byte boundaries.
		next := dataEnd
		if chunkSize%2 == 1 && next < len(wav) {
			next++
		}
		if next <= offset {
			break
		}
		offset = next
	}

	if !hasFmt || pcmData == nil {
		return nil, errors.New("wav: missing fmt or data chunk")
	}
	if audioFormat != 1 {
		return nil, fmt.Errorf("wav: expected PCM format 1, got %d", audioFormat)
	}
	if sampleRate != ExpectedSampleRate || numChannels != ExpectedChannels || bitsPerSmpl != ExpectedBitsPerSample {
		return nil, fmt.Errorf("wav: expected %dHz %dch %dbit PCM, got %dHz %dch %dbit",
			ExpectedSampleRate, ExpectedChannels, ExpectedBitsPerSample,
			sampleRate, numChannels, bitsPerSmpl,
		)
	}
	return pcmData, nil
}

package speech

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	ExpectedSampleRate    = 48000
	ExpectedChannels      = 2
	ExpectedBitsPerSample = 16

	// DefaultVolumePercent is the standard calibrated guild volume (100% = BaseVolumeGain 0.40).
	DefaultVolumePercent = 100
	MinVolumePercent     = 10
	MaxVolumePercent     = 200
	// BaseVolumeGain calibrates 100% display volume to 0.40 linear PCM amplitude so VOICEVOX
	// speech sits comfortably alongside typical Discord voice chat microphones.
	BaseVolumeGain = 0.40
)

// ParsePCM48kStereoWAV parses a RIFF/WAVE payload and verifies it contains uncompressed
// 48 kHz 16-bit stereo PCM audio, returning the raw PCM sample bytes.
func ParsePCM48kStereoWAV(wav []byte) ([]byte, error) {
	return parsePCMWAV(wav, ExpectedChannels)
}

// ParsePCM48kMonoWAV parses a RIFF/WAVE payload and verifies it contains uncompressed
// 48 kHz 16-bit mono PCM audio (e.g. Open JTalk native output), returning the raw PCM sample bytes.
func ParsePCM48kMonoWAV(wav []byte) ([]byte, error) {
	return parsePCMWAV(wav, 1)
}

func parsePCMWAV(wav []byte, expectedChannels uint16) ([]byte, error) {
	if len(wav) < 44 {
		return nil, errors.New("wav: payload too short")
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, errors.New("wav: missing RIFF/WAVE header")
	}

	var (
		hasFmt      bool
		audioFormat uint16
		numChannels uint16
		sampleRate  uint32
		bitsPerSmpl uint16
		pcmData     []byte
	)

	offset := 12
	for offset+8 <= len(wav) {
		chunkID := string(wav[offset : offset+4])
		chunkSizeRaw := binary.LittleEndian.Uint32(wav[offset+4 : offset+8])
		dataStart := offset + 8
		var dataEnd int
		if chunkID == "data" && uint64(dataStart)+uint64(chunkSizeRaw) > uint64(len(wav)) {
			// Streaming WAV writers (including pipes/stdout) may leave chunk size at 0xFFFFFFFF; clamp cleanly.
			dataEnd = len(wav)
		} else if uint64(dataStart)+uint64(chunkSizeRaw) > uint64(len(wav)) {
			return nil, fmt.Errorf("wav: chunk %q exceeds payload length", chunkID)
		} else {
			dataEnd = dataStart + int(chunkSizeRaw)
		}

		switch chunkID {
		case "fmt ":
			if chunkSizeRaw < 16 {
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
		if chunkSizeRaw%2 == 1 && next < len(wav) {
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
	if sampleRate != ExpectedSampleRate || numChannels != expectedChannels || bitsPerSmpl != ExpectedBitsPerSample {
		return nil, fmt.Errorf("wav: expected %dHz %dch %dbit PCM, got %dHz %dch %dbit",
			ExpectedSampleRate, expectedChannels, ExpectedBitsPerSample,
			sampleRate, numChannels, bitsPerSmpl,
		)
	}
	return pcmData, nil
}

// NormalizeVolumePercent clamps invalid or unset volume percentages to DefaultVolumePercent (100).
func NormalizeVolumePercent(percent int) int {
	if percent < MinVolumePercent || percent > MaxVolumePercent {
		return DefaultVolumePercent
	}
	return percent
}

// EffectiveVolumeGain converts a display volume percentage (10..200, default 100)
// to linear PCM gain anchored at BaseVolumeGain (0.40 at 100%).
func EffectiveVolumeGain(percent int) float64 {
	return BaseVolumeGain * (float64(NormalizeVolumePercent(percent)) / 100.0)
}

// ScalePCM16LE scales signed 16-bit little-endian PCM samples into a new slice with int16 clamping.
func ScalePCM16LE(pcm []byte, gain float64) []byte {
	out := make([]byte, len(pcm))
	if gain <= 0 {
		return out
	}
	copy(out, pcm)
	ScalePCM16LEInPlace(out, gain)
	return out
}

// ScalePCM16LEInPlace scales signed 16-bit little-endian PCM samples in place using
// Q15 fixed-point integer arithmetic with symmetric rounding and int16 clamping.
func ScalePCM16LEInPlace(pcm []byte, gain float64) {
	if gain == 1.0 {
		return
	}
	limit := len(pcm) &^ 1
	if gain <= 0 {
		clear(pcm[:limit])
		return
	}
	scaleQ15 := int64(math.Round(gain * 32768.0))
	for i := 0; i < limit; i += 2 {
		sample := int64(int16(binary.LittleEndian.Uint16(pcm[i : i+2])))
		prod := sample * scaleQ15
		if prod >= 0 {
			prod = (prod + 16384) >> 15
		} else {
			prod = -((-prod + 16384) >> 15)
		}
		if prod > math.MaxInt16 {
			prod = math.MaxInt16
		} else if prod < math.MinInt16 {
			prod = math.MinInt16
		}
		binary.LittleEndian.PutUint16(pcm[i:i+2], uint16(int16(prod)))
	}
}

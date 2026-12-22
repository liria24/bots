//go:build cgo && !nochibi

package speech

/*
#cgo pkg-config: chibi_tts
#include <stdlib.h>
#include <chibi_tts.h>
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"unsafe"
)

type nativeChibiEngine struct {
	mu         sync.RWMutex
	ptr        *C.ChibiEngine
	sampleRate int
	voices     []string
}

func chibiErr(op string, rc C.int, cErr *C.char) error {
	msg := "unknown error"
	if cErr != nil {
		msg = C.GoString(cErr)
		C.chibi_string_free(cErr)
	}
	return fmt.Errorf("%s failed (rc=%d): %s", op, int(rc), msg)
}

func openNativeChibiEngine(ttsPath, yomiPath, wordsPath string) (chibiEngine, error) {
	cTTS := C.CString(ttsPath)
	defer C.free(unsafe.Pointer(cTTS))
	cYomi := C.CString(yomiPath)
	defer C.free(unsafe.Pointer(cYomi))

	var cWords *C.char
	if wordsPath != "" {
		cWords = C.CString(wordsPath)
		defer C.free(unsafe.Pointer(cWords))
	}

	var eng *C.ChibiEngine
	var cErr *C.char
	rc := C.chibi_engine_open(cTTS, cYomi, cWords, &eng, &cErr)
	if rc != 0 || eng == nil {
		return nil, chibiErr("chibi_engine_open", rc, cErr)
	}

	sr := int(C.chibi_engine_sample_rate(eng))
	count := int(C.chibi_engine_voice_count(eng))
	voices := make([]string, 0, count)
	for i := range count {
		if namePtr := C.chibi_engine_voice_name(eng, C.size_t(i)); namePtr != nil {
			voices = append(voices, C.GoString(namePtr))
		}
	}

	return &nativeChibiEngine{
		ptr:        eng,
		sampleRate: sr,
		voices:     voices,
	}, nil
}

func (e *nativeChibiEngine) SampleRate() int {
	return e.sampleRate
}

func (e *nativeChibiEngine) Voices() []string {
	return slices.Clone(e.voices)
}

func (e *nativeChibiEngine) withSynthesized(
	text string,
	voiceIndex int,
	speed, pitchShift, pitchRange float32,
	seed uint32,
	fn func(borrowed []float32) error,
) error {
	if text == "" {
		return errors.New("chibi: empty synthesis text")
	}
	textBytes := []byte(text)

	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.ptr == nil {
		return errors.New("chibi: engine is closed")
	}

	var outSamples *C.float
	var outLen C.size_t
	var cErr *C.char

	rc := C.chibi_engine_synthesize(
		e.ptr,
		(*C.char)(unsafe.Pointer(&textBytes[0])),
		C.size_t(len(textBytes)),
		C.uint32_t(voiceIndex),
		C.float(speed),
		C.float(pitchShift),
		C.float(pitchRange),
		C.uint32_t(seed),
		&outSamples,
		&outLen,
		&cErr,
	)
	runtime.KeepAlive(textBytes)

	if rc != 0 {
		return chibiErr("chibi_engine_synthesize", rc, cErr)
	}
	if outSamples == nil || outLen == 0 {
		if outSamples != nil {
			C.chibi_f32_free(outSamples, outLen)
		}
		return errors.New("chibi_engine_synthesize returned empty audio")
	}
	defer C.chibi_f32_free(outSamples, outLen)

	borrowed := unsafe.Slice((*float32)(unsafe.Pointer(outSamples)), int(outLen))
	return fn(borrowed)
}

func (e *nativeChibiEngine) Synthesize(text string, voiceIndex int, speed, pitchShift, pitchRange float32, seed uint32) ([]float32, error) {
	var copied []float32
	if err := e.withSynthesized(text, voiceIndex, speed, pitchShift, pitchRange, seed, func(borrowed []float32) error {
		copied = slices.Clone(borrowed)
		return nil
	}); err != nil {
		return nil, err
	}
	return copied, nil
}

func (e *nativeChibiEngine) SynthesizeToOpus(
	text string,
	voiceIndex int,
	speed, pitchShift, pitchRange float32,
	seed uint32,
	gain float64,
	encoder OpusEncoder,
) ([]byte, error) {
	if encoder == nil {
		return nil, errors.New("chibi: nil opus encoder")
	}
	var opusBlob []byte
	if err := e.withSynthesized(text, voiceIndex, speed, pitchShift, pitchRange, seed, func(borrowed []float32) error {
		var err error
		opusBlob, err = encoder.EncodeFloat32_24kMono(borrowed, gain)
		if err != nil {
			return fmt.Errorf("chibi opus encode: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return opusBlob, nil
}

func (e *nativeChibiEngine) Close() error {
	e.mu.Lock()
	ptr := e.ptr
	e.ptr = nil
	e.mu.Unlock()
	if ptr != nil {
		C.chibi_engine_close(ptr)
	}
	return nil
}

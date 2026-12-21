//go:build cgo && !noopenjtalk

package main

/*
#cgo pkg-config: openjtalk opus
#include <math.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <mecab.h>
#include <njd.h>
#include <jpcommon.h>
#include <HTS_engine.h>

#include <text2mecab.h>
#include <mecab2njd.h>
#include <njd_set_pronunciation.h>
#include <njd_set_digit.h>
#include <njd_set_accent_phrase.h>
#include <njd_set_accent_type.h>
#include <njd_set_unvoiced_vowel.h>
#include <njd_set_long_vowel.h>
#include <njd2jpcommon.h>

#include <opus/opus.h>

typedef struct {
	Mecab mecab;
	NJD njd;
	JPCommon jpcommon;
} OjtFrontend;

typedef struct {
	HTS_Engine engine;
	double default_alpha;
	size_t sample_rate;
} OjtVoice;

static int ojt_frontend_open(const char *dic_dir, OjtFrontend **out) {
	if (dic_dir == NULL || out == NULL) {
		return 1;
	}
	*out = NULL;
	OjtFrontend *f = (OjtFrontend *)calloc(1, sizeof(OjtFrontend));
	if (f == NULL) {
		return 2;
	}
	Mecab_initialize(&f->mecab);
	NJD_initialize(&f->njd);
	JPCommon_initialize(&f->jpcommon);
	if (Mecab_load(&f->mecab, dic_dir) != TRUE) {
		JPCommon_clear(&f->jpcommon);
		NJD_clear(&f->njd);
		Mecab_clear(&f->mecab);
		free(f);
		return 3;
	}
	*out = f;
	return 0;
}

static void ojt_frontend_close(OjtFrontend *f) {
	if (f == NULL) {
		return;
	}
	JPCommon_clear(&f->jpcommon);
	NJD_clear(&f->njd);
	Mecab_clear(&f->mecab);
	free(f);
}

static int ojt_voice_open(const char *voice_path, OjtVoice **out) {
	if (voice_path == NULL || out == NULL) {
		return 1;
	}
	*out = NULL;
	OjtVoice *v = (OjtVoice *)calloc(1, sizeof(OjtVoice));
	if (v == NULL) {
		return 2;
	}
	HTS_Engine_initialize(&v->engine);
	char *copy = strdup(voice_path);
	if (copy == NULL) {
		HTS_Engine_clear(&v->engine);
		free(v);
		return 2;
	}
	char *voices[1] = { copy };
	HTS_Boolean loaded = HTS_Engine_load(&v->engine, voices, 1);
	free(copy);
	if (loaded != TRUE) {
		HTS_Engine_clear(&v->engine);
		free(v);
		return 3;
	}
	const char *fmt = HTS_Engine_get_fullcontext_label_format(&v->engine);
	if (fmt == NULL || strcmp(fmt, "HTS_TTS_JPN") != 0) {
		HTS_Engine_clear(&v->engine);
		free(v);
		return 4;
	}
	size_t sr = HTS_Engine_get_sampling_frequency(&v->engine);
	if (sr != 48000) {
		HTS_Engine_clear(&v->engine);
		free(v);
		return 5;
	}
	v->default_alpha = HTS_Engine_get_alpha(&v->engine);
	v->sample_rate = sr;
	*out = v;
	return 0;
}

static void ojt_voice_close(OjtVoice *v) {
	if (v == NULL) {
		return;
	}
	HTS_Engine_clear(&v->engine);
	free(v);
}

static OpusEncoder *ojt_create_opus_encoder(int sample_rate, int bitrate, int complexity, int *out_err) {
	int err = OPUS_OK;
	OpusEncoder *enc = opus_encoder_create((opus_int32)sample_rate, 1, OPUS_APPLICATION_AUDIO, &err);
	if (err != OPUS_OK || enc == NULL) {
		if (out_err != NULL) {
			*out_err = err;
		}
		return NULL;
	}
	err = opus_encoder_ctl(enc, OPUS_SET_BITRATE((opus_int32)bitrate));
	if (err == OPUS_OK) {
		err = opus_encoder_ctl(enc, OPUS_SET_COMPLEXITY((opus_int32)complexity));
	}
	if (err == OPUS_OK) {
		err = opus_encoder_ctl(enc, OPUS_SET_SIGNAL(OPUS_SIGNAL_VOICE));
	}
	if (err != OPUS_OK) {
		opus_encoder_destroy(enc);
		if (out_err != NULL) {
			*out_err = err;
		}
		return NULL;
	}
	if (out_err != NULL) {
		*out_err = OPUS_OK;
	}
	return enc;
}

static int ojt_reset_opus_encoder(OpusEncoder *enc) {
	return opus_encoder_ctl(enc, OPUS_RESET_STATE);
}

static int ojt_synthesize_begin(
	OjtFrontend *f,
	OjtVoice *v,
	const char *text_utf8,
	size_t text_len,
	double speed,
	double pitch_half_tone,
	int has_alpha,
	double alpha,
	size_t *out_nsamples
) {
	if (f == NULL || v == NULL || text_utf8 == NULL || text_len == 0 || out_nsamples == NULL) {
		return 1;
	}
	*out_nsamples = 0;

	char *txt_c = (char *)malloc(text_len + 1);
	if (txt_c == NULL) {
		return 2;
	}
	memcpy(txt_c, text_utf8, text_len);
	txt_c[text_len] = '\0';

	size_t buff_len = text_len * 8 + 1024;
	if (buff_len < 4096) {
		buff_len = 4096;
	}
	char *buff = (char *)calloc(1, buff_len);
	if (buff == NULL) {
		free(txt_c);
		return 2;
	}

	text2mecab(buff, txt_c);
	free(txt_c);

	Mecab_analysis(&f->mecab, buff);
	free(buff);

	mecab2njd(&f->njd, Mecab_get_feature(&f->mecab), Mecab_get_size(&f->mecab));
	njd_set_pronunciation(&f->njd);
	njd_set_digit(&f->njd);
	njd_set_accent_phrase(&f->njd);
	njd_set_accent_type(&f->njd);
	njd_set_unvoiced_vowel(&f->njd);
	njd_set_long_vowel(&f->njd);
	njd2jpcommon(&f->jpcommon, &f->njd);
	JPCommon_make_label(&f->jpcommon);

	int rc = 0;
	if (JPCommon_get_label_size(&f->jpcommon) <= 2) {
		rc = 3;
	} else {
		HTS_Engine_set_speed(&v->engine, speed);
		HTS_Engine_add_half_tone(&v->engine, pitch_half_tone);
		HTS_Engine_set_alpha(&v->engine, has_alpha ? alpha : v->default_alpha);
		if (HTS_Engine_synthesize_from_strings(
			&v->engine,
			JPCommon_get_label_feature(&f->jpcommon),
			JPCommon_get_label_size(&f->jpcommon)
		) != TRUE) {
			rc = 4;
		}
	}

	JPCommon_refresh(&f->jpcommon);
	NJD_refresh(&f->njd);
	Mecab_refresh(&f->mecab);

	if (rc != 0) {
		HTS_Engine_refresh(&v->engine);
		return rc;
	}

	size_t nsamples = HTS_Engine_get_nsamples(&v->engine);
	if (nsamples == 0) {
		HTS_Engine_refresh(&v->engine);
		return 5;
	}
	*out_nsamples = nsamples;
	return 0;
}

static void ojt_write_le32(unsigned char *dst, uint32_t v) {
	dst[0] = (unsigned char)(v & 0xffu);
	dst[1] = (unsigned char)((v >> 8) & 0xffu);
	dst[2] = (unsigned char)((v >> 16) & 0xffu);
	dst[3] = (unsigned char)((v >> 24) & 0xffu);
}

static int ojt_encode_opus_batch(
	OjtVoice *v,
	OpusEncoder *enc,
	size_t start_sample,
	size_t total_samples,
	double gain,
	size_t max_frames,
	unsigned char *out_buf,
	size_t out_cap,
	size_t *out_written,
	size_t *out_frames
) {
	const size_t frame_samples = 960;
	const size_t max_pkt = 4000;
	opus_int16 frame[960];
	size_t offset = start_sample;
	size_t pos = 0;
	size_t frames = 0;

	if (!(gain > 0.0) || gain != gain) {
		gain = 0.0;
	}

	while (frames < max_frames && offset < total_samples) {
		if (pos + 4 + max_pkt > out_cap) {
			break;
		}
		size_t remain = total_samples - offset;
		size_t copy_n = remain < frame_samples ? remain : frame_samples;
		if (gain == 0.0) {
			memset(frame, 0, sizeof(frame));
		} else {
			for (size_t i = 0; i < copy_n; i++) {
				double x = HTS_Engine_get_generated_speech(&v->engine, offset + i);
				if (x > 32767.0) {
					x = 32767.0;
				} else if (x < -32768.0) {
					x = -32768.0;
				}
				double scaled = x * gain;
				long s = scaled >= 0.0 ? (long)(scaled + 0.5) : (long)(scaled - 0.5);
				if (s > 32767) {
					s = 32767;
				} else if (s < -32768) {
					s = -32768;
				}
				frame[i] = (opus_int16)s;
			}
			if (copy_n < frame_samples) {
				memset(frame + copy_n, 0, (frame_samples - copy_n) * sizeof(opus_int16));
			}
		}

		opus_int32 n = opus_encode(enc, frame, (int)frame_samples, out_buf + pos + 4, (opus_int32)max_pkt);
		if (n < 0) {
			*out_written = pos;
			*out_frames = frames;
			return (int)n;
		}
		ojt_write_le32(out_buf + pos, (uint32_t)n);
		pos += 4 + (size_t)n;
		offset += frame_samples;
		frames++;
	}

	*out_written = pos;
	*out_frames = frames;
	return 0;
}

static void ojt_synthesize_end(OjtVoice *v) {
	if (v != NULL) {
		HTS_Engine_refresh(&v->engine);
	}
}
*/
import "C"

import (
	"container/list"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"
)

const (
	ojtSampleRate     = 48000
	ojtFrameSamples   = 960 // 20ms at 48kHz
	ojtOpusBitrate    = 64000
	ojtOpusComplexity = 5
	ojtBatchFrames    = 20 // 400ms per batch flush
	ojtBatchBufBytes  = 32 * 1024
)

type voiceCacheEntry struct {
	path  string
	voice *C.OjtVoice
}

type nativeEngine struct {
	mu        sync.Mutex
	closed    bool
	maxVoices int
	frontend  *C.OjtFrontend
	opusEnc   *C.OpusEncoder
	lru       *list.List
	voices    map[string]*list.Element
	batchBuf  []byte
}

func openNativeEngine(dicDir string, maxVoices int) (synthEngine, error) {
	if maxVoices < 1 {
		maxVoices = 1
	}
	if maxVoices > 3 {
		maxVoices = 3
	}

	cDic := C.CString(dicDir)
	defer C.free(unsafe.Pointer(cDic))

	var frontend *C.OjtFrontend
	if rc := C.ojt_frontend_open(cDic, &frontend); rc != 0 || frontend == nil {
		return nil, fmt.Errorf("failed to initialize Open JTalk frontend with dictionary %q (rc=%d)", dicDir, int(rc))
	}

	var opusErr C.int
	opusEnc := C.ojt_create_opus_encoder(ojtSampleRate, ojtOpusBitrate, ojtOpusComplexity, &opusErr)
	if opusEnc == nil {
		C.ojt_frontend_close(frontend)
		return nil, fmt.Errorf("failed to initialize Opus encoder (code=%d)", int(opusErr))
	}

	return &nativeEngine{
		maxVoices: maxVoices,
		frontend:  frontend,
		opusEnc:   opusEnc,
		lru:       list.New(),
		voices:    make(map[string]*list.Element, maxVoices),
		batchBuf:  make([]byte, ojtBatchBufBytes),
	}, nil
}

func (e *nativeEngine) getOrLoadVoiceLocked(voicePath string) (*C.OjtVoice, error) {
	if elem, ok := e.voices[voicePath]; ok {
		e.lru.MoveToFront(elem)
		return elem.Value.(*voiceCacheEntry).voice, nil
	}

	cVoice := C.CString(voicePath)
	defer C.free(unsafe.Pointer(cVoice))

	var voice *C.OjtVoice
	if rc := C.ojt_voice_open(cVoice, &voice); rc != 0 || voice == nil {
		return nil, fmt.Errorf("failed to load HTS voice %q (rc=%d)", voicePath, int(rc))
	}

	for e.lru.Len() >= e.maxVoices {
		oldest := e.lru.Back()
		if oldest == nil {
			break
		}
		e.lru.Remove(oldest)
		entry := oldest.Value.(*voiceCacheEntry)
		delete(e.voices, entry.path)
		C.ojt_voice_close(entry.voice)
	}

	entry := &voiceCacheEntry{path: voicePath, voice: voice}
	elem := e.lru.PushFront(entry)
	e.voices[voicePath] = elem
	return voice, nil
}

func (e *nativeEngine) SynthesizeStream(
	voicePath string,
	text string,
	speed float64,
	pitch float64,
	alpha *float64,
	gain float64,
	startResponse func(),
	writeChunk func([]byte) error,
) error {
	if text == "" {
		return errors.New("empty synthesis text")
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("engine is closed")
	}

	voice, err := e.getOrLoadVoiceLocked(voicePath)
	if err != nil {
		return err
	}

	textBytes := []byte(text)
	hasAlpha := C.int(0)
	alphaVal := C.double(0)
	if alpha != nil {
		hasAlpha = 1
		alphaVal = C.double(*alpha)
	}

	var nsamples C.size_t
	rc := C.ojt_synthesize_begin(
		e.frontend,
		voice,
		(*C.char)(unsafe.Pointer(&textBytes[0])),
		C.size_t(len(textBytes)),
		C.double(speed),
		C.double(pitch),
		hasAlpha,
		alphaVal,
		&nsamples,
	)
	runtime.KeepAlive(textBytes)
	if rc != 0 {
		return fmt.Errorf("open_jtalk synthesis failed (rc=%d)", int(rc))
	}
	defer C.ojt_synthesize_end(voice)

	if ctl := C.ojt_reset_opus_encoder(e.opusEnc); ctl != C.OPUS_OK {
		return fmt.Errorf("opus reset failed (code=%d)", int(ctl))
	}

	if startResponse != nil {
		startResponse()
	}

	total := int(nsamples)
	for offset := 0; offset < total; {
		var written C.size_t
		var frames C.size_t
		encRC := C.ojt_encode_opus_batch(
			voice,
			e.opusEnc,
			C.size_t(offset),
			C.size_t(total),
			C.double(gain),
			C.size_t(ojtBatchFrames),
			(*C.uchar)(unsafe.Pointer(&e.batchBuf[0])),
			C.size_t(len(e.batchBuf)),
			&written,
			&frames,
		)
		runtime.KeepAlive(e.batchBuf)
		if encRC != 0 {
			return fmt.Errorf("opus_encode failed (code=%d)", int(encRC))
		}
		if frames == 0 {
			return errors.New("opus batch encode produced zero frames")
		}
		if written > 0 {
			if err := writeChunk(e.batchBuf[:int(written)]); err != nil {
				return err
			}
		}
		offset += int(frames) * ojtFrameSamples
	}
	return nil
}

func (e *nativeEngine) UnloadVoices() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for elem := e.lru.Front(); elem != nil; {
		next := elem.Next()
		entry := elem.Value.(*voiceCacheEntry)
		C.ojt_voice_close(entry.voice)
		delete(e.voices, entry.path)
		e.lru.Remove(elem)
		elem = next
	}
}

func (e *nativeEngine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	for elem := e.lru.Front(); elem != nil; {
		next := elem.Next()
		entry := elem.Value.(*voiceCacheEntry)
		C.ojt_voice_close(entry.voice)
		delete(e.voices, entry.path)
		e.lru.Remove(elem)
		elem = next
	}
	if e.opusEnc != nil {
		C.opus_encoder_destroy(e.opusEnc)
		e.opusEnc = nil
	}
	if e.frontend != nil {
		C.ojt_frontend_close(e.frontend)
		e.frontend = nil
	}
	return nil
}

#ifndef CHIBI_TTS_H
#define CHIBI_TTS_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct ChibiEngine ChibiEngine;

// Opens and mmaps chibi-tts and chibi-yomi GGUF files and loads optional words.tsv (pass NULL or "" to skip).
// Returns 0 on success; on failure returns non-zero and writes a heap-allocated NUL-terminated UTF-8 message
// to *out_err (caller must free with chibi_string_free).
int chibi_engine_open(
    const char *tts_gguf_path,
    const char *yomi_gguf_path,
    const char *words_tsv_path,
    ChibiEngine **out_engine,
    char **out_err
);

// Frees the engine, unmaps backing GGUF files, and calls malloc_trim(0) on glibc Linux.
void chibi_engine_close(ChibiEngine *engine);

// Returns the model output sample rate (24000), voice count, and borrowed NUL-terminated voice names.
uint32_t chibi_engine_sample_rate(const ChibiEngine *engine);
size_t chibi_engine_voice_count(const ChibiEngine *engine);
const char *chibi_engine_voice_name(const ChibiEngine *engine, size_t index);

// Synthesizes NFKC-normalized UTF-8 Japanese text into 24 kHz mono f32 PCM (peak-limited to 0.99).
// Thread-safe for concurrent calls on the same ChibiEngine*.
// Caller must free *out_samples with chibi_f32_free(*out_samples, *out_len).
int chibi_engine_synthesize(
    const ChibiEngine *engine,
    const char *text_utf8,
    size_t text_len,
    uint32_t voice_index,
    float speed,
    float pitch_shift,
    float pitch_range,
    uint32_t seed,
    float **out_samples,
    size_t *out_len,
    char **out_err
);

void chibi_f32_free(float *ptr, size_t len);
void chibi_string_free(char *ptr);

#ifdef __cplusplus
}
#endif

#endif // CHIBI_TTS_H

mod frontend;
mod mmap;

use std::ffi::{CStr, CString, c_char, c_int};
use std::fs;
use std::mem::ManuallyDrop;
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::path::Path;
use std::ptr;

use chibi_tts::model::Options;
use frontend::{Frontend, finished, limit_peak, sentences, shorter};
use mmap::MappedFile;

const MAX_UTTERANCE_SPLIT_DEPTH: usize = 12;

pub struct ChibiEngine {
    tts: ManuallyDrop<chibi_tts::model::Model<'static>>,
    yomi: ManuallyDrop<chibi_yomi::model::Model<'static>>,
    words: chibi_yomi::words::Words,
    frontend: Frontend,
    voice_names: Vec<CString>,
    _tts_map: ManuallyDrop<MappedFile>,
    _yomi_map: ManuallyDrop<MappedFile>,
}

// Chibi models only perform immutable reads (&self) after construction.
unsafe impl Send for ChibiEngine {}
unsafe impl Sync for ChibiEngine {}

impl Drop for ChibiEngine {
    fn drop(&mut self) {
        // Drop models borrowing the mapped byte slices strictly before unmapping backing files.
        unsafe {
            ManuallyDrop::drop(&mut self.tts);
            ManuallyDrop::drop(&mut self.yomi);
            ManuallyDrop::drop(&mut self._tts_map);
            ManuallyDrop::drop(&mut self._yomi_map);
        }
    }
}

impl ChibiEngine {
    fn open(tts_path: &Path, yomi_path: &Path, words_path: Option<&Path>) -> Result<Self, String> {
        let tts_map = mmap::open(tts_path)?;
        let yomi_map = mmap::open(yomi_path)?;

        let tts_bytes: &'static [u8] = unsafe { std::slice::from_raw_parts(tts_map.as_slice().as_ptr(), tts_map.as_slice().len()) };
        let yomi_bytes: &'static [u8] = unsafe { std::slice::from_raw_parts(yomi_map.as_slice().as_ptr(), yomi_map.as_slice().len()) };

        let tts_gguf = chibi_core::gguf::read(tts_bytes)?;
        let tts = chibi_tts::model::Model::new(&tts_gguf)?;

        let yomi_gguf = chibi_core::gguf::read(yomi_bytes)?;
        let yomi = chibi_yomi::model::Model::new(&yomi_gguf)?;

        let mut words = chibi_yomi::words::Words::default();
        if let Some(wp) = words_path {
            let tsv = fs::read_to_string(wp).map_err(|e| format!("read words.tsv {}: {e}", wp.display()))?;
            words.load(&tsv)?;
        }

        let frontend = Frontend::new(&tts.config.symbols)?;
        let mut voice_names = Vec::with_capacity(tts.config.voices.len());
        for v in &tts.config.voices {
            let c = CString::new(v.as_str()).map_err(|_| format!("voice name contains NUL byte: {v}"))?;
            voice_names.push(c);
        }

        Ok(Self {
            tts: ManuallyDrop::new(tts),
            yomi: ManuallyDrop::new(yomi),
            words,
            frontend,
            voice_names,
            _tts_map: ManuallyDrop::new(tts_map),
            _yomi_map: ManuallyDrop::new(yomi_map),
        })
    }

    fn utterances(&self, sentence: &str, depth: usize, out: &mut Vec<(Vec<usize>, Vec<usize>)>) -> Result<(), String> {
        let trimmed = sentence.trim();
        if trimmed.is_empty() {
            return Ok(());
        }
        let substituted = self.words.substitute(trimmed);
        let read_out = match self.yomi.read(&substituted) {
            Ok(o) => o,
            Err(_) => {
                if depth >= MAX_UTTERANCE_SPLIT_DEPTH {
                    return Ok(());
                }
                for part in shorter(trimmed) {
                    self.utterances(&part, depth + 1, out)?;
                }
                return Ok(());
            }
        };
        let layer = match chibi_yomi::layer1::layer1(&substituted, &read_out.tokens, &read_out.long) {
            Ok(l) => l,
            Err(_) => return Ok(()),
        };
        let Some((ids, stress)) = self.frontend.from_layer1(&layer.symbols, &layer.pitch, self.tts.config.pitch_values) else {
            return Ok(());
        };
        let limit = self.tts.config.max_tokens.saturating_sub(12);
        if ids.len() <= limit {
            out.push((ids, stress));
            return Ok(());
        }
        if depth >= MAX_UTTERANCE_SPLIT_DEPTH {
            return Err("utterance exceeds max tokens after maximum splitting depth".to_owned());
        }
        let parts = shorter(trimmed);
        if parts.is_empty() {
            return Err("utterance exceeds max tokens and cannot be split further".to_owned());
        }
        for part in parts {
            self.utterances(&part, depth + 1, out)?;
        }
        Ok(())
    }

    fn synthesize(&self, text: &str, voice: usize, speed: f32, pitch_shift: f32, pitch_range: f32, seed: u32) -> Result<Vec<f32>, String> {
        if voice >= self.tts.voices() {
            return Err(format!("voice index {voice} out of range (count {})", self.tts.voices()));
        }
        let opts = Options {
            voice,
            speed,
            pitch_shift,
            pitch_range,
            seed,
        };
        let mut utts: Vec<(Vec<usize>, Vec<usize>)> = Vec::new();
        for sent in sentences(&finished(text)) {
            self.utterances(&sent, 0, &mut utts)?;
        }
        if utts.is_empty() {
            return Err("no speakable Japanese phonemes found in text".to_owned());
        }

        let mut audio: Vec<f32> = Vec::new();
        for (ids, stress) in utts {
            let chunk = self.tts.synthesize(&ids, &stress, &opts, None, None)?;
            audio.extend_from_slice(&chunk.audio);
        }
        if audio.is_empty() {
            return Err("synthesized audio buffer is empty".to_owned());
        }
        limit_peak(&mut audio);
        Ok(audio)
    }
}

unsafe fn set_err(out_err: *mut *mut c_char, msg: &str) {
    if out_err.is_null() {
        return;
    }
    let clean = msg.replace('\0', " ");
    if let Ok(c) = CString::new(clean) {
        unsafe { *out_err = c.into_raw() };
    }
}

unsafe fn cstr_to_str<'a>(ptr: *const c_char, label: &str) -> Result<&'a str, String> {
    if ptr.is_null() {
        return Err(format!("{label} is null"));
    }
    unsafe { CStr::from_ptr(ptr) }
        .to_str()
        .map_err(|_| format!("{label} is not valid UTF-8"))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_engine_open(
    tts_gguf_path: *const c_char,
    yomi_gguf_path: *const c_char,
    words_tsv_path: *const c_char,
    out_engine: *mut *mut ChibiEngine,
    out_err: *mut *mut c_char,
) -> c_int {
    if !out_err.is_null() {
        unsafe { *out_err = ptr::null_mut() };
    }
    if out_engine.is_null() {
        unsafe { set_err(out_err, "out_engine is null") };
        return 1;
    }
    unsafe { *out_engine = ptr::null_mut() };

    let res = catch_unwind(AssertUnwindSafe(|| {
        let tts_path = unsafe { cstr_to_str(tts_gguf_path, "tts_gguf_path") }?;
        let yomi_path = unsafe { cstr_to_str(yomi_gguf_path, "yomi_gguf_path") }?;
        let words_path = if words_tsv_path.is_null() {
            None
        } else {
            let s = unsafe { cstr_to_str(words_tsv_path, "words_tsv_path") }?;
            if s.is_empty() { None } else { Some(Path::new(s)) }
        };
        ChibiEngine::open(Path::new(tts_path), Path::new(yomi_path), words_path)
    }));

    match res {
        Ok(Ok(engine)) => {
            unsafe { *out_engine = Box::into_raw(Box::new(engine)) };
            0
        }
        Ok(Err(msg)) => {
            unsafe { set_err(out_err, &msg) };
            1
        }
        Err(_) => {
            unsafe { set_err(out_err, "panic during chibi_engine_open") };
            2
        }
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_engine_close(engine: *mut ChibiEngine) {
    if engine.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        unsafe {
            drop(Box::from_raw(engine));
        }
        mmap::trim_allocator();
    }));
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_engine_sample_rate(engine: *const ChibiEngine) -> u32 {
    if engine.is_null() {
        return 0;
    }
    let eng = unsafe { &*engine };
    eng.tts.config.sample_rate as u32
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_engine_voice_count(engine: *const ChibiEngine) -> usize {
    if engine.is_null() {
        return 0;
    }
    let eng = unsafe { &*engine };
    eng.voice_names.len()
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_engine_voice_name(engine: *const ChibiEngine, index: usize) -> *const c_char {
    if engine.is_null() {
        return ptr::null();
    }
    let eng = unsafe { &*engine };
    match eng.voice_names.get(index) {
        Some(name) => name.as_ptr(),
        None => ptr::null(),
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_engine_synthesize(
    engine: *const ChibiEngine,
    text_utf8: *const c_char,
    text_len: usize,
    voice_index: u32,
    speed: f32,
    pitch_shift: f32,
    pitch_range: f32,
    seed: u32,
    out_samples: *mut *mut f32,
    out_len: *mut usize,
    out_err: *mut *mut c_char,
) -> c_int {
    if !out_err.is_null() {
        unsafe { *out_err = ptr::null_mut() };
    }
    if !out_samples.is_null() {
        unsafe { *out_samples = ptr::null_mut() };
    }
    if !out_len.is_null() {
        unsafe { *out_len = 0 };
    }
    if engine.is_null() || out_samples.is_null() || out_len.is_null() {
        unsafe { set_err(out_err, "invalid null pointer argument") };
        return 1;
    }
    if text_utf8.is_null() || text_len == 0 {
        unsafe { set_err(out_err, "empty synthesis text") };
        return 1;
    }

    let res = catch_unwind(AssertUnwindSafe(|| {
        let bytes = unsafe { std::slice::from_raw_parts(text_utf8 as *const u8, text_len) };
        let text = std::str::from_utf8(bytes).map_err(|_| "synthesis text is not valid UTF-8".to_owned())?;
        let eng = unsafe { &*engine };
        eng.synthesize(text, voice_index as usize, speed, pitch_shift, pitch_range, seed)
    }));

    match res {
        Ok(Ok(audio)) => {
            let len = audio.len();
            let boxed = audio.into_boxed_slice();
            let ptr = Box::into_raw(boxed) as *mut f32;
            unsafe {
                *out_samples = ptr;
                *out_len = len;
            }
            0
        }
        Ok(Err(msg)) => {
            unsafe { set_err(out_err, &msg) };
            1
        }
        Err(_) => {
            unsafe { set_err(out_err, "panic during chibi_engine_synthesize") };
            2
        }
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_f32_free(ptr: *mut f32, len: usize) {
    if ptr.is_null() || len == 0 {
        return;
    }
    unsafe {
        let _ = Box::from_raw(ptr::slice_from_raw_parts_mut(ptr, len));
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn chibi_string_free(ptr: *mut c_char) {
    if ptr.is_null() {
        return;
    }
    unsafe {
        let _ = CString::from_raw(ptr);
    }
}

package speech

// chibiEngine abstracts the native Rust staticlib engine so lifecycle tests run without CGO.
type chibiEngine interface {
	SampleRate() int
	Voices() []string
	Synthesize(text string, voiceIndex int, speed, pitchShift, pitchRange float32, seed uint32) ([]float32, error)
	Close() error
}

// chibiOpusSynthesizer is an optional fast path allowing native engines to pass borrowed
// 24 kHz float32 samples directly into libopus without allocating a Go copy.
type chibiOpusSynthesizer interface {
	SynthesizeToOpus(text string, voiceIndex int, speed, pitchShift, pitchRange float32, seed uint32, gain float64, encoder OpusEncoder) ([]byte, error)
}

type chibiOpener func(ttsPath, yomiPath, wordsPath string) (chibiEngine, error)

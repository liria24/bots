package speech

// chibiEngine abstracts the native Rust staticlib engine so lifecycle tests run without CGO.
type chibiEngine interface {
	SampleRate() int
	Voices() []string
	Synthesize(text string, voiceIndex int, speed, pitchShift, pitchRange float32, seed uint32) ([]float32, error)
	Close() error
}

type chibiOpener func(ttsPath, yomiPath, wordsPath string) (chibiEngine, error)

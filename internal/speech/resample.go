package speech

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// halfBandOddCoeffs holds the 4 symmetric odd-offset taps (k = ±1, ±3, ±5, ±7) of a
// Hann-windowed 15-tap half-band FIR filter normalized so 2 * sum(coeffs) == 1.0 (exact unit DC gain).
var halfBandOddCoeffs = func() [4]float64 {
	const m = 8.0 // half-window length + 1 for 15-tap Hann window
	var c [4]float64
	sum := 0.0
	for i := 0; i < 4; i++ {
		k := float64(2*i + 1)
		sign := 1.0
		if i%2 == 1 {
			sign = -1.0
		}
		sinc := sign * 2.0 / (math.Pi * k)
		win := 0.5 * (1.0 + math.Cos(math.Pi*k/m))
		c[i] = sinc * win
		sum += c[i]
	}
	normFactor := 0.5 / sum
	for i := range c {
		c[i] *= normFactor
	}
	return c
}()

// Upsample24kF32To48kPCM16LE performs exact 1:2 integer upsampling from 24 kHz mono float32
// to 48 kHz mono signed 16-bit little-endian PCM using a 15-tap symmetric half-band FIR filter,
// applying linear gain and clamping into [-32768, 32767] in a single pre-allocated output slice.
func Upsample24kF32To48kPCM16LE(src []float32, gain float64) []byte {
	n := len(src)
	if n == 0 {
		return nil
	}
	out := make([]byte, n*4)
	if gain <= 0 || math.IsNaN(gain) || math.IsInf(gain, 0) {
		return out
	}

	c1, c3, c5, c7 := halfBandOddCoeffs[0], halfBandOddCoeffs[1], halfBandOddCoeffs[2], halfBandOddCoeffs[3]
	scale := gain * 32767.0
	last := n - 1

	sampleAt := func(idx int) float64 {
		if idx < 0 {
			return float64(src[0])
		}
		if idx > last {
			return float64(src[last])
		}
		return float64(src[idx])
	}

	for i := 0; i < n; i++ {
		// Even output sample: exact pass-through of src[i].
		even := clampPCM16(float64(src[i]) * scale)
		binary.LittleEndian.PutUint16(out[4*i:4*i+2], uint16(even))

		// Odd output sample between src[i] and src[i+1]: symmetric 4-pair half-band interpolation.
		interp := c1*(sampleAt(i)+sampleAt(i+1)) +
			c3*(sampleAt(i-1)+sampleAt(i+2)) +
			c5*(sampleAt(i-2)+sampleAt(i+3)) +
			c7*(sampleAt(i-3)+sampleAt(i+4))
		odd := clampPCM16(interp * scale)
		binary.LittleEndian.PutUint16(out[4*i+2:4*i+4], uint16(odd))
	}
	return out
}

func clampPCM16(v float64) int16 {
	if math.IsNaN(v) {
		return 0
	}
	if v >= 0 {
		v = math.Floor(v + 0.5)
	} else {
		v = math.Ceil(v - 0.5)
	}
	if v > math.MaxInt16 {
		return math.MaxInt16
	}
	if v < math.MinInt16 {
		return math.MinInt16
	}
	return int16(v)
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isFractionBoundaryDisallowed(b byte) bool {
	if isASCIIDigit(b) {
		return true
	}
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
		return true
	}
	return b == '/' || b == ':' || b == '.' || b == '-' || b == '_'
}

// preprocessChibiText NFKC-normalizes text and expands standalone 2-part integer fractions
// (e.g. "1/4" -> "4分の1") that CTC-based chibi-yomi cannot read in reverse order.
// Dates (e.g. "2026/12/20"), multi-slash chains, URLs, and zero denominators are left untouched.
func preprocessChibiText(raw string) string {
	s := norm.NFKC.String(raw)
	if !strings.ContainsRune(s, '/') {
		return collapseWhitespace(s)
	}

	var b strings.Builder
	b.Grow(len(s) + 16)
	i := 0
	for i < len(s) {
		slash := strings.IndexByte(s[i:], '/')
		if slash < 0 {
			b.WriteString(s[i:])
			break
		}
		pos := i + slash

		// Scan numerator (1..3 ASCII digits immediately preceding '/').
		numStart := pos
		for numStart > i && isASCIIDigit(s[numStart-1]) {
			numStart--
		}
		numLen := pos - numStart

		// Scan denominator (1..3 ASCII digits immediately following '/').
		denEnd := pos + 1
		for denEnd < len(s) && isASCIIDigit(s[denEnd]) {
			denEnd++
		}
		denLen := denEnd - (pos + 1)

		valid := numLen >= 1 && numLen <= 3 && denLen >= 1 && denLen <= 3
		if valid && numStart > 0 {
			prevByte := s[numStart-1]
			if prevByte < utf8.RuneSelf && isFractionBoundaryDisallowed(prevByte) {
				valid = false
			}
		}
		if valid && denEnd < len(s) {
			nextByte := s[denEnd]
			if nextByte < utf8.RuneSelf && isFractionBoundaryDisallowed(nextByte) {
				valid = false
			}
		}

		if valid {
			denStr := s[pos+1 : denEnd]
			if denVal, err := strconv.Atoi(denStr); err == nil && denVal > 0 {
				numStr := s[numStart:pos]
				b.WriteString(s[i:numStart])
				b.WriteString(denStr)
				b.WriteString("分の")
				b.WriteString(numStr)
				i = denEnd
				continue
			}
		}

		b.WriteString(s[i : pos+1])
		i = pos + 1
	}
	return collapseWhitespace(b.String())
}

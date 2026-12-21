package appemoji

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

const (
	// TTS application emoji names.
	EmojiTTSOpenJTalk = "tts_openjtalk"
	EmojiTTSChibi     = "tts_chibi"
	EmojiTTSVoicevox  = "tts_voicevox"
	EmojiTTSDice      = "tts_dice"

	// vrc-items application emoji names.
	EmojiVRCBooth = "vrc_booth"
	EmojiVRCFree  = "vrc_free"
	EmojiVRCSale  = "vrc_sale"

	iconSize = 64
)

// Spec describes an application emoji to ensure exists on Discord.
type Spec struct {
	Name string
	PNG  []byte
}

// TTSSpecs returns the deterministic branded PNG specs for the TTS bot.
func TTSSpecs() []Spec {
	return []Spec{
		{Name: EmojiTTSOpenJTalk, PNG: renderWaveBadge(color.RGBA{R: 0x22, G: 0xC5, B: 0x5E, A: 0xFF})},
		{Name: EmojiTTSChibi, PNG: renderSparkleBadge(color.RGBA{R: 0x8B, G: 0x5C, B: 0xF6, A: 0xFF})},
		{Name: EmojiTTSVoicevox, PNG: renderBarsBadge(color.RGBA{R: 0x10, G: 0xB9, B: 0x81, A: 0xFF})},
		{Name: EmojiTTSDice, PNG: renderDiceBadge(color.RGBA{R: 0x3B, G: 0x82, B: 0xF6, A: 0xFF})},
	}
}

// VRCItemsSpecs returns the deterministic branded PNG specs for the vrc-items bot.
func VRCItemsSpecs() []Spec {
	return []Spec{
		{Name: EmojiVRCBooth, PNG: renderBagBadge(color.RGBA{R: 0xFC, G: 0x4D, B: 0x50, A: 0xFF})},
		{Name: EmojiVRCFree, PNG: renderTagBadge(color.RGBA{R: 0x22, G: 0xC5, B: 0x5E, A: 0xFF})},
		{Name: EmojiVRCSale, PNG: renderPercentBadge(color.RGBA{R: 0xF5, G: 0x9E, B: 0x0B, A: 0xFF})},
	}
}

func newRoundedBadge(bg color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, iconSize, iconSize))
	const radius = 14.0
	const pad = 2.0
	for y := 0; y < iconSize; y++ {
		for x := 0; x < iconSize; x++ {
			fx := float64(x) + 0.5
			fy := float64(y) + 0.5
			cx := clamp(fx, pad+radius, iconSize-pad-radius)
			cy := clamp(fy, pad+radius, iconSize-pad-radius)
			dist := math.Hypot(fx-cx, fy-cy)
			if dist <= radius {
				img.SetRGBA(x, y, bg)
			} else if dist < radius+1.0 {
				alpha := uint8(math.Round((radius + 1.0 - dist) * 255))
				img.SetRGBA(x, y, color.RGBA{R: bg.R, G: bg.G, B: bg.B, A: alpha})
			}
		}
	}
	return img
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func fillCircle(img *image.RGBA, cx, cy, r float64, c color.RGBA) {
	for y := int(math.Floor(cy - r - 1)); y <= int(math.Ceil(cy+r+1)); y++ {
		if y < 0 || y >= iconSize {
			continue
		}
		for x := int(math.Floor(cx - r - 1)); x <= int(math.Ceil(cx+r+1)); x++ {
			if x < 0 || x >= iconSize {
				continue
			}
			d := math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)
			if d <= r {
				blendPixel(img, x, y, c, 1.0)
			} else if d < r+1.0 {
				blendPixel(img, x, y, c, r+1.0-d)
			}
		}
	}
}

func fillRoundedRect(img *image.RGBA, x0, y0, x1, y1, r float64, c color.RGBA) {
	for y := int(math.Floor(y0 - 1)); y <= int(math.Ceil(y1+1)); y++ {
		if y < 0 || y >= iconSize {
			continue
		}
		for x := int(math.Floor(x0 - 1)); x <= int(math.Ceil(x1+1)); x++ {
			if x < 0 || x >= iconSize {
				continue
			}
			fx := float64(x) + 0.5
			fy := float64(y) + 0.5
			cx := clamp(fx, x0+r, x1-r)
			cy := clamp(fy, y0+r, y1-r)
			d := math.Hypot(fx-cx, fy-cy)
			if d <= r {
				blendPixel(img, x, y, c, 1.0)
			} else if d < r+1.0 {
				blendPixel(img, x, y, c, r+1.0-d)
			}
		}
	}
}

func fillSegment(img *image.RGBA, x0, y0, x1, y1, radius float64, c color.RGBA) {
	dx := x1 - x0
	dy := y1 - y0
	lenSq := dx*dx + dy*dy
	for y := 0; y < iconSize; y++ {
		for x := 0; x < iconSize; x++ {
			px := float64(x) + 0.5
			py := float64(y) + 0.5
			t := 0.0
			if lenSq > 0 {
				t = clamp(((px-x0)*dx+(py-y0)*dy)/lenSq, 0, 1)
			}
			projX := x0 + t*dx
			projY := y0 + t*dy
			d := math.Hypot(px-projX, py-projY)
			if d <= radius {
				blendPixel(img, x, y, c, 1.0)
			} else if d < radius+1.0 {
				blendPixel(img, x, y, c, radius+1.0-d)
			}
		}
	}
}

func blendPixel(img *image.RGBA, x, y int, src color.RGBA, alpha float64) {
	if alpha <= 0 {
		return
	}
	if alpha >= 1 {
		img.SetRGBA(x, y, src)
		return
	}
	dst := img.RGBAAt(x, y)
	inv := 1.0 - alpha
	img.SetRGBA(x, y, color.RGBA{
		R: uint8(math.Round(float64(src.R)*alpha + float64(dst.R)*inv)),
		G: uint8(math.Round(float64(src.G)*alpha + float64(dst.G)*inv)),
		B: uint8(math.Round(float64(src.B)*alpha + float64(dst.B)*inv)),
		A: uint8(math.Max(float64(dst.A), math.Round(float64(src.A)*alpha+float64(dst.A)*inv))),
	})
}

func encodePNG(img *image.RGBA) []byte {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		panic("appemoji: encode png: " + err.Error())
	}
	return buf.Bytes()
}

var white = color.RGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}

// renderWaveBadge renders a smooth sine wave (Open JTalk).
func renderWaveBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	const steps = 28
	var prevX, prevY float64
	for i := 0; i <= steps; i++ {
		t := float64(i) / steps
		x := 13.0 + t*38.0
		y := 32.0 - math.Sin(t*2*math.Pi)*12.0
		if i > 0 {
			fillSegment(img, prevX, prevY, x, y, 3.0, white)
		}
		prevX, prevY = x, y
	}
	return encodePNG(img)
}

// renderSparkleBadge renders a 4-point star sparkle (Chibi-TTS).
func renderSparkleBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	const cx, cy = 32.0, 32.0
	for y := 10; y <= 54; y++ {
		for x := 10; x <= 54; x++ {
			dx := math.Abs(float64(x)+0.5-cx) / 19.0
			dy := math.Abs(float64(y)+0.5-cy) / 19.0
			// Concave astroid-like star: dx^0.55 + dy^0.55 <= 1.0
			val := math.Pow(dx, 0.55) + math.Pow(dy, 0.55)
			if val <= 1.0 {
				blendPixel(img, x, y, white, 1.0)
			} else if val < 1.10 {
				blendPixel(img, x, y, white, (1.10-val)/0.10)
			}
		}
	}
	return encodePNG(img)
}

// renderBarsBadge renders 3 symmetric voice level bars (VOICEVOX).
func renderBarsBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	fillRoundedRect(img, 14, 24, 22, 40, 3.5, white)
	fillRoundedRect(img, 28, 13, 36, 51, 3.5, white)
	fillRoundedRect(img, 42, 21, 50, 43, 3.5, white)
	return encodePNG(img)
}

// renderDiceBadge renders a 5-pip die face (random voice reroll).
func renderDiceBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	fillRoundedRect(img, 14, 14, 50, 50, 6.0, white)
	for _, p := range [][2]float64{{23, 23}, {41, 23}, {32, 32}, {23, 41}, {41, 41}} {
		fillCircle(img, p[0], p[1], 3.3, bg)
	}
	return encodePNG(img)
}

// renderBagBadge renders a shopping bag (BOOTH).
func renderBagBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	// Handle arc
	for i := 0; i <= 20; i++ {
		ang := math.Pi + (float64(i)/20.0)*math.Pi
		x := 32.0 + math.Cos(ang)*9.0
		y := 25.0 + math.Sin(ang)*9.0
		fillCircle(img, x, y, 2.5, white)
	}
	// Bag body
	fillRoundedRect(img, 16, 24, 48, 50, 4.0, white)
	// Cutout notch detail
	fillCircle(img, 25, 30, 2.0, bg)
	fillCircle(img, 39, 30, 2.0, bg)
	return encodePNG(img)
}

// renderTagBadge renders a price tag (Free item).
func renderTagBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	// Diamond-angled tag shape centered nicely
	fillRoundedRect(img, 16, 20, 48, 44, 5.0, white)
	fillCircle(img, 23, 32, 3.2, bg)
	fillRoundedRect(img, 31, 29, 43, 35, 2.5, bg)
	return encodePNG(img)
}

// renderPercentBadge renders a bold % glyph (Sale item).
func renderPercentBadge(bg color.RGBA) []byte {
	img := newRoundedBadge(bg)
	fillSegment(img, 20, 44, 44, 20, 3.2, white)
	fillCircle(img, 22, 22, 5.5, white)
	fillCircle(img, 22, 22, 2.3, bg)
	fillCircle(img, 42, 42, 5.5, white)
	fillCircle(img, 42, 42, 2.3, bg)
	return encodePNG(img)
}

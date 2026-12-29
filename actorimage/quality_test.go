package actorimage

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/bits"
	"testing"

	"github.com/disintegration/imaging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metatube-community/metatube-sdk-go/model"
)

func TestMeasureRejectsPlaceholdersAndInvalidImages(t *testing.T) {
	tests := []struct {
		name string
		img  image.Image
	}{
		{name: "nil", img: nil},
		{name: "too small", img: syntheticPortrait(32, 32, false)},
		{name: "extreme wide banner", img: syntheticPortrait(420, 80, false)},
		{name: "extreme tall strip", img: syntheticPortrait(80, 420, false)},
		{name: "solid white", img: solidImage(300, 300, color.NRGBA{255, 255, 255, 255})},
		{name: "solid black", img: solidImage(300, 300, color.NRGBA{0, 0, 0, 255})},
		{name: "solid gray", img: solidImage(300, 300, color.NRGBA{180, 180, 180, 255})},
		{name: "transparent", img: solidImage(300, 300, color.NRGBA{0, 0, 0, 0})},
		{name: "subtle gradient", img: gradientImage(300, 300)},
		{name: "text placeholder png", img: textPlaceholderImage(300, 300)},
		{name: "text placeholder jpeg", img: jpegRoundTrip(t, textPlaceholderImage(300, 300), 75)},
		{name: "silhouette placeholder png", img: silhouettePlaceholderImage(300, 300)},
		{name: "silhouette placeholder jpeg", img: jpegRoundTrip(t, silhouettePlaceholderImage(300, 300), 75)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hash, score, ok := Measure(tc.img)
			assert.False(t, ok)
			assert.Zero(t, hash)
			assert.Zero(t, score)
		})
	}
}

func TestMeasureKeepsValidPhotosWithoutDetectedFace(t *testing.T) {
	cases := []struct {
		name string
		img  image.Image
	}{
		{name: "color portrait without face", img: syntheticPortrait(400, 600, false)},
		{name: "grayscale portrait without face", img: syntheticPortrait(400, 600, true)},
		{name: "white studio background portrait", img: studioWhiteBackgroundPortrait(360, 480)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hash, score, ok := Measure(tc.img)
			require.True(t, ok)
			assert.NotZero(t, hash)
			assert.Greater(t, score, 0.0)
		})
	}
}

func TestMeasureSubImageNonZeroOrigin(t *testing.T) {
	full := syntheticPortrait(400, 400, false)
	sub := full.SubImage(image.Rect(40, 50, 340, 350))

	// Clone into a zero-origin image to verify non-zero bounds produce identical results.
	zeroOrigin := image.NewNRGBA(image.Rect(0, 0, 300, 300))
	for y := 0; y < 300; y++ {
		for x := 0; x < 300; x++ {
			zeroOrigin.Set(x, y, sub.At(40+x, 50+y))
		}
	}

	hSub, sSub, okSub := Measure(sub)
	hZero, sZero, okZero := Measure(zeroOrigin)
	require.True(t, okSub)
	require.True(t, okZero)
	assert.Equal(t, hZero, hSub)
	assert.InDelta(t, sZero, sSub, 1e-6)
}

func TestMeasureQualityScoring(t *testing.T) {
	t.Run("higher resolution scores higher", func(t *testing.T) {
		high := syntheticPortrait(600, 900, false)
		mid := syntheticPortrait(300, 450, false)
		low := syntheticPortrait(120, 180, false)

		hHigh, sHigh, okHigh := Measure(high)
		hMid, sMid, okMid := Measure(mid)
		hLow, sLow, okLow := Measure(low)
		require.True(t, okHigh && okMid && okLow)
		assert.Greater(t, sHigh, sMid)
		assert.Greater(t, sMid, sLow)
		// Same synthetic scene resized should remain perceptually near-identical.
		assert.LessOrEqual(t, bits.OnesCount64(hHigh^hMid), similarHashMaxDistance)
		assert.LessOrEqual(t, bits.OnesCount64(hHigh^hLow), similarHashMaxDistance)
	})

	t.Run("portrait aspect ratio beats wide crop of comparable area", func(t *testing.T) {
		portrait := syntheticPortrait(400, 600, false) // 240,000 px, 2:3
		wide := syntheticPortrait(720, 333, false)     // 239,760 px, ~2.16:1

		_, sPortrait, okP := Measure(portrait)
		_, sWide, okW := Measure(wide)
		require.True(t, okP && okW)
		assert.Greater(t, sPortrait, sWide)
	})

	t.Run("sharp image beats blurred copy", func(t *testing.T) {
		sharp := syntheticPortrait(420, 420, false)
		blurred := imaging.Blur(sharp, 4.5)

		hSharp, sSharp, okS := Measure(sharp)
		hBlur, sBlur, okB := Measure(blurred)
		require.True(t, okS && okB)
		assert.Greater(t, sSharp, sBlur)
		assert.LessOrEqual(t, bits.OnesCount64(hSharp^hBlur), similarHashMaxDistance)
	})

	t.Run("face framing and confidence scoring", func(t *testing.T) {
		wellFramed := scoreFaceMetrics(14.0, 0.45, 220)
		distant := scoreFaceMetrics(14.0, 0.12, 60)
		weak := scoreFaceMetrics(3.0, 0.45, 220)
		tightCrop := scoreFaceMetrics(14.0, 0.85, 220)

		assert.Greater(t, wellFramed, distant)
		assert.Greater(t, wellFramed, weak)
		assert.Greater(t, wellFramed, tightCrop)
		// Valid face detection improves over the no-face fallback.
		assert.Greater(t, wellFramed, 0.25)
	})
}

func TestRankOrderTieBreakingAndDedup(t *testing.T) {
	t.Run("empty input returns non-nil empty slice", func(t *testing.T) {
		got := Rank(nil)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("quality first, stable tie order, dedup keeps highest quality", func(t *testing.T) {
		baseHash := uint64(0x0f0f0f0f0f0f0f0f)
		nearHash := baseHash ^ 0x000000000000001f // hamming distance 5 (similar)
		diffHashA := uint64(0x5555555555555555)
		diffHashB := uint64(0x3333333333333333)
		diffHashC := uint64(0xf00ff00ff00ff00f)

		input := []Candidate{
			{Image: model.ActorImage{Source: "small-dup", URL: "https://example.invalid/small.jpg"}, Hash: nearHash, Score: 65},
			{Image: model.ActorImage{Source: "tie-1", URL: "https://example.invalid/tie1.jpg"}, Hash: diffHashA, Score: 80},
			{Image: model.ActorImage{Source: "tie-2", URL: "https://example.invalid/tie2.jpg"}, Hash: diffHashB, Score: 80},
			{Image: model.ActorImage{Source: "high-dup", URL: "https://example.invalid/high.jpg"}, Hash: baseHash, Score: 92},
			{Image: model.ActorImage{Source: "low", URL: "https://example.invalid/low.jpg"}, Hash: diffHashC, Score: 50},
		}
		origFirst := input[0].Image.Source

		got := Rank(input)
		// Input slice must not be mutated.
		assert.Equal(t, origFirst, input[0].Image.Source)

		sources := make([]string, len(got))
		for i, img := range got {
			sources[i] = img.Source
		}
		assert.Equal(t, []string{"high-dup", "tie-1", "tie-2", "low"}, sources)
	})

	t.Run("similar candidates with equal score keep earlier input", func(t *testing.T) {
		h := uint64(0x123456789abcdef0)
		got := Rank([]Candidate{
			{Image: model.ActorImage{Source: "first", URL: "https://example.invalid/1.jpg"}, Hash: h, Score: 75},
			{Image: model.ActorImage{Source: "second", URL: "https://example.invalid/2.jpg"}, Hash: h ^ 0x3, Score: 75},
		})
		require.Len(t, got, 1)
		assert.Equal(t, "first", got[0].Source)
	})

	t.Run("zero hashes are not deduplicated and NaN sorts last", func(t *testing.T) {
		got := Rank([]Candidate{
			{Image: model.ActorImage{Source: "nan-1"}, Hash: 0, Score: math.NaN()},
			{Image: model.ActorImage{Source: "zero-a"}, Hash: 0, Score: 70},
			{Image: model.ActorImage{Source: "zero-b"}, Hash: 0, Score: 70},
			{Image: model.ActorImage{Source: "nan-2"}, Hash: 0, Score: math.NaN()},
		})
		sources := make([]string, len(got))
		for i, img := range got {
			sources[i] = img.Source
		}
		assert.Equal(t, []string{"zero-a", "zero-b", "nan-1", "nan-2"}, sources)
	})
}

func TestMeasureAndRankEndToEndDedup(t *testing.T) {
	hiRes := syntheticPortrait(600, 900, false)
	loRes := imaging.Resize(hiRes, 200, 300, imaging.Lanczos)
	distinct := studioWhiteBackgroundPortrait(240, 300)

	hLo, sLo, okLo := Measure(loRes)
	hHi, sHi, okHi := Measure(hiRes)
	hDist, sDist, okDist := Measure(distinct)
	require.True(t, okLo && okHi && okDist)
	assert.Greater(t, sHi, sLo)
	assert.Greater(t, sHi, sDist)

	got := Rank([]Candidate{
		{Image: model.ActorImage{Source: "low-copy", URL: "https://example.invalid/lo.jpg"}, Hash: hLo, Score: sLo},
		{Image: model.ActorImage{Source: "other", URL: "https://example.invalid/other.jpg"}, Hash: hDist, Score: sDist},
		{Image: model.ActorImage{Source: "high-copy", URL: "https://example.invalid/hi.jpg"}, Hash: hHi, Score: sHi},
	})
	require.Len(t, got, 2)
	assert.Equal(t, "high-copy", got[0].Source)
	assert.Equal(t, "other", got[1].Source)
}

func solidImage(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func gradientImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		v := uint8(200 + y*40/max(1, h))
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
		}
	}
	return img
}

func textPlaceholderImage(w, h int) *image.NRGBA {
	img := solidImage(w, h, color.NRGBA{242, 242, 242, 255})
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x < 2 || x >= w-2 || y < 2 || y >= h-2 {
				img.SetNRGBA(x, y, color.NRGBA{200, 200, 200, 255})
			} else if y >= h/2-10 && y <= h/2+10 && x >= w/3 && x <= 2*w/3 && ((x/4)+(y/4))%3 == 0 {
				img.SetNRGBA(x, y, color.NRGBA{135, 135, 135, 255})
			}
		}
	}
	return img
}

func silhouettePlaceholderImage(w, h int) *image.NRGBA {
	img := solidImage(w, h, color.NRGBA{230, 230, 230, 255})
	cx := float64(w) * 0.5
	headY := float64(h) * 0.35
	headR := float64(min(w, h)) * 0.16
	bodyY := float64(h) * 0.86
	bodyRX := float64(w) * 0.28
	bodyRY := float64(h) * 0.32
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx, dy := float64(x)-cx, float64(y)-headY
			bx, by := (float64(x)-cx)/bodyRX, (float64(y)-bodyY)/bodyRY
			if dx*dx+dy*dy < headR*headR || bx*bx+by*by < 1.0 {
				img.SetNRGBA(x, y, color.NRGBA{175, 175, 175, 255})
			}
		}
	}
	return img
}

// syntheticPortrait generates a deterministic richly textured portrait-like scene.
func syntheticPortrait(w, h int, grayscale bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	fw, fh := float64(w), float64(h)
	for y := 0; y < h; y++ {
		ny := float64(y) / fh
		for x := 0; x < w; x++ {
			nx := float64(x) / fw
			// Background illumination and soft bokeh pattern.
			bg := 110 + 55*math.Sin(nx*math.Pi*1.7+0.4)*math.Cos(ny*math.Pi*1.3) +
				22*math.Sin((nx*7+ny*5)*math.Pi)
			r, g, b := bg+18, bg+6, bg-8

			// Shaded head oval with high-frequency hair/feature texture.
			hx, hy := (nx-0.5)/0.24, (ny-0.34)/0.22
			if d := hx*hx + hy*hy; d < 1.0 {
				shade := math.Sqrt(1.0 - d)
				detail := 24 * math.Sin(nx*42*math.Pi) * math.Cos(ny*36*math.Pi)
				r = 145 + 80*shade + detail
				g = 110 + 70*shade + detail*0.8
				b = 92 + 58*shade + detail*0.6
			}
			// Shoulders / torso region with diagonal fabric texture.
			tx, ty := (nx-0.5)/0.38, (ny-0.84)/0.34
			if d := tx*tx + ty*ty; d < 1.0 {
				shade := math.Sqrt(1.0 - d)
				weave := 26 * math.Sin((nx*30+ny*22)*math.Pi)
				r = 45 + 75*shade + weave
				g = 55 + 85*shade + weave
				b = 85 + 95*shade + weave
			}

			if grayscale {
				l := clampByte(0.299*r + 0.587*g + 0.114*b)
				img.SetNRGBA(x, y, color.NRGBA{l, l, l, 255})
			} else {
				img.SetNRGBA(x, y, color.NRGBA{clampByte(r), clampByte(g), clampByte(b), 255})
			}
		}
	}
	return img
}

// studioWhiteBackgroundPortrait simulates a formal white-backdrop portrait with rich subject shading.
func studioWhiteBackgroundPortrait(w, h int) *image.NRGBA {
	img := solidImage(w, h, color.NRGBA{252, 252, 252, 255})
	fw, fh := float64(w), float64(h)
	for y := 0; y < h; y++ {
		ny := float64(y) / fh
		for x := 0; x < w; x++ {
			nx := float64(x) / fw
			hx, hy := (nx-0.5)/0.21, (ny-0.32)/0.19
			if d := hx*hx + hy*hy; d < 1.0 {
				shade := math.Sqrt(1.0 - d)
				tex := 18 * math.Cos(nx*34*math.Pi) * math.Sin(ny*28*math.Pi)
				img.SetNRGBA(x, y, color.NRGBA{
					clampByte(160 + 75*shade + tex),
					clampByte(120 + 68*shade + tex),
					clampByte(100 + 55*shade + tex),
					255,
				})
				continue
			}
			tx, ty := (nx-0.5)/0.32, (ny-0.80)/0.32
			if d := tx*tx + ty*ty; d < 1.0 {
				shade := math.Sqrt(1.0 - d)
				stripe := 22 * math.Sin((nx*24-ny*16)*math.Pi)
				img.SetNRGBA(x, y, color.NRGBA{
					clampByte(35 + 85*shade + stripe),
					clampByte(45 + 90*shade + stripe),
					clampByte(65 + 95*shade + stripe),
					255,
				})
			}
		}
	}
	return img
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v)
}

func jpegRoundTrip(t *testing.T, img image.Image, quality int) image.Image {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}))
	decoded, _, err := image.Decode(&buf)
	require.NoError(t, err)
	return decoded
}

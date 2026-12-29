package actorimage

import (
	"cmp"
	"image"
	"math"
	"math/bits"
	"slices"

	"github.com/corona10/goimagehash"

	"github.com/metatube-community/metatube-sdk-go/detector"
	"github.com/metatube-community/metatube-sdk-go/imageutil"
	"github.com/metatube-community/metatube-sdk-go/model"
)

const (
	minPortraitSide        = 48
	maxWorkSide            = 480
	sharpnessGridSize      = 128
	similarHashMaxDistance = 8
)

// Measure validates an actor portrait and returns its perceptual hash and quality score.
func Measure(img image.Image) (hash uint64, score float64, ok bool) {
	if img == nil {
		return 0, 0, false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < minPortraitSide || h < minPortraitSide {
		return 0, 0, false
	}
	if float64(max(w, h))/float64(min(w, h)) > 3.5 {
		return 0, 0, false
	}

	work := img
	if max(w, h) > maxWorkSide {
		if w > h {
			work = imageutil.Resize(img, maxWorkSide, 0)
		} else {
			work = imageutil.Resize(img, 0, maxWorkSide)
		}
	} else if b.Min.X != 0 || b.Min.Y != 0 {
		// Normalize non-zero origin sub-images so downstream hash/face libraries use consistent coordinates.
		work = imageutil.Resize(img, w, h)
	}

	luma, sw, sh, placeholder := analyzeImage(work)
	if placeholder {
		return 0, 0, false
	}

	ph, err := goimagehash.PerceptionHash(work)
	if err != nil {
		return 0, 0, false
	}
	hash = ph.GetHash()

	sizeScore := scoreResolution(w, h)
	aspectScore := scoreAspectRatio(w, h)
	faceScore, roi := scoreFace(work, w, h, sw, sh)
	sharpScore := scoreSharpness(luma, sw, sh, roi)

	score = 100 * (0.40*sizeScore + 0.15*aspectScore + 0.25*faceScore + 0.20*sharpScore)
	return hash, score, true
}

// Rank orders portrait candidates by quality, preserves input order on ties, and deduplicates near-identical images.
func Rank(ready []Candidate) []model.ActorImage {
	if len(ready) == 0 {
		return []model.ActorImage{}
	}
	ordered := slices.Clone(ready)
	slices.SortStableFunc(ordered, func(a, b Candidate) int {
		aNaN, bNaN := math.IsNaN(a.Score), math.IsNaN(b.Score)
		switch {
		case aNaN && bNaN:
			return 0
		case aNaN:
			return 1
		case bNaN:
			return -1
		default:
			return cmp.Compare(b.Score, a.Score)
		}
	})

	kept := make([]uint64, 0, len(ordered))
	out := make([]model.ActorImage, 0, len(ordered))
	for _, c := range ordered {
		if isSimilarToAny(c.Hash, kept) {
			continue
		}
		kept = append(kept, c.Hash)
		out = append(out, c.Image)
	}
	return out
}

func isSimilarToAny(hash uint64, kept []uint64) bool {
	if hash == 0 {
		return false
	}
	for _, other := range kept {
		if other != 0 && bits.OnesCount64(hash^other) <= similarHashMaxDistance {
			return true
		}
	}
	return false
}

// analyzeImage extracts grayscale luminance and rejects blank, transparent, or flat placeholder graphics.
func analyzeImage(img image.Image) (luma []float64, w, h int, placeholder bool) {
	b := img.Bounds()
	w, h = b.Dx(), b.Dy()
	n := w * h
	if n == 0 {
		return nil, 0, 0, true
	}

	luma = make([]float64, n)
	var sumL, sumL2, sumR, sumR2, sumG, sumG2, sumB, sumB2 float64
	var lumaHist [64]int
	colorBuckets := make(map[uint16]int, 256)
	opaque := 0

	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			r16, g16, b16, a16 := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if a16 >= 0x1000 {
				opaque++
			}
			// Composite premultiplied RGBA over white so alpha cutouts have consistent luminance.
			bg := 0xffff - a16
			r := min(255.0, float64(r16+bg)/257.0)
			g := min(255.0, float64(g16+bg)/257.0)
			bl := min(255.0, float64(b16+bg)/257.0)
			l := 0.299*r + 0.587*g + 0.114*bl
			luma[row+x] = l

			sumL += l
			sumL2 += l * l
			sumR += r
			sumR2 += r * r
			sumG += g
			sumG2 += g * g
			sumB += bl
			sumB2 += bl * bl

			bin := min(63, int(l)>>2)
			lumaHist[bin]++
			key := uint16((min(255, int(r))>>4)<<8 | (min(255, int(g))>>4)<<4 | (min(255, int(bl)) >> 4))
			colorBuckets[key]++
		}
	}

	fn := float64(n)
	if float64(opaque)/fn < 0.10 {
		return nil, 0, 0, true
	}

	std := func(sum, sumSq float64) float64 {
		mean := sum / fn
		v := sumSq/fn - mean*mean
		if v <= 0 {
			return 0
		}
		return math.Sqrt(v)
	}
	maxChanStd := max(std(sumL, sumL2), max(std(sumR, sumR2), max(std(sumG, sumG2), std(sumB, sumB2))))
	if maxChanStd < 5.0 {
		return nil, 0, 0, true
	}

	var entropy float64
	for _, c := range lumaHist {
		if c > 0 {
			p := float64(c) / fn
			entropy -= p * math.Log2(p)
		}
	}

	var top1, top2, top3 int
	for _, c := range colorBuckets {
		switch {
		case c >= top1:
			top3, top2, top1 = top2, top1, c
		case c >= top2:
			top3, top2 = top2, c
		case c > top3:
			top3 = c
		}
	}
	top1Frac := float64(top1) / fn
	top3Frac := float64(top1+top2+top3) / fn

	activeGrad := 0
	inner := max(1, (w-2)*(h-2))
	for y := 1; y < h-1; y++ {
		row := y * w
		for x := 1; x < w-1; x++ {
			gx := luma[row+x+1] - luma[row+x-1]
			gy := luma[row+w+x] - luma[row-w+x]
			if gx*gx+gy*gy >= 16.0 {
				activeGrad++
			}
		}
	}
	activeFrac := float64(activeGrad) / float64(inner)

	if activeFrac < 0.015 || top1Frac >= 0.92 || (top3Frac >= 0.93 && entropy < 1.8 && activeFrac < 0.15) {
		return nil, 0, 0, true
	}
	return luma, w, h, false
}

func scoreResolution(w, h int) float64 {
	effDim := math.Sqrt(float64(w) * float64(h))
	sizeMetric := math.Sqrt(effDim * float64(min(w, h)))
	return clamp01((math.Log2(sizeMetric) - math.Log2(64)) / (math.Log2(2400) - math.Log2(64)))
}

func scoreAspectRatio(w, h int) float64 {
	ratio := float64(w) / float64(h)
	switch {
	case ratio >= 0.62 && ratio <= 1.05:
		return 1.0
	case ratio > 1.05:
		return math.Exp(-1.6 * math.Log(ratio/1.05))
	default:
		return math.Exp(-1.6 * math.Log(0.62/ratio))
	}
}

func scoreFace(work image.Image, origW, origH, sw, sh int) (score float64, roi image.Rectangle) {
	faces := detector.DetectFaces(work, 0.0, 0.13, 0.87)
	var bestQ float64
	var bestScale, bestCol, bestRow int
	for _, fc := range faces {
		q := float64(fc.Q)
		if q > bestQ || (q == bestQ && fc.Scale > bestScale) {
			bestQ = q
			bestScale = fc.Scale
			bestCol = fc.Col
			bestRow = fc.Row
		}
	}

	if bestQ >= 2.0 && bestScale > 0 {
		half := bestScale / 2
		roi = image.Rect(
			max(0, bestCol-half),
			max(0, bestRow-half),
			min(sw, bestCol+half),
			min(sh, bestRow+half),
		)
		if roi.Dx() >= 8 && roi.Dy() >= 8 {
			faceFrac := float64(bestScale) / float64(min(sw, sh))
			origFacePx := float64(bestScale) * float64(min(origW, origH)) / float64(min(sw, sh))
			return scoreFaceMetrics(bestQ, faceFrac, origFacePx), roi
		}
	}

	// Fallback to upper-center portrait framing without rejecting valid non-frontal photos.
	side := min(sw, sh)
	x0 := (sw - side) / 2
	return 0.25, image.Rect(x0, 0, x0+side, side)
}

func scoreFaceMetrics(bestQ, faceFrac, origFacePx float64) float64 {
	var fracScore float64
	switch {
	case faceFrac >= 0.25 && faceFrac <= 0.65:
		fracScore = 1.0
	case faceFrac < 0.25:
		fracScore = 0.35 + 0.65*(faceFrac/0.25)
	default:
		fracScore = max(0.45, 1.0-(faceFrac-0.65)/0.50)
	}
	confScore := clamp01(bestQ / 10.0)
	faceResScore := clamp01((math.Log2(max(16.0, origFacePx)) - math.Log2(32)) / (math.Log2(320) - math.Log2(32)))
	return 0.45*fracScore + 0.35*confScore + 0.20*faceResScore
}

func scoreSharpness(luma []float64, w, h int, roi image.Rectangle) float64 {
	grid := resampleROI(luma, w, h, roi, sharpnessGridSize)
	if len(grid) == 0 {
		return 0
	}
	var lapSum, lapSq, gradSum float64
	cnt := 0
	for y := 1; y < sharpnessGridSize-1; y++ {
		row := y * sharpnessGridSize
		for x := 1; x < sharpnessGridSize-1; x++ {
			c := grid[row+x]
			u := grid[row-sharpnessGridSize+x]
			d := grid[row+sharpnessGridSize+x]
			l := grid[row+x-1]
			r := grid[row+x+1]
			lap := 4*c - u - d - l - r
			lapSum += lap
			lapSq += lap * lap
			gradSum += math.Hypot(r-l, d-u)
			cnt++
		}
	}
	if cnt == 0 {
		return 0
	}
	fn := float64(cnt)
	lm := lapSum / fn
	lapVar := max(0.0, lapSq/fn-lm*lm)
	gradMean := gradSum / fn
	lapScore := clamp01(math.Log1p(lapVar) / math.Log1p(1200))
	gradScore := clamp01(gradMean / 24.0)
	return 0.65*lapScore + 0.35*gradScore
}

// resampleROI maps a local rectangle from luma onto a fixed size x size grid.
// Downsampling uses box averaging to avoid aliasing; upsampling uses bilinear interpolation.
func resampleROI(luma []float64, w, h int, roi image.Rectangle, size int) []float64 {
	roi = roi.Intersect(image.Rect(0, 0, w, h))
	rw, rh := roi.Dx(), roi.Dy()
	if rw < 2 || rh < 2 || size < 3 {
		return nil
	}
	out := make([]float64, size*size)
	scaleX := float64(rw) / float64(size)
	scaleY := float64(rh) / float64(size)

	if scaleX > 1.0 || scaleY > 1.0 {
		for dy := 0; dy < size; dy++ {
			sy0 := roi.Min.Y + int(float64(dy)*scaleY)
			sy1 := roi.Min.Y + int(math.Ceil(float64(dy+1)*scaleY))
			sy1 = min(roi.Max.Y, max(sy0+1, sy1))
			for dx := 0; dx < size; dx++ {
				sx0 := roi.Min.X + int(float64(dx)*scaleX)
				sx1 := roi.Min.X + int(math.Ceil(float64(dx+1)*scaleX))
				sx1 = min(roi.Max.X, max(sx0+1, sx1))
				var sum float64
				cnt := 0
				for sy := sy0; sy < sy1; sy++ {
					row := sy * w
					for sx := sx0; sx < sx1; sx++ {
						sum += luma[row+sx]
						cnt++
					}
				}
				out[dy*size+dx] = sum / float64(cnt)
			}
		}
		return out
	}

	for dy := 0; dy < size; dy++ {
		fy := float64(roi.Min.Y) + (float64(dy)+0.5)*scaleY - 0.5
		fy = max(float64(roi.Min.Y), min(float64(roi.Max.Y-1), fy))
		y0 := int(math.Floor(fy))
		y1 := min(roi.Max.Y-1, y0+1)
		wy := fy - float64(y0)
		for dx := 0; dx < size; dx++ {
			fx := float64(roi.Min.X) + (float64(dx)+0.5)*scaleX - 0.5
			fx = max(float64(roi.Min.X), min(float64(roi.Max.X-1), fx))
			x0 := int(math.Floor(fx))
			x1 := min(roi.Max.X-1, x0+1)
			wx := fx - float64(x0)

			v00 := luma[y0*w+x0]
			v10 := luma[y0*w+x1]
			v01 := luma[y1*w+x0]
			v11 := luma[y1*w+x1]
			top := v00 + (v10-v00)*wx
			bot := v01 + (v11-v01)*wx
			out[dy*size+dx] = top + (bot-top)*wy
		}
	}
	return out
}

func clamp01(v float64) float64 {
	return max(0.0, min(1.0, v))
}

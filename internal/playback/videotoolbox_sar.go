package playback

import (
	"fmt"
	"math"
	"math/big"
	"strings"
)

const (
	// minPlausibleVideoToolboxSAR and maxPlausibleVideoToolboxSAR match the
	// 1:4..4:1 plausibility range used by mediasample so corrupt container
	// metadata never injects an absurd pixel aspect ratio into the H.264 VUI.
	minPlausibleVideoToolboxSAR = 0.25
	maxPlausibleVideoToolboxSAR = 4.0

	// squarePixelSARTolerance leaves square-pixel sources (including common
	// rounded display ratios such as 2.39:1 on 1920x804) untouched so
	// h264_metadata runs only on genuinely anamorphic inputs.
	squarePixelSARTolerance = 0.01

	// maxH264SARComponent is the 16-bit unsigned range of H.264 VUI
	// Extended_SAR (sar_width and sar_height).
	maxH264SARComponent = 65535

	maxAspectRatioTermLen = 32
)

// videoToolboxH264SARBitstreamFilter returns an h264_metadata bitstream filter
// that restores the output sample aspect ratio for anamorphic h264_videotoolbox
// encodes. VideoToolbox omits the H.264 VUI SAR on macOS, so MPEG-TS segments
// carry no pixel aspect ratio and players stretch non-square-pixel video.
// Returns "" for square-pixel sources, unknown/unparseable aspect ratios, or
// implausible metadata.
func videoToolboxH264SARBitstreamFilter(opts TranscodeOpts) string {
	num, den, ok := videoToolboxH264OutputSAR(opts)
	if !ok {
		return ""
	}
	return fmt.Sprintf("h264_metadata=sample_aspect_ratio=%d/%d", num, den)
}

// appendVideoBitstreamFilter attaches filter to -bsf:v, merging into an
// existing -bsf:v option with a comma because FFmpeg honors only the last
// -bsf:v flag on a stream.
func appendVideoBitstreamFilter(args []string, filter string) []string {
	if filter == "" {
		return args
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-bsf:v" {
			if args[i+1] == "" {
				args[i+1] = filter
			} else {
				args[i+1] += "," + filter
			}
			return args
		}
	}
	return append(args, "-bsf:v", filter)
}

// videoToolboxH264OutputSAR derives the encoded stream's sample aspect ratio
// from the catalog display aspect ratio and the post-scale coded dimensions
// (DAR * outHeight / outWidth), reduced to H.264's 16-bit Extended_SAR bounds.
func videoToolboxH264OutputSAR(opts TranscodeOpts) (num, den int64, ok bool) {
	if opts.SourceVideoWidth <= 0 || opts.SourceVideoHeight <= 0 {
		return 0, 0, false
	}
	dar, ok := parseAspectRatioRational(opts.SourceVideoAspectRatio)
	if !ok {
		return 0, 0, false
	}
	sourceSAR := new(big.Rat).Mul(dar, big.NewRat(int64(opts.SourceVideoHeight), int64(opts.SourceVideoWidth)))
	sourceSARFloat, _ := sourceSAR.Float64()
	if !isPlausibleAnamorphicSAR(sourceSARFloat) {
		return 0, 0, false
	}

	outW, outH := opts.SourceVideoWidth, opts.SourceVideoHeight
	if targetHeight, scaled := scaleTargetHeight(opts.TargetResolution); scaled {
		outH = targetHeight
		outW = max(2, scaledEvenWidth(opts.SourceVideoWidth, opts.SourceVideoHeight, targetHeight))
	}

	outputSAR := new(big.Rat).Mul(dar, big.NewRat(int64(outH), int64(outW)))
	num, den, ok = reducePositiveRational(outputSAR, maxH264SARComponent)
	if !ok || num <= 0 || den <= 0 || num == den {
		return 0, 0, false
	}
	return num, den, true
}

func isPlausibleAnamorphicSAR(sar float64) bool {
	if math.IsNaN(sar) || math.IsInf(sar, 0) {
		return false
	}
	if sar < minPlausibleVideoToolboxSAR || sar > maxPlausibleVideoToolboxSAR {
		return false
	}
	return math.Abs(sar-1.0) > squarePixelSARTolerance
}

// parseAspectRatioRational parses a display aspect ratio such as "40:17",
// "16:9", or "2.35:1" into a positive exact rational.
func parseAspectRatioRational(raw string) (*big.Rat, bool) {
	a, b, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || strings.Contains(b, ":") {
		return nil, false
	}
	num, ok := parsePositiveDecimalRational(a)
	if !ok {
		return nil, false
	}
	den, ok := parsePositiveDecimalRational(b)
	if !ok {
		return nil, false
	}
	return new(big.Rat).Quo(num, den), true
}

func parsePositiveDecimalRational(raw string) (*big.Rat, bool) {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || len(s) > maxAspectRatioTermLen {
		return nil, false
	}
	dots := 0
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
			if dots > 1 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	if digits == 0 {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	return r, true
}

// reducePositiveRational approximates a positive rational with numerator and
// denominator bounded by maxVal using continued-fraction convergents and the
// best fitting semi-convergent (matching FFmpeg's av_reduce).
func reducePositiveRational(r *big.Rat, maxVal int64) (int64, int64, bool) {
	if r == nil || r.Sign() <= 0 || maxVal < 1 {
		return 0, 0, false
	}
	p := new(big.Int).Set(r.Num())
	q := new(big.Int).Set(r.Denom())
	limit := big.NewInt(maxVal)
	if p.Cmp(limit) <= 0 && q.Cmp(limit) <= 0 {
		return p.Int64(), q.Int64(), true
	}

	a0P, a0Q := big.NewInt(0), big.NewInt(1)
	a1P, a1Q := big.NewInt(1), big.NewInt(0)
	remP, remQ := new(big.Int).Set(p), new(big.Int).Set(q)
	quot := new(big.Int)

	for remQ.Sign() > 0 {
		nextRem := new(big.Int)
		quot.QuoRem(remP, remQ, nextRem)
		nextP := new(big.Int).Add(new(big.Int).Mul(quot, a1P), a0P)
		nextQ := new(big.Int).Add(new(big.Int).Mul(quot, a1Q), a0Q)
		if nextP.Cmp(limit) > 0 || nextQ.Cmp(limit) > 0 {
			k := new(big.Int).Set(quot)
			if a1P.Sign() > 0 {
				kp := new(big.Int).Quo(new(big.Int).Sub(limit, a0P), a1P)
				if kp.Cmp(k) < 0 {
					k = kp
				}
			}
			if a1Q.Sign() > 0 {
				kq := new(big.Int).Quo(new(big.Int).Sub(limit, a0Q), a1Q)
				if kq.Cmp(k) < 0 {
					k = kq
				}
			}
			bestP, bestQ := a1P, a1Q
			if k.Sign() > 0 {
				semiP := new(big.Int).Add(new(big.Int).Mul(k, a1P), a0P)
				semiQ := new(big.Int).Add(new(big.Int).Mul(k, a1Q), a0Q)
				if semiP.Sign() > 0 && semiQ.Sign() > 0 {
					if bestP.Sign() == 0 || bestQ.Sign() == 0 || rationalCloser(r, semiP, semiQ, bestP, bestQ) {
						bestP, bestQ = semiP, semiQ
					}
				}
			}
			if bestP.Sign() <= 0 || bestQ.Sign() <= 0 || bestP.Cmp(limit) > 0 || bestQ.Cmp(limit) > 0 {
				return 0, 0, false
			}
			return bestP.Int64(), bestQ.Int64(), true
		}
		a0P, a0Q = a1P, a1Q
		a1P, a1Q = nextP, nextQ
		remP, remQ = remQ, nextRem
	}
	if a1P.Sign() <= 0 || a1Q.Sign() <= 0 || a1P.Cmp(limit) > 0 || a1Q.Cmp(limit) > 0 {
		return 0, 0, false
	}
	return a1P.Int64(), a1Q.Int64(), true
}

func rationalCloser(target *big.Rat, p1, q1, p2, q2 *big.Int) bool {
	c1 := new(big.Rat).SetFrac(p1, q1)
	c2 := new(big.Rat).SetFrac(p2, q2)
	d1 := new(big.Rat).Sub(target, c1)
	d1.Abs(d1)
	d2 := new(big.Rat).Sub(target, c2)
	d2.Abs(d2)
	return d1.Cmp(d2) < 0
}

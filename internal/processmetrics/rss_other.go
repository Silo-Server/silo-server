//go:build !linux && !darwin

package processmetrics

import "os"

func captureStartWatermark() StartWatermark { return StartWatermark{captured: true} }

func maximumRSSWithStart(*os.ProcessState, StartWatermark) (float64, bool) { return 0, false }

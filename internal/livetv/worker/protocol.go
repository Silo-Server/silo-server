// Package worker carries one live rendition between the API that owns the
// source and a transcode node. Only transport packets cross the input boundary.
// The worker never receives a provider URL, source headers or a file path.
package worker

import (
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A batch fits the signed node protocol's 1 MiB body limit.
const BatchBytes = 5000 * livetv.TSPacketBytes

type StartRequest struct {
	IngestID   string
	Info       livetv.StreamInfo
	Plan       livetv.RenditionPlan
	Window     time.Duration
	AfterEpoch int64
	Gap        time.Duration
	Budget     int64
}

type Started struct {
	ID       string
	Decision livetv.Decision
	// HEVC says that the worker reads H.265 sources. One from before it could
	// starts a conversion of one all the same, and then calls the channel
	// unsupported, for which the API would mark it.
	HEVC bool
	// TooLarge says, in place of a job, that the worker is too small to convert
	// the channel (livetv.ErrTooLargeToConvert).
	TooLarge bool
}

// Progress accompanies the acknowledgement of each ordered batch, including
// empty heartbeats when the upstream is reconnecting.
type Progress struct {
	Ready        bool
	Epoch        int64
	Master       []byte
	Inventory    livetv.Inventory
	Stats        livetv.RenditionStats
	Usage        livetv.ScratchUsage
	Repeating    bool
	End          string
	Change       *livetv.StreamInfo `json:"Change,omitempty"`
	UnsafeReason string
	// MadeRoom is set beside TooSlow for livetv.ErrConversionMadeRoom.
	MadeRoom bool `json:"MadeRoom,omitempty"`
}

const (
	Changed     = "changed"
	Unsupported = "unsupported"
	Failed      = "failed"
	Full        = "full"
	Repeating   = "repeating"
	// TooSlow is a conversion the worker cannot do as fast as the channel
	// comes (livetv.ErrConversionTooSlow).
	TooSlow = "too_slow"
)

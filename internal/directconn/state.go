package directconn

import "context"

// DirectState answers playback questions about one device. Planning uses
// one snapshot taken after any path wait.
type DirectState interface {
	// Device returns the device's enrollment and the API host's live path for
	// it. A device without a live enrollment returns ok=false.
	Device(ctx context.Context, userID int, deviceID string) (DeviceDirect, bool, error)
	// AwaitDevice is Device for a request that asks for the direct transport.
	// When the device's own registration confirms a direct path to the API host
	// that the API host has not confirmed yet, it waits a short, bounded time
	// for that confirmation and reloads the enrollment after the wait.
	AwaitDevice(ctx context.Context, userID int, deviceID string) (DeviceDirect, bool, error)
	// PreparePathWait reads the enrollment once for concurrent replans.
	// Each caller can run the returned wait with its own context. A nil
	// result means no wait. This supplies no authority to choose a route.
	PreparePathWait(ctx context.Context, userID int, deviceID string) func(context.Context)
	// PathGeneration reports the API host's current path generation for the
	// device, or 0 when no live path exists.
	PathGeneration(userID int, deviceID string) uint64
	// PathObservation reports, in one observation, whether this replica's
	// engine is running and the device's path generation. A caller that needs
	// both must use it: PathGeneration alone answers 0 for "no engine here" and
	// for "engine here, no live path", and two separate calls can straddle an
	// engine stop or restart.
	PathObservation(userID int, deviceID string) (engineRunning bool, generation uint64)
	// Enrolled reports whether the device holds a live enrollment.
	Enrolled(ctx context.Context, userID int, deviceID string) (bool, error)
}

// DeviceDirect is one device's direct-connection state.
type DeviceDirect struct {
	Policy         string // "automatic" or "direct_only"
	APIReady       bool   // engine up and the API host's confirmation for the device is live
	ConnectionKey  string // "direct:" + HMAC of the peer's public IP, empty when unresolved
	PathGeneration uint64 // random per path, never 0 when APIReady
}

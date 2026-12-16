package taskmanager

import "context"

// DefaultTriggerValidator lets a task reject an outdated default before
// its timer consumes the cluster claim for a current firing.
type DefaultTriggerValidator interface {
	DefaultTriggerCurrent(ctx context.Context, fired TriggerConfig) (bool, error)
}

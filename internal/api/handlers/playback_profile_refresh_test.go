package handlers

import "context"

type countingSignalsNotifier struct{ calls int }

func (c *countingSignalsNotifier) NotifySignalsChanged(context.Context, int, string) { c.calls++ }

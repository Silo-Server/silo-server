package handlers

import (
	"context"
)

type recordingScopeNotifier struct {
	profiles []string
	accounts [][]int
}

func (n *recordingScopeNotifier) NotifySignalsChanged(_ context.Context, _ int, profileID string) {
	n.profiles = append(n.profiles, profileID)
}

func (n *recordingScopeNotifier) NotifyAccountsScopeChanged(_ context.Context, userIDs []int) {
	n.accounts = append(n.accounts, userIDs)
}

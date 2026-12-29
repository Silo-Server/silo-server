package access

import "context"

type contextKey string

const (
	scopeKey          contextKey = "access_scope"
	resolvedPolicyKey contextKey = "access_resolved_user_policy"
)

// SetScope stores a resolved access scope in context.
func SetScope(ctx context.Context, scope Scope) context.Context {
	return context.WithValue(ctx, scopeKey, scope)
}

// GetScope retrieves the resolved access scope from context.
func GetScope(ctx context.Context) (Scope, bool) {
	scope, ok := ctx.Value(scopeKey).(Scope)
	return scope, ok
}

// SetResolvedUserPolicy stores the request's resolved account policy in context.
func SetResolvedUserPolicy(ctx context.Context, policy ResolvedUserPolicy) context.Context {
	return context.WithValue(ctx, resolvedPolicyKey, policy)
}

// GetResolvedUserPolicy retrieves the request's resolved account policy for
// userID if viewer access resolution already loaded it on this request.
func GetResolvedUserPolicy(ctx context.Context, userID int) (EffectiveUserPolicy, bool) {
	resolved, ok := GetResolvedAccount(ctx, userID)
	return resolved.Policy, ok
}

// GetResolvedAccount is GetResolvedUserPolicy with the account facts the
// policy was resolved from.
func GetResolvedAccount(ctx context.Context, userID int) (ResolvedUserPolicy, bool) {
	resolved, ok := ctx.Value(resolvedPolicyKey).(ResolvedUserPolicy)
	if !ok || !resolved.Resolved || resolved.UserID != userID {
		return ResolvedUserPolicy{}, false
	}
	return resolved, true
}

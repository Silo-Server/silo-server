package auth

// Setup approvals: a device sign-in approved by a session a setup code opened
// or let in (docs/architecture/app-keys.md, "Setup codes during a rolling
// upgrade"). The request keeps status pending and records the approval in
// setup_approved_at beside the usual approval columns. A server that
// predates setup codes answers a pending request as still waiting (its poll
// knows no other way to read it), so only a server that ties the device to
// the approving session collects it. Every reader here treats a setup
// approval as approved.
//
// An older server may still approve the same request while it waits: it sets
// status approved and every approval column except approved_by_session_id and
// setup_approved_at, which it doesn't know. That later approval replaces the
// setup approval: the device collects it with the later approver's account,
// identity binding and key flag, and neither the tie nor the setup code's
// limits. Leaving the tie off is safe because the older server took the
// approval from a session it allows to approve, and it refuses a session a
// setup code opened: #6475, one release ahead of setup codes, makes an
// unknown session origin fail closed there.

// setupApprovalSQL matches a request holding a setup approval no device has
// collected yet.
const setupApprovalSQL = `(status = '` + DeviceLoginStatusPending + `' AND setup_approved_at IS NOT NULL)`

// uncollectedApprovalSQL matches a request holding any approval no device has
// collected yet: approved, or a setup approval.
const uncollectedApprovalSQL = `(status = '` + DeviceLoginStatusApproved + `' OR ` + setupApprovalSQL + `)`

// setupApproval reports that a setup code's session (or one it let in)
// approved the request and no device has collected it yet.
func (r *deviceLoginRecord) setupApproval() bool {
	return r.Status == DeviceLoginStatusPending && r.SetupApprovedAt != nil
}

// approved reports that the request holds an approval no device has
// collected yet: approved, or a setup approval.
func (r *deviceLoginRecord) approved() bool {
	return r.Status == DeviceLoginStatusApproved || r.setupApproval()
}

// collectedStatus is the status the approver's lookup reports: a setup
// approval reads as approved, so the phone shows the TV approved, not still
// waiting.
func (r *deviceLoginRecord) collectedStatus() string {
	if r.setupApproval() {
		return DeviceLoginStatusApproved
	}
	return r.Status
}

// approvalStatus is the status an approval writes: pending for a setup
// approval, which setup_approved_at then marks, approved otherwise.
func approvalStatus(setup bool) string {
	if setup {
		return DeviceLoginStatusPending
	}
	return DeviceLoginStatusApproved
}

// collectionTieSQL sets, on the session a device collects from request r, the
// tie to the approving session and the setup code's limits: both for a setup
// approval; neither when an older server's approval replaced one; the tie
// alone for any other approval.
const collectionTieSQL = `approved_by_session_id = CASE WHEN r.setup_approved_at IS NOT NULL AND r.status <> '` + DeviceLoginStatusPending + `'
			THEN NULL ELSE r.approved_by_session_id END,
		setup_code_limited = ` + `(r.status = '` + DeviceLoginStatusPending + `' AND r.setup_approved_at IS NOT NULL)`

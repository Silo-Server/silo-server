package activitylog

// WithoutDetails projects the frozen v1 audit wire shape.
func WithoutDetails(entry AuditEntry) AuditEntry {
	entry.Action, entry.TargetType, entry.TargetID, entry.Changes = "", "", "", nil
	return entry
}

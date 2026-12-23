package tasks

// Quiet servers still accept sign-ins, write logs and receive diagnostics.
// Keep their expiry and retention schedules, including the daily database
// sweeps for sessions, device sign-ins, OAuth flows and policy logs.
func (*RecheckExternalIdentitiesTask) KeepScheduledInQuietMode() bool { return true }
func (*AppKeyChallengeCleanupTask) KeepScheduledInQuietMode() bool    { return true }
func (*DatabaseMaintenanceTask) KeepScheduledInQuietMode() bool       { return true }
func (*ClientDiagnosticsCleanupTask) KeepScheduledInQuietMode() bool  { return true }
func (*OperationalLogCleanupTask) KeepScheduledInQuietMode() bool     { return true }
func (*SettingMutationsRetentionTask) KeepScheduledInQuietMode() bool { return true }
func (*SummarizeAPIUsageTask) KeepScheduledInQuietMode() bool         { return true }

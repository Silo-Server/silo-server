package models

import "time"

// InviteCode represents a row in the invite_codes table.
type InviteCode struct {
	ID        int
	Code      string
	Label     string
	MaxUses   int
	UseCount  int
	CreatedBy int
	Enabled   bool
	// AccessGroupID is the group an account created with the code joins; nil
	// is the server's default group.
	AccessGroupID *int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// CreateInviteCodeInput contains the fields required to create an invite code.
type CreateInviteCodeInput struct {
	Code          string // if empty, auto-generated
	Label         string
	MaxUses       int
	CreatedBy     int
	AccessGroupID *int64
}

// UpdateInviteCodeInput contains optional fields for updating an invite code.
type UpdateInviteCodeInput struct {
	Label         *string
	MaxUses       *int
	Enabled       *bool
	AccessGroupID Optional[int64]
}

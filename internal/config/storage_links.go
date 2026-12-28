package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// S3PublicSignedEndpointSettingKey is the S3 API address presigned links are
// signed for, when clients can't reach s3.public_endpoint.
const S3PublicSignedEndpointSettingKey = "s3.public_signed_endpoint"

const (
	s3TimedLinkTTLSettingKey  = "s3.public_token_ttl"
	s3SignedLinkTTLSettingKey = "s3.metadata_presign_expiry"
)

// minStorageLinkLifetime is the shortest lifetime an administrator can give
// artwork links. A resolved link is reused for up to 5 minutes before a page
// receives it, and the page still has to load its images after that.
const minStorageLinkLifetime = 15 * time.Minute

// CheckStorageLinkLifetimes refuses a change that would make artwork links
// expire too soon. before and after are effective settings. A short value
// already in effect passes, so it blocks neither a save of other settings nor
// a start with the environment variable that set it.
func CheckStorageLinkLifetimes(before, after map[string]string) error {
	if value := after[s3TimedLinkTTLSettingKey]; value != before[s3TimedLinkTTLSettingKey] {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds < int64(minStorageLinkLifetime/time.Second) {
			return fmt.Errorf("%s must be at least %d seconds", s3TimedLinkTTLSettingKey, int64(minStorageLinkLifetime/time.Second))
		}
	}
	if value := after[s3SignedLinkTTLSettingKey]; value != before[s3SignedLinkTTLSettingKey] {
		expiry, err := parseDuration(value)
		if err != nil || expiry < minStorageLinkLifetime {
			return fmt.Errorf("%s must be at least %d minutes", s3SignedLinkTTLSettingKey, int64(minStorageLinkLifetime/time.Minute))
		}
	}
	return nil
}

// PlanLegacyStorageFold moves the s3.operational_* rows of older builds into
// the s3.public_* and s3.private_* keys they still fill, and empties them. The
// effective settings stay the same, and a field cleared afterwards stays
// clear. It returns nil when no legacy row holds a value.
func PlanLegacyStorageFold(stored map[string]string) map[string]string {
	writes := map[string]string{}
	for _, fallback := range legacyAdminSettingFallbacks {
		value := stored[fallback.legacy]
		if value == "" || !strings.HasPrefix(fallback.legacy, "s3.operational_") {
			continue
		}
		if stored[fallback.canonical] == "" {
			writes[fallback.canonical] = value
		}
		writes[fallback.legacy] = ""
	}
	if len(writes) == 0 {
		return nil
	}
	return writes
}

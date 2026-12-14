package handlers

// jellyfinBadge applies the same grant and compatibility rules to live
// sessions as the history and insights readers.
func jellyfinBadge(clientName, userAgent string) bool {
	return isJellyfinEcosystemClient(clientName, userAgent)
}

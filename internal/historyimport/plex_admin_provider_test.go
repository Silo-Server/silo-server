package historyimport

func newUnthrottledPlexClient() *PlexClient {
	client := NewPlexClient()
	client.limiter = nil
	return client
}

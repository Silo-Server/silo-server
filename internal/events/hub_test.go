package events

import (
	"context"
	"testing"
)

// TestHubTellsAWatchingSubscriberOfADroppedEnvelope pins the one thing a
// slow subscriber can learn about what it lost. A subscriber's buffer holds
// 64 envelopes and the hub drops the rest without blocking. A subscriber
// that watches a channel is signaled when an envelope on that channel was
// dropped for it: once, however many were dropped, until it takes the
// signal. It is not signaled for a drop on a channel it does not watch,
// nor once it has room again.
func TestHubTellsAWatchingSubscriberOfADroppedEnvelope(t *testing.T) {
	hub := NewHub("server", nil)
	envelopes, dropped, unsubscribe := hub.SubscribeNotifyDrops(ChannelTV)
	defer unsubscribe()
	_, stopPlain := hub.Subscribe()
	defer stopPlain()
	publish := func(channel EventChannel) {
		t.Helper()
		if err := hub.Publish(context.Background(), Envelope{Channel: channel, Event: "e"}); err != nil {
			t.Fatal(err)
		}
	}
	signaled := func() bool {
		select {
		case <-dropped:
			return true
		default:
			return false
		}
	}

	for range cap(envelopes) {
		publish(ChannelTV)
	}
	if signaled() || hub.Dropped(ChannelTV) != 0 {
		t.Fatal("a full buffer that lost nothing was reported as a drop")
	}
	publish(ChannelCatalog)
	if signaled() {
		t.Fatal("a drop on a channel the subscriber does not watch was signaled")
	}
	publish(ChannelTV)
	publish(ChannelTV)
	// Both subscribers lost both envelopes.
	if got := hub.Dropped(ChannelTV); got != 4 {
		t.Fatalf("the hub counts %d dropped tv envelopes, want 4", got)
	}
	if !signaled() || signaled() {
		t.Fatal("two dropped envelopes on the watched channel were not signaled exactly once")
	}
	for range cap(envelopes) {
		<-envelopes
	}
	publish(ChannelTV)
	if signaled() {
		t.Fatal("an envelope that was delivered was signaled as dropped")
	}
	if env := <-envelopes; env.Channel != ChannelTV {
		t.Fatalf("delivered %+v", env)
	}
}

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// `silo stream-keys rotate` begins a rotation: the new key is published and
// the current one keeps signing; asked again while it is pending, it reports
// the pending key. `-now` replaces every key with one that signs at once.
// A deployment without keys is told why there is nothing to rotate.
func TestStreamKeysCommandRotatesAndReplaces(t *testing.T) {
	for _, args := range [][]string{nil, {"spin"}, {"rotate", "extra"}, {"rotate", "-later"}} {
		if _, err := parseStreamKeysCommand(args); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Fatalf("parse %v = %v, want the usage", args, err)
		}
	}
	cmd, err := parseStreamKeysCommand([]string{"rotate", "-now", "-env", "/etc/silo.env"})
	if err != nil || !cmd.now || cmd.envFile != "/etc/silo.env" {
		t.Fatalf("parse = %+v, %v", cmd, err)
	}

	ctx := t.Context()
	store := &signingStore{}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var out strings.Builder
	if err := rotateStreamKeys(ctx, store, streamKeysCommand{}, now, &out); err == nil || !strings.Contains(err.Error(), "no stream signing keys yet") {
		t.Fatalf("rotate without keys = %v", err)
	}
	first, err := auth.EnsureStreamSigningKeys(ctx, store, now)
	if err != nil {
		t.Fatal(err)
	}
	oldKID, _, _ := first.Signing()

	if err := rotateStreamKeys(ctx, store, streamKeysCommand{}, now, &out); err != nil || !strings.HasPrefix(out.String(), "Published st1-") {
		t.Fatalf("rotate = %v, %q", err, out.String())
	}
	keys, err := auth.LoadStreamSigningKeys(ctx, store)
	if kid, _, _ := keys.Signing(); err != nil || kid != oldKID || len(keys.Keys()) != 2 {
		t.Fatalf("after rotate: signing %q, %d keys, %v; want the old key signing beside the published one", kid, len(keys.Keys()), err)
	}
	out.Reset()
	if err := rotateStreamKeys(ctx, store, streamKeysCommand{}, now.Add(time.Minute), &out); err != nil || !strings.Contains(out.String(), "already under way") {
		t.Fatalf("rotate again = %v, %q", err, out.String())
	}

	out.Reset()
	if err := rotateStreamKeys(ctx, store, streamKeysCommand{now: true}, now.Add(2*time.Minute), &out); err != nil || !strings.HasPrefix(out.String(), "Replaced every stream signing key") {
		t.Fatalf("rotate -now = %v, %q", err, out.String())
	}
	keys, err = auth.LoadStreamSigningKeys(ctx, store)
	if kid, _, _ := keys.Signing(); err != nil || kid == oldKID || len(keys.Keys()) != 1 {
		t.Fatalf("after rotate -now: signing %q, %d keys, %v", kid, len(keys.Keys()), err)
	}
	if _, err := keys.Public().Lookup(oldKID, now); err == nil {
		t.Fatal("the replaced key is still accepted")
	}
}

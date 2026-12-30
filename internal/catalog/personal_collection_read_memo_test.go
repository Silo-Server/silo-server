package catalog

import (
	"testing"
	"time"
)

func TestPersonalCollectionReadMemo(t *testing.T) {
	var memo personalCollectionReadMemo[int]
	key := personalCollectionReadKey{userID: 1, collectionID: "c", accessKey: "a"}
	now := time.Now()

	if _, ok := memo.get(key, 1, now); ok {
		t.Fatal("an empty memo remembered a value")
	}
	memo.put(key, 1, 7, now)
	if got, ok := memo.get(key, 1, now.Add(personalCollectionReadMemoTTL-time.Second)); !ok || got != 7 {
		t.Fatalf("get = %d, %v; want 7, true", got, ok)
	}
	if _, ok := memo.get(key, 2, now); ok {
		t.Fatal("a value was served for another revision")
	}
	if _, ok := memo.get(personalCollectionReadKey{userID: 1, collectionID: "c", accessKey: "b"}, 1, now); ok {
		t.Fatal("a value was served for another viewer access")
	}
	if _, ok := memo.get(key, 1, now.Add(personalCollectionReadMemoTTL)); ok {
		t.Fatal("an expired value was served")
	}
}

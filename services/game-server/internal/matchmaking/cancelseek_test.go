package matchmaking

import (
	"context"
	"testing"
)

// #105: the match names each player's seek, and a cancelled seek never pairs.

func TestMatchCarriesBothSeekIDs(t *testing.T) {
	m, _, _ := newTestMatchmaker(t, true)
	ctx := context.Background()
	if _, matched, err := m.Seek(ctx, seeker("s1", "alice")); err != nil || matched {
		t.Fatalf("first seek: matched=%v err=%v", matched, err)
	}
	match, matched, err := m.Seek(ctx, seeker("s2", "bob"))
	if err != nil || !matched {
		t.Fatalf("second seek: matched=%v err=%v", matched, err)
	}
	if match.SeekIDs["alice"] != "s1" || match.SeekIDs["bob"] != "s2" || len(match.SeekIDs) != 2 {
		t.Fatalf("SeekIDs = %v, want alice:s1 bob:s2", match.SeekIDs)
	}
}

func TestCancelledSeekNeverPairs(t *testing.T) {
	m, pool, _ := newTestMatchmaker(t, true)
	ctx := context.Background()
	if _, _, err := m.Seek(ctx, seeker("s1", "alice")); err != nil {
		t.Fatal(err)
	}
	if err := m.CancelSeek(ctx, "blitz-5+3", "s1"); err != nil {
		t.Fatalf("CancelSeek: %v", err)
	}
	pool.mu.Lock()
	n := len(pool.waiting)
	pool.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d seekers left after CancelSeek, want 0", n)
	}
	if _, matched, err := m.Seek(ctx, seeker("s2", "bob")); err != nil || matched {
		t.Fatalf("bob paired with a cancelled seek: matched=%v err=%v", matched, err)
	}
	// Cancelling a seek that is already gone is not an error.
	if err := m.CancelSeek(ctx, "blitz-5+3", "s1"); err != nil {
		t.Fatalf("second CancelSeek: %v", err)
	}
}

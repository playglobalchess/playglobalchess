package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

type leaseMaker func(t *testing.T) game.LeaseStore

func memLease(t *testing.T) game.LeaseStore { return game.NewMemStore() }

func dynLease(t *testing.T) game.LeaseStore {
	s, _ := newTestStore(t)
	return s
}

const cl = "c1"

// renewal builds a renewal of the lease the store holds after seeding, at t2.
func renewal(inc int64, nonce string, t2 int64) game.Renewal {
	return game.Renewal{Cluster: cl, ExpectIncarnation: inc, ExpectNonce: nonce,
		Incarnation: inc, Nonce: nonce, RenewedMs: t2, NodeID: "n1"}
}

// hNonce is the nonce of the lease after seedClaimed.
const hNonce = "h1"

// seedClaimed seeds the lease at 500 and claims it at 1000 (incarnation 1,
// nonce hNonce, node n1, no gap): the state a started node holds. The seed
// nonce itself can never be renewed (Renewal.Validate).
func seedClaimed(t *testing.T, s game.LeaseStore) {
	t.Helper()
	ctx := context.Background()
	if err := s.SeedLease(ctx, cl, "n0", 500); err != nil {
		t.Fatal(err)
	}
	claim := game.Renewal{Cluster: cl, ExpectIncarnation: 0, ExpectNonce: game.SeedNonce,
		Incarnation: 1, Nonce: hNonce, RenewedMs: 1000, NodeID: "n1"}
	if err := s.Renew(ctx, claim); err != nil {
		t.Fatal(err)
	}
}

func withGap(r game.Renewal, start int64, suspect bool) game.Renewal {
	r.Gap = &game.Gap{StartMs: start, EndMs: r.RenewedMs, Suspect: suspect}
	return r
}

func mustLease(t *testing.T, s game.LeaseStore) game.Lease {
	t.Helper()
	l, found, err := s.ReadLease(context.Background(), cl)
	if err != nil || !found {
		t.Fatalf("ReadLease = %+v, found %v, err %v", l, found, err)
	}
	return l
}

func mustGaps(t *testing.T, s game.LeaseStore) []game.Gap {
	t.Helper()
	g, err := s.ReadGaps(context.Background(), cl)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func runLeaseContract(t *testing.T, mk leaseMaker) {
	ctx := context.Background()

	t.Run("no lease: nothing to read, renew or enable", func(t *testing.T) {
		s := mk(t)
		if _, found, err := s.ReadLease(ctx, cl); err != nil || found {
			t.Fatalf("ReadLease on empty = found %v, err %v", found, err)
		}
		if g := mustGaps(t, s); len(g) != 0 {
			t.Fatalf("gaps on empty = %v", g)
		}
		if err := s.Renew(ctx, renewal(1, hNonce, 1000)); !errors.Is(err, game.ErrLeaseCondition) {
			t.Fatalf("Renew with no lease = %v, want ErrLeaseCondition", err)
		}
		if err := s.SetLeaseEnabled(ctx, cl, 5); !errors.Is(err, game.ErrNoLease) {
			t.Fatalf("SetLeaseEnabled with no lease = %v, want ErrNoLease", err)
		}
		if _, found, _ := s.ReadLease(ctx, cl); found {
			t.Fatal("a failed enable created a lease")
		}
	})

	t.Run("seed stores incarnation 0 once", func(t *testing.T) {
		s := mk(t)
		if err := s.SeedLease(ctx, cl, "n0", 1000); err != nil {
			t.Fatal(err)
		}
		want := game.Lease{Incarnation: 0, Nonce: game.SeedNonce, RenewedMs: 1000, EnabledAtMs: 0, NodeID: "n0"}
		if got := mustLease(t, s); got != want {
			t.Fatalf("seeded lease = %+v, want %+v", got, want)
		}
		if err := s.SeedLease(ctx, cl, "n9", 9999); !errors.Is(err, game.ErrLeaseExists) {
			t.Fatalf("second seed = %v, want ErrLeaseExists", err)
		}
		if got := mustLease(t, s); got != want {
			t.Fatalf("a refused seed changed the lease: %+v", got)
		}
	})

	t.Run("a renewal advances renewed_ms and keeps enabled_at_ms", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		if err := s.SetLeaseEnabled(ctx, cl, 555); err != nil {
			t.Fatal(err)
		}
		if err := s.Renew(ctx, renewal(1, hNonce, 1500)); err != nil {
			t.Fatal(err)
		}
		got := mustLease(t, s)
		if got.RenewedMs != 1500 || got.EnabledAtMs != 555 || got.NodeID != "n1" {
			t.Fatalf("after renewal = %+v", got)
		}
		if err := s.SetLeaseEnabled(ctx, cl, 0); err != nil {
			t.Fatal(err)
		}
		if got := mustLease(t, s); got.EnabledAtMs != 0 || got.RenewedMs != 1500 {
			t.Fatalf("after switching off = %+v", got)
		}
	})

	t.Run("a condition that fails writes nothing, gap included", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		before := mustLease(t, s)
		bad := map[string]game.Renewal{
			"wrong nonce":       withGap(renewal(0, "other", 2000), 1200, false),
			"wrong incarnation": withGap(renewal(3, hNonce, 2000), 1200, false),
			"not newer":         withGap(renewal(1, hNonce, 1000), 900, false),
			"older":             withGap(renewal(1, hNonce, 800), 700, false),
		}
		for name, r := range bad {
			if name == "not newer" || name == "older" {
				r.Gap.StartMs = 1 // keeps the gap valid (start < end)
			}
			if err := s.Renew(ctx, r); !errors.Is(err, game.ErrLeaseCondition) {
				t.Fatalf("%s: Renew = %v, want ErrLeaseCondition", name, err)
			}
			if got := mustLease(t, s); got != before {
				t.Fatalf("%s: the lease changed: %+v", name, got)
			}
			if g := mustGaps(t, s); len(g) != 0 {
				t.Fatalf("%s: a gap was written with a failed lease write: %v", name, g)
			}
		}
	})

	t.Run("a gap commits with its lease and keeps its flags", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		if err := s.Renew(ctx, withGap(renewal(1, hNonce, 3000), 1500, true)); err != nil {
			t.Fatal(err)
		}
		g := mustGaps(t, s)
		want := game.Gap{StartMs: 1500, EndMs: 3000, Suspect: true, Incarnation: 1, NodeID: "n1"}
		if len(g) != 1 || g[0] != want {
			t.Fatalf("gaps = %+v, want [%+v]", g, want)
		}
		if got := mustLease(t, s); got.RenewedMs != 3000 {
			t.Fatalf("lease = %+v", got)
		}
	})

	t.Run("a retry with the same start extends one gap", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		if err := s.Renew(ctx, withGap(renewal(1, hNonce, 2000), 1500, false)); err != nil {
			t.Fatal(err)
		}
		if err := s.Renew(ctx, withGap(renewal(1, hNonce, 2600), 1500, false)); err != nil {
			t.Fatal(err)
		}
		g := mustGaps(t, s)
		if len(g) != 1 || g[0].StartMs != 1500 || g[0].EndMs != 2600 {
			t.Fatalf("gaps = %+v, want one gap [1500,2600)", g)
		}
	})

	t.Run("a claim takes the lease and the old holder is refused", func(t *testing.T) {
		s := mk(t)
		s.SeedLease(ctx, cl, "n0", 1000)
		claim := game.Renewal{Cluster: cl, ExpectIncarnation: 0, ExpectNonce: game.SeedNonce,
			Incarnation: 1, Nonce: "new", RenewedMs: 4000, NodeID: "n2",
			Gap: &game.Gap{StartMs: 1000, EndMs: 4000}}
		if err := s.Renew(ctx, claim); err != nil {
			t.Fatal(err)
		}
		got := mustLease(t, s)
		if got.Incarnation != 1 || got.Nonce != "new" || got.NodeID != "n2" || got.RenewedMs != 4000 {
			t.Fatalf("after claim = %+v", got)
		}
		if g := mustGaps(t, s); len(g) != 1 || g[0].Incarnation != 1 || g[0].NodeID != "n2" {
			t.Fatalf("claim gap = %+v", g)
		}
		if err := s.Renew(ctx, renewal(0, "old", 4500)); !errors.Is(err, game.ErrLeaseCondition) {
			t.Fatalf("the superseded holder's renewal = %v, want ErrLeaseCondition", err)
		}
		if err := s.Renew(ctx, claim); !errors.Is(err, game.ErrLeaseCondition) {
			t.Fatalf("the same claim again = %v, want ErrLeaseCondition", err)
		}
		if err := s.Renew(ctx, renewal(1, "new", 4500)); err != nil {
			t.Fatalf("the new holder's renewal: %v", err)
		}
	})

	t.Run("the seed lease cannot be renewed, only claimed", func(t *testing.T) {
		s := mk(t)
		s.SeedLease(ctx, cl, "n0", 1000)
		if err := s.Renew(ctx, game.Renewal{Cluster: cl, ExpectNonce: game.SeedNonce, Nonce: game.SeedNonce,
			RenewedMs: 2000, NodeID: "n1"}); err == nil || errors.Is(err, game.ErrLeaseCondition) {
			t.Fatalf("renewing the seed nonce = %v, want a validation error", err)
		}
		if got := mustLease(t, s); got.RenewedMs != 1000 {
			t.Fatalf("a refused renewal moved the lease: %+v", got)
		}
	})

	t.Run("a retry of a renewal that already committed is a condition failure the caller reads back", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		r := renewal(1, hNonce, 2000)
		if err := s.Renew(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := s.Renew(ctx, r); !errors.Is(err, game.ErrLeaseCondition) {
			t.Fatalf("replayed renewal = %v, want ErrLeaseCondition", err)
		}
		if got := mustLease(t, s); got.Nonce != hNonce || got.RenewedMs != 2000 {
			t.Fatalf("read-back = %+v: own nonce at own time is how the caller sees its attempt landed", got)
		}
	})

	t.Run("gaps with no lease read as empty and non-nil", func(t *testing.T) {
		s := mk(t)
		if g, err := s.ReadGaps(ctx, cl); err != nil || g == nil || len(g) != 0 {
			t.Fatalf("ReadGaps = %#v, %v; want empty non-nil", g, err)
		}
	})

	t.Run("gaps come back ordered across pages", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		last := int64(1000)
		for i := 0; i < 25; i++ {
			end := last + 100 + int64(i)
			if err := s.Renew(ctx, withGap(renewal(1, hNonce, end), last, i%7 == 0)); err != nil {
				t.Fatal(err)
			}
			last = end
		}
		g := mustGaps(t, s)
		if len(g) != 25 {
			t.Fatalf("%d gaps, want 25", len(g))
		}
		for i := 1; i < len(g); i++ {
			if g[i-1].StartMs >= g[i].StartMs {
				t.Fatalf("gaps not ascending at %d: %+v then %+v", i, g[i-1], g[i])
			}
		}
		if !g[0].Suspect || g[1].Suspect {
			t.Fatalf("suspect flags lost: %+v %+v", g[0], g[1])
		}
	})

	t.Run("clusters are separate", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		if err := s.SeedLease(ctx, "c2", "n0", 2000); err != nil {
			t.Fatalf("seeding a second cluster: %v", err)
		}
		if err := s.Renew(ctx, withGap(renewal(1, hNonce, 3000), 1500, false)); err != nil {
			t.Fatal(err)
		}
		other, _, _ := s.ReadLease(ctx, "c2")
		og, _ := s.ReadGaps(ctx, "c2")
		if other.RenewedMs != 2000 || len(og) != 0 {
			t.Fatalf("cluster c2 changed: %+v %v", other, og)
		}
	})

	t.Run("a renewal no correct caller sends is refused before any write", func(t *testing.T) {
		s := mk(t)
		seedClaimed(t, s)
		before := mustLease(t, s)
		bad := map[string]game.Renewal{
			"gap ends before the lease": {Cluster: cl, ExpectNonce: game.SeedNonce, Nonce: game.SeedNonce, RenewedMs: 3000, NodeID: "n", Gap: &game.Gap{StartMs: 1500, EndMs: 2999}},
			"empty gap":                 withGap(renewal(1, hNonce, 3000), 3000, false),
			"incarnation jumps by two":  {Cluster: cl, ExpectNonce: game.SeedNonce, Incarnation: 2, Nonce: "x", RenewedMs: 3000, NodeID: "n"},
			"claim keeps the nonce":     {Cluster: cl, ExpectNonce: game.SeedNonce, Incarnation: 1, Nonce: game.SeedNonce, RenewedMs: 3000, NodeID: "n"},
			"no node":                   {Cluster: cl, ExpectNonce: game.SeedNonce, Nonce: game.SeedNonce, RenewedMs: 3000},
			"no cluster":                {ExpectNonce: game.SeedNonce, Nonce: game.SeedNonce, RenewedMs: 3000, NodeID: "n"},
		}
		for name, r := range bad {
			err := s.Renew(ctx, r)
			if err == nil || errors.Is(err, game.ErrLeaseCondition) {
				t.Fatalf("%s: Renew = %v, want a validation error", name, err)
			}
		}
		if got := mustLease(t, s); got != before || len(mustGaps(t, s)) != 0 {
			t.Fatal("a refused renewal wrote something")
		}
	})
}

func TestLeaseContractMemStore(t *testing.T) { runLeaseContract(t, memLease) }
func TestLeaseContractDynamoStore(t *testing.T) {
	var fakes []*fakeDynamo
	runLeaseContract(t, func(t *testing.T) game.LeaseStore {
		s, f := newTestStore(t)
		fakes = append(fakes, f)
		return s
	})
	for _, f := range fakes {
		if f.inconsistentQueries != 0 {
			t.Fatalf("%d lease or gap queries were not strongly consistent", f.inconsistentQueries)
		}
	}
}

// Lease and gap items live in the event table but are not game streams. A
// reader of events must never take them for one (GS-9 section 4, Items).
func TestLeaseItemsAreNotGameStreams(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	seedClaimed(t, s)
	if err := s.Renew(ctx, withGap(renewal(1, hNonce, 3000), 1500, false)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{game.LeaseStreamID(cl), game.GapStreamID(cl)} {
		if evs, err := s.Load(ctx, id); err == nil && len(evs) > 0 {
			t.Fatalf("Load(%q) returned %d events from a non-game stream", id, len(evs))
		}
	}
}

// A DynamoDB error that is not a failed condition is not ErrLeaseCondition: the
// caller must read the lease back, because the write may have committed.
func TestRenewOtherErrorIsNotACondition(t *testing.T) {
	s, f := newTestStore(t)
	s.SeedLease(context.Background(), cl, "n0", 1000)
	s.db = failTx{DynamoAPI: f}
	err := s.Renew(context.Background(), renewal(1, hNonce, 2000))
	if err == nil || errors.Is(err, game.ErrLeaseCondition) {
		t.Fatalf("Renew on a transport error = %v", err)
	}
}

type failTx struct{ DynamoAPI }

func (failTx) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, fmt.Errorf("fault: timeout")
}

// A gap already stored at the same start that ends at or after the new one is
// not replaced, and the lease does not move with it. Renew cannot reach this
// state on its own, so the test plants the gap with a raw PutItem.
func runGapGuard(t *testing.T, db DynamoAPI, s *Store) {
	ctx := context.Background()
	seedClaimed(t, s)
	if _, err := db.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(tableName), Item: map[string]ddbtypes.AttributeValue{
		"stream_id": str(game.GapStreamID(cl)), "seq": num(1500), "end_ms": num(9000),
		"suspect": &ddbtypes.AttributeValueMemberBOOL{Value: false}, "incarnation": num(1), "node_id": str("n1"),
	}}); err != nil {
		t.Fatal(err)
	}
	err := s.Renew(ctx, withGap(renewal(1, hNonce, 2000), 1500, false))
	if !errors.Is(err, game.ErrLeaseCondition) {
		t.Fatalf("Renew = %v, want ErrLeaseCondition", err)
	}
	if got := mustLease(t, s); got.RenewedMs != 1000 {
		t.Fatalf("a refused gap still moved the lease to %d", got.RenewedMs)
	}
	if g := mustGaps(t, s); len(g) != 1 || g[0].EndMs != 9000 {
		t.Fatalf("the stored gap was replaced: %+v", g)
	}
}

func TestGapGuardFake(t *testing.T) {
	s, f := newTestStore(t)
	runGapGuard(t, f, s)
}

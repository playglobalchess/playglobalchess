package store

import (
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// GS-9 step 3a gate. The Rust codec's Termination enum stops at 0x0A, so the
// real store cannot persist GameEnded{ABORT_OUTAGE 0x0B} until the ADR-20 codec
// bump (GS-9 step 4). With the switch on that would leave a voided game that
// can never end. This test pins the fact; when step 4 lands it must be flipped
// to assert success, and step 5 (switch on) must not ship before that.
func TestTheCodecCannotYetEncodeAbortOutage(t *testing.T) {
	enc := func(term game.Termination) error {
		_, err := codec.EncodeEvent(codec.EventHeader{StreamID: "game/x", Seq: 1, SchemaVer: currentEncodingVersion, TS: 1},
			game.Event{Type: game.EvGameEnded, GameEnded: &game.GameEnded{
				ResultVector: []game.Result{game.ResultDraw, game.ResultDraw}, Termination: term}})
		return err
	}
	if err := enc(game.TermAbort); err != nil {
		t.Fatalf("ABORT must encode: %v", err)
	}
	if err := enc(game.TermAbortOutage); err == nil {
		t.Fatal("the codec now encodes 0x0B: flip this test, and check step 5's prerequisite is met")
	}
}

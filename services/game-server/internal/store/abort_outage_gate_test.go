package store

import (
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// GS-9 step 4 (ADR-20). The v1.4 codec carries termination 0x0B, so the real
// store can persist GameEnded{ABORT_OUTAGE}: the voided game's ending is
// storable and reloads unchanged. Before v1.4 this test pinned the refusal.
func TestTheCodecEncodesAndReloadsAbortOutage(t *testing.T) {
	hdr := codec.EventHeader{StreamID: "game/x", Seq: 1, SchemaVer: currentEncodingVersion, TS: 1}
	ev := game.Event{Type: game.EvGameEnded, GameEnded: &game.GameEnded{
		ResultVector: []game.Result{game.ResultDraw, game.ResultDraw}, Termination: game.TermAbortOutage}}
	b, err := codec.EncodeEvent(hdr, ev)
	if err != nil {
		t.Fatalf("ABORT_OUTAGE must encode: %v", err)
	}
	_, got, err := codec.DecodeEvent(b)
	if err != nil {
		t.Fatalf("ABORT_OUTAGE must decode: %v", err)
	}
	if got.Type != game.EvGameEnded || got.GameEnded.Termination != game.TermAbortOutage {
		t.Fatalf("reloaded %+v, want GameEnded{ABORT_OUTAGE}", got)
	}
	// An unknown termination is still refused.
	ev.GameEnded.Termination = 0x0C
	if _, err := codec.EncodeEvent(hdr, ev); err == nil {
		t.Fatal("termination 0x0C must be refused")
	}
}

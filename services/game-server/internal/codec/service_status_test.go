package codec

import "testing"

// v1.4 (ADR-20) SERVICE_STATUS on the Go seam: the writer does no invariant
// check of its own, so these pin that the Rust codec refuses the bad shape and
// that the Go reader is strict and keeps both fields.

func TestServiceStatusUnpausedWithSinceIsRefused(t *testing.T) {
	_, err := EncodeServer(ServerMsg{Type: SMServiceStatus, ServiceStatus: &ServiceStatusPayload{Paused: false, SinceMs: 7}})
	if err == nil {
		t.Fatal("paused=false with since_ms=7 must not encode")
	}
	if err == ErrBadIntermediate {
		t.Fatalf("must be the codec's refusal, not a bad intermediate: %v", err)
	}
}

func TestServiceStatusIntermediateKeepsBothFields(t *testing.T) {
	for _, p := range []ServiceStatusPayload{{Paused: true, SinceMs: 1_728_000_000_250}, {Paused: true, SinceMs: 1<<64 - 1}, {}} {
		b, err := marshalServerIntermediate(ServerMsg{Type: SMServiceStatus, ServiceStatus: &p})
		if err != nil {
			t.Fatal(err)
		}
		m, err := unmarshalServerIntermediate(b)
		if err != nil {
			t.Fatal(err)
		}
		if m.Type != SMServiceStatus || m.ServiceStatus == nil || *m.ServiceStatus != p {
			t.Fatalf("got %+v, want %+v", m.ServiceStatus, p)
		}
	}
}

func TestServiceStatusIntermediateIsStrict(t *testing.T) {
	v := byte(SMServiceStatus)
	for name, b := range map[string][]byte{
		"bool byte 2":     {v, 0x02, 0x00},
		"truncated since": {v, 0x01, 0x80},
		"no fields":       {v},
		"trailing byte":   {v, 0x01, 0x05, 0x00},
	} {
		if _, err := unmarshalServerIntermediate(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

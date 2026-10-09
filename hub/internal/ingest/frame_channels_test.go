package ingest

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/mike-at-base/equipment_monitor/hub/internal/tracker"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// EmTelemetryTransport 0.2.0 sends over four UDP channels, each from its own
// local port with its own frameSeq. Interleaved, they must not read as lost
// frames -- and a real loss on one channel must still be reported.
func TestFrameSeqIsPerChannel(t *testing.T) {
	var logs bytes.Buffer
	svc := New(0, map[Key]*tracker.EM{}, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	senders := map[string]*frameSender{}

	ports := []string{"192.168.0.1:4001", "192.168.0.1:4002", "192.168.0.1:4003", "192.168.0.1:4004"}
	for seq := uint32(1); seq <= 5; seq++ {
		for _, from := range ports {
			svc.frameDiagnostics(&wire.Frame{Sender: "MOD3-PLC1", Seq: seq}, from, senders)
		}
	}
	if strings.Contains(logs.String(), "missed v7 frames") {
		t.Fatalf("interleaved channels reported as lost frames:\n%s", logs.String())
	}

	svc.frameDiagnostics(&wire.Frame{Sender: "MOD3-PLC1", Seq: 8}, ports[2], senders)
	if n := strings.Count(logs.String(), "missed v7 frames"); n != 1 || !strings.Contains(logs.String(), "frames=2") {
		t.Fatalf("a 2-frame loss on one channel: %d warnings\n%s", n, logs.String())
	}
}

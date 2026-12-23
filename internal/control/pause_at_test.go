package control

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestPauseReturnsPausedAtRFC3339Nano(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 30, 45, 123456789, time.UTC)
	ctrl := &stubController{
		snapshot: newEmptyTestSnapshot(now),
		pausedAt: now,
	}
	tok := loadTestAPIToken(t)
	srv, _ := startTestServer(t, ctrl, tok, false)
	tcpAddr := srv.TCPAddr()

	resp, body := doTCPRequest(t, tcpAddr, http.MethodPost, "/pause", tcpAddr, tok.Value(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /pause status = %d, want 200; body = %s", resp.StatusCode, body)
	}

	var payload struct {
		Paused   bool   `json:"paused"`
		PausedAt string `json:"paused_at"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal POST /pause response %q: %v", body, err)
	}
	if !payload.Paused {
		t.Fatalf("POST /pause paused = false, want true")
	}
	if payload.PausedAt == "" {
		t.Fatalf("POST /pause missing paused_at field; body = %s", body)
	}

	gotTime, err := time.Parse(time.RFC3339Nano, payload.PausedAt)
	if err != nil {
		t.Fatalf("POST /pause paused_at = %q is not valid RFC3339Nano: %v", payload.PausedAt, err)
	}
	if !gotTime.Equal(now) {
		t.Fatalf("POST /pause paused_at = %v, want %v", gotTime, now)
	}
	if !ctrl.Snapshot().Paused {
		t.Fatalf("expected controller Snapshot().Paused = true after POST /pause")
	}
}

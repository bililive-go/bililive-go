package bilibili

import "testing"

func TestReadTimeoutExceedsHeartbeatInterval(t *testing.T) {
	if readTimeout < 2*heartbeatInterval {
		t.Fatalf("readTimeout (%v) must be at least 2x heartbeatInterval (%v) to avoid spurious i/o timeout reconnects on sparse danmaku rooms", readTimeout, heartbeatInterval)
	}
}

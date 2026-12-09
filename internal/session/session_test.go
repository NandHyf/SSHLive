package session

import "testing"

func TestDeviceKey(t *testing.T) {
	if got, want := DeviceKey("192.168.1.50", 7003), "192.168.1.50:7003"; got != want {
		t.Fatalf("DeviceKey() = %q, want %q", got, want)
	}
}

func TestKeyOf(t *testing.T) {
	tests := []struct {
		name    string
		device  string
		session string
		wantOK  bool
		wantKey Key
	}{
		{name: "normal", device: "h:22", session: "s-1", wantOK: true, wantKey: Key{DeviceKey: "h:22", SessionID: "s-1"}},
		{name: "empty session", device: "h:22", session: "", wantOK: false},
		{name: "blank session", device: "h:22", session: "   ", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := KeyOf(tt.device, tt.session)
			if ok != tt.wantOK || got != tt.wantKey {
				t.Fatalf("KeyOf(%q, %q) = (%+v, %v), want (%+v, %v)", tt.device, tt.session, got, ok, tt.wantKey, tt.wantOK)
			}
		})
	}
}

func TestKeyComposition(t *testing.T) {
	device := DeviceKey("h", 7003)
	key, ok := KeyOf(device, "s-1")
	if !ok || key.DeviceKey != device {
		t.Fatalf("KeyOf(DeviceKey(...)) = (%+v, %v), device=%q", key, ok, device)
	}
}

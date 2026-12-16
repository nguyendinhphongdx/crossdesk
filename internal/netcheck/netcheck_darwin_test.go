package netcheck

import "testing"

func TestWifiDevice(t *testing.T) {
	out := "\nHardware Port: Ethernet Adapter (en4)\nDevice: en4\nEthernet Address: x\n\nHardware Port: Wi-Fi\nDevice: en0\nEthernet Address: y\n"
	if d := wifiDevice(out); d != "en0" {
		t.Fatalf("got %q", d)
	}
	if d := wifiDevice("Hardware Port: Ethernet\nDevice: en7\n"); d != "" {
		t.Fatalf("no Wi-Fi port, got %q", d)
	}
}

func TestFixRejectsUnknown(t *testing.T) {
	if Fix("rm -rf") == nil {
		t.Fatal("unknown actions must be rejected")
	}
}

package usbip

import "testing"

func TestIsAppleMobileDevice(t *testing.T) {
	for _, test := range []struct {
		name              string
		vendorID, product uint16
		want              bool
	}{
		{"iPhone", 0x05ac, 0x12a8, true},
		{"iPad", 0x05ac, 0x12ab, true},
		{"recovery mode", 0x05ac, 0x1281, false},
		{"DFU mode", 0x05ac, 0x1227, false},
		{"Apple keyboard", 0x05ac, 0x024f, false},
		{"other vendor", 0x18d1, 0x12a8, false},
	} {
		if got := isAppleMobileDevice(test.vendorID, test.product); got != test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

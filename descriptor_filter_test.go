package usbip

import "testing"

// The configuration descriptor of a USB to SATA/PCIe bridge: Bulk-Only at alternate setting 0, UAS at 1.
var uasBridgeConfig = []byte{
	0x09, 0x02, 0x79, 0x00, 0x01, 0x01, 0x00, 0xc0, 0x00,
	0x09, 0x04, 0x00, 0x00, 0x02, 0x08, 0x06, 0x50, 0x00,
	0x07, 0x05, 0x81, 0x02, 0x00, 0x04, 0x00,
	0x06, 0x30, 0x0f, 0x00, 0x00, 0x00,
	0x07, 0x05, 0x02, 0x02, 0x00, 0x04, 0x00,
	0x06, 0x30, 0x0f, 0x00, 0x00, 0x00,
	0x09, 0x04, 0x00, 0x01, 0x04, 0x08, 0x06, 0x62, 0x00,
	0x07, 0x05, 0x01, 0x02, 0x00, 0x04, 0x00,
	0x06, 0x30, 0x00, 0x00, 0x00, 0x00,
	0x04, 0x24, 0x04, 0x00,
}

func TestHideUASAltSettings(t *testing.T) {
	buf := append([]byte(nil), uasBridgeConfig...)
	if !hideUASAltSettings(buf) {
		t.Fatal("UAS alternate setting not found")
	}
	if buf[14] != usbClassMassStorage {
		t.Fatalf("Bulk-Only interface class changed to %#x", buf[14])
	}
	for i := 49; i <= 51; i++ {
		if buf[i] != usbClassVendorSpecific {
			t.Fatalf("UAS interface byte %d is %#x, want %#x", i, buf[i], usbClassVendorSpecific)
		}
	}
	for i := range buf {
		if (i < 49 || i > 51) && buf[i] != uasBridgeConfig[i] {
			t.Fatalf("byte %d changed", i)
		}
	}
}

func TestHideUASAltSettingsPartial(t *testing.T) {
	for n := 0; n <= len(uasBridgeConfig); n++ {
		buf := append([]byte(nil), uasBridgeConfig[:n]...)
		got := hideUASAltSettings(buf)
		if want := n >= 52; got != want {
			t.Fatalf("first %d bytes: changed %v, want %v", n, got, want)
		}
	}
}

func TestHideUASAltSettingsIgnoresOthers(t *testing.T) {
	device := []byte{0x12, 0x01, 0x20, 0x03, 0x00, 0x00, 0x00, 0x09}
	if hideUASAltSettings(device) {
		t.Fatal("rewrote a device descriptor")
	}
	if isConfigDescriptorRequest([8]byte{0x80, 6, 0, 1, 0, 0, 0x12, 0}) {
		t.Fatal("device descriptor request taken for a configuration request")
	}
	if !isConfigDescriptorRequest([8]byte{0x80, 6, 0, 2, 0, 0, 9, 0}) {
		t.Fatal("configuration descriptor request not recognized")
	}
}

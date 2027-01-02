package usbip

const (
	usbVendorApple = 0x05ac

	// product IDs of iPhone, iPad and iPod touch running iOS, as in usbmuxd;
	// the recovery and DFU modes have others
	usbProductAppleMobileFirst = 0x1290
	usbProductAppleMobileLast  = 0x12af
)

// isAppleMobileDevice reports whether the device is an iPhone, iPad or iPod
// touch running iOS. macOS switches such a device to another USB mode, with
// more configurations, and the device enumerates again to get there. A reset
// takes it back to the initial mode. macOS resets the port whenever a device
// appears, so forwarding that reset would undo every switch, and the device
// would never stay connected.
func isAppleMobileDevice(vendorID uint16, productID uint16) bool {
	return vendorID == usbVendorApple && productID >= usbProductAppleMobileFirst && productID <= usbProductAppleMobileLast
}

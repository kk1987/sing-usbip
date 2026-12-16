package usbip

const (
	usbDescriptorTypeConfiguration     = 2
	usbDescriptorTypeInterface         = 4
	usbDescriptorTypeOtherSpeedConfig  = 7
	usbClassMassStorage                = 0x08
	usbMassStorageProtocolUAS          = 0x62
	usbClassVendorSpecific             = 0xff
	usbRequestGetDescriptor            = 6
	usbRequestTypeStandardDeviceToHost = 0x80
)

// isConfigDescriptorRequest reports whether setup is a standard GET_DESCRIPTOR for a configuration descriptor, whose
// reply hideUASAltSettings may need to rewrite.
func isConfigDescriptorRequest(setup [8]byte) bool {
	return setup[0] == usbRequestTypeStandardDeviceToHost && setup[1] == usbRequestGetDescriptor &&
		(setup[3] == usbDescriptorTypeConfiguration || setup[3] == usbDescriptorTypeOtherSpeedConfig)
}

// hideUASAltSettings rewrites, in place, every USB Attached SCSI interface descriptor of a configuration descriptor
// (whole or the first bytes of it) to vendor-specific class, subclass and protocol. UAS on SuperSpeed needs bulk
// streams, which USB/IP cannot carry: a host that picks the UAS alternate setting gets no answer to its first command
// and resets the device. Hidden, the host's mass storage driver uses the device's Bulk-Only alternate setting. The
// length of the descriptor does not change, so a host that reads its first 9 bytes for wTotalLength sees a consistent
// reply.
func hideUASAltSettings(buf []byte) bool {
	if len(buf) < 2 || (buf[1] != usbDescriptorTypeConfiguration && buf[1] != usbDescriptorTypeOtherSpeedConfig) {
		return false
	}
	changed := false
	for offset := 0; offset+2 <= len(buf); {
		length := int(buf[offset])
		if length < 2 {
			break
		}
		if buf[offset+1] == usbDescriptorTypeInterface && length >= 9 && offset+8 <= len(buf) &&
			buf[offset+5] == usbClassMassStorage && buf[offset+7] == usbMassStorageProtocolUAS {
			// macOS's IOUSBMassStorageDriver finds the UAS setting by subclass and protocol alone, so all three go
			buf[offset+5] = usbClassVendorSpecific
			buf[offset+6] = usbClassVendorSpecific
			buf[offset+7] = usbClassVendorSpecific
			changed = true
		}
		offset += length
	}
	return changed
}

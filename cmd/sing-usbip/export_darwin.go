//go:build darwin

package main

// Copied into cmd/sing-usbip for -buildmode=c-shared: the entry point
// usbci-host calls (see usbci-host.c).

import "C"

import (
	"os"
	"unsafe"

	"github.com/sagernet/sing-box/log"
)

//export SingUsbipMain
func SingUsbipMain(argc C.int, argv **C.char) C.int {
	args := unsafe.Slice(argv, int(argc))
	os.Args = make([]string, len(args))
	for i, a := range args {
		os.Args[i] = C.GoString(a)
	}
	mainCommand.SetArgs(os.Args[1:])
	if err := mainCommand.Execute(); err != nil {
		log.Error(err)
		return 1
	}
	return 0
}

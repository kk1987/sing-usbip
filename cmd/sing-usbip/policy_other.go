//go:build (darwin && cgo) || windows

package main

import (
	"context"

	usbip "github.com/sagernet/sing-usbip"
	E "github.com/sagernet/sing/common/exceptions"
)

func setupPolicy(_ context.Context, _ *usbip.ServerOptions) (func(*usbip.ServerService) error, error) {
	if policyPath != "" || controlSocket != "" || controlListen != "" {
		return nil, E.New("--policy is only supported on Linux")
	}
	return nil, nil
}

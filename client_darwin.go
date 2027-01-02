//go:build darwin && !ios && cgo

package usbip

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/logger"
)

type darwinControllerEvent struct {
	command  *darwinCIMessage
	doorbell uint32
	// disconnect: the USB/IP peer is gone (the device was unplugged from
	// the exporting host, or the connection dropped)
	disconnect bool
}

// darwinDisconnectGrace bounds how long a controller whose peer is gone
// waits for the kernel to destroy the device after the port reported it
// disconnected, before the controller is torn down regardless.
const darwinDisconnectGrace = 5 * time.Second

// darwinDisconnectSettle is how long the controller stays up, with the port
// empty, after the kernel destroyed the disconnected device.
const darwinDisconnectSettle = time.Second

type darwinEndpointKey struct {
	device   uint8
	endpoint uint8
}

var _ AttachedSession = (*darwinVirtualController)(nil)

type darwinVirtualController struct {
	ctx        context.Context
	cancel     context.CancelFunc
	logger     logger.ContextLogger
	conn       net.Conn
	info       DeviceInfoTruncated
	startTicks uint64

	peer *UsbIpPeer

	controller   *darwinUSBHostController
	events       chan darwinControllerEvent
	done         chan struct{}
	doneOnce     sync.Once
	eventDone    chan struct{}
	closeOnce    sync.Once
	runErr       error
	eventStarted atomic.Bool

	active       bool
	lastFrame    uint64
	lastFrameSet bool
	powered      bool
	connected    bool
	gone         bool
	nextAddress  uint8
	devices      map[uint8]*darwinUSBHostDeviceSM
	endpoints    map[darwinEndpointKey]*darwinEndpoint
	draining     []*darwinEndpoint
}

func newDarwinVirtualController(ctx context.Context, logger logger.ContextLogger, conn net.Conn, info DeviceInfoTruncated) *darwinVirtualController {
	ctx, cancel := context.WithCancel(ctx)
	c := &darwinVirtualController{
		ctx:         ctx,
		cancel:      cancel,
		logger:      logger,
		conn:        conn,
		info:        info,
		startTicks:  darwinCIFrameTimestamp(),
		events:      make(chan darwinControllerEvent, 64),
		done:        make(chan struct{}),
		eventDone:   make(chan struct{}),
		nextAddress: 1,
		devices:     make(map[uint8]*darwinUSBHostDeviceSM),
		endpoints:   make(map[darwinEndpointKey]*darwinEndpoint),
	}
	return c
}

func (c *darwinVirtualController) CurrentFrame() uint64 {
	frame, _ := darwinCIFrameClock(c.startTicks)
	return frame
}

func (c *darwinVirtualController) currentFrameAndTimestamp() (uint64, uint64) {
	return darwinCIFrameClock(c.startTicks)
}

func (c *darwinVirtualController) Start() error {
	c.peer = NewUsbIpPeer(c.ctx, c.logger, c.conn)
	controller, err := darwinCreateUSBHostController(c, 1, c.info.Speed)
	if err != nil {
		_ = c.peer.Close()
		return err
	}
	c.controller = controller
	c.eventStarted.Store(true)
	go c.watchPeer()
	go c.eventLoop()
	return nil
}

func (c *darwinVirtualController) Close() error {
	c.requestClose()
	if c.eventStarted.Load() {
		<-c.eventDone
	}
	return nil
}

func (c *darwinVirtualController) requestClose() {
	c.closeOnce.Do(func() {
		c.cancel()
		if c.peer != nil {
			_ = c.peer.Close()
		} else if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}

// watchPeer turns the end of the USB/IP session into a port disconnect
// instead of tearing the controller down under the device: with a CDC NCM
// device such as an iPhone, the network interfaces then go away the way they
// do when a cable is pulled.
func (c *darwinVirtualController) watchPeer() {
	select {
	case <-c.peer.Done():
	case <-c.ctx.Done():
		return
	}
	c.runErr = c.peer.Err()
	c.enqueueEvent(darwinControllerEvent{disconnect: true})
}

func (c *darwinVirtualController) finish() {
	c.cancel()
	c.doneOnce.Do(func() { close(c.done) })
}

func (c *darwinVirtualController) Done() <-chan struct{} {
	return c.done
}

func (c *darwinVirtualController) Err() error {
	return c.runErr
}

func (c *darwinVirtualController) Description() string {
	return "IOUSBHostControllerInterface"
}

func (c *darwinVirtualController) enqueueEvent(event darwinControllerEvent) {
	select {
	case c.events <- event:
	case <-c.ctx.Done():
	default:
		c.logger.Warn("IOUSBHostControllerInterface event queue overflow")
		c.requestClose()
	}
}

func (c *darwinVirtualController) eventLoop() {
	defer close(c.eventDone)
	defer c.finish()
	defer c.teardownIOUSBHostState()
	var grace, settle <-chan time.Time
	// AppleUSBUserHCI rejects isochronous I/O with kIOReturnNotReady when the
	// frame reference ages past ~1525 ms. Proactively pushing frame updates
	// every second while active matches the SDK guidance and keeps the frame
	// reference fresh across rapid alternate-setting switches.
	frameTicker := time.NewTicker(time.Second)
	defer frameTicker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			c.logger.Debug("controller closing: ", context.Cause(c.ctx))
			return
		case <-settle:
			return
		case <-grace:
			c.logger.Debug("device not destroyed within ", darwinDisconnectGrace, " of the disconnect; closing the controller")
			return
		case <-frameTicker.C:
			if c.active && !c.gone {
				frame, timestamp := c.currentFrameAndTimestamp()
				if !c.lastFrameSet || frame >= c.lastFrame+500 {
					if err := c.controller.updateFrame(frame, timestamp); err != nil {
						c.logger.Debug("update frame: ", err)
					} else {
						c.lastFrame = frame
						c.lastFrameSet = true
					}
				}
			}
		case event := <-c.events:
			switch {
			case event.disconnect:
				c.logger.Debug("USB/IP peer gone (", c.runErr, "); disconnecting the port, devices ", len(c.devices), ", endpoints ", len(c.endpoints))
				c.gone = true
				err := c.controller.disconnectPort(1)
				if err != nil {
					c.logger.Debug("port disconnect: ", err)
					return
				}
				c.connected = false
				timer := time.NewTimer(darwinDisconnectGrace)
				defer timer.Stop()
				grace = timer.C
			case event.command != nil:
				c.handleCommand(*event.command)
			default:
				c.handleDoorbell(event.doorbell)
			}
			if c.ctx.Err() != nil {
				c.logger.Debug("controller closing after an event: ", context.Cause(c.ctx))
				return
			}
			if c.gone && len(c.devices) == 0 && len(c.endpoints) == 0 && settle == nil {
				// The response to DeviceDestroy is still in the kernel's
				// command queue: closing the controller now makes the
				// kernel fail the destroy ("unexpected command
				// completion"). Let it settle with the port empty first.
				c.logger.Debug("device destroyed after the disconnect; closing the controller in ", darwinDisconnectSettle)
				timer := time.NewTimer(darwinDisconnectSettle)
				defer timer.Stop()
				settle = timer.C
			}
		}
	}
}

func (c *darwinVirtualController) handleCommand(message darwinCIMessage) {
	var err error
	switch message.messageType() {
	case ciMsgControllerPowerOn:
		err = c.controller.respond(message, ciStatusSuccess)
	case ciMsgControllerPowerOff, ciMsgControllerPause:
		c.active = false
		err = c.controller.respond(message, ciStatusSuccess)
	case ciMsgControllerStart:
		err = c.controller.respond(message, ciStatusSuccess)
		if err == nil {
			c.active = true
		}
	case ciMsgControllerFrameNumber:
		frame, timestamp := c.currentFrameAndTimestamp()
		if c.lastFrameSet && frame <= c.lastFrame {
			time.Sleep(time.Millisecond)
			frame, timestamp = c.currentFrameAndTimestamp()
		}
		err = c.controller.respondFrame(message, ciStatusSuccess, frame, timestamp)
		if err == nil {
			c.lastFrame = frame
			c.lastFrameSet = true
		}
	case ciMsgPortPowerOn:
		c.powered = true
		err = c.controller.respondPort(message, ciStatusSuccess, c.powered, c.connected, c.info.Speed)
	case ciMsgPortPowerOff:
		c.powered = false
		c.connected = false
		err = c.controller.respondPort(message, ciStatusSuccess, c.powered, c.connected, c.info.Speed)
	case ciMsgPortReset:
		if c.powered && !c.gone {
			if !isAppleMobileDevice(c.info.IDVendor, c.info.IDProduct) {
				c.resetDevice()
			}
			c.connected = true
		}
		err = c.controller.respondPort(message, ciStatusSuccess, c.powered, c.connected, c.info.Speed)
	case ciMsgPortStatus, ciMsgPortResume:
		if c.powered && !c.gone {
			c.connected = true
		}
		err = c.controller.respondPort(message, ciStatusSuccess, c.powered, c.connected, c.info.Speed)
	case ciMsgPortSuspend, ciMsgPortDisable:
		err = c.controller.respondPort(message, ciStatusSuccess, c.powered, c.connected, c.info.Speed)
	case ciMsgDeviceCreate:
		err = c.handleDeviceCreate(message)
	case ciMsgDeviceDestroy, ciMsgDeviceStart, ciMsgDevicePause, ciMsgDeviceUpdate:
		err = c.handleDeviceCommand(message)
	case ciMsgEndpointCreate:
		err = c.handleEndpointCreate(message)
	case ciMsgEndpointDestroy, ciMsgEndpointPause, ciMsgEndpointUpdate, ciMsgEndpointReset, ciMsgEndpointSetNext:
		err = c.handleEndpointCommand(message)
	default:
		c.logger.Debug("unhandled IOUSBHostCI command ", fmt.Sprintf("0x%02x", message.messageType()))
	}
	if err != nil {
		c.logger.Debug("IOUSBHostCI command ", fmt.Sprintf("0x%02x", message.messageType()), ": ", err)
		c.requestClose()
		return
	}
}

// darwinPortResetTimeout bounds the wait for the server to reset the device. It must stay below the command timeout
// that box_usbhost_controller_create declares (8 s): macOS shuts the controller down when a command takes longer.
const darwinPortResetTimeout = 6 * time.Second

// resetDevice resets the real device when macOS resets the port: a SET_FEATURE(PORT_RESET) request to the port, which
// Linux usbip-host turns into usb_reset_device (stub_rx.c, is_reset_device_cmd) and completes without sending it to
// the device. A device can need it: a USB to SATA bridge last driven over UAS does not answer Bulk-Only commands until
// it is reset, and macOS's mass storage driver resets the port to recover it. Errors are logged and the port reset
// still succeeds, as it did before resets were forwarded.
func (c *darwinVirtualController) resetDevice() {
	transaction, err := c.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     c.info.DevID(),
			Direction: USBIPDirOut,
			Endpoint:  0,
		},
		NumberOfPackets: nonIsoPacketCount,
		Setup:           [8]byte{0x23, 0x03, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00},
	})
	if err != nil {
		c.logger.Debug("port reset: ", err)
		return
	}
	timer := time.NewTimer(darwinPortResetTimeout)
	defer timer.Stop()
	select {
	case <-transaction.Done():
		response, err := transaction.Wait()
		if err != nil || response.Status != 0 {
			c.logger.Debug("port reset: status ", response.Status, ", ", err)
		}
	case <-timer.C:
		c.logger.Debug("port reset: no answer in ", darwinPortResetTimeout)
		_ = transaction.Cancel()
	case <-c.ctx.Done():
		_ = transaction.Cancel()
	}
}

func (c *darwinVirtualController) handleDeviceCreate(message darwinCIMessage) error {
	device, err := c.controller.createDeviceSM(message)
	if err != nil {
		return err
	}
	address, allocated := c.allocateDeviceAddress()
	if !allocated {
		err = device.respondCreate(message, ciStatusNoResources, 0)
		device.Close()
		return err
	}
	c.devices[address] = device
	return device.respondCreate(message, ciStatusSuccess, address)
}

func (c *darwinVirtualController) allocateDeviceAddress() (uint8, bool) {
	for range 255 {
		address := c.nextAddress
		c.nextAddress++
		if c.nextAddress == 0 {
			c.nextAddress = 1
		}
		if address == 0 {
			continue
		}
		if _, used := c.devices[address]; !used {
			return address, true
		}
	}
	return 0, false
}

func (c *darwinVirtualController) handleDeviceCommand(message darwinCIMessage) error {
	address := message.deviceAddress()
	device := c.devices[address]
	if device == nil {
		return nil
	}
	err := device.respond(message, ciStatusSuccess)
	if message.messageType() == ciMsgDeviceDestroy {
		delete(c.devices, address)
		device.Close()
	}
	return err
}

func (c *darwinVirtualController) handleEndpointCreate(message darwinCIMessage) error {
	stateMachine, err := c.controller.createEndpointSM(message)
	if err != nil {
		return err
	}
	var interval int32
	if transferType, bInterval, ok := message.endpointDescriptor(); ok {
		interval = usbipEndpointInterval(c.info.Speed, transferType, bInterval)
	}
	key := darwinEndpointKey{device: message.deviceAddress(), endpoint: message.endpointAddress()}
	endpoint := newDarwinEndpoint(c.ctx, c.logger, stateMachine, c.peer, c.CurrentFrame, c.info.DevID(), c.info.Speed, interval, key)
	c.endpoints[key] = endpoint
	return stateMachine.respond(message, ciStatusSuccess)
}

func (c *darwinVirtualController) handleEndpointCommand(message darwinCIMessage) error {
	key := darwinEndpointKey{device: message.deviceAddress(), endpoint: message.endpointAddress()}
	destroy := message.messageType() == ciMsgEndpointDestroy
	endpoint := c.endpoints[key]
	if destroy {
		delete(c.endpoints, key)
	}
	if endpoint == nil {
		return nil
	}
	endpoint.Command(message)
	if destroy {
		c.draining = pruneDrainedEndpoints(c.draining)
		c.draining = append(c.draining, endpoint)
	}
	return nil
}

func pruneDrainedEndpoints(draining []*darwinEndpoint) []*darwinEndpoint {
	kept := draining[:0]
	for _, endpoint := range draining {
		select {
		case <-endpoint.workerDone:
		default:
			kept = append(kept, endpoint)
		}
	}
	return kept
}

func (c *darwinVirtualController) handleDoorbell(doorbell uint32) {
	key := darwinEndpointKey{
		device:   uint8(doorbell & 0xff),
		endpoint: uint8((doorbell >> 8) & 0xff),
	}
	endpoint := c.endpoints[key]
	if endpoint == nil {
		return
	}
	endpoint.EnqueueDoorbell(doorbell)
}

func (c *darwinVirtualController) teardownIOUSBHostState() {
	endpoints := make([]*darwinEndpoint, 0, len(c.endpoints))
	for _, endpoint := range c.endpoints {
		endpoints = append(endpoints, endpoint)
	}
	c.endpoints = make(map[darwinEndpointKey]*darwinEndpoint)
	devices := make([]*darwinUSBHostDeviceSM, 0, len(c.devices))
	for _, device := range c.devices {
		devices = append(devices, device)
	}
	c.devices = make(map[uint8]*darwinUSBHostDeviceSM)
	controller := c.controller
	c.controller = nil

	for _, endpoint := range endpoints {
		endpoint.Close()
	}
	for _, endpoint := range c.draining {
		endpoint.Wait()
	}
	c.draining = nil
	for _, device := range devices {
		device.Close()
	}
	controller.Close()
}

//go:build darwin && !ios && cgo

package usbip

import (
	"context"
	"errors"
	"sync"
	"unsafe"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

const (
	usbEndpointTransferControl     uint8 = 0
	usbEndpointTransferIsochronous uint8 = 1
	usbEndpointTransferBulk        uint8 = 2
	usbEndpointTransferInterrupt   uint8 = 3
)

type darwinEndpointEvent struct {
	command  *darwinCIMessage
	doorbell uint32
}

type darwinEndpoint struct {
	ctx    context.Context
	cancel context.CancelFunc
	logger logger.ContextLogger

	stateMachine *darwinUSBHostEndpointSM
	peer         *UsbIpPeer
	currentFrame func() uint64
	devID        uint32
	speed        uint32
	interval     int32
	key          darwinEndpointKey

	eventMu     sync.Mutex
	events      []darwinEndpointEvent
	eventNotify chan struct{}
	cmdNotify   chan struct{}
	workerDone  chan struct{}

	setup    [8]byte
	setupSet bool
}

type pendingTransfer struct {
	transaction *UrbTransaction
	transfer    darwinCITransfer
	direction   uint32
	requestLen  int
	bufferPtr   unsafe.Pointer
	noResponse  bool
	// configuration descriptor reply: hide UAS alternate settings (hideUASAltSettings)
	configDescriptor bool
}

func newDarwinEndpoint(ctx context.Context, logger logger.ContextLogger, stateMachine *darwinUSBHostEndpointSM, peer *UsbIpPeer, currentFrame func() uint64, devID uint32, speed uint32, interval int32, key darwinEndpointKey) *darwinEndpoint {
	ctx, cancel := context.WithCancel(ctx)
	e := &darwinEndpoint{
		ctx:          ctx,
		cancel:       cancel,
		logger:       logger,
		stateMachine: stateMachine,
		peer:         peer,
		currentFrame: currentFrame,
		devID:        devID,
		speed:        speed,
		interval:     interval,
		key:          key,
		eventNotify:  make(chan struct{}, 1),
		cmdNotify:    make(chan struct{}, 1),
		workerDone:   make(chan struct{}),
	}
	go e.worker()
	return e
}

func (e *darwinEndpoint) Command(message darwinCIMessage) {
	msg := message
	e.eventMu.Lock()
	e.events = append(e.events, darwinEndpointEvent{command: &msg})
	e.eventMu.Unlock()
	select {
	case e.cmdNotify <- struct{}{}:
	default:
	}
	select {
	case e.eventNotify <- struct{}{}:
	default:
	}
}

func (e *darwinEndpoint) EnqueueDoorbell(doorbell uint32) {
	e.eventMu.Lock()
	if n := len(e.events); n > 0 && e.events[n-1].command == nil && e.events[n-1].doorbell == doorbell {
		e.eventMu.Unlock()
		return
	}
	e.events = append(e.events, darwinEndpointEvent{doorbell: doorbell})
	e.eventMu.Unlock()
	select {
	case e.eventNotify <- struct{}{}:
	default:
	}
}

// stopsEndpoint reports whether a command leaves the endpoint's earlier
// doorbells obsolete: after EndpointPause, EndpointReset, EndpointSetNext or
// EndpointDestroy the kernel rings again for whatever it wants run, and a
// doorbell from before must not re-activate the endpoint. EndpointUpdate
// leaves the transfers in place, so the doorbells before it still count.
func stopsEndpoint(command *darwinCIMessage) bool {
	switch command.messageType() {
	case ciMsgEndpointPause, ciMsgEndpointReset, ciMsgEndpointSetNext, ciMsgEndpointDestroy:
		return true
	}
	return false
}

// dropObsoleteDoorbellsLocked drops the doorbells queued before the first
// command that stops the endpoint.
func (e *darwinEndpoint) dropObsoleteDoorbellsLocked() {
	stop := -1
	for i, event := range e.events {
		if event.command != nil && stopsEndpoint(event.command) {
			stop = i
			break
		}
	}
	if stop <= 0 {
		return
	}
	kept := e.events[:0]
	for i, event := range e.events {
		if i >= stop || event.command != nil {
			kept = append(kept, event)
		}
	}
	clear(e.events[len(kept):])
	e.events = kept
}

func (e *darwinEndpoint) removeEventLocked(i int) darwinEndpointEvent {
	event := e.events[i]
	remaining := i + copy(e.events[i:], e.events[i+1:])
	clear(e.events[remaining:])
	e.events = e.events[:remaining]
	return event
}

// popCommand takes the earliest queued command, for an endpoint with a
// transfer in flight.
func (e *darwinEndpoint) popCommand() (darwinCIMessage, bool) {
	e.eventMu.Lock()
	defer e.eventMu.Unlock()
	e.dropObsoleteDoorbellsLocked()
	for i, event := range e.events {
		if event.command != nil {
			return *e.removeEventLocked(i).command, true
		}
	}
	return darwinCIMessage{}, false
}

// popEvent takes the next event in arrival order.
func (e *darwinEndpoint) popEvent() (darwinEndpointEvent, bool) {
	e.eventMu.Lock()
	defer e.eventMu.Unlock()
	e.dropObsoleteDoorbellsLocked()
	if len(e.events) == 0 {
		return darwinEndpointEvent{}, false
	}
	return e.removeEventLocked(0), true
}

func (e *darwinEndpoint) Close() {
	e.cancel()
	<-e.workerDone
}

func (e *darwinEndpoint) Wait() {
	<-e.workerDone
}

func (e *darwinEndpoint) worker() {
	defer close(e.workerDone)
	defer e.stateMachine.Close()

	var pending *pendingTransfer
	var pendingDoorbell bool
	var previousNoResponse unsafe.Pointer

	for {
		if pending != nil {
			if message, ok := e.popCommand(); ok {
				e.abortPending(pending, true)
				pending = nil
				if e.handleCommand(message) {
					return
				}
				pendingDoorbell = false
				previousNoResponse = nil
				continue
			}
			select {
			case <-e.ctx.Done():
				e.abortPending(pending, false)
				return
			case <-e.cmdNotify:
				continue
			case <-pending.transaction.Done():
				e.finalizePending(pending)
				pending = nil
				pendingDoorbell = true
			}
			continue
		}

		if message, ok := e.popCommand(); ok {
			if e.handleCommand(message) {
				return
			}
			pendingDoorbell = false
			previousNoResponse = nil
			continue
		}

		if pendingDoorbell {
			transfer := e.stateMachine.currentTransfer()
			if transfer.ptr == nil || !transfer.message.valid() {
				pendingDoorbell = false
				continue
			}
			noResponse := transfer.message.control&(1<<14) != 0
			if noResponse {
				if transfer.ptr == previousNoResponse {
					pendingDoorbell = false
					continue
				}
				previousNoResponse = transfer.ptr
			} else {
				previousNoResponse = nil
			}
			pending = e.startTransfer(transfer, noResponse)
			continue
		}

		if event, ok := e.popEvent(); ok {
			if event.command != nil {
				if e.handleCommand(*event.command) {
					return
				}
				previousNoResponse = nil
				continue
			}
			err := e.stateMachine.processDoorbell(event.doorbell)
			if err != nil {
				e.logger.Debug("process doorbell: ", err)
				continue
			}
			pendingDoorbell = true
			continue
		}

		select {
		case <-e.ctx.Done():
			return
		case <-e.eventNotify:
		}
	}
}

func (e *darwinEndpoint) handleCommand(message darwinCIMessage) bool {
	var updatedInterval int32
	var hasUpdatedInterval bool
	if message.messageType() == ciMsgEndpointUpdate {
		if transferType, bInterval, ok := message.endpointDescriptor(); ok {
			updatedInterval = usbipEndpointInterval(e.speed, transferType, bInterval)
			hasUpdatedInterval = true
		}
	}
	err := e.stateMachine.respond(message, ciStatusSuccess)
	if err != nil {
		e.logger.Debug("respond endpoint command: ", err)
	} else if hasUpdatedInterval {
		e.interval = updatedInterval
	}
	return message.messageType() == ciMsgEndpointDestroy
}

// A transfer retired by a driver command (EndpointPause and its follow-ups)
// must complete with EndpointStopped: any other non-success status transitions
// the endpoint to Halted.
func (e *darwinEndpoint) abortPending(pending *pendingTransfer, retiredByCommand bool) {
	_ = pending.transaction.Cancel()
	select {
	case <-pending.transaction.Done():
	case <-e.peer.Done():
	}
	if !retiredByCommand {
		e.finalizePending(pending)
		return
	}
	response, err := pending.transaction.Wait()
	if err == nil && response.Status == 0 && pending.transfer.message.messageType() != ciMsgIsochronousTransfer {
		e.finalizePending(pending)
		return
	}
	// The buffer of an isochronous transfer retired by a command is gone by
	// then: writing a completed one's data into it crashed (SIGSEGV). It ends
	// as stopped, without its data.
	if pending.noResponse {
		return
	}
	if (errors.Is(err, ErrCanceled) || response.Status == usbipStatusECONNRESET) && pending.transfer.message.messageType() == ciMsgStatusTransfer {
		// EndpointStopped leaves the current descriptor in place. A resumed
		// no-data control request still needs its original setup packet.
		e.setupSet = true
	}
	completeErr := e.stateMachine.complete(pending.transfer, ciStatusEndpointStopped, 0)
	if completeErr != nil {
		e.logger.Debug("complete stopped transfer: ", completeErr)
		e.cancel()
	}
}

func (e *darwinEndpoint) finalizePending(pending *pendingTransfer) {
	response, err := pending.transaction.Wait()
	var status int32
	var length int
	switch {
	case errors.Is(err, ErrCanceled):
		status = usbipStatusECONNRESET
		length = 0
	case errors.Is(err, ErrPeerClosed):
		status = usbipStatusENODEV
		length = 0
	case err != nil:
		status = usbipStatusEIO
		length = 0
	default:
		var acceptErr error
		status, length, acceptErr = pending.accept(response)
		if acceptErr != nil {
			e.logger.Debug("RET_SUBMIT validation: ", acceptErr, " (request length ", pending.requestLen, ")")
			e.cancel()
		}
	}
	if pending.noResponse {
		return
	}
	completeErr := e.stateMachine.complete(pending.transfer, darwinUSBIPStatusToCIStatus(status), length)
	if completeErr != nil {
		e.logger.Debug("complete transfer: ", completeErr)
		e.cancel()
	}
}

func (p *pendingTransfer) validateResponse(response SubmitResponse) (int32, error) {
	if response.ActualLength < 0 {
		return usbipStatusEPROTO, E.New("RET_SUBMIT actual_length is negative: ", response.ActualLength)
	}
	if int(response.ActualLength) > p.requestLen {
		return usbipStatusEOVERFLOW, E.New("RET_SUBMIT actual_length exceeds request length: actual_length ", response.ActualLength, ", request ", p.requestLen)
	}
	if p.direction != USBIPDirIn {
		return 0, nil
	}
	if len(response.Buffer) > p.requestLen {
		return usbipStatusEOVERFLOW, E.New("RET_SUBMIT buffer exceeds request length: buffer ", len(response.Buffer), ", request ", p.requestLen)
	}
	if len(response.IsoPackets) > 0 {
		err := ValidateIsoResponse(p.requestLen, int(response.ActualLength), response.IsoPackets, len(response.Buffer))
		if err != nil {
			return usbipStatusEPROTO, err
		}
	}
	return 0, nil
}

func (p *pendingTransfer) accept(response SubmitResponse) (int32, int, error) {
	errStatus, err := p.validateResponse(response)
	if err != nil {
		return errStatus, 0, err
	}
	actualLength := int(response.ActualLength)
	if p.direction != USBIPDirIn {
		return response.Status, actualLength, nil
	}
	copyLength := min(actualLength, len(response.Buffer))
	if copyLength > 0 && p.bufferPtr != nil {
		dst := unsafe.Slice((*byte)(p.bufferPtr), p.requestLen)
		if len(response.IsoPackets) > 0 {
			ScatterIsoResponse(dst, response.Buffer[:copyLength], response.IsoPackets)
		} else {
			copy(dst[:copyLength], response.Buffer[:copyLength])
			if p.configDescriptor {
				hideUASAltSettings(dst[:copyLength])
			}
		}
	}
	return response.Status, actualLength, nil
}

func (e *darwinEndpoint) startTransfer(transfer darwinCITransfer, noResponse bool) *pendingTransfer {
	message := transfer.message
	switch message.messageType() {
	case ciMsgSetupTransfer:
		e.setup = message.setup()
		e.setupSet = true
		if !noResponse {
			err := e.stateMachine.complete(transfer, ciStatusSuccess, 0)
			if err != nil {
				e.logger.Debug("complete setup transfer: ", err)
				e.cancel()
			}
		}
		return nil
	case ciMsgStatusTransfer:
		return e.startControlStatusTransfer(transfer, noResponse)
	case ciMsgNormalTransfer:
		if e.key.endpoint == 0 {
			return e.startControlDataTransfer(transfer, message, noResponse)
		}
		return e.startNormalTransfer(transfer, message, noResponse)
	case ciMsgIsochronousTransfer:
		return e.startIsoTransfer(transfer, message, noResponse)
	default:
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
}

func (e *darwinEndpoint) startControlStatusTransfer(transfer darwinCITransfer, noResponse bool) *pendingTransfer {
	if !e.setupSet {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, ciStatusSuccess, 0)
		}
		return nil
	}
	setup := e.setup
	e.setupSet = false
	if setup[6] != 0 || setup[7] != 0 {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, ciStatusSuccess, 0)
		}
		return nil
	}
	transaction, err := e.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: USBIPDirOut,
			Endpoint:  0,
		},
		NumberOfPackets: nonIsoPacketCount,
		Setup:           setup,
	})
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   USBIPDirOut,
		noResponse:  noResponse,
	}
}

func (e *darwinEndpoint) startControlDataTransfer(transfer darwinCITransfer, message darwinCIMessage, noResponse bool) *pendingTransfer {
	if !e.setupSet {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEPROTO), 0)
		}
		return nil
	}
	setup := e.setup
	length := int(message.normalLength())
	direction := USBIPDirOut
	var buffer []byte
	if setup[0]&0x80 != 0 {
		direction = USBIPDirIn
	} else {
		buffer = bytesFromUnsafe(message.bufferPointer(), length)
	}
	transaction, err := e.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: direction,
			Endpoint:  0,
		},
		TransferBufferLength: int32(length),
		NumberOfPackets:      nonIsoPacketCount,
		Setup:                setup,
		Buffer:               buffer,
	})
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction:      transaction,
		transfer:         transfer,
		direction:        direction,
		requestLen:       length,
		bufferPtr:        message.bufferPointer(),
		noResponse:       noResponse,
		configDescriptor: direction == USBIPDirIn && isConfigDescriptorRequest(setup),
	}
}

func (e *darwinEndpoint) startNormalTransfer(transfer darwinCITransfer, message darwinCIMessage, noResponse bool) *pendingTransfer {
	length := int(message.normalLength())
	direction := USBIPDirOut
	var buffer []byte
	if e.key.endpoint&0x80 != 0 {
		direction = USBIPDirIn
	} else {
		buffer = bytesFromUnsafe(message.bufferPointer(), length)
	}
	transaction, err := e.peer.Submit(SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: direction,
			Endpoint:  uint32(e.key.endpoint & 0x0f),
		},
		TransferBufferLength: int32(length),
		NumberOfPackets:      nonIsoPacketCount,
		Interval:             e.interval,
		Buffer:               buffer,
	})
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   direction,
		requestLen:  length,
		bufferPtr:   message.bufferPointer(),
		noResponse:  noResponse,
	}
}

func (e *darwinEndpoint) startIsoTransfer(transfer darwinCITransfer, message darwinCIMessage, noResponse bool) *pendingTransfer {
	length := int(message.normalLength())
	direction := USBIPDirOut
	var buffer []byte
	if e.key.endpoint&0x80 != 0 {
		direction = USBIPDirIn
	} else {
		buffer = bytesFromUnsafe(message.bufferPointer(), length)
	}
	ciFrame := uint8(message.control >> ciIsochronousTransferControlFramePhase)
	asap := message.control&ciIsochronousTransferControlASAP != 0
	command := EncodeIsoSubmit(e.currentFrame(), SubmitCommand{
		Header: DataHeader{
			Command:   CmdSubmit,
			DevID:     e.devID,
			Direction: direction,
			Endpoint:  uint32(e.key.endpoint & 0x0f),
		},
		TransferBufferLength: int32(length),
		NumberOfPackets:      1,
		Interval:             e.interval,
		Buffer:               buffer,
		IsoPackets: []IsoPacketDescriptor{{
			Offset: 0,
			Length: int32(length),
		}},
	}, ciFrame, asap)
	transaction, err := e.peer.Submit(command)
	if err != nil {
		if !noResponse {
			_ = e.stateMachine.complete(transfer, darwinUSBIPStatusToCIStatus(usbipStatusEIO), 0)
		}
		return nil
	}
	return &pendingTransfer{
		transaction: transaction,
		transfer:    transfer,
		direction:   direction,
		requestLen:  length,
		bufferPtr:   message.bufferPointer(),
		noResponse:  noResponse,
	}
}

func usbipEndpointInterval(speed uint32, transferType uint8, bInterval uint8) int32 {
	switch transferType {
	case usbEndpointTransferInterrupt:
		if speed != SpeedHigh && speed != SpeedSuper && speed != SpeedSuperPlus {
			if bInterval == 0 {
				return 1
			}
			return int32(bInterval)
		}
		fallthrough
	case usbEndpointTransferIsochronous:
		if bInterval < 1 {
			bInterval = 1
		} else if bInterval > 16 {
			bInterval = 16
		}
		return int32(1) << (bInterval - 1)
	default:
		return 0
	}
}

func bytesFromUnsafe(ptr unsafe.Pointer, length int) []byte {
	if ptr == nil || length == 0 {
		return nil
	}
	out := make([]byte, length)
	copy(out, unsafe.Slice((*byte)(ptr), length))
	return out
}

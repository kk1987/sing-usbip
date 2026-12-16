//go:build linux

package main

// Control protocol of the passthrough policy: one command per line, one JSON
// object per reply line. Every successful reply carries the full status
// ({"ok":true,"default":...,"viewer":...,"devices":[...]}); a failed one is
// {"ok":false,"error":"..."}.
//
//	list
//	attach BUSID | detach BUSID      by hand, until the device is unplugged
//	rule BUSID always|never|none
//	allow BUSID on|off               let an internal (fixed) device be passed through
//	default on|off|auto
//	viewer front|back                the guest is (not) fullscreen and focused;
//	                                 back is implied when the connection closes

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/user"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/log"
	usbip "github.com/sagernet/sing-usbip"
	E "github.com/sagernet/sing/common/exceptions"
)

var connectionIDs atomic.Uint64

type controlReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	*policyStatus
}

func (p *passthroughPolicy) handleCommand(id uint64, line string) controlReply {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return controlReply{Error: "empty command"}
	}
	arg := func(i int) string {
		if i < len(fields) {
			return fields[i]
		}
		return ""
	}
	var err error
	switch fields[0] {
	case "list":
	case "attach", "detach":
		err = p.setPass(arg(1), fields[0] == "attach")
	case "rule":
		err = p.setRule(arg(1), arg(2))
	case "allow":
		switch arg(2) {
		case "on", "off":
			err = p.setAllow(arg(1), arg(2) == "on")
		default:
			err = E.New("allow BUSID on|off")
		}
	case "default":
		err = p.setDefault(arg(1))
	case "viewer":
		switch arg(1) {
		case "front", "back":
			p.setViewer(id, arg(1) == "front")
		default:
			err = E.New("viewer front|back")
		}
	default:
		err = E.New("unknown command ", fields[0])
	}
	if err != nil {
		return controlReply{Error: err.Error()}
	}
	status := p.status()
	return controlReply{OK: true, policyStatus: &status}
}

func (p *passthroughPolicy) serveConn(conn net.Conn) {
	defer conn.Close()
	id := connectionIDs.Add(1)
	defer p.setViewer(id, false)
	scanner := bufio.NewScanner(conn)
	encoder := json.NewEncoder(conn)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		reply := p.handleCommand(id, line)
		if !reply.OK {
			log.Info("policy: control ", strconv.Quote(line), ": ", reply.Error)
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if encoder.Encode(reply) != nil {
			return
		}
	}
}

func (p *passthroughPolicy) serve(ctx context.Context, listener net.Listener) {
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("policy: accept: ", err)
			}
			return
		}
		go p.serveConn(conn)
	}
}

func listenControlUnix(path, group string) (net.Listener, error) {
	_ = os.Remove(path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	gid := -1
	if group != "" {
		found, err := user.LookupGroup(group)
		if err != nil {
			listener.Close()
			return nil, err
		}
		gid, _ = strconv.Atoi(found.Gid)
	}
	if gid >= 0 {
		err = os.Chown(path, -1, gid)
		if err == nil {
			err = os.Chmod(path, 0o660)
		}
	} else {
		err = os.Chmod(path, 0o600)
	}
	if err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// setupPolicy loads the policy and installs it as the server's device
// filter; the returned function starts its control listeners once the
// server runs.
func setupPolicy(ctx context.Context, options *usbip.ServerOptions) (func(*usbip.ServerService) error, error) {
	if policyPath == "" {
		if controlSocket != "" || controlListen != "" {
			return nil, E.New("--control and --control-listen need --policy")
		}
		return nil, nil
	}
	policy, err := newPassthroughPolicy(policyPath)
	if err != nil {
		return nil, err
	}
	options.DeviceFilter = policy.filter
	return func(service *usbip.ServerService) error {
		policy.service = service
		if controlSocket != "" {
			listener, err := listenControlUnix(controlSocket, controlGroup)
			if err != nil {
				return E.Cause(err, "control socket")
			}
			log.Info("policy control at ", controlSocket)
			go policy.serve(ctx, listener)
		}
		if controlListen != "" {
			var listenConfig net.ListenConfig
			listener, err := listenConfig.Listen(ctx, "tcp", controlListen)
			if err != nil {
				return E.Cause(err, "control listener")
			}
			log.Info("policy control at ", listener.Addr())
			go policy.serve(ctx, listener)
		}
		// Devices plugged in before the policy had its service were
		// decided already; nothing else to do.
		return nil
	}, nil
}

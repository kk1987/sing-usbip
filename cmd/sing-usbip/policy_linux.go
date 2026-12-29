//go:build linux

package main

// Passthrough policy for "run --server --policy FILE": which local USB
// devices are exported, decided per device and changeable at run time over a
// small line protocol (see control_linux.go).
//
// Every device gets a decision when it is plugged in (a new busid, or the
// same busid with a new devnum) and keeps it until it is unplugged, unless it
// is changed by hand (attach/detach) or a rule or the default changes. The
// decision for a new device:
//
//   - Hubs and devices on a fixed (internal) port, as sysfs "removable"
//     reports it, are never exported.
//   - An "always" or "never" rule for the device decides.
//   - Otherwise the default decides: on, off, or auto. Auto exports the
//     device when the viewer reports that the guest is in front (fullscreen
//     and focused) at the moment the device appears. Losing focus later
//     does not take a device back. Auto keeps keyboards and mice with the
//     host: the viewer hands their input to the guest, so they work in both.
//
// Rules and the default live in FILE; the per-device decisions do not
// survive a restart of the server.

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sagernet/sing-box/log"
	usbip "github.com/sagernet/sing-usbip"
	E "github.com/sagernet/sing/common/exceptions"
)

const sysUSBDevices = "/sys/bus/usb/devices"

type policyDefault string

const (
	defaultOn   policyDefault = "on"
	defaultOff  policyDefault = "off"
	defaultAuto policyDefault = "auto"
)

type ruleMode string

const (
	ruleAlways ruleMode = "always"
	ruleNever  ruleMode = "never"
)

type plugState struct {
	devnum   string
	vendor   uint16
	product  uint16
	serial   string
	pass     bool
	override bool
	pending  bool // no decision yet: its interfaces are not there
	known    bool // input is
	input    bool // a keyboard or a mouse
}

type passthroughPolicy struct {
	path    string
	service *usbip.ServerService

	access  sync.Mutex
	def     policyDefault
	rules   map[string]ruleMode
	viewer  bool
	viewers map[uint64]bool
	plugs   map[string]*plugState
}

func newPassthroughPolicy(path string) (*passthroughPolicy, error) {
	p := &passthroughPolicy{
		path:    path,
		def:     defaultAuto,
		rules:   make(map[string]ruleMode),
		viewers: make(map[uint64]bool),
		plugs:   make(map[string]*plugState),
	}
	err := p.load()
	if err != nil {
		return nil, err
	}
	return p, nil
}

func deviceKeyString(vendor, product uint16, serial string) string {
	key := fmt.Sprintf("%04x:%04x", vendor, product)
	if serial != "" {
		key += ":" + url.PathEscape(serial)
	}
	return key
}

func parseKey(text string) (string, error) {
	parts := strings.SplitN(text, ":", 3)
	if len(parts) < 2 {
		return "", E.New("bad device key ", text, ": want VID:PID[:SERIAL]")
	}
	vendor, err := strconv.ParseUint(parts[0], 16, 16)
	if err != nil {
		return "", E.New("bad vendor id in ", text)
	}
	product, err := strconv.ParseUint(parts[1], 16, 16)
	if err != nil {
		return "", E.New("bad product id in ", text)
	}
	serial := ""
	if len(parts) == 3 {
		serial, err = url.PathUnescape(parts[2])
		if err != nil {
			return "", E.New("bad serial in ", text)
		}
	}
	return deviceKeyString(uint16(vendor), uint16(product), serial), nil
}

func (p *passthroughPolicy) load() error {
	file, err := os.Open(p.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	line := 0
	for scanner.Scan() {
		line++
		text := scanner.Text()
		if i := strings.IndexByte(text, '#'); i >= 0 {
			text = text[:i]
		}
		fields := strings.Fields(text)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return E.New(p.path, ":", line, ": want two fields")
		}
		switch fields[0] {
		case "default":
			switch policyDefault(fields[1]) {
			case defaultOn, defaultOff, defaultAuto:
				p.def = policyDefault(fields[1])
			default:
				return E.New(p.path, ":", line, ": default must be on, off or auto")
			}
		case string(ruleAlways), string(ruleNever):
			key, err := parseKey(fields[1])
			if err != nil {
				return E.Cause(err, p.path, ":", line)
			}
			p.rules[key] = ruleMode(fields[0])
		case "allow":
			// Internal devices could once be allowed; they no longer can be,
			// and the next save drops the line.
			log.Warn(p.path, ":", line, ": allow is gone, internal devices stay with the host")
		default:
			return E.New(p.path, ":", line, ": unknown directive ", fields[0])
		}
	}
	return scanner.Err()
}

func (p *passthroughPolicy) saveLocked() error {
	var b strings.Builder
	b.WriteString("# USB passthrough policy of sing-usbip (run --policy); rewritten when it is changed at run time.\n")
	b.WriteString("# default on|off|auto; always|never VID:PID[:SERIAL]\n")
	fmt.Fprintf(&b, "default %s\n", p.def)
	keys := make([]string, 0, len(p.rules))
	for key := range p.rules {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fmt.Fprintf(&b, "%s %s\n", p.rules[key], key)
	}
	err := os.MkdirAll(filepath.Dir(p.path), 0o755)
	if err != nil {
		return err
	}
	temp := p.path + ".tmp"
	err = os.WriteFile(temp, []byte(b.String()), 0o644)
	if err != nil {
		return err
	}
	return os.Rename(temp, p.path)
}

// lookup returns the entry of table for the device: the one with its serial
// if there is one, else the one for its vendor and product.
func lookup[V any](table map[string]V, vendor, product uint16, serial string) (string, V, bool) {
	if serial != "" {
		key := deviceKeyString(vendor, product, serial)
		if value, ok := table[key]; ok {
			return key, value, true
		}
	}
	key := deviceKeyString(vendor, product, "")
	value, ok := table[key]
	return key, value, ok
}

func readAttr(busid, name string) string {
	content, err := os.ReadFile(filepath.Join(sysUSBDevices, busid, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(content))
}

func isFixed(busid string) bool {
	return readAttr(busid, "removable") == "fixed"
}

// isStorage reports whether one of the device's interfaces is a mass storage one (class 0x08), such as a USB disk,
// a card reader or a dock's storage function.
func isStorage(busid string) bool {
	classes, _ := filepath.Glob(filepath.Join(sysUSBDevices, busid+":*", "bInterfaceClass"))
	for _, path := range classes {
		content, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(content)) == "08" {
			return true
		}
	}
	return false
}

// readInput reports whether the device is a keyboard or a mouse and nothing else: all its interfaces are HID (class
// 0x03) and one of them speaks the boot protocol of a keyboard (1) or a mouse (2). A game controller has no boot
// protocol; a security key that also types has a smart card interface. The device is announced before it is configured:
// ready is false until all its interfaces are there (and again while usbip-host has it).
func readInput(devices, busid string) (input, ready bool) {
	attr := func(name, attribute string) string {
		content, _ := os.ReadFile(filepath.Join(devices, name, attribute))
		return strings.TrimSpace(string(content))
	}
	interfaces, _ := filepath.Glob(filepath.Join(devices, busid+":*"))
	if count, err := strconv.Atoi(attr(busid, "bNumInterfaces")); err != nil || count == 0 || len(interfaces) != count {
		return false, false
	}
	other := false
	for _, path := range interfaces {
		name := filepath.Base(path)
		protocol := attr(name, "bInterfaceProtocol")
		switch attr(name, "bInterfaceClass") {
		case "":
			return false, false
		case "03":
			if attr(name, "bInterfaceSubClass") == "01" && (protocol == "01" || protocol == "02") {
				input = true
			}
		default:
			other = true
		}
	}
	return input && !other, true
}

// decideLocked decides about a device without a manual override.
func (p *passthroughPolicy) decideLocked(busid string, plug *plugState) {
	if !plug.known {
		plug.input, plug.known = readInput(sysUSBDevices, busid)
	}
	plug.pending = false
	if isFixed(busid) {
		plug.pass = false
		return
	}
	if _, rule, ok := lookup(p.rules, plug.vendor, plug.product, plug.serial); ok {
		plug.pass = rule == ruleAlways
		return
	}
	switch p.def {
	case defaultOn:
		plug.pass = true
	case defaultAuto:
		plug.pending = p.viewer && !plug.known && !plug.pass
		plug.pass = p.viewer && !plug.input && !plug.pending
	default:
		plug.pass = false
	}
}

// plugLocked returns the device's state, starting a new one (and deciding)
// when the device at busid is not the one seen there before.
func (p *passthroughPolicy) plugLocked(busid string, vendor, product uint16, serial string) *plugState {
	devnum := readAttr(busid, "devnum")
	plug, ok := p.plugs[busid]
	if ok && plug.devnum == devnum && plug.vendor == vendor && plug.product == product && plug.serial == serial {
		if !plug.pending {
			return plug
		}
	} else {
		plug = &plugState{devnum: devnum, vendor: vendor, product: product, serial: serial}
		p.plugs[busid] = plug
	}
	p.decideLocked(busid, plug)
	if plug.pending {
		return plug
	}
	log.Info("policy: ", busid, " ", deviceKeyString(vendor, product, serial), " plugged in, passthrough ", plug.pass,
		" (default ", string(p.def), ", viewer in front ", p.viewer, ", keyboard or mouse ", plug.input, ")")
	return plug
}

// filter is the server's DeviceFilter.
func (p *passthroughPolicy) filter(key usbip.DeviceKey) bool {
	p.access.Lock()
	defer p.access.Unlock()
	plug := p.plugLocked(key.BusID, key.VendorID, key.ProductID, key.Serial)
	return plug.pass && !isFixed(key.BusID)
}

// reapplyLocked re-decides every plugged device without a manual override,
// after a rule or the default changed.
func (p *passthroughPolicy) reapplyLocked() {
	for busid, plug := range p.plugs {
		if _, err := os.Stat(filepath.Join(sysUSBDevices, busid)); err != nil {
			delete(p.plugs, busid)
			continue
		}
		if plug.override {
			continue
		}
		p.decideLocked(busid, plug)
	}
}

func (p *passthroughPolicy) reconcile() {
	if p.service == nil {
		return
	}
	err := p.service.Reconcile()
	if err != nil {
		log.Warn("policy: reconcile: ", err)
	}
}

type policyDevice struct {
	busid   string
	vendor  uint16
	product uint16
	serial  string
	name    string
	class   string
}

func readPolicyDevice(busid string) (policyDevice, bool) {
	if strings.Contains(busid, ":") || strings.HasPrefix(busid, "usb") {
		return policyDevice{}, false
	}
	vendor, err := strconv.ParseUint(readAttr(busid, "idVendor"), 16, 16)
	if err != nil {
		return policyDevice{}, false
	}
	product, _ := strconv.ParseUint(readAttr(busid, "idProduct"), 16, 16)
	device := policyDevice{
		busid:   busid,
		vendor:  uint16(vendor),
		product: uint16(product),
		serial:  readAttr(busid, "serial"),
		class:   readAttr(busid, "bDeviceClass"),
	}
	device.name = readAttr(busid, "product")
	if device.name == "" {
		device.name = readAttr(busid, "manufacturer")
	}
	return device, true
}

func listPolicyDevices() []policyDevice {
	entries, err := os.ReadDir(sysUSBDevices)
	if err != nil {
		return nil
	}
	var devices []policyDevice
	for _, entry := range entries {
		device, ok := readPolicyDevice(entry.Name())
		if !ok || device.class == "09" {
			continue
		}
		devices = append(devices, device)
	}
	slices.SortFunc(devices, func(a, b policyDevice) int { return strings.Compare(a.busid, b.busid) })
	return devices
}

type deviceStatus struct {
	BusID    string `json:"busid"`
	Key      string `json:"key"`
	Name     string `json:"name"`
	Fixed    bool   `json:"fixed"`
	Storage  bool   `json:"storage"`
	Eligible bool   `json:"eligible"`
	Rule     string `json:"rule"`
	RuleKey  string `json:"rule_key,omitempty"`
	Pass     bool   `json:"pass"`
	Override bool   `json:"override"`
	State    string `json:"state"`
}

type policyStatus struct {
	Default string         `json:"default"`
	Viewer  bool           `json:"viewer"`
	Devices []deviceStatus `json:"devices"`
}

func (p *passthroughPolicy) status() policyStatus {
	exported := make(map[string]string)
	if p.service != nil {
		for _, info := range p.service.DeviceSnapshot() {
			exported[info.BusID] = info.State.String()
		}
	}
	p.access.Lock()
	defer p.access.Unlock()
	result := policyStatus{Default: string(p.def), Viewer: p.viewer, Devices: []deviceStatus{}}
	for _, device := range listPolicyDevices() {
		status := deviceStatus{
			BusID:   device.busid,
			Key:     deviceKeyString(device.vendor, device.product, device.serial),
			Name:    device.name,
			Fixed:   isFixed(device.busid),
			Storage: isStorage(device.busid),
		}
		if status.Name == "" {
			status.Name = fmt.Sprintf("%04x:%04x", device.vendor, device.product)
		}
		status.Eligible = !status.Fixed
		if key, rule, ok := lookup(p.rules, device.vendor, device.product, device.serial); ok {
			status.Rule, status.RuleKey = string(rule), key
		}
		plug, ok := p.plugs[device.busid]
		if ok && plug.devnum == readAttr(device.busid, "devnum") {
			status.Pass = plug.pass && status.Eligible
			status.Override = plug.override
		}
		// "host": Linux has it; "exported": waiting for the guest to import
		// it; "attached": the guest has it
		status.State = "host"
		switch exported[device.busid] {
		case "idle":
			status.State = "exported"
		case "attached":
			status.State = "attached"
		}
		result.Devices = append(result.Devices, status)
	}
	return result
}

func (p *passthroughPolicy) findDeviceLocked(busid string) (policyDevice, error) {
	device, ok := readPolicyDevice(busid)
	if !ok || device.class == "09" {
		return policyDevice{}, E.New("no such device: ", busid)
	}
	return device, nil
}

// setPass attaches or detaches a device by hand, until it is unplugged.
func (p *passthroughPolicy) setPass(busid string, pass bool) error {
	p.access.Lock()
	device, err := p.findDeviceLocked(busid)
	if err != nil {
		p.access.Unlock()
		return err
	}
	if pass && isFixed(busid) {
		p.access.Unlock()
		return E.New(busid, " is an internal device, which stays with the host")
	}
	plug := p.plugLocked(busid, device.vendor, device.product, device.serial)
	plug.pass, plug.override, plug.pending = pass, true, false
	p.access.Unlock()
	log.Info("policy: ", busid, " passthrough ", pass, " by hand")
	p.reconcile()
	return nil
}

// setRule sets the device's rule (always, never, or none to remove it). A new
// rule is keyed by the serial when the device has one; removing takes away
// the rule that applies to the device, which may be one for its vendor and
// product.
func (p *passthroughPolicy) setRule(busid, mode string) error {
	p.access.Lock()
	device, err := p.findDeviceLocked(busid)
	if err != nil {
		p.access.Unlock()
		return err
	}
	switch mode {
	case string(ruleAlways), string(ruleNever):
		if key, _, ok := lookup(p.rules, device.vendor, device.product, device.serial); ok {
			delete(p.rules, key)
		}
		p.rules[deviceKeyString(device.vendor, device.product, device.serial)] = ruleMode(mode)
	case "none":
		if key, _, ok := lookup(p.rules, device.vendor, device.product, device.serial); ok {
			delete(p.rules, key)
		}
	default:
		p.access.Unlock()
		return E.New("rule must be always, never or none")
	}
	if plug, ok := p.plugs[busid]; ok {
		plug.override = false
	}
	return p.commitLocked()
}

func (p *passthroughPolicy) setDefault(value string) error {
	switch policyDefault(value) {
	case defaultOn, defaultOff, defaultAuto:
	default:
		return E.New("default must be on, off or auto")
	}
	p.access.Lock()
	p.def = policyDefault(value)
	return p.commitLocked()
}

// commitLocked saves the file, re-decides and reconciles; it unlocks.
func (p *passthroughPolicy) commitLocked() error {
	err := p.saveLocked()
	p.reapplyLocked()
	p.access.Unlock()
	if err != nil {
		return E.Cause(err, "save ", p.path)
	}
	p.reconcile()
	return nil
}

// setViewer records whether the viewer connection id has the guest in front.
// The guest counts as in front while any viewer says so.
func (p *passthroughPolicy) setViewer(id uint64, front bool) {
	p.access.Lock()
	defer p.access.Unlock()
	if front {
		p.viewers[id] = true
	} else {
		delete(p.viewers, id)
	}
	now := len(p.viewers) > 0
	if now != p.viewer {
		log.Debug("policy: viewer in front ", now)
	}
	p.viewer = now
}

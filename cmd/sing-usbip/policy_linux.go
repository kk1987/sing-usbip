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
//   - Hubs are never exported. Devices on a fixed (internal) port, as sysfs
//     "removable" reports it, are not eligible unless listed with "allow";
//     an allowed fixed device is exported only by hand or by an "always"
//     rule, never by the default.
//   - An "always" or "never" rule for the device decides.
//   - Otherwise the default decides: on, off, or auto. Auto exports the
//     device when the viewer reports that the guest is in front (fullscreen
//     and focused) at the moment the device appears. Losing focus later
//     does not take a device back.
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
}

type passthroughPolicy struct {
	path    string
	service *usbip.ServerService

	access  sync.Mutex
	def     policyDefault
	rules   map[string]ruleMode
	allow   map[string]bool
	viewer  bool
	viewers map[uint64]bool
	plugs   map[string]*plugState
}

func newPassthroughPolicy(path string) (*passthroughPolicy, error) {
	p := &passthroughPolicy{
		path:    path,
		def:     defaultAuto,
		rules:   make(map[string]ruleMode),
		allow:   make(map[string]bool),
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
		case string(ruleAlways), string(ruleNever), "allow":
			key, err := parseKey(fields[1])
			if err != nil {
				return E.Cause(err, p.path, ":", line)
			}
			if fields[0] == "allow" {
				p.allow[key] = true
			} else {
				p.rules[key] = ruleMode(fields[0])
			}
		default:
			return E.New(p.path, ":", line, ": unknown directive ", fields[0])
		}
	}
	return scanner.Err()
}

func (p *passthroughPolicy) saveLocked() error {
	var b strings.Builder
	b.WriteString("# USB passthrough policy of sing-usbip (run --policy); rewritten when it is changed at run time.\n")
	b.WriteString("# default on|off|auto; always|never VID:PID[:SERIAL]; allow VID:PID[:SERIAL] (a fixed, internal device)\n")
	fmt.Fprintf(&b, "default %s\n", p.def)
	keys := make([]string, 0, len(p.rules))
	for key := range p.rules {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fmt.Fprintf(&b, "%s %s\n", p.rules[key], key)
	}
	keys = keys[:0]
	for key := range p.allow {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fmt.Fprintf(&b, "allow %s\n", key)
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

func (p *passthroughPolicy) allowedLocked(vendor, product uint16, serial string) bool {
	_, allowed, _ := lookup(p.allow, vendor, product, serial)
	return allowed
}

func (p *passthroughPolicy) eligibleLocked(busid string, vendor, product uint16, serial string) bool {
	return !isFixed(busid) || p.allowedLocked(vendor, product, serial)
}

// decideLocked is the decision for a device without a manual override.
func (p *passthroughPolicy) decideLocked(busid string, vendor, product uint16, serial string) bool {
	if !p.eligibleLocked(busid, vendor, product, serial) {
		return false
	}
	if _, rule, ok := lookup(p.rules, vendor, product, serial); ok {
		return rule == ruleAlways
	}
	if isFixed(busid) {
		return false
	}
	switch p.def {
	case defaultOn:
		return true
	case defaultAuto:
		return p.viewer
	default:
		return false
	}
}

// plugLocked returns the device's state, starting a new one (and deciding)
// when the device at busid is not the one seen there before.
func (p *passthroughPolicy) plugLocked(busid string, vendor, product uint16, serial string) *plugState {
	devnum := readAttr(busid, "devnum")
	plug, ok := p.plugs[busid]
	if ok && plug.devnum == devnum && plug.vendor == vendor && plug.product == product && plug.serial == serial {
		return plug
	}
	plug = &plugState{devnum: devnum, vendor: vendor, product: product, serial: serial}
	plug.pass = p.decideLocked(busid, vendor, product, serial)
	p.plugs[busid] = plug
	log.Info("policy: ", busid, " ", deviceKeyString(vendor, product, serial), " plugged in, passthrough ", plug.pass,
		" (default ", string(p.def), ", viewer in front ", p.viewer, ")")
	return plug
}

// filter is the server's DeviceFilter.
func (p *passthroughPolicy) filter(key usbip.DeviceKey) bool {
	p.access.Lock()
	defer p.access.Unlock()
	plug := p.plugLocked(key.BusID, key.VendorID, key.ProductID, key.Serial)
	if !p.eligibleLocked(key.BusID, key.VendorID, key.ProductID, key.Serial) {
		return false
	}
	return plug.pass
}

// reapplyLocked re-decides every plugged device without a manual override,
// after a rule, an allow entry or the default changed.
func (p *passthroughPolicy) reapplyLocked() {
	for busid, plug := range p.plugs {
		if _, err := os.Stat(filepath.Join(sysUSBDevices, busid)); err != nil {
			delete(p.plugs, busid)
			continue
		}
		if plug.override {
			continue
		}
		plug.pass = p.decideLocked(busid, plug.vendor, plug.product, plug.serial)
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
	Allowed  bool   `json:"allowed"`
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
			Allowed: p.allowedLocked(device.vendor, device.product, device.serial),
		}
		if status.Name == "" {
			status.Name = fmt.Sprintf("%04x:%04x", device.vendor, device.product)
		}
		status.Eligible = !status.Fixed || status.Allowed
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
	if pass && !p.eligibleLocked(busid, device.vendor, device.product, device.serial) {
		p.access.Unlock()
		return E.New(busid, " is an internal device; allow it first")
	}
	plug := p.plugLocked(busid, device.vendor, device.product, device.serial)
	plug.pass, plug.override = pass, true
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

func (p *passthroughPolicy) setAllow(busid string, allow bool) error {
	p.access.Lock()
	device, err := p.findDeviceLocked(busid)
	if err != nil {
		p.access.Unlock()
		return err
	}
	if allow {
		p.allow[deviceKeyString(device.vendor, device.product, device.serial)] = true
	} else {
		for {
			key, _, ok := lookup(p.allow, device.vendor, device.product, device.serial)
			if !ok {
				break
			}
			delete(p.allow, key)
		}
		if plug, ok := p.plugs[busid]; ok {
			plug.override = false
		}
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

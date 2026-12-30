package webui

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"rd450x-console/internal/kvm/vmedia"
	"rd450x-console/internal/rfb"
)

// ControlHandler executes out-of-band console actions (power, …) issued from the
// injected toolbar over the /control WebSocket. It is deliberately separate from
// the RFB video/input path (/websockify) so a control action never stalls
// framebuffer updates. A nil handler means controls are unavailable (e.g. the
// test-pattern mode with no BMC credentials).
type ControlHandler interface {
	// Power performs a power action ("on", "off", "acpi", "reset", "cycle").
	Power(ctx context.Context, action string) error
	// PowerStatus reports whether the host is currently powered on.
	PowerStatus(ctx context.Context) (on bool, err error)
}

// BMCController is the optional IPMI-only extension of ControlHandler: BMC
// reset, chassis identify, and boot device override have no IVTP equivalent,
// so only the IPMI power path implements it. The toolbar hides these controls
// unless the handler implements this interface (signalled to the browser via
// the ipmi flag on power.status replies), and the server rejects the actions
// when it doesn't.
type BMCController interface {
	// BMCReset restarts the management controller (cold = full reset).
	BMCReset(ctx context.Context, cold bool) error
	// Identify blinks the chassis identify LED for seconds (0 = off).
	Identify(ctx context.Context, seconds int) error
	// SetBootDevice sets the boot override ("default"|"pxe"|"disk"|"cd"|"bios").
	SetBootDevice(ctx context.Context, device string, persist bool) error
}

// VMediaController attaches a browser-backed virtual-media device to the host.
// The browser supplies the medium's bytes on demand (File.slice / WebUSB) via the
// backing's ReadAt/WriteAt, which ride the same /control WebSocket; the controller
// opens the AMI IUSB redirection (CD 5120 / FD 5122 / HD 5123) and serves the
// BMC's SCSI requests from that backing. A nil controller disables virtual media.
type VMediaController interface {
	// Attach opens a redirection for kind ("cd"|"fd"|"hd") backed by backing (a
	// medium of size bytes; writable enables host writes). The returned Mount runs
	// until its Close is called.
	Attach(ctx context.Context, kind string, backing vmedia.ReadWriter, size int64, writable bool) (Mount, error)
}

// Mount is an active virtual-media redirection; Close detaches it and releases the
// BMC web session opened for it.
type Mount interface {
	Close() error
}

// Binary control-frame opcodes (server → browser requests). See docs/kvm-vmedia.md.
const (
	opRead  = 0 // [op][dev][u32 reqId][u64 off][u32 len]            → response carries len bytes
	opWrite = 1 // [op][dev][u32 reqId][u64 off][u32 len][len bytes] → response carries only status
)

// Device bytes (frame[1]) tell the browser which mounted backing a request targets,
// so cd/fd/hd can be mounted in parallel over one /control socket. The response is
// unchanged — its globally-unique reqId already routes it back on the Go side.
const (
	devCD = 0
	devFD = 1
	devHD = 2
)

// kindToDev maps a vmedia kind ("cd"|"fd"|"hd") to its device byte. Unknown kinds
// default to devHD (the generic disk type), matching the browser's fallback.
func kindToDev(kind string) byte {
	switch kind {
	case "cd":
		return devCD
	case "fd":
		return devFD
	default:
		return devHD
	}
}

// browserOpTimeout bounds a single on-demand read/write round-trip to the browser.
// Disconnects unblock sooner via context cancellation; this only guards a browser
// that stays connected but stops answering.
const browserOpTimeout = 30 * time.Second

// maxControlFrame caps an inbound control frame. The vmedia read cache fetches a
// whole aligned window (vmedia.WindowSize) from the browser in ONE round-trip, so a
// read response frame can be that large — well above coder/websocket's 32 KiB
// default read limit. Size the limit to the window plus the small response header,
// or those frames silently fail and the host sees "no medium".
const maxControlFrame = vmedia.WindowSize + 4096

// maxTypeTextRunes bounds one Type request. The HID sink types each character
// as a paced press/release pair, so this is a practical UI limit (commands,
// credentials, short scripts), not a protocol limit.
const maxTypeTextRunes = 8192

// ctrlMsg is a JSON control command from the browser. Virtual-media sector data is
// binary and handled separately (see docs/kvm-vmedia.md); this struct covers the
// JSON control plane only.
type ctrlMsg struct {
	Type     string `json:"type"`
	Action   string `json:"action,omitempty"`
	Kind     string `json:"kind,omitempty"` // vmedia: cd|fd|hd
	Name     string `json:"name,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Writable bool   `json:"writable,omitempty"`
	Text     string `json:"text,omitempty"`    // type: text to send as keystrokes
	Device   string `json:"device,omitempty"`  // boot: default|pxe|disk|cd|bios
	Persist  bool   `json:"persist,omitempty"` // boot: apply to every boot
	Seconds  int    `json:"seconds,omitempty"` // bmc identify duration
}

// ctrlReply is a JSON response to the browser.
type ctrlReply struct {
	Type   string `json:"type"`
	OK     bool   `json:"ok"`
	Action string `json:"action,omitempty"`
	Kind   string `json:"kind,omitempty"`
	On     bool   `json:"on,omitempty"`
	IPMI   bool   `json:"ipmi,omitempty"` // power.status: BMC (IPMI-only) controls available
	State  string `json:"state,omitempty"`
	Error  string `json:"error,omitempty"`
}

// vmResp is a decoded binary response from the browser to one of our requests.
type vmResp struct {
	status byte
	data   []byte
}

// controlConn is one /control WebSocket session. A single read loop demultiplexes
// JSON control messages from binary virtual-media responses; all writes are
// serialized through wmu so JSON replies and binary sector requests never interleave
// on the wire. Several mounts (e.g. a CD and an HD) can be active at once, each
// running its own vmedia.Session goroutine that calls into request() concurrently —
// hence the locked pending map and atomic request id.
type controlConn struct {
	ctx    context.Context
	cancel context.CancelFunc
	ws     *websocket.Conn
	power  ControlHandler
	vmedia VMediaController
	typer  rfb.Sink

	wmu sync.Mutex // serializes every write to ws

	nextID  atomic.Uint32
	pmu     sync.Mutex
	pending map[uint32]chan vmResp

	mmu    sync.Mutex
	mounts map[string]Mount // active redirections keyed by kind (cd|fd|hd)
}

// serveControl runs one /control WebSocket until it closes or the parent context
// is cancelled, then tears down any mounts it opened.
func serveControl(parent context.Context, c *websocket.Conn, power ControlHandler, vm VMediaController, typer rfb.Sink) {
	ctx, cancel := context.WithCancel(parent)
	cc := &controlConn{
		ctx: ctx, cancel: cancel, ws: c,
		power: power, vmedia: vm, typer: typer,
		pending: map[uint32]chan vmResp{},
		mounts:  map[string]Mount{},
	}
	cc.serve()
}

func (cc *controlConn) serve() {
	// JSON control messages can trigger slow BMC round-trips (a power command, or a
	// vmedia login that opens a redirection). Handle them on a dedicated serialized
	// worker so they never block the read loop from delivering binary sector
	// responses — otherwise a power poll could stall host disk I/O.
	jsonCh := make(chan []byte, 16)
	go cc.jsonWorker(jsonCh)
	defer close(jsonCh) // runs second: lets the worker drain and exit
	defer cc.cleanup()  // runs first: cancels ctx and detaches mounts

	for {
		typ, data, err := cc.ws.Read(cc.ctx)
		if err != nil {
			return // closed / cancelled
		}
		switch typ {
		case websocket.MessageText:
			// Copy: the ws read buffer may be reused once Read is called again.
			select {
			case jsonCh <- append([]byte(nil), data...):
			case <-cc.ctx.Done():
				return
			}
		case websocket.MessageBinary:
			cc.handleBinaryResponse(data)
		}
	}
}

func (cc *controlConn) jsonWorker(ch chan []byte) {
	for data := range ch {
		cc.handleJSON(data)
	}
}

// cleanup cancels in-flight requests and detaches every mount this connection
// opened (releasing the BMC web sessions), so a closed tab or dropped socket never
// leaves a redirection — or a web session — orphaned on the card.
func (cc *controlConn) cleanup() {
	cc.cancel() // unblocks any request() waiting on cc.ctx

	cc.mmu.Lock()
	ms := cc.mounts
	cc.mounts = map[string]Mount{}
	cc.mmu.Unlock()
	for kind, mt := range ms {
		if err := mt.Close(); err != nil {
			log.Printf("control: detach %s on disconnect: %v", kind, err)
		}
	}
}

// ---- JSON control plane ----------------------------------------------------

func (cc *controlConn) handleJSON(data []byte) {
	var m ctrlMsg
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	switch m.Type {
	case "power":
		cc.handlePower(m)
	case "power.status":
		cc.handlePowerStatus()
	case "bmc":
		cc.handleBMC(m)
	case "boot":
		cc.handleBoot(m)
	case "type":
		cc.handleType(m)
	case "vmedia.attach":
		cc.handleAttach(m)
	case "vmedia.detach":
		cc.handleDetach(m)
	default:
		cc.reply(&ctrlReply{Type: "error", Error: "unknown control message: " + m.Type})
	}
}

func (cc *controlConn) handlePower(m ctrlMsg) {
	if cc.power == nil {
		cc.reply(&ctrlReply{Type: "power.result", Action: m.Action, Error: "power control unavailable (no BMC credentials)"})
		return
	}
	if err := cc.power.Power(cc.ctx, m.Action); err != nil {
		log.Printf("control: power %s failed: %v", m.Action, err)
		cc.reply(&ctrlReply{Type: "power.result", Action: m.Action, Error: err.Error()})
		return
	}
	log.Printf("control: power %s issued", m.Action)
	cc.reply(&ctrlReply{Type: "power.result", Action: m.Action, OK: true})
}

func (cc *controlConn) handlePowerStatus() {
	if cc.power == nil {
		cc.reply(&ctrlReply{Type: "power.status", Error: "unavailable"})
		return
	}
	// The ipmi flag tells the toolbar whether the IPMI-only BMC controls
	// (BMC reset, identify, boot override) exist on this power path; the
	// panel keeps them hidden unless it is set.
	_, ipmi := cc.power.(BMCController)
	on, err := cc.power.PowerStatus(cc.ctx)
	if err != nil {
		cc.reply(&ctrlReply{Type: "power.status", IPMI: ipmi, Error: err.Error()})
		return
	}
	cc.reply(&ctrlReply{Type: "power.status", OK: true, On: on, IPMI: ipmi})
}

// bmcController returns the IPMI-only BMC operations, or nil when the power
// path doesn't provide them (IVTP mode, or no BMC credentials).
func (cc *controlConn) bmcController() BMCController {
	bmc, _ := cc.power.(BMCController)
	return bmc
}

func (cc *controlConn) handleBMC(m ctrlMsg) {
	cc.reply(cc.bmcAction(m))
}

// bmcAction runs one BMC operation: "cold-reset", "warm-reset", or "identify".
func (cc *controlConn) bmcAction(m ctrlMsg) *ctrlReply {
	bmc := cc.bmcController()
	if bmc == nil {
		return &ctrlReply{Type: "bmc.result", Action: m.Action,
			Error: "BMC operations require the IPMI power path (-power ipmi)"}
	}
	var err error
	switch m.Action {
	case "cold-reset":
		err = bmc.BMCReset(cc.ctx, true)
	case "warm-reset":
		err = bmc.BMCReset(cc.ctx, false)
	case "identify":
		err = bmc.Identify(cc.ctx, m.Seconds)
	default:
		return &ctrlReply{Type: "bmc.result", Action: m.Action, Error: "unknown BMC action: " + m.Action}
	}
	if err != nil {
		log.Printf("control: bmc %s failed: %v", m.Action, err)
		return &ctrlReply{Type: "bmc.result", Action: m.Action, Error: err.Error()}
	}
	log.Printf("control: bmc %s issued", m.Action)
	return &ctrlReply{Type: "bmc.result", Action: m.Action, OK: true}
}

func (cc *controlConn) handleBoot(m ctrlMsg) {
	cc.reply(cc.bootDevice(m))
}

// bootDevice sets the boot device override (next boot, or every boot when
// persist is set).
func (cc *controlConn) bootDevice(m ctrlMsg) *ctrlReply {
	bmc := cc.bmcController()
	if bmc == nil {
		return &ctrlReply{Type: "boot.result", Action: m.Device,
			Error: "boot override requires the IPMI power path (-power ipmi)"}
	}
	if err := bmc.SetBootDevice(cc.ctx, m.Device, m.Persist); err != nil {
		log.Printf("control: boot device %s (persist=%v) failed: %v", m.Device, m.Persist, err)
		return &ctrlReply{Type: "boot.result", Action: m.Device, Error: err.Error()}
	}
	log.Printf("control: boot device %s set (persist=%v)", m.Device, m.Persist)
	return &ctrlReply{Type: "boot.result", Action: m.Device, OK: true}
}

func (cc *controlConn) handleType(m ctrlMsg) {
	cc.reply(cc.typeText(m.Text))
}

// typeText validates one Type request and hands the text to the HID sink,
// whose CutText path translates characters into keystrokes: capital letters
// and shifted punctuation carry Shift, and each line break becomes Enter.
// The text itself is never logged — it may be a password.
func (cc *controlConn) typeText(text string) *ctrlReply {
	if cc.typer == nil {
		return &ctrlReply{Type: "type.result", Error: "typing unavailable (no BMC session)"}
	}
	text = normalizeTypeText(text)
	if text == "" {
		return &ctrlReply{Type: "type.result", Error: "enter text to type"}
	}
	n := utf8.RuneCountInString(text)
	if n > maxTypeTextRunes {
		return &ctrlReply{Type: "type.result", Error: "text too long (max 8192 characters)"}
	}
	log.Printf("control: typing %d characters as keystrokes", n)
	cc.typer.CutText(text)
	return &ctrlReply{Type: "type.result", OK: true}
}

// normalizeTypeText folds CRLF and lone CR line endings to LF, so one line
// break in the prompt sends exactly one Enter keystroke (the HID layer maps
// both CR and LF to Enter and would otherwise double-send for CRLF text).
func normalizeTypeText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

func (cc *controlConn) handleAttach(m ctrlMsg) {
	if cc.vmedia == nil {
		cc.reply(&ctrlReply{Type: "vmedia.status", Kind: m.Kind, State: "error",
			Error: "virtual media unavailable (no BMC credentials)"})
		return
	}
	if m.Size <= 0 {
		cc.reply(&ctrlReply{Type: "vmedia.status", Kind: m.Kind, State: "error", Error: "invalid medium size"})
		return
	}
	backing := newBrowserBacking(cc, kindToDev(m.Kind), m.Size, m.Writable)
	mt, err := cc.vmedia.Attach(cc.ctx, m.Kind, backing, m.Size, m.Writable)
	if err != nil {
		log.Printf("control: vmedia attach %s (%s, %d bytes): %v", m.Kind, m.Name, m.Size, err)
		cc.reply(&ctrlReply{Type: "vmedia.status", Kind: m.Kind, State: "error", Error: err.Error()})
		return
	}
	cc.setMount(m.Kind, mt)
	log.Printf("control: vmedia attached %s %q (%d bytes, writable=%v)", m.Kind, m.Name, m.Size, m.Writable)
	cc.reply(&ctrlReply{Type: "vmedia.status", Kind: m.Kind, State: "mounted"})
}

func (cc *controlConn) handleDetach(m ctrlMsg) {
	cc.mmu.Lock()
	mt := cc.mounts[m.Kind]
	delete(cc.mounts, m.Kind)
	cc.mmu.Unlock()
	if mt != nil {
		if err := mt.Close(); err != nil {
			log.Printf("control: vmedia detach %s: %v", m.Kind, err)
		}
	}
	cc.reply(&ctrlReply{Type: "vmedia.status", Kind: m.Kind, State: "unmounted"})
}

// setMount stores a mount, detaching any previous mount of the same kind first.
func (cc *controlConn) setMount(kind string, mt Mount) {
	cc.mmu.Lock()
	old := cc.mounts[kind]
	cc.mounts[kind] = mt
	cc.mmu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (cc *controlConn) reply(r *ctrlReply) {
	if r == nil {
		return
	}
	cc.wmu.Lock()
	defer cc.wmu.Unlock()
	if err := wsjson.Write(cc.ctx, cc.ws, r); err != nil {
		cc.cancel()
	}
}

// ---- binary virtual-media plane -------------------------------------------

// request sends one binary request to the browser and waits for the matching
// response (correlated by id). op is opRead/opWrite; dev selects the target backing
// (devCD/devFD/devHD) so parallel mounts route to the right source in the browser;
// data is the write payload (nil for reads).
func (cc *controlConn) request(op, dev byte, off uint64, length uint32, data []byte) (vmResp, error) {
	id := cc.nextID.Add(1)
	ch := make(chan vmResp, 1)
	cc.pmu.Lock()
	cc.pending[id] = ch
	cc.pmu.Unlock()
	defer func() {
		cc.pmu.Lock()
		delete(cc.pending, id)
		cc.pmu.Unlock()
	}()

	// [u8 op][u8 dev][u32 reqId][u64 offset][u32 len][data…] — big-endian, matching
	// the browser's onBinaryRequest. The dev byte routes the request to one of the
	// parallel backings; reqId routes the response back here.
	frame := make([]byte, 18+len(data))
	frame[0] = op
	frame[1] = dev
	binary.BigEndian.PutUint32(frame[2:6], id)
	binary.BigEndian.PutUint64(frame[6:14], off)
	binary.BigEndian.PutUint32(frame[14:18], length)
	copy(frame[18:], data)

	if err := cc.writeBinary(frame); err != nil {
		return vmResp{}, err
	}

	timer := time.NewTimer(browserOpTimeout)
	defer timer.Stop()
	select {
	case <-cc.ctx.Done():
		return vmResp{}, cc.ctx.Err()
	case <-timer.C:
		return vmResp{}, errBrowserTimeout
	case r := <-ch:
		return r, nil
	}
}

func (cc *controlConn) writeBinary(b []byte) error {
	cc.wmu.Lock()
	defer cc.wmu.Unlock()
	return cc.ws.Write(cc.ctx, websocket.MessageBinary, b)
}

// handleBinaryResponse routes a browser response — [u32 reqId][u8 status][data…] —
// to the request() waiting on that id.
func (cc *controlConn) handleBinaryResponse(b []byte) {
	if len(b) < 5 {
		return
	}
	id := binary.BigEndian.Uint32(b[0:4])
	r := vmResp{status: b[4]}
	if len(b) > 5 {
		r.data = append([]byte(nil), b[5:]...) // copy: the ws read buffer may be reused
	}
	cc.pmu.Lock()
	ch := cc.pending[id]
	cc.pmu.Unlock()
	if ch != nil {
		ch <- r // buffered (cap 1); request() always drains or has timed out/cancelled
	}
}

package kvm

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"rd450x-console/internal/config"
	"rd450x-console/internal/kvm/codec"
	"rd450x-console/internal/power"
	"rd450x-console/internal/rfb"
	"rd450x-console/internal/webui"
)

// powerControl adapts *power.Controller to webui.ControlHandler, mapping the
// toolbar's string actions onto typed chassis-control commands.
type powerControl struct{ c *power.Controller }

// ivtpPowerControl is a webui.ControlHandler that drives chassis power
// in-band over the live KVM session (IVTP types 34/35/36, see power.go).
// Like the HID sink it is late-binding: the BMC client publishes itself
// once connected, and calls before that fail politely.
type ivtpPowerControl struct {
	mu sync.Mutex
	cl *Client
}

func (p *ivtpPowerControl) setClient(c *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cl = c
}

func (p *ivtpPowerControl) client() (*Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cl == nil {
		return nil, fmt.Errorf("ivtp power: KVM session not connected yet")
	}
	return p.cl, nil
}

func (p *ivtpPowerControl) Power(ctx context.Context, action string) error {
	cl, err := p.client()
	if err != nil {
		return err
	}
	var a PowerAction
	switch action {
	case "on":
		a = PowerOn
	case "off":
		a = PowerOffImmediate
	case "acpi":
		a = PowerSoftReset
	case "reset":
		a = PowerHardReset
	case "cycle":
		a = PowerCycle
	default:
		return fmt.Errorf("ivtp power: unknown action %q", action)
	}
	return cl.PowerControl(ctx, a)
}

func (p *ivtpPowerControl) PowerStatus(ctx context.Context) (bool, error) {
	cl, err := p.client()
	if err != nil {
		return false, err
	}
	return cl.PowerStatus(ctx)
}

func (p powerControl) Power(ctx context.Context, action string) error {
	return p.c.Do(ctx, power.Action(action))
}

func (p powerControl) PowerStatus(ctx context.Context) (bool, error) {
	return p.c.Status(ctx)
}

// The IPMI power path also provides the BMC operations (webui.BMCController);
// the IVTP handler deliberately does not, so the toolbar hides them there.
func (p powerControl) BMCReset(ctx context.Context, cold bool) error {
	return p.c.BMCReset(ctx, cold)
}

func (p powerControl) Identify(ctx context.Context, seconds int) error {
	return p.c.Identify(ctx, seconds)
}

func (p powerControl) SetBootDevice(ctx context.Context, device string, persist bool) error {
	return p.c.SetBootDevice(ctx, device, persist)
}

// RunCommand implements `rd450x-console kvm`.
//
// It starts a local web server hosting the embedded noVNC client and acts as the
// RFB (VNC) server behind it. When credentials are present it connects to the
// BMC, completes the IVTP handshake, decodes the ASPEED video stream into RGB
// frames for noVNC, and forwards browser keyboard/mouse events back as USB HID
// reports. Without credentials it serves an animated test pattern so the
// noVNC↔RFB pipeline is still verifiable end-to-end.
func RunCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("kvm", flag.ContinueOnError)
	host := fs.String("host", "", "BMC host (default: IPMI_HOST)")
	user := fs.String("user", "", "BMC user (default: IPMI_USER)")
	port := fs.Int("port", 7582, "KVM video port")
	useTLS := fs.Bool("tls", true, "wrap the video socket in TLS (kvmsecure)")
	listen := fs.String("listen", "127.0.0.1:6080", "local web server address")
	noBrowser := fs.Bool("no-browser", false, "do not open a browser automatically")
	jnlpFile := fs.String("jnlp", "", "load the session from a saved JViewer .jnlp file instead of web login (no password needed)")
	proxyChain := fs.String("proxy", "", "comma-separated HTTP CONNECT proxy chain (host:port,...) used to reach the BMC")
	singlePort := fs.String("singleport", "auto", "AMI single-port tunnel mode: auto (follow the jnlp -singleportenabled), on, or off")
	legacyValidate := fs.Bool("legacy-validate", false, "use the older JViewer validation flow (type 21 + 324-byte validate packet, no keepalive); default: on when single-port mode is on")
	powerMode := fs.String("power", "ipmi", "power control transport: ipmi (out-of-band RMCP+ chassis control) or ivtp (in-band over the KVM session, IVTP types 34/35/36)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Which flags were explicitly set (unset flags defer to the BMC's own
	// config carried in the session jnlp).
	flagSet := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { flagSet[f.Name] = true })
	spMode := ""
	switch *singlePort {
	case "auto":
	case "on", "off":
		spMode = *singlePort
	default:
		return fmt.Errorf("invalid -singleport value %q (want auto|on|off)", *singlePort)
	}
	var legacyPtr *bool
	if flagSet["legacy-validate"] {
		legacyPtr = legacyValidate
	}
	proxies := splitChain(*proxyChain)

	// A cancellable child context so a signal tears down both the web server
	// and the BMC client. A noVNC disconnect only releases the BMC session
	// (see sessionDemand); the bridge keeps serving for the next viewer.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	creds := config.Load(*host, *user)

	var (
		src       rfb.Source
		sink      rfb.Sink
		control   webui.ControlHandler
		vmediaCtl webui.VMediaController
		demand    *sessionDemand
	)

	if (creds.Host != "" && creds.User != "" && creds.Password != "") || *jnlpFile != "" {
		// Power control defaults to standard IPMI chassis control over
		// RMCP+ (UDP 623), independent of the KVM video port. With
		// -power ivtp it rides the KVM session instead (IVTP 34/35/36);
		// the handler binds to the live client once connected.
		var ivtpCtl *ivtpPowerControl
		switch *powerMode {
		case "ipmi":
			control = powerControl{power.New(creds.Host, config.PortOr(623), creds.User, creds.Password)}
		case "ivtp":
			ivtpCtl = &ivtpPowerControl{}
			control = ivtpCtl
		default:
			return fmt.Errorf("invalid -power value %q (want ipmi|ivtp)", *powerMode)
		}
		// Virtual media opens an AMI IUSB redirection per attach, backed by bytes
		// the browser streams on demand (File.slice / WebUSB). It reuses the KVM
		// client's web session for auth, so the live client is published to it once
		// connected (below).
		vmCtl := newVMediaControl(creds.Host)
		vmediaCtl = vmCtl
		// Real BMC: a dynamic FrameSource fed by decoded video, and a HID Sink
		// driving keyboard/mouse. Both are created up front so the BMC client's
		// OnFrame and the sink are wired before Run starts.
		const initW, initH = 1024, 768
		fsrc := rfb.NewFrameSource(initW, initH)
		// The BMC connects asynchronously, so the real HID sink isn't available
		// until then. A late-binding sink discards input until it is published,
		// avoiding a data race on the pointer.
		late := newLateSink()
		src = fsrc
		sink = late
		demand = newSessionDemand()
		go connectBMC(ctx, demand, Options{
			Host: creds.Host, Port: *port, TLS: *useTLS, TLSSet: flagSet["tls"], User: creds.User,
			JNLPFile: *jnlpFile, Proxies: proxies, SinglePort: spMode, LegacyValidate: legacyPtr,
		}, creds.Password, fsrc, late, vmCtl, ivtpCtl)
	} else {
		log.Printf("kvm: IPMI_USER/IPMI_PASSWORD not set — serving test pattern only")
		src = rfb.NewTestPattern(ctx, 1024, 768)
		sink = rfb.NopSink()
	}

	var onActive, onIdle func()
	if demand != nil {
		onActive, onIdle = demand.acquire, demand.release
	}
	return webui.Serve(ctx, *listen, src, sink, !*noBrowser, onActive, onIdle, control, vmediaCtl)
}

// Reconnect backoff bounds for connectBMC: BMCs wedge and recover (or get
// cold-reset) on their own schedule, so a failed handshake or dropped
// session retries indefinitely instead of leaving a dead console.
const (
	reconnectMinBackoff = 2 * time.Second
	reconnectMaxBackoff = 60 * time.Second
	// A session that stayed up at least this long resets the backoff;
	// instant drops keep backing off so a refusing BMC isn't hammered.
	reconnectResetAfter = 30 * time.Second
)

// nextBackoff doubles cur up to the cap.
func nextBackoff(cur time.Duration) time.Duration {
	if cur *= 2; cur > reconnectMaxBackoff {
		return reconnectMaxBackoff
	}
	return cur
}

// sessionDemand gates the BMC session on viewer presence: the session is
// held only while a noVNC viewer is connected (plus webui's idle grace), so
// an unwatched bridge doesn't squat on the card's tiny session pool — and
// releasing it doesn't exit the process, so no supervisor restart cycle.
type sessionDemand struct {
	mu      sync.Mutex
	want    bool
	changed chan struct{} // closed+replaced on every state change
	cancel  context.CancelFunc
}

func newSessionDemand() *sessionDemand {
	return &sessionDemand{changed: make(chan struct{})}
}

func (d *sessionDemand) signalLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

// acquire marks a viewer present; connectBMC (re)connects if needed.
func (d *sessionDemand) acquire() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.want {
		d.want = true
		d.signalLocked()
	}
}

// release marks the last viewer gone and cancels any live session, whose
// deferred Close logs out a self-minted web session.
func (d *sessionDemand) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.want {
		d.want = false
		d.signalLocked()
	}
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
}

func (d *sessionDemand) wanted() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.want
}

// wait blocks until a viewer wants the session or ctx ends.
func (d *sessionDemand) wait(ctx context.Context) bool {
	for {
		d.mu.Lock()
		want, changed := d.want, d.changed
		d.mu.Unlock()
		if want {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// sessionCtx derives the per-session context release() cancels. If demand
// was already released, the returned context is cancelled up front.
func (d *sessionDemand) sessionCtx(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.want {
		d.cancel = cancel
	} else {
		cancel()
	}
	return ctx
}

// connectBMC establishes the BMC session, wires decoded frames into fsrc and
// builds the HID sink, publishing it through late for the RFB server. It also
// publishes the live client to vmCtl so virtual media can reuse the web session.
// Connect failures and session drops retry with backoff until ctx ends; while
// disconnected, input is discarded and vmedia/IVTP report not-ready.
func connectBMC(ctx context.Context, demand *sessionDemand, opts Options, password string, fsrc *rfb.FrameSource, late *lateSink, vmCtl *vmediaControl, ivtpCtl *ivtpPowerControl) {
	backoff := reconnectMinBackoff
	for {
		if !demand.wait(ctx) {
			return
		}
		sctx := demand.sessionCtx(ctx)
		start := time.Now()
		c, err := Connect(sctx, opts, password)
		if err == nil {
			log.Printf("kvm: connected to BMC %s:%d, streaming video fragments", opts.Host, opts.Port)
			vmCtl.setClient(c)
			if ivtpCtl != nil {
				ivtpCtl.setClient(c)
			}
			hid := NewSink(sctx, c, 1024, 768)
			c.OnFrame = func(f *codec.Frame) {
				fsrc.Update(f.W, f.H, f.Pix)
				hid.SetFrameSize(f.W, f.H)
			}
			late.set(hid)
			err = c.Run(sctx) // defers Close: logs out a self-minted web session
			late.set(rfb.NopSink())
			vmCtl.setClient(nil)
			if ivtpCtl != nil {
				ivtpCtl.setClient(nil)
			}
			if ctx.Err() != nil {
				return
			}
			if !demand.wanted() {
				log.Printf("kvm: BMC session released (no viewer)")
				backoff = reconnectMinBackoff
				continue
			}
			log.Printf("kvm: BMC session ended: %v", err)
		} else {
			if ctx.Err() != nil {
				return
			}
			if !demand.wanted() {
				backoff = reconnectMinBackoff
				continue
			}
			log.Printf("kvm: BMC connect failed: %v", err)
		}
		if time.Since(start) >= reconnectResetAfter {
			backoff = reconnectMinBackoff
		}
		log.Printf("kvm: reconnecting to BMC in %s", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = nextBackoff(backoff)
	}
}

// splitChain parses the -proxy flag into a list of host:port proxies.
func splitChain(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

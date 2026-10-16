package kvm

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"rd450x-console/internal/kvm/codec"
)

const keepAliveInterval = 5 * time.Second

// maxFrameBytes caps the reassembled video frame. A 1080p ASPEED frame is well
// under this; the bound just stops a malformed or hostile stream (huge h.Size,
// or an endless run of non-terminal fragments) from growing the buffer until it
// exhausts memory before the codec can reject it.
const maxFrameBytes = 8 << 20 // 8 MiB

// FrameFunc is called with each fully decoded video frame.
type FrameFunc func(f *codec.Frame)

// Client speaks the BMC's IVTP KVM protocol over one TCP/TLS socket.
type Client struct {
	conn net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex // serializes writes
	dec  *codec.Decoder

	webHost   string // for releasing the web session on close
	webCookie string
	webToken  string            // STOKEN, reused for virtual-media auth
	webArgs   map[string]string // parsed jnlp args (vmedia ports, vmsecure)

	legacy     bool // older JViewer validation flow (no keepalive/reconnect)
	ownSession bool // we minted the web session, so Close logs it out

	// IVTP power (types 34/35/36): one-shot response waiters by opcode,
	// plus the last observed power state. See power.go.
	powerMu      sync.Mutex
	powerWaiters map[uint16]chan uint16
	powerOn      atomic.Bool
	powerKnown   atomic.Bool

	OnFrame FrameFunc // optional; invoked on each decoded frame
}

// Options configure a KVM connection.
type Options struct {
	Host string
	Port int  // video port, default 7582 (single-port mode: the jnlp -kvmport)
	TLS  bool // kvmsecure
	User string

	// TLSSet records whether TLS was explicitly chosen (command-line flag).
	// When false and the session's jnlp carries a -kvmsecure argument, that
	// argument decides instead — matching how JViewer follows the BMC config.
	TLSSet bool

	// JNLPFile, when set, loads the session from a saved JViewer .jnlp file
	// instead of logging into the web UI (the password is then unused).
	JNLPFile string

	// Proxies is an optional chain of HTTP CONNECT proxies (host:port)
	// used to reach the BMC when it is not directly routable.
	Proxies []string

	// SinglePort selects the AMI single-port tunnel mode: "" or "auto"
	// follows the session jnlp's -singleportenabled argument; "on"/"off"
	// force it either way.
	SinglePort string

	// LegacyValidate selects the older JViewer session-validation flow
	// (type=21 web-token packet + 324-byte validate packet, resume sent
	// immediately, no keepalive/reconnect packets). nil means: use it when
	// single-port mode is active (the BMCs that need single-port mode ship
	// the older client), otherwise use the modern flow.
	LegacyValidate *bool
}

// Connect obtains a web session (web login, or a saved jnlp file when
// opts.JNLPFile is set), opens the video socket, and completes the IVTP
// handshake (validate → resume). The password is used only for the web
// login and is never stored or logged.
func Connect(ctx context.Context, opts Options, password string) (*Client, error) {
	// Session acquisition. FetchLaunchArgs (rather than Login) so we keep
	// the full jnlp arg map: the virtual-media path reuses this session's
	// token and needs the per-device ports and vmsecure flag carried in the
	// same response.
	var (
		args       map[string]string
		sess       WebSession
		ownSession bool // true when we minted the session via web login
	)
	if opts.JNLPFile != "" {
		var err error
		args, sess, err = LoadJNLPFile(opts.JNLPFile)
		if err != nil {
			return nil, err
		}
		if opts.Host == "" {
			opts.Host = args["hostname"] // the jnlp names its BMC
		}
		log.Printf("kvm: session loaded from jnlp file (token %d bytes)", len(sess.Token))
	} else {
		var cookie string
		var err error
		args, cookie, err = fetchLaunchArgs(ctx, opts.Host, opts.User, password, opts.Proxies)
		if err != nil {
			return nil, err
		}
		token := args["kvmtoken"]
		if token == "" {
			Logout(opts.Host, cookie)
			return nil, fmt.Errorf("launch jnlp: no -kvmtoken in response (parsed %d args)", len(args))
		}
		webcookie := args["webcookie"]
		if webcookie == "" {
			webcookie = cookie
		}
		sess = WebSession{Token: token, Cookie: webcookie}
		ownSession = true
		log.Printf("kvm: web session established (token %d bytes)", len(token))
	}
	releaseSession := func() {
		// Only log out sessions we minted; a session from a user's own
		// jnlp file belongs to their browser session.
		if ownSession {
			Logout(opts.Host, sess.Cookie)
		}
	}

	// Resolve connection parameters from the session's jnlp config, the way
	// JViewer itself does (explicit options still win).
	singlePort := opts.SinglePort == "on" ||
		(opts.SinglePort != "off" && args["singleportenabled"] == "1")
	legacy := singlePort
	if opts.LegacyValidate != nil {
		legacy = *opts.LegacyValidate
	}
	useTLS := opts.TLS
	if !opts.TLSSet {
		if v, ok := args["kvmsecure"]; ok {
			useTLS = v == "1"
		}
	}
	port := opts.Port
	switch {
	case singlePort:
		// In single-port mode the "KVM port" is the web port everything is
		// tunnelled through (jnlp -kvmport, typically 80).
		if p := portOr(args["kvmport"], 0); p > 0 {
			port = p
		} else if port == 0 {
			port = 80
		}
	case port == 0:
		port = 7582
	}

	conn, err := dialProxied(opts.Host, port, useTLS, opts.Proxies)
	if err != nil {
		releaseSession()
		return nil, fmt.Errorf("dial video port: %w", err)
	}
	br := bufio.NewReaderSize(conn, 1<<16)
	if singlePort {
		securePort := portOr(args["websecureport"], 443)
		if err := singlePortHandshake(conn, br, opts.Host, securePort, sess.Cookie, "VIDEO"); err != nil {
			conn.Close()
			releaseSession()
			return nil, err
		}
		log.Printf("kvm: single-port tunnel established (web port %d, secure port %d)", port, securePort)
	}

	c := &Client{
		conn:       conn,
		r:          br,
		dec:        codec.New(),
		webHost:    opts.Host,
		webCookie:  sess.Cookie,
		webToken:   sess.Token,
		webArgs:    args,
		legacy:     legacy,
		ownSession: ownSession,
	}

	// Bound the handshake: after the TCP/TLS dial, a BMC that stops responding
	// mid-handshake would otherwise block this goroutine forever (the read loop
	// itself is unbounded by design — frames arrive continuously). Clear the
	// deadline once validated so the steady video stream is not time-limited.
	conn.SetDeadline(time.Now().Add(dialTimeout))
	if err := c.handshake(sess, opts.User); err != nil {
		conn.Close()
		releaseSession()
		return nil, err
	}
	conn.SetDeadline(time.Time{})

	// Keep the web session alive. It minted the kvmtoken and allocated the video
	// session, but virtual media reuses that same token to authenticate its IUSB
	// redirection (internal/kvm/vmediactl.go), so we no longer release it after the
	// handshake. The session is logged out when the KVM client closes (Close),
	// tearing down video and virtual media together.
	log.Printf("kvm: web session retained for virtual-media reuse")
	return c, nil
}

// VMediaSession returns the live web-session token and the parsed jnlp arg map
// (per-device vmedia ports, vmsecure). The virtual-media path uses these to open an
// IUSB redirection by reusing this KVM session instead of opening a new web login.
func (c *Client) VMediaSession() (token string, args map[string]string) {
	return c.webToken, c.webArgs
}

func (c *Client) handshake(sess WebSession, user string) error {
	sentValidate := false // legacy flow: validate at most once
	// The BMC handshake is reactive: on connect the card first sends
	// SESSION_ACCEPTED (23) with the active-client list; only then does the client
	// reply with VALIDATE_VIDEO_SESSION (18), and the card returns the validate
	// response (19). Sending validate before 23 makes the card reject it with
	// status 3 (INVALID_VIDEO_SESSION_INFO).
	for {
		h, err := readHeader(c.r)
		if err != nil {
			return fmt.Errorf("handshake read: %w", err)
		}
		switch h.Type {
		case opSessionAccepted:
			if h.Size > 0 {
				if _, err := c.r.Discard(int(h.Size)); err != nil {
					return fmt.Errorf("read session-accepted body: %w", err)
				}
			}
			if c.legacy {
				// Older JViewer flow (JViewerApp.OnsendWebsessionToken):
				// present the web-token packet (21) and the 324-byte
				// validate packet (18), then send RESUME immediately —
				// the type=19 verdict is still read and enforced below,
				// but the legacy client does not wait for it first.
				if sentValidate {
					continue
				}
				sentValidate = true
				if err := c.write(buildWebTokenPacket(sess.Cookie)); err != nil {
					return fmt.Errorf("send web token: %w", err)
				}
				ip, _ := localAddrInfo(c.conn)
				if err := c.write(buildLegacyValidatePacket(sess.Token, ip, user)); err != nil {
					return fmt.Errorf("send validate (legacy): %w", err)
				}
				if err := c.sendHeader(opResumeRedirection, 0); err != nil {
					return fmt.Errorf("send resume (legacy): %w", err)
				}
				continue
			}
			// With KVM reconnect enabled (oemfeatures & 32, which this BMC sets),
			// JViewer sends a bodyless CONNECTION_COMPLETE (58) before the validate.
			// Without it the card treats the validate as a reconnect with mismatched
			// info and replies status 3 ("Invalid Session Information To Reconnect").
			if err := c.sendHeader(opConnectionComplete, 0); err != nil {
				return fmt.Errorf("send connection-complete: %w", err)
			}
			ip, mac := localAddrInfo(c.conn)
			pkt := buildValidatePacket(sess.Token, ip, user, mac)
			if err := c.write(pkt); err != nil {
				return fmt.Errorf("send validate: %w", err)
			}

		case opValidateVideoResp:
			body := make([]byte, h.Size)
			if _, err := io.ReadFull(c.r, body); err != nil {
				return fmt.Errorf("read validate body: %w", err)
			}
			if c.legacy {
				// Legacy verdict semantics (KVMClient.onValidateSession):
				// 0 = invalid session, 2 = KVM disabled on the BMC,
				// anything else = valid (and the header status carries
				// our session id). RESUME was already sent.
				if len(body) == 0 {
					return fmt.Errorf("session rejected by BMC (empty validate response)")
				}
				switch body[0] {
				case 0:
					return fmt.Errorf("session rejected by BMC (invalid session)")
				case 2:
					return fmt.Errorf("session rejected by BMC (KVM disabled)")
				}
				log.Printf("kvm: video session validated (legacy, session id %d)", h.Status)
				return nil
			}
			if len(body) == 0 || body[0] != 1 { // 1 = VALID_SESSION
				return fmt.Errorf("session rejected by BMC (status %v)", body)
			}
			log.Printf("kvm: video session validated")
			if err := c.sendHeader(opResumeRedirection, 0); err != nil {
				return fmt.Errorf("send resume: %w", err)
			}
			return nil

		case opStopSession:
			return fmt.Errorf("BMC refused session (stop, status %d)", h.Status)

		default:
			if h.Size > 0 {
				if _, err := c.r.Discard(int(h.Size)); err != nil {
					return fmt.Errorf("skip handshake msg %d: %w", h.Type, err)
				}
			}
		}
	}
}

// Run drives the read loop and a keep-alive ticker until ctx is cancelled or the
// socket fails.
func (c *Client) Run(ctx context.Context) error {
	if !c.legacy {
		go c.keepAlive(ctx)
	}
	defer c.Close()

	errc := make(chan error, 1)
	go func() { errc <- c.readLoop() }()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errc:
		return err
	}
}

func (c *Client) readLoop() error {
	var frame []byte
	seq := 0
	for {
		h, err := readHeader(c.r)
		if err != nil {
			return err
		}
		switch h.Type {
		case opVideoFragment:
			if h.Size < 2 {
				if _, err := c.r.Discard(int(h.Size)); err != nil {
					return err
				}
				continue
			}
			var fn [2]byte
			if _, err := io.ReadFull(c.r, fn[:]); err != nil {
				return err
			}
			fragNum := binary.LittleEndian.Uint16(fn[:])
			dataLen := int(h.Size) - 2

			if fragNum&0x7fff == 0 { // first fragment of a frame
				frame = frame[:0]
			}
			start := len(frame)
			if start+dataLen > maxFrameBytes {
				return fmt.Errorf("video frame exceeds %d bytes", maxFrameBytes)
			}
			frame = append(frame, make([]byte, dataLen)...)
			if _, err := io.ReadFull(c.r, frame[start:]); err != nil {
				return err
			}

			if fragNum&0x8000 != 0 { // last fragment → frame complete
				seq++
				c.handleFrame(seq, frame)
				frame = frame[:0]
			}

		case opPowerStatus, opPowerControlResp:
			// The payload (if any) is informational; the verdict/state is
			// in the header status field. Consume the body, then deliver.
			if h.Size > 0 {
				if _, err := c.r.Discard(int(h.Size)); err != nil {
					return err
				}
			}
			c.deliverPower(h.Type, h.Status)

		default:
			if h.Size > 0 {
				if _, err := c.r.Discard(int(h.Size)); err != nil {
					return err
				}
			}
			// TODO(kvm): dispatch control messages (LED, encryption...).
		}
	}
}

func (c *Client) handleFrame(seq int, frame []byte) {
	f, err := c.dec.Decode(frame)
	if err != nil {
		if seq == 1 || seq%60 == 0 {
			log.Printf("kvm: frame %d, %d bytes (decode failed: %v)", seq, len(frame), err)
		}
		return
	}
	if seq == 1 || seq%120 == 0 {
		log.Printf("kvm: decoded frame %d (%dx%d)", seq, f.W, f.H)
	}
	if c.OnFrame != nil {
		c.OnFrame(f)
	}
}

func (c *Client) keepAlive(ctx context.Context) {
	t := time.NewTicker(keepAliveInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.sendHeader(opKeepAlive, 0); err != nil {
				return
			}
		}
	}
}

// sendHeader sends a bodyless IVTP packet.
func (c *Client) sendHeader(typ, status uint16) error {
	return c.write(header{Type: typ, Status: status}.marshal())
}

func (c *Client) write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.conn.Write(b)
	return err
}

// Close tears down the socket and releases the BMC web session.
func (c *Client) Close() error {
	err := c.conn.Close()
	if c.ownSession {
		Logout(c.webHost, c.webCookie)
	}
	c.webCookie = ""
	return err
}

package kvm

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// WebSession is the result of logging into the BMC web UI. The token is
// presented to the video port to validate the KVM session.
type WebSession struct {
	Token  string // STOKEN — the JNLP -kvmtoken
	Cookie string // SESSION_COOKIE — the JNLP -webcookie
}

var (
	reCookie = regexp.MustCompile(`'SESSION_COOKIE'\s*:\s*'([^']*)'`)
	reArg    = regexp.MustCompile(`<argument>([^<]*)</argument>`)
)

// LoadJNLPFile reads a JViewer launch file (.jnlp) from disk and returns its
// parsed argument map and session, without any web login. This mirrors how
// the real JViewer is normally launched — the web UI hands the browser a
// jnlp whose -kvmtoken/-webcookie pair is already bound to an allocated
// video session — and is the session source for BMCs where the user prefers
// to launch from a saved file (or where only the file is available).
// The file contains live session credentials; callers must not log it.
func LoadJNLPFile(path string) (map[string]string, WebSession, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, WebSession{}, err
	}
	args := parseJNLPArgs(string(data))
	token := args["kvmtoken"]
	if token == "" {
		return nil, WebSession{}, fmt.Errorf("jnlp %s: no -kvmtoken argument (%d args parsed)", path, len(args))
	}
	return args, WebSession{Token: token, Cookie: args["webcookie"]}, nil
}

// Login authenticates to the MegaRAC web UI and obtains a KVM video-session token:
//
//  1. POST /rpc/WEBSES/create.asp  → SESSION_COOKIE
//  2. GET  /Java/jviewer.jnlp?EXTRNIP=<host>&JNLPSTR=JViewer (with the cookie)
//
// Fetching the launch jnlp is the step that ALLOCATES the video session on the
// card and embeds a fresh -kvmtoken bound to it. Minting a bare token via
// getsessiontoken.asp instead yields a token with no video-session info, which
// the card rejects at validate time with status 3 (INVALID_VIDEO_SESSION_INFO).
//
// The password is sent over the BMC HTTP session only and is never logged.
func Login(ctx context.Context, host, user, password string) (WebSession, error) {
	args, cookie, err := FetchLaunchArgs(ctx, host, user, password)
	if err != nil {
		return WebSession{}, err
	}
	token := args["kvmtoken"]
	if token == "" {
		return WebSession{}, fmt.Errorf("launch jnlp: no -kvmtoken in response (parsed %d args)", len(args))
	}
	webcookie := args["webcookie"]
	if webcookie == "" {
		webcookie = cookie
	}
	return WebSession{Token: token, Cookie: webcookie}, nil
}

// FetchLaunchArgs performs the two-step web login and returns the full parsed
// JViewer jnlp argument map plus the create.asp session cookie. Beyond the
// kvmtoken/webcookie that Login extracts, the map carries the virtual-media
// parameters the vmedia data plane needs: kvmport, cdport/fdport/hdport,
// cdnum/fdnum/hdnum, singleportenabled, vmsecure/kvmsecure.
//
// The token/cookie values in the map are secrets — callers must not log them.
func FetchLaunchArgs(ctx context.Context, host, user, password string) (map[string]string, string, error) {
	return fetchLaunchArgs(ctx, host, user, password, nil)
}

// fetchLaunchArgs is FetchLaunchArgs with an optional CONNECT proxy chain
// for reaching a BMC that is not directly routable.
func fetchLaunchArgs(ctx context.Context, host, user, password string, proxies []string) (map[string]string, string, error) {
	hc := &http.Client{Timeout: 15 * time.Second}
	if len(proxies) > 0 {
		dial := chainDialer(proxies)
		hc.Transport = &http.Transport{
			DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
				return dial(network, addr)
			},
		}
	}
	base := "http://" + host

	// Step 1: create web session.
	form := url.Values{"WEBVAR_USERNAME": {user}, "WEBVAR_PASSWORD": {password}}
	body, err := httpDo(ctx, hc, http.MethodPost, base+"/rpc/WEBSES/create.asp",
		strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if err != nil {
		return nil, "", fmt.Errorf("web login: %w", err)
	}
	m := reCookie.FindStringSubmatch(body)
	if m == nil {
		return nil, "", fmt.Errorf("web login: no SESSION_COOKIE in response (bad credentials?)")
	}
	cookie := m[1]

	// Step 2: fetch the launch jnlp to allocate the video session.
	jnlpURL := base + "/Java/jviewer.jnlp?EXTRNIP=" + url.QueryEscape(host) + "&JNLPSTR=JViewer"
	body, err = httpDo(ctx, hc, http.MethodGet, jnlpURL, nil,
		map[string]string{"Cookie": "SessionCookie=" + cookie})
	if err != nil {
		return nil, "", fmt.Errorf("launch jnlp: %w", err)
	}
	if strings.Contains(body, "session_expired") {
		return nil, "", fmt.Errorf("launch jnlp: BMC rejected the web session (session_expired) — " +
			"likely too many stale web sessions on the card; wait for them to idle out or reduce concurrent logins")
	}
	return parseJNLPArgs(body), cookie, nil
}

// Logout best-effort releases a BMC web session so it does not linger and
// exhaust the card's small session pool. Errors are ignored.
func Logout(host, cookie string) {
	if cookie == "" {
		return
	}
	hc := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "http://"+host+"/rpc/WEBSES/logout.asp", nil)
	if err != nil {
		return
	}
	req.Header.Set("Cookie", "SessionCookie="+cookie)
	if resp, err := hc.Do(req); err == nil {
		resp.Body.Close()
	}
}

// parseJNLPArgs extracts the <argument>-name</argument><argument>value</argument>
// pairs from a JViewer jnlp into a map keyed by the flag name (leading '-' stripped).
func parseJNLPArgs(body string) map[string]string {
	ms := reArg.FindAllStringSubmatch(body, -1)
	out := make(map[string]string, len(ms)/2)
	for i := 0; i+1 < len(ms); i += 2 {
		name := strings.TrimPrefix(strings.TrimSpace(ms[i][1]), "-")
		out[name] = strings.TrimSpace(ms[i+1][1])
	}
	return out
}

func httpDo(ctx context.Context, hc *http.Client, method, u string, body io.Reader, headers map[string]string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return string(b), nil
}

// buildValidatePacket assembles the IVTP type=18 VALIDATE_VIDEO_SESSION packet:
// an 8-byte header followed by a 373-byte body of zero-padded fixed-width fields.
//
//	[0]      token type (0 = web session token)
//	[1..129] session token
//	[130..194] client IP
//	[195..323] client username
//	[324..372] client MAC (aa-bb-cc-...)
func buildValidatePacket(token, clientIP, username, mac string) []byte {
	const (
		tokenField = 130 // type byte + token
		ipField    = 65
		userField  = 129
		macField   = 49
	)
	h := header{Type: opValidateVideo, Size: VideoPacketSize}
	buf := make([]byte, HeaderSize+VideoPacketSize)
	copy(buf, h.marshal())

	body := buf[HeaderSize:]
	off := 0
	body[off] = 0 // WEB_SESSION_TOKEN
	putFixed(body[off+1:off+tokenField], token)
	off += tokenField
	putFixed(body[off:off+ipField], clientIP)
	off += ipField
	putFixed(body[off:off+userField], username)
	off += userField
	putFixed(body[off:off+macField], mac)
	return buf
}

// buildWebTokenPacket assembles the IVTP type=21 GET_WEB_TOKEN packet the
// legacy JViewer client sends immediately before the validate packet in
// jnlp/standalone mode: an 8-byte header (size = cookie length) followed by
// the raw web-session cookie bytes, unpadded. Older BMCs use it to bind the
// video connection to the web session before session validation proper.
func buildWebTokenPacket(cookie string) []byte {
	h := header{Type: opGetWebToken, Size: uint32(len(cookie))}
	buf := make([]byte, HeaderSize+len(cookie))
	copy(buf, h.marshal())
	copy(buf[HeaderSize:], cookie)
	return buf
}

// buildLegacyValidatePacket assembles the type=18 VALIDATE_VIDEO_SESSION
// packet exactly as older JViewer builds (e.g. app 1.261.3, ASRock Rack
// MegaRAC) send it — see JViewerApp.OnsendWebsessionToken:
//
//   - body is 324 bytes: token-type byte (0 = web session token), a 130-byte
//     token block (type byte + 129-byte zero-padded token), a 65-byte
//     zero-padded client-IP field, and a 129-byte zero-padded username field;
//   - the header's size field carries 332 — the total packet size including
//     the header, a quirk of the Java client (every other IVTP packet counts
//     payload only). The BMC special-cases type 18 to a fixed-size body, and
//     matching the quirk byte-for-byte is the conservative choice;
//   - unlike the newer flow, the caller sends RESUME_REDIRECTION (6)
//     immediately after this packet rather than waiting for the type=19
//     response, and no client MAC field exists in this build.
func buildLegacyValidatePacket(token, clientIP, username string) []byte {
	const (
		totalSize  = 332 // header + body, the value written into the size field
		tokenField = 130 // type byte + token
		ipField    = 65
		userField  = 129
	)
	h := header{Type: opValidateVideo, Size: totalSize}
	buf := make([]byte, totalSize)
	copy(buf, h.marshal())

	body := buf[HeaderSize:]
	off := 0
	body[off] = 0 // WEB_SESSION_TOKEN
	putFixed(body[off+1:off+tokenField], token)
	off += tokenField
	putFixed(body[off:off+ipField], clientIP)
	off += ipField
	putFixed(body[off:off+userField], username)
	return buf
}

// localAddrInfo returns the local IP and MAC (dash-separated) for the connection,
// used to populate the validate packet. Best-effort; blanks on failure.
func localAddrInfo(conn net.Conn) (ip, mac string) {
	if ta, ok := conn.LocalAddr().(*net.TCPAddr); ok {
		ip = ta.IP.String()
	}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagLoopback != 0 || ifc.HardwareAddr == nil {
				continue
			}
			if addrs, _ := ifc.Addrs(); len(addrs) > 0 {
				mac = strings.ReplaceAll(ifc.HardwareAddr.String(), ":", "-")
				break
			}
		}
	}
	return ip, mac
}

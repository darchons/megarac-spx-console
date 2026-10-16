package kvm

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const dialTimeout = 15 * time.Second

// dial opens the video socket to the BMC. When useTLS is set (kvmsecure=1) the
// connection is TLS-wrapped; the BMC presents a self-signed cert and old TLS, so
// verification is disabled and a low MinVersion is allowed (matching JViewer's
// trust-all SSLContext).
func dial(host string, port int, useTLS bool) (net.Conn, error) {
	return dialProxied(host, port, useTLS, nil)
}

// dialProxied is dial with an optional chain of HTTP CONNECT proxies in front
// of the BMC: each proxy in the list is asked to CONNECT to the next hop
// (the following proxy, or finally the BMC itself). An empty chain is a
// direct connection. This is how the client reaches a BMC that is not
// directly routable from the machine running it — e.g. a BMC on a home LAN
// reached through a relay host on that LAN.
func dialProxied(host string, port int, useTLS bool, proxies []string) (net.Conn, error) {
	target := net.JoinHostPort(host, strconv.Itoa(port))
	d := &net.Dialer{Timeout: dialTimeout}

	var conn net.Conn
	var err error
	next := target
	if len(proxies) > 0 {
		next = proxies[0]
	}
	if conn, err = d.Dial("tcp", next); err != nil {
		return nil, err
	}
	// Walk the chain: CONNECT through proxy i to proxy i+1, and through the
	// last proxy to the BMC.
	for i, proxy := range proxies {
		dest := target
		if i+1 < len(proxies) {
			dest = proxies[i+1]
		}
		if conn, err = httpConnect(conn, proxy, dest); err != nil {
			conn.Close()
			return nil, err
		}
	}
	if !useTLS {
		return conn, nil
	}
	tlsConn := tls.Client(conn, &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // BMC self-signed cert, matches JViewer
		MinVersion:         tls.VersionTLS10,
		ServerName:         host,
	})
	if err := tlsConn.Handshake(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("TLS handshake to BMC: %w", err)
	}
	return tlsConn, nil
}

// bufferedConn reads through a bufio.Reader so bytes a proxy read past the
// end of its CONNECT response are not lost.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// httpConnect issues an HTTP CONNECT request for dest on an already-open
// connection to a proxy and returns the tunnelled connection. proxyAddr is
// only used for error messages and the Host header.
func httpConnect(conn net.Conn, proxyAddr, dest string) (net.Conn, error) {
	if err := conn.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
		return nil, err
	}
	defer conn.SetDeadline(time.Time{})
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", dest, dest); err != nil {
		return nil, fmt.Errorf("CONNECT via %s: write: %w", proxyAddr, err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("CONNECT via %s: read response: %w", proxyAddr, err)
	}
	parts := strings.Fields(statusLine)
	if len(parts) < 2 || parts[1] != "200" {
		return nil, fmt.Errorf("CONNECT via %s to %s: %s", proxyAddr, dest, strings.TrimSpace(statusLine))
	}
	// Consume response headers up to the blank line.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("CONNECT via %s: read headers: %w", proxyAddr, err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	return &bufferedConn{Conn: conn, r: br}, nil
}

// chainDialer dials addr (host:port) through the CONNECT proxy chain, the
// same path dialProxied uses for the video socket. It backs the HTTP
// transport used for web-login requests when the BMC is not directly
// routable, so the login and the video connection take the same route.
func chainDialer(proxies []string) func(network, addr string) (net.Conn, error) {
	return func(network, addr string) (net.Conn, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, err
		}
		return dialProxied(host, port, false, proxies)
	}
}

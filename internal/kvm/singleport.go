package kvm

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"time"
)

// Single-port mode (jnlp: singleportenabled=1) is how AMI MegaRAC BMCs serve
// every service through the web port when only one port is exposed. Instead
// of dialing a dedicated KVM port, the client connects to the web port
// (jnlp -kvmport, typically 80) and performs an ASCII tunnel handshake
// before IVTP begins, mirroring com.ami.kvm.jviewer.gui.SinglePortKVM:
//
//	CONNECT <host>:<websecureport> HTTP/1.1\n cookie <webcookie>\r\n\r\n
//	JVIEWER VIDEO cookie <webcookie>\r\n\r\n
//	<one short ASCII reply from the BMC; contains "ERROR" on failure>
//
// Media services use the same handshake with a different service name
// (CDMEDIA / FDMEDIA / HDMEDIA) on their own connections.

// singlePortHandshake runs the tunnel handshake for the given service on an
// established connection. Replies are read through br so any IVTP bytes the
// BMC pipelines after its ASCII reply stay buffered for the caller.
func singlePortHandshake(conn net.Conn, br *bufio.Reader, host string, securePort int, cookie, service string) error {
	connectLine := fmt.Sprintf("CONNECT %s:%d HTTP/1.1\n cookie %s\r\n\r\n", host, securePort, cookie)
	if _, err := conn.Write([]byte(connectLine)); err != nil {
		return fmt.Errorf("single-port: write CONNECT: %w", err)
	}
	serviceLine := fmt.Sprintf("JVIEWER %s cookie %s\r\n\r\n", service, cookie)
	if _, err := conn.Write([]byte(serviceLine)); err != nil {
		return fmt.Errorf("single-port: write service line: %w", err)
	}
	reply, err := readSinglePortReply(conn, br)
	if err != nil {
		return err
	}
	if strings.Contains(reply, "ERROR") {
		return fmt.Errorf("single-port: BMC refused %s service: %s", service, strings.TrimSpace(reply))
	}
	return nil
}

// readSinglePortReply reads the BMC's short ASCII reply. The Java client
// reads byte-by-byte and stops as soon as a byte arrives with nothing more
// buffered; the equivalent here is: stop at a blank line, and treat a short
// read pause after at least one byte as the end of the reply.
func readSinglePortReply(conn net.Conn, br *bufio.Reader) (string, error) {
	var sb strings.Builder
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return sb.String(), err
		}
		b, err := br.ReadByte()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				if sb.Len() > 0 {
					return sb.String(), nil
				}
				return "", fmt.Errorf("single-port: timed out waiting for BMC reply")
			}
			if sb.Len() > 0 {
				return sb.String(), nil // EOF after a reply counts as a reply
			}
			return "", fmt.Errorf("single-port: read reply: %w", err)
		}
		sb.WriteByte(b)
		if strings.HasSuffix(sb.String(), "\r\n\r\n") || strings.HasSuffix(sb.String(), "\n\n") {
			return sb.String(), nil
		}
		// After the first byte, only wait briefly for more.
		deadline = time.Now().Add(300 * time.Millisecond)
		if sb.Len() > 512 {
			return sb.String(), nil
		}
	}
}

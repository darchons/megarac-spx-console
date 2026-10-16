package kvm

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"
)

// The legacy validate packet must match JViewerApp.OnsendWebsessionToken
// byte-for-byte: header size field = 332 (total), 324-byte body made of a
// token-type byte + 130-byte token block + 65-byte IP + 129-byte username.
func TestBuildLegacyValidatePacket(t *testing.T) {
	pkt := buildLegacyValidatePacket("TOKEN123", "192.168.1.5", "admin")
	if len(pkt) != 332 {
		t.Fatalf("len = %d, want 332", len(pkt))
	}
	if got := binary.LittleEndian.Uint16(pkt[0:]); got != opValidateVideo {
		t.Fatalf("type = %d, want %d", got, opValidateVideo)
	}
	if got := binary.LittleEndian.Uint32(pkt[2:]); got != 332 {
		t.Fatalf("size field = %d, want 332 (Java quirk: total size)", got)
	}
	body := pkt[HeaderSize:]
	if body[0] != 0 {
		t.Fatalf("token type = %d, want 0 (web session token)", body[0])
	}
	if got := string(body[1:9]); got != "TOKEN123" {
		t.Fatalf("token field = %q", got)
	}
	if got := string(body[130:141]); got != "192.168.1.5" {
		t.Fatalf("ip field = %q", got)
	}
	if got := string(body[195:200]); got != "admin" {
		t.Fatalf("username field = %q", got)
	}
	// Everything outside the written strings must be zero padding.
	for i, b := range body {
		inStr := (i >= 1 && i < 9) || (i >= 130 && i < 141) || (i >= 195 && i < 200)
		if !inStr && b != 0 {
			t.Fatalf("body[%d] = %d, want zero padding", i, b)
		}
	}
}

func TestBuildWebTokenPacket(t *testing.T) {
	pkt := buildWebTokenPacket("cookie-value")
	if len(pkt) != HeaderSize+len("cookie-value") {
		t.Fatalf("len = %d", len(pkt))
	}
	if got := binary.LittleEndian.Uint16(pkt[0:]); got != opGetWebToken {
		t.Fatalf("type = %d, want %d", got, opGetWebToken)
	}
	if got := binary.LittleEndian.Uint32(pkt[2:]); got != uint32(len("cookie-value")) {
		t.Fatalf("size = %d, want cookie length", got)
	}
	if got := string(pkt[HeaderSize:]); got != "cookie-value" {
		t.Fatalf("payload = %q", got)
	}
}

// The single-port handshake must emit exactly the two ASCII messages the
// Java SinglePortKVM sends (including the lone \n after HTTP/1.1 and the
// lowercase " cookie " line), and surface an ERROR reply as a failure.
func TestSinglePortHandshake(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	errCh := make(chan error, 1)
	go func() {
		br := bufio.NewReader(client)
		errCh <- singlePortHandshake(client, br, "bmc.example", 443, "COOKIE42", "VIDEO")
	}()

	var got bytes.Buffer
	buf := make([]byte, 4096)
	server.SetReadDeadline(time.Now().Add(2 * time.Second))
	want := "CONNECT bmc.example:443 HTTP/1.1\n cookie COOKIE42\r\n\r\n" +
		"JVIEWER VIDEO cookie COOKIE42\r\n\r\n"
	for got.Len() < len(want) {
		n, err := server.Read(buf)
		if err != nil {
			t.Fatalf("server read: %v", err)
		}
		got.Write(buf[:n])
	}
	if got.String() != want {
		t.Fatalf("handshake bytes:\n got %q\nwant %q", got.String(), want)
	}
	if _, err := server.Write([]byte("OK\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("handshake: %v", err)
	}
}

func TestSinglePortHandshakeErrorReply(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	errCh := make(chan error, 1)
	go func() {
		br := bufio.NewReader(client)
		errCh <- singlePortHandshake(client, br, "bmc.example", 443, "BADCOOKIE", "VIDEO")
	}()
	go func() {
		buf := make([]byte, 4096)
		want := "CONNECT bmc.example:443 HTTP/1.1\n cookie BADCOOKIE\r\n\r\n" +
			"JVIEWER VIDEO cookie BADCOOKIE\r\n\r\n"
		var got bytes.Buffer
		server.SetReadDeadline(time.Now().Add(2 * time.Second))
		for got.Len() < len(want) {
			n, err := server.Read(buf)
			if err != nil {
				return
			}
			got.Write(buf[:n])
		}
		server.Write([]byte("ERROR:4\\Invalid web session cookie\r\n\r\n"))
	}()
	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v, want a refusal mentioning the ERROR reply", err)
	}
}

// Power waiters: a type=34 delivery reports the state to the waiter and is
// remembered by LastPowerOn; a type=36 delivery reports the verdict.
func TestDeliverPower(t *testing.T) {
	c := &Client{}
	statCh := c.awaitPower(opPowerStatus)
	c.deliverPower(opPowerStatus, 1)
	select {
	case st := <-statCh:
		if st != 1 {
			t.Fatalf("status = %d", st)
		}
	default:
		t.Fatal("status waiter not delivered")
	}
	if on, known := c.LastPowerOn(); !on || !known {
		t.Fatalf("LastPowerOn = %v,%v, want true,true", on, known)
	}
	respCh := c.awaitPower(opPowerControlResp)
	c.deliverPower(opPowerControlResp, 0)
	if st := <-respCh; st != 0 {
		t.Fatalf("response = %d", st)
	}
	// Unsolicited push updates the remembered state without a waiter.
	c.deliverPower(opPowerStatus, 0)
	if on, _ := c.LastPowerOn(); on {
		t.Fatal("LastPowerOn should be false after push with status 0")
	}
}

package mysql

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonbaldie/database/internal/catalog"
)

func TestPreAuthDefaults(t *testing.T) {
	server := newTestServer(t, Config{})
	if server.handshakeDeadline != 10*time.Second {
		t.Fatalf("handshakeDeadline = %v, want 10s", server.handshakeDeadline)
	}
	cases := []struct {
		maxAllowed int64
		want       int64
	}{
		{-1, 128 * 1024},
		{0, 128 * 1024},
		{1, 1},
		{1024, 1024},
		{128*1024 - 1, 128*1024 - 1},
		{128 * 1024, 128 * 1024},
		{128*1024 + 1, 128 * 1024},
		{64 << 20, 128 * 1024},
	}
	for _, tc := range cases {
		if got := preAuthPacketLimit(tc.maxAllowed); got != tc.want {
			t.Errorf("preAuthPacketLimit(%d) = %d, want %d", tc.maxAllowed, got, tc.want)
		}
	}
}

func TestPreAuthSilentConnectionClosedWithinDeadline(t *testing.T) {
	server := newTestServer(t, Config{})
	server.handshakeDeadline = 80 * time.Millisecond
	go server.Serve()

	addr := server.Listener.Addr().String()
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if _, _, err := readPacket(conn, 64<<20); err != nil {
		t.Fatalf("read greeting: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	var probe [1]byte
	if _, err := conn.Read(probe[:]); err == nil {
		t.Fatal("expected silent connection to be closed")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("silent connection was not closed within handshake deadline: %v", err)
	}

	waitForGreeting(t, addr, 500*time.Millisecond)
}

func TestPreAuthSilentFloodRecoversAfterDeadline(t *testing.T) {
	server := newTestServer(t, Config{})
	server.handshakeDeadline = 350 * time.Millisecond
	go server.Serve()
	addr := server.Listener.Addr().String()

	conns := make([]net.Conn, maximumPendingConnections)
	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, maximumPendingConnections)
	for i := 0; i < maximumPendingConnections; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				errs <- err
				return
			}
			conns[idx] = c
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := readPacket(c, 64<<20); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("fill pending slots: %v", err)
	}

	blocked, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial blocked: %v", err)
	}
	_ = blocked.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := readPacket(blocked, 64<<20); err == nil {
		_ = blocked.Close()
		t.Fatal("129th connection received a greeting while all pending slots were held")
	}
	_ = blocked.Close()

	time.Sleep(450 * time.Millisecond)

	fresh, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial fresh: %v", err)
	}
	defer fresh.Close()
	_ = fresh.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := readPacket(fresh, 64<<20); err != nil {
		t.Fatalf("fresh client did not receive greeting after deadline: %v", err)
	}
}

func TestPreAuthOversizedHeaderClosesWithoutDraining(t *testing.T) {
	cases := []struct {
		name             string
		maxAllowedPacket int64
		declaredLength   int
	}{
		{name: "above fixed pre-auth cap", maxAllowedPacket: 64 << 20, declaredLength: int(maxPreAuthPacketBytes) + 1},
		{name: "full 16 MiB frame header", maxAllowedPacket: 64 << 20, declaredLength: maximumPacketFrame},
		{name: "above smaller max_allowed_packet", maxAllowedPacket: 1024, declaredLength: 1025},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t, Config{MaxAllowedPacket: tc.maxAllowedPacket})
			server.handshakeDeadline = 5 * time.Second
			go server.Serve()

			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()

			if _, _, err := readPacket(conn, 64<<20); err != nil {
				t.Fatalf("read greeting: %v", err)
			}

			header := []byte{
				byte(tc.declaredLength),
				byte(tc.declaredLength >> 8),
				byte(tc.declaredLength >> 16),
				1,
			}
			if _, err := conn.Write(header); err != nil {
				t.Fatalf("write oversize header: %v", err)
			}

			_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			var probe [1]byte
			if n, err := conn.Read(probe[:]); err == nil {
				t.Fatalf("expected immediate close without writing bytes, read %d byte(s)", n)
			} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatalf("oversize pre-auth header stalled instead of closing immediately: %v", err)
			}
		})
	}
}

func TestPreAuthOversizedAtLaterExchangeStagesClosesWithoutDraining(t *testing.T) {
	store := openPreAuthTestCatalog(t)
	certFile, keyFile := writePreAuthTestTLSCert(t)
	server := newTestServer(t, Config{
		Catalog:     store,
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
	})
	server.handshakeDeadline = 5 * time.Second
	go server.Serve()
	addr := server.Listener.Addr().String()
	oversize := int(maxPreAuthPacketBytes) + 1
	oversizeHeader := func(seq byte) []byte {
		return []byte{byte(oversize), byte(oversize >> 8), byte(oversize >> 16), seq}
	}

	t.Run("after TLS upgrade", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if seq, _, err := readPacket(conn, 64<<20); err != nil || seq != 0 {
			t.Fatalf("greeting: seq=%d err=%v", seq, err)
		}
		if err := writePacket(conn, 1, preAuthTLSRequest()); err != nil {
			t.Fatalf("write tls request: %v", err)
		}
		tlsConn := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
		if err := tlsConn.Handshake(); err != nil {
			t.Fatalf("tls handshake: %v", err)
		}
		if _, err := tlsConn.Write(oversizeHeader(2)); err != nil {
			t.Fatalf("write oversize header: %v", err)
		}
		assertImmediateClose(t, tlsConn)
	})

	t.Run("at full password stage", func(t *testing.T) {
		conn, nonce := dialAndReadGreeting(t, addr)
		defer conn.Close()
		if err := writePacket(conn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 2 || len(pkt) != 2 || pkt[0] != 0x01 || pkt[1] != 0x04 {
			t.Fatalf("full password request: seq=%d err=%v %x", seq, err, pkt)
		}
		if _, err := conn.Write(oversizeHeader(3)); err != nil {
			t.Fatalf("write oversize header: %v", err)
		}
		assertImmediateClose(t, conn)
	})

	t.Run("at RSA encrypted password stage", func(t *testing.T) {
		conn, nonce := dialAndReadGreeting(t, addr)
		defer conn.Close()
		if err := writePacket(conn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 2 || len(pkt) != 2 || pkt[0] != 0x01 || pkt[1] != 0x04 {
			t.Fatalf("full password request: seq=%d err=%v %x", seq, err, pkt)
		}
		if err := writePacket(conn, 3, []byte{0x02}); err != nil {
			t.Fatalf("write rsa key request: %v", err)
		}
		if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 4 || len(pkt) < 2 || pkt[0] != 0x01 {
			t.Fatalf("public key packet: seq=%d err=%v %x", seq, err, pkt)
		}
		if _, err := conn.Write(oversizeHeader(5)); err != nil {
			t.Fatalf("write oversize header: %v", err)
		}
		assertImmediateClose(t, conn)
	})
}

func TestPreAuthHandshakeAtExactCapWithAttributesSucceeds(t *testing.T) {
	store := openPreAuthTestCatalog(t)
	server := newTestServer(t, Config{Catalog: store})
	go server.Serve()

	conn, nonce := dialAndReadGreeting(t, server.Listener.Addr().String())
	defer conn.Close()

	payload := buildExactSizeHandshakeWithAttrs(t, "alice", throttleTestToken(throttleTestPassword, nonce), int(maxPreAuthPacketBytes))
	if err := writePacket(conn, 1, payload); err != nil {
		t.Fatalf("write handshake with attributes: %v", err)
	}
	completeRSAAuthAndPing(t, conn, nonce)
}

func TestPreAuthThrottleAllowsLegitimateLoginBeyondHandshakeDeadline(t *testing.T) {
	store := openPreAuthTestCatalog(t)
	server := newTestServer(t, Config{Catalog: store})
	server.handshakeDeadline = 150 * time.Millisecond
	server.auth.throttle.baseDelay = 250 * time.Millisecond
	server.auth.throttle.failures["alice"] = 1
	go server.Serve()

	start := time.Now()
	conn, nonce := dialAndReadGreeting(t, server.Listener.Addr().String())
	defer conn.Close()
	if err := writePacket(conn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	completeRSAAuthAndPing(t, conn, nonce)
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Fatalf("throttled login completed in %v, want at least 200ms throttle delay", elapsed)
	}

	server.auth.throttle.mu.Lock()
	_, tracked := server.auth.throttle.failures["alice"]
	server.auth.throttle.mu.Unlock()
	if tracked {
		t.Fatal("throttle state was not reset after legitimate throttled login succeeded")
	}
}

func TestPreAuthPostThrottleSilentClientClosesWithinIOBudgetAndFreesSlot(t *testing.T) {
	store := openPreAuthTestCatalog(t)
	server := newTestServer(t, Config{Catalog: store})
	server.handshakeDeadline = 150 * time.Millisecond
	server.connections.pendingMax = 1
	server.auth.throttle.baseDelay = 250 * time.Millisecond
	server.auth.throttle.failures["alice"] = 1
	go server.Serve()
	addr := server.Listener.Addr().String()

	start := time.Now()
	conn, nonce := dialAndReadGreeting(t, addr)
	defer conn.Close()
	if err := writePacket(conn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 2 || len(pkt) != 2 || pkt[0] != 0x01 || pkt[1] != 0x04 {
		t.Fatalf("full password request after throttle wait: seq=%d err=%v %x", seq, err, pkt)
	}

	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var probe [1]byte
	if n, err := conn.Read(probe[:]); err == nil {
		t.Fatalf("expected post-throttle silent client to be closed, read %d byte(s)", n)
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("post-throttle silent client did not close within remaining I/O budget: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed >= 900*time.Millisecond {
		t.Fatalf("post-throttle silent client held connection for %v, want near 400ms (250ms throttle + 150ms I/O)", elapsed)
	}

	waitForGreeting(t, addr, 500*time.Millisecond)
}

func TestAuthenticateWithDeadlineExtendsDeadlineAfterThrottle(t *testing.T) {
	t.Run("extends deadline by waited duration", func(t *testing.T) {
		auth, throttle, sleeps := throttleTestAuthenticator(t)
		nonce := []byte("0123456789abcdefghij")
		throttle.failures["alice"] = 1

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		wrapped := &failingDeadlineConn{Conn: serverConn}
		deadline := time.Now().Add(5 * time.Second)

		done := make(chan error, 1)
		go func() {
			_, err := auth.authenticateWithDeadline(wrapped, nonce, deadline)
			done <- err
		}()
		if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		completeRSAExchange(t, clientConn, nonce)
		if err := <-done; err != nil {
			t.Fatalf("authenticateWithDeadline: %v", err)
		}
		if len(*sleeps) != 1 || (*sleeps)[0] != loginThrottleBaseDelay {
			t.Fatalf("slept %v, want [%v]", *sleeps, loginThrottleBaseDelay)
		}
		wantDeadline := deadline.Add(loginThrottleBaseDelay)
		if len(wrapped.deadlines) != 1 || !wrapped.deadlines[0].Equal(wantDeadline) {
			t.Fatalf("SetDeadline calls = %v, want [%v]", wrapped.deadlines, wantDeadline)
		}
	})

	t.Run("does not call SetDeadline when unthrottled", func(t *testing.T) {
		auth, _, _ := throttleTestAuthenticator(t)
		nonce := []byte("0123456789abcdefghij")

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		wrapped := &failingDeadlineConn{Conn: serverConn}
		deadline := time.Now().Add(5 * time.Second)

		done := make(chan error, 1)
		go func() {
			_, err := auth.authenticateWithDeadline(wrapped, nonce, deadline)
			done <- err
		}()
		if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		completeRSAExchange(t, clientConn, nonce)
		if err := <-done; err != nil {
			t.Fatalf("authenticateWithDeadline: %v", err)
		}
		if len(wrapped.deadlines) != 0 {
			t.Fatalf("unthrottled auth called SetDeadline %v, want none", wrapped.deadlines)
		}
	})

	t.Run("does not call SetDeadline when deadline is zero", func(t *testing.T) {
		auth, throttle, _ := throttleTestAuthenticator(t)
		nonce := []byte("0123456789abcdefghij")
		throttle.failures["alice"] = 1

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		wrapped := &failingDeadlineConn{Conn: serverConn}

		done := make(chan error, 1)
		go func() {
			_, err := auth.authenticateWithDeadline(wrapped, nonce, time.Time{})
			done <- err
		}()
		if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		completeRSAExchange(t, clientConn, nonce)
		if err := <-done; err != nil {
			t.Fatalf("authenticateWithDeadline: %v", err)
		}
		if len(wrapped.deadlines) != 0 {
			t.Fatalf("zero-deadline auth called SetDeadline %v, want none", wrapped.deadlines)
		}
	})

	t.Run("returns error when SetDeadline fails after throttle wait", func(t *testing.T) {
		auth, throttle, _ := throttleTestAuthenticator(t)
		nonce := []byte("0123456789abcdefghij")
		throttle.failures["alice"] = 1

		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		wrapped := &failingDeadlineConn{Conn: serverConn, failOnCall: 1}
		deadline := time.Now().Add(5 * time.Second)

		done := make(chan error, 1)
		go func() {
			_, err := auth.authenticateWithDeadline(wrapped, nonce, deadline)
			done <- err
		}()
		if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		err := <-done
		if err == nil || !strings.Contains(err.Error(), "deadline failed") {
			t.Fatalf("authenticateWithDeadline error = %v, want deadline failed", err)
		}
		if got := throttle.failures["alice"]; got != 1 {
			t.Fatalf("failures = %d, want 1", got)
		}
	})
}

func TestReportAuthenticationErrorSkipsOversize(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantWrite bool
	}{
		{name: "access denied writes error packet", err: sqlFailure{1045, "28000", "access denied"}, wantWrite: true},
		{name: "oversize skips write", err: errPacketTooLarge, wantWrite: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			defer clientConn.Close()
			go func() {
				reportAuthenticationError(authenticationResult{connection: serverConn, nextSequence: 2}, tc.err)
				_ = serverConn.Close()
			}()
			if tc.wantWrite {
				seq, pkt, err := readPacket(clientConn, 64<<20)
				if err != nil || seq != 2 || len(pkt) == 0 || pkt[0] != 0xff {
					t.Fatalf("read error packet = (seq=%d, pkt=%x, err=%v), want ERR packet seq 2", seq, pkt, err)
				}
				return
			}
			var buf [1]byte
			if n, err := clientConn.Read(buf[:]); err == nil || n != 0 {
				t.Fatalf("expected no bytes written, read %d bytes (err=%v)", n, err)
			}
		})
	}
}

func TestPreAuthDeadlineAppliesAcrossTLSAndClearsAfterAuth(t *testing.T) {
	store := openPreAuthTestCatalog(t)
	certFile, keyFile := writePreAuthTestTLSCert(t)
	server := newTestServer(t, Config{
		Catalog:     store,
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
	})
	server.handshakeDeadline = 120 * time.Millisecond
	go server.Serve()
	addr := server.Listener.Addr().String()

	t.Run("stalled TLS handshake expires", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if _, _, err := readPacket(conn, 64<<20); err != nil {
			t.Fatalf("greeting: %v", err)
		}
		if err := writePacket(conn, 1, preAuthTLSRequest()); err != nil {
			t.Fatalf("tls request: %v", err)
		}
		assertImmediateClose(t, conn)
	})

	t.Run("TLS auth clears deadline", func(t *testing.T) {
		conn, nonce := dialAndReadGreeting(t, addr)
		defer conn.Close()
		if err := writePacket(conn, 1, preAuthTLSRequest()); err != nil {
			t.Fatalf("tls request: %v", err)
		}
		tlsConn := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
		if err := tlsConn.Handshake(); err != nil {
			t.Fatalf("tls handshake: %v", err)
		}
		if err := writePacket(tlsConn, 2, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		if seq, pkt, err := readPacket(tlsConn, 64<<20); err != nil || seq != 3 || len(pkt) != 2 || pkt[0] != 0x01 || pkt[1] != 0x04 {
			t.Fatalf("full password request: seq=%d err=%v %x", seq, err, pkt)
		}
		if err := writePacket(tlsConn, 4, append([]byte(throttleTestPassword), 0)); err != nil {
			t.Fatalf("write plain password over tls: %v", err)
		}
		if seq, pkt, err := readPacket(tlsConn, 64<<20); err != nil || seq != 5 || len(pkt) == 0 || pkt[0] != 0x00 {
			t.Fatalf("auth ok: seq=%d err=%v %x", seq, err, pkt)
		}

		time.Sleep(200 * time.Millisecond)
		assertPingSucceeds(t, tlsConn)
	})

	t.Run("plain auth clears deadline", func(t *testing.T) {
		conn, nonce := dialAndReadGreeting(t, addr)
		defer conn.Close()
		if err := writePacket(conn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		completeRSAAuth(t, conn, nonce)
		time.Sleep(200 * time.Millisecond)
		assertPingSucceeds(t, conn)
	})
}

type failingDeadlineConn struct {
	net.Conn
	failOnCall int
	calls      int
	deadlines  []time.Time
}

func (c *failingDeadlineConn) SetDeadline(t time.Time) error {
	c.calls++
	c.deadlines = append(c.deadlines, t)
	if c.calls == c.failOnCall {
		return errors.New("deadline failed")
	}
	return c.Conn.SetDeadline(t)
}

func TestConversationAuthenticateFailsWhenSetDeadlineFails(t *testing.T) {
	store := openPreAuthTestCatalog(t)
	server := newTestServer(t, Config{Catalog: store})

	t.Run("initial deadline error", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		wrapped := &failingDeadlineConn{Conn: serverConn, failOnCall: 1}
		deadline := time.Now().Add(server.handshakeDeadline)
		conv := newConversation(server, wrapped, deadline)
		if conv.authenticate() {
			t.Fatal("authenticate succeeded when initial SetDeadline failed")
		}
		if len(wrapped.deadlines) != 1 || !wrapped.deadlines[0].Equal(deadline) {
			t.Fatalf("SetDeadline received %v, want [%v]", wrapped.deadlines, deadline)
		}
	})

	t.Run("clear deadline error", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		defer serverConn.Close()
		defer clientConn.Close()
		wrapped := &failingDeadlineConn{Conn: serverConn, failOnCall: 2}
		if !server.connections.register(wrapped) {
			t.Fatal("register connection")
		}
		deadline := time.Now().Add(server.handshakeDeadline)
		conv := newConversation(server, wrapped, deadline)
		done := make(chan bool, 1)
		go func() {
			ok := conv.authenticate()
			conv.close()
			done <- ok
		}()
		seq, greeting, err := readPacket(clientConn, 64<<20)
		if err != nil || seq != 0 {
			t.Fatalf("read greeting: seq=%d err=%v", seq, err)
		}
		nonce := extractGreetingNonce(t, greeting)
		if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
			t.Fatalf("write handshake: %v", err)
		}
		completeRSAAuth(t, clientConn, nonce)
		if <-done {
			t.Fatal("authenticate succeeded when clearing deadline failed")
		}
		if len(wrapped.deadlines) != 2 || !wrapped.deadlines[0].Equal(deadline) || !wrapped.deadlines[1].IsZero() {
			t.Fatalf("SetDeadline calls = %v, want [%v, zero]", wrapped.deadlines, deadline)
		}
	})
	t.Run("write ok error", func(t *testing.T) {
		serverConn, clientConn := net.Pipe()
		_ = serverConn.Close()
		_ = clientConn.Close()
		if finishAuthentication(serverConn, 1) {
			t.Fatal("finishAuthentication succeeded on closed connection")
		}
	})
}

func TestReadPacketDoesNotPreallocateDeclaredFrameLength(t *testing.T) {
	header := []byte{0xff, 0xff, 0xff, 0x00}
	partial := append(append([]byte{}, header...), make([]byte, 1024)...)
	for _, tc := range []struct {
		name  string
		input []byte
	}{
		{name: "empty 16 MiB frame header", input: header},
		{name: "1 KiB of 16 MiB frame", input: partial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const runs = 16
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for i := 0; i < runs; i++ {
				if _, _, err := readPacket(bytes.NewReader(tc.input), 64<<20); err == nil {
					t.Fatal("expected error reading truncated frame")
				}
			}
			runtime.ReadMemStats(&after)
			perRun := (after.TotalAlloc - before.TotalAlloc) / runs
			if perRun >= 64*1024 {
				t.Fatalf("readPacket allocated %d B/op for %s, want < 65536", perRun, tc.name)
			}
		})
	}
}

func TestReadFramedPacketBoundaries(t *testing.T) {
	if _, _, err := readPacket(bytes.NewReader(nil), 0); err == nil {
		t.Fatal("readPacket accepted zero maximum")
	}

	var buf bytes.Buffer
	buf.Write([]byte{0x05, 0x00, 0x00, 0x07})
	buf.Write([]byte("abcde"))
	seq, payload, err := readPreAuthPacket(&buf, 4)
	if !errors.Is(err, errPacketTooLarge) || seq != 7 || payload != nil {
		t.Fatalf("readPreAuthPacket oversize = (%d, %v, %v), want (7, nil, errPacketTooLarge)", seq, payload, err)
	}
	if buf.Len() != 5 {
		t.Fatalf("readPreAuthPacket drained %d body bytes, want 0", 5-buf.Len())
	}

	var multi bytes.Buffer
	if err := writePacket(&multi, 1, make([]byte, maximumPacketFrame+2)); err != nil {
		t.Fatalf("write multi-frame: %v", err)
	}
	seq, payload, err = readPacket(&multi, int64(maximumPacketFrame+1))
	if !errors.Is(err, errPacketTooLarge) || seq != 2 || payload != nil {
		t.Fatalf("multi-frame oversize = (%d, %v, %v), want (2, nil, errPacketTooLarge)", seq, payload, err)
	}
	if multi.Len() != 0 {
		t.Fatalf("readPacket left %d unread bytes after discarding multi-frame oversize", multi.Len())
	}
}

type partialErrReader struct {
	data []byte
	err  error
}

func (r *partialErrReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestReadFramedPacketTruncatedBodyErrors(t *testing.T) {
	t.Run("partial body EOF returns ErrUnexpectedEOF", func(t *testing.T) {
		input := []byte{0x05, 0x00, 0x00, 0x01, 'a', 'b'}
		if _, _, err := readPacket(bytes.NewReader(input), 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readPacket partial EOF = %v, want io.ErrUnexpectedEOF", err)
		}
		if _, _, err := readPreAuthPacket(bytes.NewReader(input), 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readPreAuthPacket partial EOF = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("zero body EOF returns io.EOF", func(t *testing.T) {
		input := []byte{0x05, 0x00, 0x00, 0x01}
		if _, _, err := readPacket(bytes.NewReader(input), 1024); !errors.Is(err, io.EOF) {
			t.Fatalf("readPacket zero-body EOF = %v, want io.EOF", err)
		}
		if _, _, err := readPreAuthPacket(bytes.NewReader(input), 1024); !errors.Is(err, io.EOF) {
			t.Fatalf("readPreAuthPacket zero-body EOF = %v, want io.EOF", err)
		}
	})

	t.Run("partial body non-EOF error is preserved", func(t *testing.T) {
		sentinel := errors.New("connection reset")
		r := &partialErrReader{data: []byte{0x05, 0x00, 0x00, 0x01, 'a', 'b'}, err: sentinel}
		if _, _, err := readPacket(r, 1024); !errors.Is(err, sentinel) {
			t.Fatalf("readPacket partial error = %v, want %v", err, sentinel)
		}
	})
}

func openPreAuthTestCatalog(t *testing.T) *catalog.Store {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	stage1 := sha256.Sum256([]byte(throttleTestPassword))
	if err := store.CreateAccount(catalog.Account{Name: "alice", PasswordHash: hex.EncodeToString(stage1[:])}); err != nil {
		t.Fatalf("create alice: %v", err)
	}
	return store
}

func writePreAuthTestTLSCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certFile, keyFile
}

func preAuthTLSRequest() []byte {
	capabilities := uint32(clientLongPassword | clientProtocol41 | clientSecureConnection | clientPluginAuth | clientSSL)
	payload := make([]byte, 32)
	payload[0] = byte(capabilities)
	payload[1] = byte(capabilities >> 8)
	payload[2] = byte(capabilities >> 16)
	payload[3] = byte(capabilities >> 24)
	payload[8] = 45
	return payload
}

func preAuthHandshakeWithAttrs(username string, token []byte) []byte {
	capabilities := uint32(clientLongPassword | clientProtocol41 | clientSecureConnection | clientPluginAuth | clientConnectAttrs)
	payload := make([]byte, 0, 128+len(username)+len(token))
	payload = append(payload, byte(capabilities), byte(capabilities>>8), byte(capabilities>>16), byte(capabilities>>24))
	payload = append(payload, 0, 0, 0, 0, 45)
	payload = append(payload, make([]byte, 23)...)
	payload = append(payload, username...)
	payload = append(payload, 0, byte(len(token)))
	payload = append(payload, token...)
	payload = append(payload, "caching_sha2_password"...)
	return append(payload, 0)
}

func buildExactSizeHandshakeWithAttrs(t *testing.T, username string, token []byte, targetSize int) []byte {
	t.Helper()
	base := preAuthHandshakeWithAttrs(username, token)
	prefix := append(lengthEncodedString("_client_name"), lengthEncodedString("go-mysql-driver")...)
	prefix = append(prefix, lengthEncodedString("_os")...)
	prefix = append(prefix, lengthEncodedString("darwin")...)
	key := lengthEncodedString("payload")

	totalLenPrefixBytes := 4
	totalAttrsLen := targetSize - len(base) - totalLenPrefixBytes
	valBudget := totalAttrsLen - len(prefix) - len(key)
	valLen := valBudget - 4
	attrs := append(append(prefix, key...), lengthEncodedString(strings.Repeat("x", valLen))...)
	if len(attrs) != totalAttrsLen {
		t.Fatalf("attrs len = %d, want %d", len(attrs), totalAttrsLen)
	}
	payload := append(append(base, lengthEncodedInt(len(attrs))...), attrs...)
	if len(payload) != targetSize {
		t.Fatalf("handshake payload len = %d, want %d", len(payload), targetSize)
	}
	return payload
}

func dialAndReadGreeting(t *testing.T, addr string) (net.Conn, []byte) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	seq, greeting, err := readPacket(conn, 64<<20)
	if err != nil || seq != 0 {
		_ = conn.Close()
		t.Fatalf("read greeting: seq=%d err=%v", seq, err)
	}
	return conn, extractGreetingNonce(t, greeting)
}

func extractGreetingNonce(t *testing.T, greeting []byte) []byte {
	t.Helper()
	versionEnd := bytes.IndexByte(greeting[1:], 0)
	if versionEnd < 0 {
		t.Fatalf("malformed greeting: %x", greeting)
	}
	pos := 1 + versionEnd + 1 + 4
	part1 := greeting[pos : pos+8]
	part2Start := pos + 8 + 1 + 2 + 1 + 2 + 2 + 1 + 10
	part2 := greeting[part2Start : part2Start+12]
	nonce := make([]byte, 20)
	copy(nonce[:8], part1)
	copy(nonce[8:], part2)
	return nonce
}

func completeRSAExchange(t *testing.T, conn io.ReadWriter, nonce []byte) {
	t.Helper()
	if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 2 || len(pkt) != 2 || pkt[0] != 0x01 || pkt[1] != 0x04 {
		t.Fatalf("full password request: seq=%d err=%v %x", seq, err, pkt)
	}
	if err := writePacket(conn, 3, []byte{0x02}); err != nil {
		t.Fatalf("write rsa request: %v", err)
	}
	seq, keyPacket, err := readPacket(conn, 64<<20)
	if err != nil || seq != 4 || len(keyPacket) < 2 || keyPacket[0] != 0x01 {
		t.Fatalf("public key packet: seq=%d err=%v %x", seq, err, keyPacket)
	}
	block, _ := pem.Decode(keyPacket[1:])
	if block == nil {
		t.Fatalf("invalid public key pem")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	plain := append([]byte(throttleTestPassword), 0)
	for i := range plain {
		plain[i] ^= nonce[i%len(nonce)]
	}
	encrypted, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub.(*rsa.PublicKey), plain, nil)
	if err != nil {
		t.Fatalf("encrypt password: %v", err)
	}
	if err := writePacket(conn, 5, encrypted); err != nil {
		t.Fatalf("write encrypted password: %v", err)
	}
}

func completeRSAAuth(t *testing.T, conn io.ReadWriter, nonce []byte) {
	t.Helper()
	completeRSAExchange(t, conn, nonce)
	if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 6 || len(pkt) == 0 || pkt[0] != 0x00 {
		t.Fatalf("auth ok: seq=%d err=%v %x", seq, err, pkt)
	}
}

func waitForGreeting(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			lastErr = err
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		seq, _, err := readPacket(conn, 64<<20)
		_ = conn.Close()
		if err == nil && seq == 0 {
			return
		}
		lastErr = err
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fresh client did not receive greeting within %v: %v", timeout, lastErr)
}

func completeRSAAuthAndPing(t *testing.T, conn io.ReadWriter, nonce []byte) {
	t.Helper()
	completeRSAAuth(t, conn, nonce)
	assertPingSucceeds(t, conn)
}

func assertPingSucceeds(t *testing.T, conn io.ReadWriter) {
	t.Helper()
	if err := writePacket(conn, 0, []byte{comPing}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	if seq, pkt, err := readPacket(conn, 64<<20); err != nil || seq != 1 || len(pkt) == 0 || pkt[0] != 0x00 {
		t.Fatalf("ping ok: seq=%d err=%v %x", seq, err, pkt)
	}
}

func assertImmediateClose(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	var probe [1]byte
	if n, err := conn.Read(probe[:]); err == nil {
		t.Fatalf("expected immediate close, read %d byte(s)", n)
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("connection did not close promptly: %v", err)
	}
}

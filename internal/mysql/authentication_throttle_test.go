package mysql

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/jonbaldie/database/internal/catalog"
)

const throttleTestPassword = "correct-horse-42"

// throttleTestAuthenticator returns an authenticator whose catalog holds
// alice with the throttle-test password, plus a throttle on a frozen
// clock recording sleeps.
func throttleTestAuthenticator(t *testing.T) (authenticator, *loginThrottle, *[]time.Duration) {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	stage1 := sha256.Sum256([]byte(throttleTestPassword))
	if err := store.CreateAccount(catalog.Account{Name: "alice", PasswordHash: hex.EncodeToString(stage1[:])}); err != nil {
		t.Fatalf("create alice: %v", err)
	}
	auth, err := newAuthenticator(Config{Catalog: store, MaxAllowedPacket: 64 * 1024 * 1024})
	if err != nil {
		t.Fatalf("new authenticator: %v", err)
	}
	if auth.throttle == nil {
		t.Fatal("newAuthenticator must install a login throttle")
	}
	throttle := newLoginThrottle()
	throttle.now = func() time.Time { return time.Unix(1000, 0) }
	var sleeps []time.Duration
	throttle.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	auth.throttle = throttle
	return auth, throttle, &sleeps
}

func throttleTestToken(password string, nonce []byte) []byte {
	stage1 := sha256.Sum256([]byte(password))
	stage2 := sha256.Sum256(stage1[:])
	scramble := sha256.Sum256(append(append([]byte{}, stage2[:]...), nonce...))
	token := make([]byte, sha256.Size)
	for index := range token {
		token[index] = stage1[index] ^ scramble[index]
	}
	return token
}

func throttleTestHandshake(username string, token []byte, plugin string) []byte {
	capabilities := uint32(clientLongPassword | clientProtocol41 | clientSecureConnection | clientPluginAuth)
	payload := make([]byte, 0, 64+len(username)+len(token))
	payload = append(payload, byte(capabilities), byte(capabilities>>8), byte(capabilities>>16), byte(capabilities>>24))
	payload = append(payload, 0, 0, 0, 0, 45)
	payload = append(payload, make([]byte, 23)...)
	payload = append(payload, username...)
	payload = append(payload, 0, byte(len(token)))
	payload = append(payload, token...)
	payload = append(payload, plugin...)
	return append(payload, 0)
}

// throttleTestClient drives one authenticate call over a net.Pipe. It
// sends a handshake response for token. When exchange is false it stops
// there, expecting authenticate to fail before the secure exchange.
// Otherwise it answers the secure-exchange request by encrypting
// exchangedPassword, or sends undecryptable bytes when garbage is set.
// It returns the error authenticate reported.
func throttleTestClient(t *testing.T, auth authenticator, nonce []byte, token []byte, exchangedPassword []byte, exchange bool, garbage bool) error {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	done := make(chan error, 1)
	go func() {
		_, err := auth.authenticate(serverConn, nonce)
		done <- err
	}()
	if err := writePacket(clientConn, 1, throttleTestHandshake("alice", token, "caching_sha2_password")); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	if !exchange {
		return <-done
	}
	if garbage {
		_, packet, err := readPacket(clientConn, 64<<20)
		if err != nil || len(packet) != 2 || packet[0] != 0x01 || packet[1] != 0x04 {
			t.Fatalf("full password request: %v %x", err, packet)
		}
		// Answer the secure-exchange request with undecryptable bytes.
		if err := writePacket(clientConn, 2, []byte{0x02}); err != nil {
			t.Fatalf("write exchange request: %v", err)
		}
		if _, packet, err := readPacket(clientConn, 64<<20); err != nil || len(packet) == 0 || packet[0] != 0x01 {
			t.Fatalf("public key packet: %v %x", err, packet)
		}
		if err := writePacket(clientConn, 3, make([]byte, 128)); err != nil {
			t.Fatalf("write garbage: %v", err)
		}
	} else {
		_, packet, err := readPacket(clientConn, 64<<20)
		if err != nil || len(packet) != 2 || packet[0] != 0x01 || packet[1] != 0x04 {
			t.Fatalf("full password request: %v %x", err, packet)
		}
		if err := writePacket(clientConn, 2, []byte{0x02}); err != nil {
			t.Fatalf("write exchange request: %v", err)
		}
		_, keyPacket, err := readPacket(clientConn, 64<<20)
		if err != nil || len(keyPacket) < 2 || keyPacket[0] != 0x01 {
			t.Fatalf("public key packet: %v %x", err, keyPacket)
		}
		block, _ := pem.Decode(keyPacket[1:])
		if block == nil {
			t.Fatalf("invalid public key packet: %q", keyPacket[1:])
		}
		publicKey, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			t.Fatalf("parse public key: %v", err)
		}
		rsaKey, ok := publicKey.(*rsa.PublicKey)
		if !ok {
			t.Fatalf("public key is %T, not RSA", publicKey)
		}
		plain := append([]byte{}, exchangedPassword...)
		plain = append(plain, 0)
		for index := range plain {
			plain[index] ^= nonce[index%len(nonce)]
		}
		encrypted, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, rsaKey, plain, nil)
		if err != nil {
			t.Fatalf("encrypt password: %v", err)
		}
		if err := writePacket(clientConn, 3, encrypted); err != nil {
			t.Fatalf("write encrypted password: %v", err)
		}
	}
	return <-done
}

func TestIsAccessDenied(t *testing.T) {
	if !isAccessDenied(sqlFailure{1045, "28000", "access denied"}) {
		t.Fatal("1045 is not access denied")
	}
	if isAccessDenied(sqlFailure{1043, "08S01", "malformed handshake response"}) {
		t.Fatal("1043 is access denied")
	}
	if isAccessDenied(sqlFailure{1251, "08004", "client does not support caching_sha2_password"}) {
		t.Fatal("1251 is access denied")
	}
	if isAccessDenied(nil) {
		t.Fatal("nil error is access denied")
	}
	if isAccessDenied(errors.New("transport failure")) {
		t.Fatal("plain error is access denied")
	}
}

func TestAuthenticateBadTokenRecordsFailure(t *testing.T) {
	auth, throttle, sleeps := throttleTestAuthenticator(t)
	nonce := []byte("0123456789abcdefghij")
	throttle.failures["alice"] = 1
	err := throttleTestClient(t, auth, nonce, throttleTestToken("wrong-password", nonce), nil, false, false)
	assertFailureCode(t, err, 1045)
	if len(*sleeps) != 1 || (*sleeps)[0] != 100*time.Millisecond {
		t.Fatalf("wait slept %v, want one 100ms delay before the token check", *sleeps)
	}
	if got := throttle.failures["alice"]; got != 2 {
		t.Fatalf("failures = %d, want 2 after a bad token", got)
	}
}

func TestAuthenticateUndecryptableExchangeRecordsFailure(t *testing.T) {
	auth, throttle, _ := throttleTestAuthenticator(t)
	nonce := []byte("0123456789abcdefghij")
	err := throttleTestClient(t, auth, nonce, throttleTestToken(throttleTestPassword, nonce), nil, true, true)
	assertFailureCode(t, err, 1045)
	if got := throttle.failures["alice"]; got != 1 {
		t.Fatalf("failures = %d, want 1 after an undecryptable exchange", got)
	}
}

func TestAuthenticateWrongPlainPasswordRecordsFailure(t *testing.T) {
	auth, throttle, _ := throttleTestAuthenticator(t)
	nonce := []byte("0123456789abcdefghij")
	err := throttleTestClient(t, auth, nonce, throttleTestToken(throttleTestPassword, nonce), []byte("not-the-password"), true, false)
	assertFailureCode(t, err, 1045)
	if got := throttle.failures["alice"]; got != 1 {
		t.Fatalf("failures = %d, want 1 after a wrong plain password", got)
	}
}

func TestAuthenticateSuccessResetsThrottle(t *testing.T) {
	auth, throttle, _ := throttleTestAuthenticator(t)
	nonce := []byte("0123456789abcdefghij")
	throttle.failures["alice"] = 3
	err := throttleTestClient(t, auth, nonce, throttleTestToken(throttleTestPassword, nonce), []byte(throttleTestPassword), true, false)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if _, ok := throttle.failures["alice"]; ok {
		t.Fatal("success did not reset the throttle state")
	}
}

func TestAuthenticateTransportFailureIsNotThrottled(t *testing.T) {
	auth, throttle, _ := throttleTestAuthenticator(t)
	nonce := []byte("0123456789abcdefghij")
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	done := make(chan error, 1)
	go func() {
		_, err := auth.authenticate(serverConn, nonce)
		done <- err
	}()
	if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "caching_sha2_password")); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	if _, packet, err := readPacket(clientConn, 64<<20); err != nil || len(packet) != 2 || packet[0] != 0x01 || packet[1] != 0x04 {
		t.Fatalf("full password request: %v %x", err, packet)
	}
	// Dropping the connection mid-exchange is a transport error, not a
	// credential failure: it propagates and records nothing.
	_ = clientConn.Close()
	err := <-done
	if isFailureCode(err, 1045) {
		t.Fatalf("transport error was rewritten as access denied: %v", err)
	}
	if len(throttle.failures) != 0 {
		t.Fatalf("transport failure was recorded: %v", throttle.failures)
	}
}

func TestAuthenticateUnsupportedPluginDoesNotRecordFailure(t *testing.T) {
	auth, throttle, _ := throttleTestAuthenticator(t)
	nonce := []byte("0123456789abcdefghij")
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	done := make(chan error, 1)
	go func() {
		_, err := auth.authenticate(serverConn, nonce)
		done <- err
	}()
	if err := writePacket(clientConn, 1, throttleTestHandshake("alice", throttleTestToken(throttleTestPassword, nonce), "mysql_native_password")); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	assertFailureCode(t, <-done, 1251)
	if len(throttle.failures) != 0 {
		t.Fatalf("non-1045 handshake failure was recorded: %v", throttle.failures)
	}
}

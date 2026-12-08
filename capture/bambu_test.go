package capture

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

var jpegA = []byte{0xFF, 0xD8, 1, 2, 3, 0xFF, 0xD9}
var jpegB = []byte{0xFF, 0xD8, 9, 8, 0xFF, 0xD9}

// fakeBambu serves the port-6000 protocol over TLS: it checks the 80-byte
// sign-in, then sends one metadata frame and the given pictures.
func fakeBambu(t *testing.T, wantCode string, frames ...[]byte) (addr string, gotAuth chan []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	gotAuth = make(chan []byte, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				auth := make([]byte, 80)
				if _, err := io.ReadFull(c, auth); err != nil {
					return
				}
				gotAuth <- auth
				if strings.TrimRight(string(auth[48:80]), "\x00") != wantCode {
					return
				}
				send := func(p []byte) {
					hdr := make([]byte, 16)
					binary.LittleEndian.PutUint32(hdr, uint32(len(p)))
					c.Write(hdr)
					c.Write(p)
				}
				send([]byte("meta")) // not a picture: must be skipped
				for _, f := range frames {
					send(f)
				}
				time.Sleep(200 * time.Millisecond)
			}()
		}
	}()
	return ln.Addr().String(), gotAuth
}

func TestBambuStreamReadsFramesInLoop(t *testing.T) {
	addr, gotAuth := fakeBambu(t, "12345678", jpegA, jpegB)
	s, err := DialBambu(addr, "12345678")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i, want := range [][]byte{jpegA, jpegB} {
		got, err := s.Next()
		if err != nil || string(got) != string(want) {
			t.Fatalf("frame %d = %v, %v; want %v", i, got, err, want)
		}
	}
	auth := <-gotAuth
	if binary.LittleEndian.Uint32(auth[0:4]) != 0x40 || binary.LittleEndian.Uint32(auth[4:8]) != 0x3000 ||
		strings.TrimRight(string(auth[16:48]), "\x00") != "bblp" {
		t.Errorf("sign-in is not the port-6000 format: %x", auth)
	}
}

func TestBambuFrameReturnsFirstPicture(t *testing.T) {
	addr, _ := fakeBambu(t, "code", jpegA, jpegB)
	got, err := BambuFrameAddr(addr, "code")
	if err != nil || string(got) != string(jpegA) {
		t.Fatalf("got %v, %v; want the first picture", got, err)
	}
}

func TestBambuFrameWrongCodeFails(t *testing.T) {
	addr, _ := fakeBambu(t, "right", jpegA)
	old := bambuFrameTimeout
	bambuFrameTimeout = 500 * time.Millisecond
	defer func() { bambuFrameTimeout = old }()
	if got, err := BambuFrameAddr(addr, "wrong"); err == nil {
		t.Fatalf("got a picture %v with the wrong access code", got)
	}
}

func TestBambuFrameNothingListening(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if _, err := BambuFrameAddr(addr, "x"); err == nil {
		t.Fatal("no error for a closed port")
	}
}

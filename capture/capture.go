package capture

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"time"
)

// Timeouts of the port-6000 camera protocol. Variables so tests can shorten them.
var (
	bambuDialTimeout  = 5 * time.Second
	bambuAuthTimeout  = 5 * time.Second
	bambuFrameTimeout = 10 * time.Second // BambuFrame's wait for the first picture
)

// BambuStream is one authenticated port-6000 camera connection. It is the
// single reader of the protocol: the dashboard proxy calls Next in a loop,
// BambuFrame calls it once.
//
// Auth: 80-byte binary struct (NOT JSON):
//
//	[0:4]   = 0x40 (LE u32), magic
//	[4:8]   = 0x3000 (LE u32), command
//	[8:16]  = 8 zero bytes, padding
//	[16:48] = "bblp" NUL-padded to 32 bytes, username
//	[48:80] = access_code NUL-padded to 32 bytes, password
//
// Each frame: 16-byte header where bytes [0:4] are the LE u32 payload size,
// followed by that many bytes. Only A1 and P1 series serve this protocol; the
// X1, H2 and P2S series stream RTSP on port 322 instead.
type BambuStream struct {
	conn net.Conn
	r    *bufio.Reader
	hdr  [16]byte
}

// DialBambu connects to addr (host:6000), signs in and returns the stream.
// The caller must Close it.
func DialBambu(addr, lanCode string) (*BambuStream, error) {
	conn, err := tls.DialWithDialer(
		&net.Dialer{Timeout: bambuDialTimeout},
		"tcp",
		addr,
		&tls.Config{InsecureSkipVerify: true},
	)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	auth := make([]byte, 80)
	binary.LittleEndian.PutUint32(auth[0:4], 0x40)   // magic
	binary.LittleEndian.PutUint32(auth[4:8], 0x3000) // command
	copy(auth[16:48], []byte("bblp"))
	copy(auth[48:80], []byte(lanCode))
	conn.SetDeadline(time.Now().Add(bambuAuthTimeout))
	if _, err := conn.Write(auth); err != nil {
		conn.Close()
		return nil, fmt.Errorf("auth write: %w", err)
	}
	return &BambuStream{conn: conn, r: bufio.NewReader(conn)}, nil
}

// SetReadDeadline bounds the next Next call.
func (s *BambuStream) SetReadDeadline(t time.Time) { s.conn.SetReadDeadline(t) }

// Close ends the camera session.
func (s *BambuStream) Close() error { return s.conn.Close() }

// Next returns the next JPEG frame, skipping non-JPEG payloads (some frames
// are metadata, not images).
func (s *BambuStream) Next() ([]byte, error) {
	for {
		if _, err := io.ReadFull(s.r, s.hdr[:]); err != nil {
			return nil, fmt.Errorf("header read: %w", err)
		}
		frameSize := binary.LittleEndian.Uint32(s.hdr[0:4])
		if frameSize == 0 || frameSize > 10<<20 {
			return nil, fmt.Errorf("invalid frame size %d", frameSize)
		}
		frame := make([]byte, frameSize)
		if _, err := io.ReadFull(s.r, frame); err != nil {
			return nil, fmt.Errorf("frame read: %w", err)
		}
		if frameSize >= 2 && frame[0] == 0xFF && frame[1] == 0xD8 {
			return frame, nil
		}
	}
}

// BambuFrame connects to the printer's camera port (6000), reads the first
// valid JPEG frame, and closes.
func BambuFrame(ip, lanCode, printerName string) ([]byte, error) {
	return BambuFrameAddr(net.JoinHostPort(ip, "6000"), lanCode)
}

// BambuFrameAddr is BambuFrame for an explicit host:port.
func BambuFrameAddr(addr, lanCode string) ([]byte, error) {
	s, err := DialBambu(addr, lanCode)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	s.SetReadDeadline(time.Now().Add(bambuFrameTimeout))
	return s.Next()
}

// snapshotTransport is shared by every webcam fetch. A per-call transport owns a
// connection pool nothing ever closes, so each snapshot left an idle socket open
// for the life of the process. See lan.sharedInsecureTransport.
var snapshotTransport = &http.Transport{
	TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 4,
	IdleConnTimeout:     90 * time.Second,
}

// KlipperFrame fetches a single JPEG snapshot from the given webcam URL.
// Handles both plain JPEG responses and MJPEG multipart streams (returns the first frame).
func KlipperFrame(webcamURL string) ([]byte, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: snapshotTransport}
	resp, err := client.Get(webcamURL)
	if err != nil {
		return nil, fmt.Errorf("GET: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("webcam returned HTTP %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "multipart") {
		_, params, err := mime.ParseMediaType(ct)
		if err != nil {
			return nil, fmt.Errorf("parse content-type: %w", err)
		}
		mr := multipart.NewReader(resp.Body, params["boundary"])
		part, err := mr.NextPart()
		if err != nil {
			return nil, fmt.Errorf("read multipart frame: %w", err)
		}
		defer part.Close()
		return io.ReadAll(io.LimitReader(part, 10<<20))
	}

	return io.ReadAll(io.LimitReader(resp.Body, 10<<20))
}

//go:build headless

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	mqttpkg "foxtrack-bridge/mqtt"
)

// A viewer that stops reading (a phone that went to sleep) must release the
// printer's single camera session once a picture cannot be written.
func TestProxyBambuCamera_StalledViewerReleasesCamera(t *testing.T) {
	prev := cameraWriteTimeout
	cameraWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { cameraWriteTimeout = prev })

	released := make(chan struct{})
	addr := fakeCameraListener(t, func(c net.Conn) {
		defer close(released)
		auth := make([]byte, 80)
		io.ReadFull(c, auth)
		pic := append([]byte{0xFF, 0xD8}, make([]byte, 1<<20)...)
		for {
			if _, err := c.Write(frameBytes(pic)); err != nil {
				return // the Bridge closed the camera session
			}
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyBambuCamera(w, r, addr, "code", "P")
	}))
	defer srv.Close()

	// A client that asks for the stream and then never reads.
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))

	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("the camera session was still held 10 s after the viewer stopped reading")
	}
}

// A viewer that leaves ends the wait for the next picture too.
func TestProxyBambuCamera_ViewerGoneClosesCamera(t *testing.T) {
	released := make(chan struct{})
	addr := fakeCameraListener(t, func(c net.Conn) {
		defer close(released)
		auth := make([]byte, 80)
		io.ReadFull(c, auth)
		c.Write(frameBytes([]byte{0xFF, 0xD8, 1, 2})) // one picture, then silence
		io.Copy(io.Discard, c)                        // returns when the Bridge hangs up
	})
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	proxyBambuCamera(httptest.NewRecorder(), req, addr, "code", "P")
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("the camera session stayed open after the viewer left")
	}
}

// fakeJPEGFFmpeg writes a stand-in ffmpeg that prints one JPEG and counts its runs.
func fakeJPEGFFmpeg(t *testing.T) (runs string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stand-in")
	}
	dir := t.TempDir()
	runs = filepath.Join(dir, "runs")
	script := "#!/bin/sh\necho x >> " + runs + "\nprintf '\\377\\330abc\\377\\331'\n"
	bin := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOXTRACK_BRIDGE_FFMPEG", bin)
	return runs
}

func TestSnapshotSource_X1UsesRTSPNotPort6000(t *testing.T) {
	// Anything on port 6000 would be a bug for an X1: fail if it is dialled.
	ln, err := net.Listen("tcp", "127.0.0.1:6000")
	attempts := make(chan struct{}, 8)
	if err == nil {
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				attempts <- struct{}{}
				c.Close()
			}
		}()
	}
	runs := fakeJPEGFFmpeg(t)
	installSnapshotSource()
	t.Cleanup(func() { mqttpkg.SetSnapshotSource(nil) })

	got, err := mqttpkg.Snapshot(context.Background(), mqttpkg.Printer{Name: "x1-snap", IP: "127.0.0.1", Serial: "00M00A123456789", LANCode: "12345678"})
	if err != nil || len(got) < 4 || got[0] != 0xFF || got[1] != 0xD8 {
		t.Fatalf("X1 snapshot = %v, %v; want the ffmpeg picture", got, err)
	}
	if b, _ := os.ReadFile(runs); len(b) == 0 {
		t.Error("ffmpeg was not run for an X1")
	}
	select {
	case <-attempts:
		t.Error("the X1 snapshot dialled port 6000")
	default:
	}
}

func TestSnapshotSource_X1WithoutFFmpegIsTold(t *testing.T) {
	t.Setenv("FOXTRACK_BRIDGE_FFMPEG", "")
	t.Setenv("PATH", t.TempDir())
	installSnapshotSource()
	t.Cleanup(func() { mqttpkg.SetSnapshotSource(nil) })
	_, err := mqttpkg.Snapshot(context.Background(), mqttpkg.Printer{Name: "x1-noff", IP: "127.0.0.1", Serial: "00M00A123456789", LANCode: "12345678"})
	if err != mqttpkg.ErrSnapshotNeedsFFmpeg {
		t.Fatalf("err = %v, want ErrSnapshotNeedsFFmpeg", err)
	}
}

func TestSnapshotSource_P1StaysOnPort6000(t *testing.T) {
	runs := fakeJPEGFFmpeg(t)
	installSnapshotSource()
	t.Cleanup(func() { mqttpkg.SetSnapshotSource(nil) })
	// Nothing listens on port 6000 here, so the P1 attempt fails; what
	// matters is that it was a port-6000 attempt and ffmpeg never ran.
	_, err := mqttpkg.Snapshot(context.Background(), mqttpkg.Printer{Name: "p1-snap", IP: "127.0.0.1", Serial: "01P00A123456789", LANCode: "12345678"})
	if err == nil {
		t.Log("something answered on port 6000")
	}
	if b, _ := os.ReadFile(runs); len(b) != 0 {
		t.Error("ffmpeg ran for a P1")
	}
}

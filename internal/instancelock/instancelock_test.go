package instancelock

import (
	"errors"
	"os"
	"testing"
)

func TestAcquireHeldRelease(t *testing.T) {
	dir := t.TempDir()
	a, err := Acquire(dir, 8123)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(dir, 9000); !errors.Is(err, ErrHeld) {
		t.Fatalf("second Acquire = %v, want ErrHeld", err)
	}
	in := ReadInfo(dir)
	if in.PID != os.Getpid() || in.Port != 8123 {
		t.Fatalf("info = %+v, want pid %d port 8123", in, os.Getpid())
	}
	a.Release()
	a.Release() // twice is fine
	b, err := Acquire(dir, 9000)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	if err := a.Reacquire(); !errors.Is(err, ErrHeld) {
		t.Fatalf("Reacquire while another holds = %v, want ErrHeld", err)
	}
	b.Release()
	if err := a.Reacquire(); err != nil || !a.Held() {
		t.Fatalf("Reacquire = %v, held = %v", err, a.Held())
	}
	a.Release()
}

func TestReadInfoMissing(t *testing.T) {
	if in := ReadInfo(t.TempDir()); in != (Info{}) {
		t.Fatalf("got %+v", in)
	}
}

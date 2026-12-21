package mqtt

import (
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// waitCardError waits until the printer's card carries a disconnect reason.
func waitCardError(t *testing.T, name string) *TelemetryData {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if s := GetPrinterState(name); s != nil && s.Status == "disconnected" && s.Error != "" {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never got a disconnect reason: %+v", name, GetPrinterState(name))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Every reason is a short plain sentence: no token, account id, address or
// raw error, and nothing the dashboard's friendlyError would rewrite.
func TestCloudProblems_PlainAndSafe(t *testing.T) {
	for _, msg := range []string{CloudProblemSignIn, CloudProblemNotLinked, CloudProblemHeld, CloudProblemLost, CloudProblemSubscribe} {
		if len(msg) > 140 {
			t.Errorf("too long for a card line (%d): %q", len(msg), msg)
		}
		low := strings.ToLower(msg)
		for _, bad := range []string{"mqtt", "broker", "tcp", "ssl", "token", "u_", "dial", "i/o timeout", "connection refused", "context deadline", "is not connected"} {
			if strings.Contains(low, bad) {
				t.Errorf("%q must not contain %q", msg, bad)
			}
		}
	}
	for _, sign := range []string{CloudProblemSignIn, CloudProblemNotLinked} {
		if !strings.Contains(sign, "Settings, Bambu Cloud") {
			t.Errorf("%q must say where to sign in", sign)
		}
	}
	if !strings.Contains(CloudProblemHeld, "Restarting Bridge does not help") || !strings.Contains(CloudProblemHeld, "try again") {
		t.Errorf("held reason must say Bridge waits and that restarting does not help: %q", CloudProblemHeld)
	}
}

func TestProblemForState(t *testing.T) {
	cases := map[string]string{
		CloudStateAuthFailed: CloudProblemSignIn,
		CloudStateHeld:       CloudProblemHeld,
		CloudStateBackoff:    CloudProblemLost,
	}
	for state, want := range cases {
		if got := problemForState(state); got != want {
			t.Errorf("problemForState(%q) = %q, want %q", state, got, want)
		}
	}
}

func TestSetCloudPrinters_NoSessionSaysWhy(t *testing.T) {
	for _, tc := range []struct{ kind, want string }{
		{CloudProblemSignIn, CloudProblemSignIn},
		{CloudProblemNotLinked, CloudProblemNotLinked},
		{"", CloudProblemNotLinked},
	} {
		SetCloudPrinters(nil, []Printer{{Name: "NoSess", Serial: "NS1"}}, nil, tc.kind)
		s := GetPrinterState("NoSess")
		if s.Status != "disconnected" || s.Error != tc.want {
			t.Errorf("kind %q: status %q, error %q, want disconnected and %q", tc.kind, s.Status, s.Error, tc.want)
		}
		resetPrinterState("NoSess")
	}
}

// The first connect fails and no session was ever up: the card still gets a
// reason (before, it had no state at all and read "Can't reach").
func TestCloudLoop_FailedConnectGivesReason(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens: the connect is refused at once
	r := newCloudRunner(CloudSession{Broker: "tcp://" + addr, Username: "u_99887", Token: "tok-secret-1"}, []Printer{{Name: "LoopP", Serial: "L1"}}, nil)
	go r.loop()
	t.Cleanup(func() { stopCloudRunner(r); resetPrinterState("LoopP") })

	s := waitCardError(t, "LoopP")
	if s.Error != CloudProblemLost {
		t.Errorf("error = %q, want %q", s.Error, CloudProblemLost)
	}
	for _, leak := range []string{addr, "u_99887", "tok-secret-1", "refused"} {
		if strings.Contains(s.Error, leak) {
			t.Errorf("card text leaks %q: %q", leak, s.Error)
		}
	}
}

// Bambu Cloud rejecting the sign-in: the card says to sign in again, and the
// loop still stops for good.
func TestCloudLoop_RejectedSignInGivesReason(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 512)
				c.Read(buf)                             // the CONNECT packet
				c.Write([]byte{0x20, 0x02, 0x00, 0x05}) // CONNACK: not authorized
				time.Sleep(200 * time.Millisecond)
				c.Close()
			}()
		}
	}()

	var rejected atomic.Int32
	old := OnCloudAuthFailed
	OnCloudAuthFailed = func() { rejected.Add(1) }
	t.Cleanup(func() { OnCloudAuthFailed = old })

	r := newCloudRunner(CloudSession{Broker: "tcp://" + ln.Addr().String(), Username: "u_99887", Token: "tok-secret-2"}, []Printer{{Name: "AuthP", Serial: "A1"}}, nil)
	go r.loop()
	t.Cleanup(func() { stopCloudRunner(r); resetPrinterState("AuthP") })

	s := waitCardError(t, "AuthP")
	if s.Error != CloudProblemSignIn {
		t.Errorf("error = %q, want %q", s.Error, CloudProblemSignIn)
	}
	if st := cloudStatusOf(r); st.State != CloudStateAuthFailed {
		t.Errorf("state = %q, want auth_failed", st.State)
	}
	time.Sleep(100 * time.Millisecond)
	if rejected.Load() != 1 {
		t.Errorf("OnCloudAuthFailed called %d times, want 1", rejected.Load())
	}
}

// A printer added while the connection is down shows the reason at once.
func TestCloudSetPrinters_AddedDuringOutageSaysWhy(t *testing.T) {
	r := newCloudRunner(CloudSession{}, nil, nil)
	r.problem = CloudProblemHeld
	t.Cleanup(func() { resetPrinterState("LateP") })
	r.setPrinters([]Printer{{Name: "LateP", Serial: "LP1"}}, nil)
	if s := GetPrinterState("LateP"); s.Status != "disconnected" || s.Error != CloudProblemHeld {
		t.Errorf("state = %q / %q, want disconnected and the held reason", s.Status, s.Error)
	}
}

func TestCloudSubscribe_FailureSaysWhyWithoutRawError(t *testing.T) {
	fake := &fakeCloudClient{subTok: fakeToken{}}
	r := newCloudRunner(CloudSession{}, []Printer{{Name: "SubWhy", Serial: "SW1"}}, nil)
	r.client = fake
	markConnected("SubWhy")
	t.Cleanup(func() {
		r.stopOnce.Do(func() { close(r.stop) })
		resetPrinterState("SubWhy")
	})
	r.awaitSubscribe(fake, fakeToken{err: errors.New("raw broker detail 10.0.0.9")}, "SW1")
	s := GetPrinterState("SubWhy")
	if s.Status != "disconnected" || s.Error != CloudProblemSubscribe {
		t.Errorf("state = %q / %q, want disconnected and the subscribe reason", s.Status, s.Error)
	}
	if strings.Contains(s.Error, "raw") || strings.Contains(s.Error, "10.0.0.9") {
		t.Errorf("card text leaks the raw error: %q", s.Error)
	}
}

// A working session clears the reason.
func TestCloudConnected_ClearsReason(t *testing.T) {
	markDisconnectedWhy("Clr", CloudProblemLost)
	markConnected("Clr")
	t.Cleanup(func() { resetPrinterState("Clr") })
	if s := GetPrinterState("Clr"); s.Status != "connected" || s.Error != "" {
		t.Errorf("state = %q / %q, want connected with no error", s.Status, s.Error)
	}
}

// Bambu Cloud answers a subscribe after the 10 s wait, then the reports arrive.
// The printer is back: its card drops the subscribe text, and the report
// handler must not take that text for the printer's last error (which a
// stopped print's FAILED would then turn into "error" instead of "cancelled").
func TestCloudReport_AfterLateSubscribeClearsFailure(t *testing.T) {
	fake := &fakeCloudClient{subTok: fakeToken{}}
	r := newCloudRunner(CloudSession{}, []Printer{{Name: "LateSub", Serial: "TEST"}}, nil)
	r.client = fake
	markConnected("LateSub")
	t.Cleanup(func() {
		r.stopOnce.Do(func() { close(r.stop) })
		resetPrinterState("LateSub")
	})
	r.awaitSubscribe(fake, fakeToken{err: errors.New("no answer from Bambu Cloud")}, "TEST")
	if s := GetPrinterState("LateSub"); s.Error != CloudProblemSubscribe {
		t.Fatalf("setup: error = %q, want the subscribe reason", s.Error)
	}

	r.handleMessage(nil, fakeMessage{payload: `{"print":{"mc_percent":5}}`})

	s := GetPrinterState("LateSub")
	if s.Status != "connected" || s.Error != "" {
		t.Errorf("state = %q / %q, want connected with no error", s.Status, s.Error)
	}
	r.mu.Lock()
	_, stillFailed := r.subFailed["TEST"]
	r.mu.Unlock()
	if stillFailed {
		t.Error("subFailed must be cleared once a report arrives")
	}
}

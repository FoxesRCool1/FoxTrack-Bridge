package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"foxtrack-bridge/config"
	"foxtrack-bridge/events"
)

func boolp(b bool) *bool { return &b }

func testMessage() Message {
	return Compose(events.Event{Kind: events.Test, Progress: -1})
}

// A channel saved before allow_private existed has no such key, and it must
// keep reaching an address on this network.
func TestWebhookOldChannelStillReachesThisNetwork(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	ch := config.NotifyChannel{ID: "c", Kind: "webhook", URL: srv.URL} // AllowPrivate nil
	if err := Validate(ch); err != nil {
		t.Fatalf("an old channel must validate: %v", err)
	}
	if err := Send(context.Background(), ch, testMessage()); err != nil || hits != 1 {
		t.Fatalf("send: err=%v hits=%d", err, hits)
	}
}

func TestWebhookNewChannelRefusesThisNetwork(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	ch := config.NotifyChannel{ID: "c", Kind: "webhook", URL: srv.URL, AllowPrivate: boolp(false)}
	if err := Validate(ch); err == nil || !strings.Contains(err.Error(), "own network") {
		t.Fatalf("validate = %v, want the own-network refusal", err)
	}
	// Even if validation were skipped, the connection itself is refused.
	if err := Send(context.Background(), ch, testMessage()); err == nil || hits != 0 {
		t.Fatalf("send: err=%v hits=%d, want a refusal with no request made", err, hits)
	}
	ch.AllowPrivate = boolp(true)
	if err := Send(context.Background(), ch, testMessage()); err != nil || hits != 1 {
		t.Fatalf("allowed: err=%v hits=%d", err, hits)
	}
}

func TestCheckPublicURL(t *testing.T) {
	old := lookupAddrs
	defer func() { lookupAddrs = old }()
	lookupAddrs = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "rebind.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("192.168.1.1")}, nil
		case "hook.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return nil, context.DeadlineExceeded
	}
	for _, u := range []string{
		"http://127.0.0.1/x", "http://localhost:8080/", "http://[::1]/", "http://10.0.0.5/", "http://192.168.1.20:8123/api",
		"http://172.16.0.1/", "http://169.254.169.254/latest/meta-data", "http://[fe80::1]/", "http://100.64.1.1/", "http://0.0.0.0/",
		"http://[::ffff:127.0.0.1]/", "http://rebind.example/",
	} {
		if err := CheckPublicURL(u); err == nil {
			t.Errorf("%s was allowed", u)
		}
	}
	for _, u := range []string{"https://hook.example/a", "https://93.184.216.34/", "https://unresolved.example/"} {
		if err := CheckPublicURL(u); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
}

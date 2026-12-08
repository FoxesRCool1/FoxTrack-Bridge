//go:build headless

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"foxtrack-bridge/config"
	mqttpkg "foxtrack-bridge/mqtt"
	"foxtrack-bridge/notify"
	"foxtrack-bridge/plug"
	"foxtrack-bridge/version"
)

// Tests for the security Mediums and Lows (tokens, MQTT commands, framing,
// private webhook targets, sign out everywhere, throttle, share expiry, AI
// redaction, URL logins, CORS). Several pin that a config written before the
// setting existed keeps its old behaviour.

func testHash(t *testing.T) string {
	t.Helper()
	h, err := hashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func mkToken(t *testing.T, scope string) (string, config.APIToken) {
	t.Helper()
	tok := tokenPrefix + randomHex(16)
	return tok, config.APIToken{ID: randomHex(4), Name: "t-" + scope, Hash: sha256Hex(tok), Hint: tok[len(tok)-4:], Scope: scope}
}

// ---- tokens ----

func TestTokenCreateRefusedWithoutPassword(t *testing.T) {
	withSecurityConfig(t, nil)
	w := httptest.NewRecorder()
	handleTokens(w, jsonPost("/api/security/tokens", `{"name":"x"}`))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body)
	}
	if n := len(currentSecurityView().Tokens); n != 0 {
		t.Fatalf("%d tokens stored with no password", n)
	}
	// An empty security block (a new install) is the same.
	withSecurityConfig(t, &config.Security{Framing: &config.Framing{}})
	w = httptest.NewRecorder()
	handleTokens(w, jsonPost("/api/security/tokens", `{"name":"x"}`))
	if w.Code != http.StatusConflict {
		t.Fatalf("new install: status = %d, want 409", w.Code)
	}
}

func TestNewTokenDefaultsToRead(t *testing.T) {
	withSecurityConfig(t, &config.Security{PasswordHash: testHash(t), SessionKey: randomHex(8)})
	w := httptest.NewRecorder()
	handleTokens(w, jsonPost("/api/security/tokens", `{"name":"prom"}`))
	w2 := httptest.NewRecorder()
	handleTokens(w2, jsonPost("/api/security/tokens", `{"name":"ha","scope":"full"}`))
	w3 := httptest.NewRecorder()
	handleTokens(w3, jsonPost("/api/security/tokens", `{"name":"bad","scope":"root"}`))
	if w.Code != 200 || w2.Code != 200 || w3.Code != 400 {
		t.Fatalf("codes %d %d %d", w.Code, w2.Code, w3.Code)
	}
	got := map[string]string{}
	for _, tk := range currentSecurityView().Tokens {
		got[tk.Name] = tk.Scope
	}
	if got["prom"] != "read" || got["ha"] != "full" {
		t.Fatalf("scopes = %v", got)
	}
}

func setFirstPassword(t *testing.T, body string) (int, securityView) {
	t.Helper()
	w := httptest.NewRecorder()
	handleSecurity(w, jsonPost("/api/security", body))
	var v securityView
	json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v
}

func TestFirstPasswordRevokesTokens(t *testing.T) {
	_, old := mkToken(t, "")
	withSecurityConfig(t, &config.Security{Tokens: []config.APIToken{old}}) // made before any password
	code, v := setFirstPassword(t, `{"new":"a long enough password"}`)
	if code != 200 || len(v.Tokens) != 0 || v.TokensRevoked != 1 {
		t.Fatalf("code %d tokens %d revoked %d", code, len(v.Tokens), v.TokensRevoked)
	}
	if s := securitySnapshot(); s == nil || len(s.Tokens) != 0 {
		t.Fatalf("stored tokens survived the first password: %+v", s)
	}
}

func TestFirstPasswordKeepTokensOptIn(t *testing.T) {
	_, old := mkToken(t, "")
	withSecurityConfig(t, &config.Security{Tokens: []config.APIToken{old}})
	code, v := setFirstPassword(t, `{"new":"a long enough password","keep_tokens":true}`)
	if code != 200 || len(v.Tokens) != 1 {
		t.Fatalf("code %d tokens %d", code, len(v.Tokens))
	}
}

func TestChangingPasswordKeepsTokens(t *testing.T) {
	_, tk := mkToken(t, "full")
	h := testHash(t)
	withSecurityConfig(t, &config.Security{PasswordHash: h, SessionKey: randomHex(8), Tokens: []config.APIToken{tk}})
	code, v := setFirstPassword(t, `{"current":"correct horse battery","new":"another long password"}`)
	if code != 200 || len(v.Tokens) != 1 {
		t.Fatalf("a password change must keep tokens: code %d tokens %d", code, len(v.Tokens))
	}
}

func TestScopes(t *testing.T) {
	readTok, read := mkToken(t, "read")
	fullTok, full := mkToken(t, "full")
	legacyTok, legacy := mkToken(t, "") // a token from before scopes existed
	withSecurityConfig(t, &config.Security{PasswordHash: testHash(t), SessionKey: randomHex(8), Tokens: []config.APIToken{read, full, legacy}})
	h := requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	do := func(method, path, tok string) int {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/status", 200},
		{"GET", "/metrics", 200},
		{"POST", "/api/control/Fox/stop", 403},
		{"POST", "/api/config", 403},
		{"DELETE", "/api/printers/p1", 403},
		{"POST", "/api/security/tokens", 403},
		{"GET", "/api/security", 403},
		{"GET", "/api/security/tokens", 403},
		{"GET", "/api/config/export", 403},
	} {
		if got := do(c.method, c.path, readTok); got != c.want {
			t.Errorf("read token %s %s = %d, want %d", c.method, c.path, got, c.want)
		}
	}
	for name, tok := range map[string]string{"full": fullTok, "legacy (no scope)": legacyTok} {
		for _, c := range []struct{ method, path string }{
			{"GET", "/api/security"}, {"POST", "/api/control/Fox/stop"}, {"POST", "/api/security/tokens"}, {"GET", "/metrics"},
		} {
			if got := do(c.method, c.path, tok); got != 200 {
				t.Errorf("%s token %s %s = %d, want 200", name, c.method, c.path, got)
			}
		}
	}
	// A signed-in browser is never limited.
	r := httptest.NewRequest("POST", "/api/security", nil)
	sec := securitySnapshot()
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: newSessionValue(sec, time.Now().Add(time.Hour))})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Errorf("session on /api/security = %d", w.Code)
	}
}

// ---- framing ----

func headerFor(t *testing.T, sec *config.Security) http.Header {
	t.Helper()
	withSecurityConfig(t, sec)
	w := httptest.NewRecorder()
	requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(w, httptest.NewRequest("GET", "/api/version", nil))
	return w.Header()
}

func TestFrameAncestorsOnNewConfig(t *testing.T) {
	cfg := newInstallConfig()
	h := headerFor(t, cfg.Security)
	if got := h.Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Fatalf("new config CSP = %q", got)
	}
	if h.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options = %q", h.Get("X-Frame-Options"))
	}
	// A Home Assistant iframe, once the user lists it.
	h = headerFor(t, &config.Security{Framing: &config.Framing{Allow: []string{"https://ha.local:8123"}}})
	if got := h.Get("Content-Security-Policy"); got != "frame-ancestors 'self' https://ha.local:8123" {
		t.Fatalf("CSP with allow list = %q", got)
	}
	if h.Get("X-Frame-Options") != "" {
		t.Fatalf("X-Frame-Options must not block the allowed page: %q", h.Get("X-Frame-Options"))
	}
}

// A config from before the framing setting keeps the old behaviour: nothing
// without a password, DENY with one.
func TestUpdatesKeepOldFramingBehaviour(t *testing.T) {
	var old config.Config
	if err := json.Unmarshal([]byte(`{"printers":[],"security":{"tokens":[{"id":"a","name":"n","hash":"h"}]}}`), &old); err != nil {
		t.Fatal(err)
	}
	h := headerFor(t, old.Security)
	if h.Get("Content-Security-Policy") != "" || h.Get("X-Frame-Options") != "" {
		t.Fatalf("an old config without a password must send no framing header: %v", h)
	}
	h = headerFor(t, &config.Security{PasswordHash: testHash(t), SessionKey: "00"})
	if h.Get("Content-Security-Policy") != "frame-ancestors 'none'" || h.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("an old config with a password keeps DENY: %v", h)
	}
	// Absent from an old config.json, and an old token has no scope.
	if old.Security.Framing != nil || !old.Security.Tokens[0].IsFull() {
		t.Fatal("old fields must load as 'old behaviour'")
	}
}

func TestFramingEndpoint(t *testing.T) {
	withSecurityConfig(t, &config.Security{})
	w := httptest.NewRecorder()
	handleFraming(w, jsonPost("/api/security/framing", `{"allow":["https://ha.local:8123/","https://ha.local:8123","http://x; script-src *"]}`))
	if w.Code != 400 {
		t.Fatalf("an entry that could add a CSP directive: %d", w.Code)
	}
	w = httptest.NewRecorder()
	handleFraming(w, jsonPost("/api/security/framing", `{"allow":["https://ha.local:8123/","https://ha.local:8123"]}`))
	var v securityView
	json.Unmarshal(w.Body.Bytes(), &v)
	if w.Code != 200 || !v.FramingSet || len(v.FramingAllow) != 1 || v.FramingAllow[0] != "https://ha.local:8123" {
		t.Fatalf("code %d view %+v", w.Code, v)
	}
}

// ---- sign out everywhere ----

func TestSignOutEverywhere(t *testing.T) {
	withSecurityConfig(t, &config.Security{PasswordHash: testHash(t), SessionKey: randomHex(32)})
	before := securitySnapshot()
	old := newSessionValue(before, time.Now().Add(sessionLong))
	if !validSession(old, before, time.Now()) {
		t.Fatal("sanity")
	}
	w := httptest.NewRecorder()
	handleSignOutEverywhere(w, jsonPost("/api/security/signout-all", `{}`))
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	after := securitySnapshot()
	if validSession(old, after, time.Now()) {
		t.Fatal("a 30-day cookie survived sign out everywhere")
	}
	var fresh string
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			fresh = c.Value
		}
	}
	if fresh == "" || !validSession(fresh, after, time.Now()) {
		t.Fatal("the browser that asked must stay signed in")
	}
	// Nothing to sign out of without a password.
	withSecurityConfig(t, nil)
	w = httptest.NewRecorder()
	handleSignOutEverywhere(w, jsonPost("/api/security/signout-all", `{}`))
	if w.Code != http.StatusConflict {
		t.Fatalf("no password: %d", w.Code)
	}
}

// ---- login throttle ----

func resetThrottle() {
	loginMu.Lock()
	loginByIP = map[string]*loginTries{}
	globalFails, globalUntil = nil, time.Time{}
	loginMu.Unlock()
}

func TestGlobalLoginCap(t *testing.T) {
	resetThrottle()
	t.Cleanup(resetThrottle)
	now := time.Now()
	for i := 0; i < globalFailMax; i++ { // one wrong password each from 30 different addresses
		if w := beginLogin("203.0.113."+itoa(i+1), now); w != 0 {
			t.Fatalf("try %d paused early: %v", i, w)
		}
	}
	w := beginLogin("203.0.113.200", now)
	if w < 59*time.Second || w > time.Minute {
		t.Fatalf("after %d failures wait = %v, want about a minute", globalFailMax, w)
	}
	if loginLockedFor("198.51.100.9", now) == 0 {
		t.Fatal("an address that never failed must also wait during the pause")
	}
	// The owner on this computer is never paused by addresses elsewhere.
	if w := beginLogin("127.0.0.1", now); w != 0 {
		t.Fatalf("loopback paused: %v", w)
	}
	if w := beginLogin("::1", now); w != 0 || loginLockedFor("::1", now) != 0 {
		t.Fatalf("loopback v6 paused: %v", w)
	}
	if w := beginLogin("203.0.113.201", now.Add(61*time.Second)); w != 0 {
		t.Fatalf("still paused after a minute: %v", w)
	}
}

func TestGlobalCapIgnoresOldFailuresAndCorrectPasswords(t *testing.T) {
	resetThrottle()
	t.Cleanup(resetThrottle)
	now := time.Now()
	for i := 0; i < globalFailMax-1; i++ {
		beginLogin("203.0.113."+itoa(i+1), now)
	}
	// Eleven minutes on, those have aged out of the window.
	later := now.Add(11 * time.Minute)
	for i := 0; i < 10; i++ {
		if w := beginLogin("198.51.100."+itoa(i+1), later); w != 0 {
			t.Fatalf("old failures counted: %v", w)
		}
	}
	// A correct password takes its own try back.
	resetThrottle()
	for i := 0; i < 100; i++ {
		ip := "203.0.113." + itoa(i%250+1)
		beginLogin(ip, now)
		noteLogin(ip, true, now)
	}
	if loginLockedFor("203.0.113.254", now) != 0 {
		t.Fatal("correct passwords must not fill the failure window")
	}
}

func TestLoginThrottleCountsIPv6PerSlash64(t *testing.T) {
	resetThrottle()
	t.Cleanup(resetThrottle)
	now := time.Now()
	for i := 0; i < 5; i++ { // five different addresses, one /64
		beginLogin("2001:db8:1:2::"+string(rune('a'+i)), now)
	}
	if w := beginLogin("2001:db8:1:2:ffff::1", now); w == 0 {
		t.Fatal("addresses in one /64 must share a lock")
	}
	if w := beginLogin("2001:db8:1:3::1", now); w != 0 {
		t.Fatalf("another /64 is a different visitor: %v", w)
	}
	if ipKey("::ffff:192.0.2.7") != "192.0.2.7" || ipKey("192.0.2.7") != "192.0.2.7" {
		t.Fatalf("IPv4 is counted per address: %q", ipKey("::ffff:192.0.2.7"))
	}
}

// ---- share expiry ----

func TestShareExpiry(t *testing.T) {
	withShareConfig(t)
	isolateConfigDir(t)
	code, tok := createShare(t, `{"printer_id":"p1"}`)
	if code != 200 {
		t.Fatalf("create: %d", code)
	}
	link, _, ok := shareLookup(tok)
	if !ok {
		t.Fatal("new link not found")
	}
	if d := time.Until(time.Unix(link.ExpiresAt, 0)); d < 6*24*time.Hour || d > 7*24*time.Hour+time.Minute {
		t.Fatalf("default expiry is %v away, want 7 days", d)
	}
	// Past its date it stops working.
	configMutex.Lock()
	configStore.Security.Shares[0].ExpiresAt = time.Now().Add(-time.Minute).Unix()
	configMutex.Unlock()
	if _, _, ok := shareLookup(tok); ok {
		t.Fatal("an expired link still works")
	}
	if v := shareViews(); len(v) != 1 || !v[0].Expired {
		t.Fatalf("the list must show it as expired: %+v", v)
	}
	// 0 days = never; a link with no value (made before expiry existed) never expires.
	_, tok2 := createShare(t, `{"printer_id":"p1","expires_in_days":0}`)
	if l, _, ok := shareLookup(tok2); !ok || l.ExpiresAt != 0 {
		t.Fatalf("expires_in_days 0: %+v ok=%v", l, ok)
	}
	configMutex.Lock()
	configStore.Security.Shares[1].ExpiresAt = 0
	configMutex.Unlock()
	if _, _, ok := shareLookup(tok2); !ok {
		t.Fatal("an old link with no expiry must keep working")
	}
	if code, _ := createShare(t, `{"printer_id":"p1","expires_in_days":4000}`); code != 400 {
		t.Fatalf("absurd expiry accepted: %d", code)
	}
}

// ---- private webhook targets ----

func postNotify(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	handleNotifications(w, jsonPost("/api/notifications", body))
	return w
}

func TestNewWebhookChannelRefusesPrivateTarget(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	prev := configStore
	configStore = &config.Config{Printers: []config.Printer{}}
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })

	w := postNotify(t, `{"channels":[{"id":"w1","kind":"webhook","url":"http://192.168.1.1/admin","enabled":true}]}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "own network") {
		t.Fatalf("new private webhook: %d %s", w.Code, w.Body)
	}
	w = postNotify(t, `{"channels":[{"id":"w1","kind":"webhook","url":"http://192.168.1.1/hook","enabled":true,"allow_private":true}]}`)
	if w.Code != 200 {
		t.Fatalf("ticked the box: %d %s", w.Code, w.Body)
	}
	configMutex.RLock()
	ch := configStore.Notifications.Channels[0]
	configMutex.RUnlock()
	if ch.AllowPrivate == nil || !*ch.AllowPrivate {
		t.Fatalf("allow_private not saved: %+v", ch.AllowPrivate)
	}
}

// A webhook saved before allow_private existed keeps sending, and saving the
// dashboard's channel list again does not turn it off.
func TestExistingWebhookChannelStillSends(t *testing.T) {
	isolateConfigDir(t)
	var old config.Config
	if err := json.Unmarshal([]byte(`{"printers":[],"notifications":{"channels":[{"id":"w1","kind":"webhook","enabled":true,"url":"http://192.168.1.50:8123/api/webhook/x"}]}}`), &old); err != nil {
		t.Fatal(err)
	}
	if !old.Notifications.Channels[0].PrivateAllowed() {
		t.Fatal("a channel without allow_private must be allowed")
	}
	configMutex.Lock()
	prev := configStore
	configStore = &old
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })

	// The dashboard sends back what it was shown (allow_private true).
	w := postNotify(t, `{"channels":[{"id":"w1","kind":"webhook","url":"http://192.168.1.50:8123/api/webhook/x","enabled":true,"allow_private":true}]}`)
	if w.Code != 200 {
		t.Fatalf("saving an existing channel: %d %s", w.Code, w.Body)
	}
	// And one that omits the key (an older dashboard page) is untouched too.
	w = postNotify(t, `{"channels":[{"id":"w1","kind":"webhook","url":"http://192.168.1.50:8123/api/webhook/x","enabled":true}]}`)
	if w.Code != 200 {
		t.Fatalf("saving without the key: %d %s", w.Code, w.Body)
	}
	// Pointing it somewhere else without ticking the box is a new address.
	w = postNotify(t, `{"channels":[{"id":"w1","kind":"webhook","url":"http://10.0.0.1/","enabled":true}]}`)
	if w.Code != 400 {
		t.Fatalf("a changed private address on an old channel: %d %s", w.Code, w.Body)
	}
}

func TestNotificationTestRefusesPrivateTarget(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	prev := configStore
	configStore = &config.Config{Printers: []config.Printer{}}
	configMutex.Unlock()
	oldSend := notifySend
	called := false
	notifySend = func(ctx context.Context, ch config.NotifyChannel, m notify.Message) error { called = true; return nil }
	t.Cleanup(func() { notifySend = oldSend; configMutex.Lock(); configStore = prev; configMutex.Unlock() })

	w := httptest.NewRecorder()
	handleNotificationTest(w, jsonPost("/api/notifications/test", `{"channel":{"id":"new","kind":"webhook","url":"http://127.0.0.1:8090/api/config"}}`))
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.OK || !strings.Contains(out.Error, "own network") || called {
		t.Fatalf("test to a private address: %+v called=%v", out, called)
	}
	w = httptest.NewRecorder()
	handleNotificationTest(w, jsonPost("/api/notifications/test", `{"channel":{"id":"new","kind":"webhook","url":"http://127.0.0.1:8090/x","allow_private":true}}`))
	json.Unmarshal(w.Body.Bytes(), &out)
	if !out.OK || !called {
		t.Fatalf("with the box ticked: %+v called=%v", out, called)
	}
}

// ---- virtual printer key, URL logins in /api/config ----

func TestConfigViewHidesVirtualPrinterKeyAndURLLogins(t *testing.T) {
	cfg := &config.Config{
		Printers:       []config.Printer{{ID: "k1", Name: "Voron", MoonrakerURL: "http://fox:hunter2pw@voron.local:7125", WebcamURL: "http://cam:camsecret1@voron.local/s", OctoPrintURL: ""}},
		VirtualPrinter: &config.VirtualPrinter{Enabled: true, APIKey: "vpkey-abcdef123456"},
	}
	b, _ := json.Marshal(redactConfig(cfg))
	for _, secret := range []string{"hunter2pw", "camsecret1", "vpkey-abcdef123456"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("/api/config shows %q: %s", secret, b)
		}
	}
	for _, flag := range []string{`"moonraker_url_login_set":true`, `"webcam_url_login_set":true`, `"api_key_set":true`} {
		if !strings.Contains(string(b), flag) {
			t.Errorf("missing %s in %s", flag, b)
		}
	}
	// The dashboard posts the address back as it saw it: the login stays.
	body := `{"printers":[{"id":"k1","name":"Voron","moonraker_url":"http://voron.local:7125","webcam_url":"http://voron.local/s"}]}`
	next, err := resolveConfigUpdate(cfg, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if got := next.Printers[0].MoonrakerURL; got != "http://fox:hunter2pw@voron.local:7125" {
		t.Fatalf("login lost on save: %q", got)
	}
	if got := next.Printers[0].WebcamURL; got != "http://cam:camsecret1@voron.local/s" {
		t.Fatalf("webcam login lost on save: %q", got)
	}
	// A different address is a different server: it does not inherit the login.
	next, _ = resolveConfigUpdate(cfg, []byte(`{"printers":[{"id":"k1","name":"Voron","moonraker_url":"http://other.local:7125"}]}`))
	if strings.Contains(next.Printers[0].MoonrakerURL, "hunter2pw") {
		t.Fatalf("login carried to another host: %q", next.Printers[0].MoonrakerURL)
	}
	if editedURL("http://voron.local:7125", cfg.Printers[0].MoonrakerURL) != cfg.Printers[0].MoonrakerURL {
		t.Fatal("an edit that leaves the address alone must keep its login")
	}
}

func TestVirtualPrinterKeyOnlyOnRequest(t *testing.T) {
	configMutex.Lock()
	prev := configStore
	configStore = &config.Config{VirtualPrinter: &config.VirtualPrinter{Enabled: true, APIKey: "vpkey-abcdef123456"}}
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })
	w := httptest.NewRecorder()
	handleVirtualPrinter(w, httptest.NewRequest("GET", "/api/virtual-printer", nil))
	if strings.Contains(w.Body.String(), "vpkey-abcdef123456") || !strings.Contains(w.Body.String(), `"api_key_set":true`) {
		t.Fatalf("GET shows the key: %s", w.Body)
	}
	w = httptest.NewRecorder()
	handleVirtualPrinterKey(w, httptest.NewRequest("GET", "/api/virtual-printer/key", nil))
	if w.Code != 405 {
		t.Fatalf("the key must not be readable with a GET: %d", w.Code)
	}
	w = httptest.NewRecorder()
	handleVirtualPrinterKey(w, jsonPost("/api/virtual-printer/key", `{}`))
	if !strings.Contains(w.Body.String(), "vpkey-abcdef123456") {
		t.Fatalf("Show key returned %s", w.Body)
	}
}

// ---- CORS ----

func TestCORSReleaseVersusDevBuild(t *testing.T) {
	old := version.AppVersion
	t.Cleanup(func() { version.AppVersion = old })
	t.Setenv("FOXTRACK_BRIDGE_DEV_ORIGINS", "")
	dev := []string{"http://localhost:5173", "http://127.0.0.1:3000", "http://[::1]:8080", "https://foxtrack-beta.lovable.app"}
	prod := []string{"https://foxtrack.studio", "https://www.foxtrack.studio"}

	version.AppVersion = "dev"
	for _, o := range append(append([]string{}, dev...), prod...) {
		if !isFoxTrackWebOrigin(o) {
			t.Errorf("dev build refused %s", o)
		}
	}
	version.AppVersion = "2.7.0"
	for _, o := range dev {
		if isFoxTrackWebOrigin(o) {
			t.Errorf("release build accepted %s", o)
		}
	}
	for _, o := range prod {
		if !isFoxTrackWebOrigin(o) {
			t.Errorf("release build refused %s", o)
		}
	}
	// The setting that brings them back.
	t.Setenv("FOXTRACK_BRIDGE_DEV_ORIGINS", "1")
	for _, o := range dev {
		if !isFoxTrackWebOrigin(o) {
			t.Errorf("FOXTRACK_BRIDGE_DEV_ORIGINS=1 refused %s", o)
		}
	}
	if isFoxTrackWebOrigin("https://evil.example") {
		t.Error("an unknown origin was accepted")
	}
}

// ---- FoxTrack plug_off mid-print ----

func TestRefusePlugOffMidPrint(t *testing.T) {
	// No live state: left to the plug's own guard, never refused here.
	if err := refusePlugOffMidPrint("No-such-printer", "plug_off", false); err != nil {
		t.Fatalf("unknown state: %v", err)
	}
	if err := refusePlugOffMidPrint("No-such-printer", "plug_on", false); err != nil {
		t.Fatalf("plug_on: %v", err)
	}
	if !strings.HasPrefix(errPrinterBusy.Error(), "printer_busy: ") {
		t.Fatalf("the refusal must start with its code: %q", errPrinterBusy)
	}
	if !errors.Is(errPrinterBusy, errPrinterBusy) {
		t.Fatal("sanity")
	}
}

// FoxTrack's plug_off is refused while the printer prints or is paused, with
// the printer_busy code in its failure text; args.force overrides it. The
// dashboard's own path (runPlugCommand) keeps its behaviour.
func TestPlugOffFromFoxTrackMidPrint(t *testing.T) {
	var mu sync.Mutex
	var offs int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/rpc/Switch.GetStatus":
			_, _ = w.Write([]byte(`{"output":true,"apower":120,"aenergy":{"total":500}}`))
		case "/rpc/Switch.Set":
			if strings.Contains(r.URL.RawQuery, "on=false") {
				offs++
			}
			_, _ = w.Write([]byte(`{"was_on":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	const name, serial = "Madame-plug-busy-test", "01P00BUSYPLUG"
	printers := []config.Printer{{
		ID: "p-busy", Name: name, Serial: serial, Connection: "cloud",
		Plug: &config.Plug{Kind: "shelly", Address: strings.TrimPrefix(srv.URL, "http://")},
	}}
	configMutex.Lock()
	oldCfg := configStore
	configStore = &config.Config{Printers: printers}
	configMutex.Unlock()
	oldPlugs := plugs
	plugs = plug.NewManager()
	t.Cleanup(func() {
		plugs.Stop()
		plugs = oldPlugs
		wirePlugs()
		configMutex.Lock()
		configStore = oldCfg
		configMutex.Unlock()
	})
	wirePlugs()
	plugs.Sync(printers)

	run := func(args map[string]interface{}) error {
		return executeBridgeCommand(bridgeCommand{ID: "c1", ExternalID: serial, Command: "plug_off", Args: args})
	}
	switched := func() int { mu.Lock(); defer mu.Unlock(); return offs }

	for _, status := range []string{"printing", "paused", "prepare"} {
		mqttpkg.UpdatePrinterState(name, mqttpkg.TelemetryData{Status: status, NozzleTemp: 210})
		err := run(nil)
		if err == nil || !strings.HasPrefix(err.Error(), "printer_busy:") {
			t.Fatalf("plug_off while %s: %v, want printer_busy", status, err)
		}
		if err := run(map[string]interface{}{"force": false}); err == nil {
			t.Fatalf("force:false while %s went through", status)
		}
		if switched() != 0 {
			t.Fatalf("the plug was switched off while %s", status)
		}
	}
	// The dashboard path keeps the plug package's own refusal.
	mqttpkg.UpdatePrinterState(name, mqttpkg.TelemetryData{Status: "printing", NozzleTemp: 210})
	if err := runPlugCommand(name, "plug_off"); !errors.Is(err, plug.ErrPrinting) || strings.HasPrefix(err.Error(), "printer_busy") {
		t.Fatalf("dashboard plug_off = %v, want the plug guard's ErrPrinting", err)
	}
	// force never skips the hot-nozzle guard (a printing nozzle is hot).
	if err := run(map[string]interface{}{"force": true}); !errors.Is(err, plug.ErrHot) {
		t.Fatalf("force with a hot nozzle: %v, want ErrHot", err)
	}
	// force skips only the printing/paused check.
	mqttpkg.UpdatePrinterState(name, mqttpkg.TelemetryData{Status: "printing", NozzleTemp: 30})
	if err := run(map[string]interface{}{"force": true}); err != nil {
		t.Fatalf("force: %v", err)
	}
	if switched() != 1 {
		t.Fatalf("force did not switch the plug off (%d)", switched())
	}
	// Settled and cool goes through with no force, as before.
	mqttpkg.UpdatePrinterState(name, mqttpkg.TelemetryData{Status: "idle", NozzleTemp: 30})
	if err := run(nil); err != nil {
		t.Fatalf("idle plug_off: %v", err)
	}
}

// ---- MQTT export: new setups start with broker commands off ----

func TestMQTTExportAllowCommandsDefaults(t *testing.T) {
	isolateConfigDir(t)
	post := func(body string) mqttExportView {
		w := httptest.NewRecorder()
		handleMQTTExport(w, jsonPost("/api/mqtt-export", body))
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		var v mqttExportView
		json.Unmarshal(w.Body.Bytes(), &v)
		return v
	}
	configMutex.Lock()
	prev := configStore
	configStore = &config.Config{Printers: []config.Printer{}}
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })

	// No block yet: the form shows commands off, and a first save keeps them off.
	w := httptest.NewRecorder()
	handleMQTTExport(w, httptest.NewRequest("GET", "/api/mqtt-export", nil))
	var v mqttExportView
	json.Unmarshal(w.Body.Bytes(), &v)
	if v.AllowCommands {
		t.Fatal("a new setup must start with commands off")
	}
	v = post(`{"broker":"tcp://127.0.0.1:1","username":"u"}`)
	if v.AllowCommands || v.CommandsWarning != "" {
		t.Fatalf("first save: %+v", v)
	}
	configMutex.RLock()
	stored := configStore.MQTTExport
	configMutex.RUnlock()
	if stored.AllowCommands == nil || *stored.AllowCommands {
		t.Fatal("allow_commands:false must be written out for a new block")
	}
	// Turning it on is explicit, and without a broker username it warns.
	v = post(`{"broker":"tcp://127.0.0.1:1","username":"","allow_commands":true}`)
	if !v.AllowCommands || v.CommandsWarning == "" {
		t.Fatalf("on without a username: %+v", v)
	}
}

// A config.json written before allow_commands has no such key and keeps its
// commands, entities and warning.
func TestMQTTExportOldConfigKeepsCommands(t *testing.T) {
	var old config.Config
	if err := json.Unmarshal([]byte(`{"printers":[],"mqtt_export":{"enabled":true,"broker":"tcp://10.0.0.2:1883"}}`), &old); err != nil {
		t.Fatal(err)
	}
	if !old.MQTTExport.CommandsAllowed() {
		t.Fatal("an old mqtt_export block must keep broker commands on")
	}
	v := mqttExportViewOf(*old.MQTTExport)
	if !v.AllowCommands || v.CommandsWarning == "" {
		t.Fatalf("old block view: %+v", v)
	}
	b, _ := json.Marshal(old.MQTTExport)
	if strings.Contains(string(b), "allow_commands") {
		t.Fatalf("loading must not add the key to an old block: %s", b)
	}
}

func TestNewInstallConfigDefaults(t *testing.T) {
	c := newInstallConfig()
	if c.Security == nil || c.Security.Framing == nil || c.ListenLocalOnly {
		t.Fatalf("new install: %+v", c.Security)
	}
	b, _ := json.Marshal(c)
	if !strings.Contains(string(b), `"framing":{}`) {
		t.Fatalf("the framing marker must be written: %s", b)
	}
}

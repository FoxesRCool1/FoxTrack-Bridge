package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"foxtrack-bridge/config"
)

// The dashboard password. Off by default (the Bridge stays open to the local
// network, as it always was); once set, every page and API call needs a
// signed session cookie or an API token, except the few listed in
// publicPaths. Sessions are stateless: an HMAC over the expiry and the
// password hash, so they survive restarts and a new password ends them all.

const (
	sessionCookie    = "ftb_session"
	sessionShort     = 12 * time.Hour
	sessionLong      = 30 * 24 * time.Hour
	pbkdf2Iterations = 600_000
	minPasswordLen   = 8
	tokenPrefix      = "ftk_"
)

// publicPaths answer without signing in: the sign-in page and what it loads,
// and the version (Docker's health check).
var publicPaths = map[string]bool{
	"/login":                true,
	"/api/auth/login":       true,
	"/api/auth/status":      true,
	"/api/auth/logout":      true,
	"/api/version":          true,
	"/logo.png":             true,
	"/logo-192.png":         true,
	"/logo-light.png":       true,
	"/logo-dark.png":        true,
	"/tailwind.css":         true,
	"/icons.css":            true,
	"/fonts.css":            true,
	"/favicon.ico":          true,
	"/manifest.webmanifest": true,
}

// A share link (/share/{token}) carries its own credential, so it answers
// without signing in; handleSharePage refuses any unknown token. The
// translations (/i18n/) are public too: the sign-in and share pages need them
// and they hold nothing but the dashboard's text.
func isPublicPath(p string) bool {
	return publicPaths[p] || strings.HasPrefix(p, "/fonts/") || strings.HasPrefix(p, "/share/") || strings.HasPrefix(p, "/i18n/")
}

// securitySnapshot returns a copy of the security block, nil when no
// password is set.
func securitySnapshot() *config.Security {
	configMutex.RLock()
	defer configMutex.RUnlock()
	s := configStore.Security
	if s == nil || s.PasswordHash == "" {
		return nil
	}
	cp := *s
	cp.Tokens = append([]config.APIToken(nil), s.Tokens...)
	return &cp
}

// isConfigTransferPath is the settings backup and restore (config_transfer.go).
func isConfigTransferPath(p string) bool {
	p = strings.TrimSuffix(p, "/")
	return p == "/api/config/export" || p == "/api/config/import" || p == "/api/backups/restore"
}

// loopbackClient reports whether the request came from this computer
// (127.0.0.0/8 or ::1). It goes by the connection and never trusts a forwarding
// header, which any client can set. A forwarding header does make it answer no:
// a reverse proxy on this computer makes every remote visitor look local.
func loopbackClient(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// framingSnapshot returns a copy of the framing block, nil for a config from
// before it existed.
func framingSnapshot() *config.Framing {
	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore == nil || configStore.Security == nil || configStore.Security.Framing == nil {
		return nil
	}
	cp := *configStore.Security.Framing
	cp.Allow = append([]string(nil), cp.Allow...)
	return &cp
}

// setFramingHeaders says who may frame the dashboard (a click-jacked Stop
// button) and, with a password, hides its address from other sites.
//
//   - Config from before the framing block: unchanged. A password means no
//     framing at all; no password means no header, so a Home Assistant iframe
//     keeps working.
//   - Config with the block (every new one): frame-ancestors 'self' plus the
//     user's allow list, password or not.
func setFramingHeaders(h http.Header, passwordSet bool, f *config.Framing) {
	switch {
	case f != nil:
		anc := "'self'"
		for _, o := range f.Allow {
			anc += " " + o
		}
		h.Set("Content-Security-Policy", "frame-ancestors "+anc)
		if len(f.Allow) == 0 {
			h.Set("X-Frame-Options", "SAMEORIGIN")
		}
	case passwordSet:
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	}
	if passwordSet {
		h.Set("Referrer-Policy", "no-referrer")
	}
}

// cleanFrameOrigin accepts "http(s)://host[:port]" and nothing else, so a
// stored entry can never add a second CSP directive.
func cleanFrameOrigin(s string) (string, bool) {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(s, " ;,'\"\r\n") {
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

// requireAuth wraps the whole mux. With no password set it changes nothing,
// except that backup and restore answer only this computer.
func requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		sec := securitySnapshot()
		setFramingHeaders(h, sec != nil, framingSnapshot())
		// A backup is the whole setup, and a restore replaces it. With a
		// password both need the sign-in like any request (not a public path, so
		// the check below holds); with none, only this computer may use them.
		if sec == nil && isConfigTransferPath(r.URL.Path) && !loopbackClient(r) {
			writeErr(w, http.StatusForbidden, "Backup and restore from another device need a dashboard password. Set one in Settings, or use the Bridge on the computer it runs on.")
			return
		}
		if sec == nil || isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if ok, readOnly := authorize(r, sec); ok {
			if readOnly && !readScopeAllows(r) {
				writeErr(w, http.StatusForbidden, "This API token is read-only. Create a full token in Settings, Security and sharing to change things.")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// A CORS preflight carries no credentials. Only the two endpoints the
		// FoxTrack web app calls answer it (their handlers return before doing
		// anything); every other OPTIONS needs a session like any request.
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if strings.HasPrefix(r.URL.Path, "/api/control/") || strings.HasPrefix(r.URL.Path, "/api/camera/") {
				next.ServeHTTP(w, r)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Tells the dashboard this 401 is the Bridge's own sign-in, not an
		// error passed through from a printer or the Bambu cloud.
		h.Set("X-Bridge-Auth", "required")
		switch {
		case r.URL.Path == "/" || r.URL.Path == "/index.html":
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		case r.URL.Path == "/metrics":
			w.Header().Set("WWW-Authenticate", `Bearer realm="FoxTrack Bridge"`)
			writeErr(w, http.StatusUnauthorized, "This Bridge has a password. Send an API token as a bearer token.")
		default:
			writeErr(w, http.StatusUnauthorized, "Sign in to the Bridge first.")
		}
	})
}

// authorized accepts a valid session cookie or an API token.
func authorized(r *http.Request, sec *config.Security) bool {
	ok, _ := authorize(r, sec)
	return ok
}

// authorize is authorized plus whether the caller is only a read-scoped token.
func authorize(r *http.Request, sec *config.Security) (ok, readOnly bool) {
	if c, err := r.Cookie(sessionCookie); err == nil && validSession(c.Value, sec, time.Now()) {
		return true, false
	}
	if tok, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); found {
		t, valid := findToken(strings.TrimSpace(tok), sec)
		return valid, valid && !t.IsFull()
	}
	return false, false
}

func tokenValid(tok string, sec *config.Security) bool {
	_, ok := findToken(tok, sec)
	return ok
}

func findToken(tok string, sec *config.Security) (config.APIToken, bool) {
	if !strings.HasPrefix(tok, tokenPrefix) {
		return config.APIToken{}, false
	}
	want := sha256Hex(tok)
	var found config.APIToken
	ok := false
	for _, t := range sec.Tokens {
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(want)) == 1 {
			found, ok = t, true
		}
	}
	return found, ok
}

// readScopeAllows says whether a read-scoped token may make this request:
// GET or HEAD, never the security settings or the settings backup (which holds
// every secret). /metrics is a GET like any other.
func readScopeAllows(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	return !(p == "/api/security" || strings.HasPrefix(p, "/api/security/") || isConfigTransferPath(p))
}

// sessionMAC binds a session to its expiry and to the current password: a
// new password (or a new key) makes every earlier cookie invalid.
func sessionMAC(sec *config.Security, expiry int64) []byte {
	key, _ := hex.DecodeString(sec.SessionKey)
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "session|%d|%s", expiry, sec.PasswordHash)
	return m.Sum(nil)
}

func newSessionValue(sec *config.Security, expiry time.Time) string {
	b := make([]byte, 8, 8+sha256.Size)
	binary.BigEndian.PutUint64(b, uint64(expiry.Unix()))
	b = append(b, sessionMAC(sec, expiry.Unix())...)
	return base64.RawURLEncoding.EncodeToString(b)
}

func validSession(v string, sec *config.Security, now time.Time) bool {
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || len(b) != 8+sha256.Size || sec.SessionKey == "" {
		return false
	}
	expiry := int64(binary.BigEndian.Uint64(b[:8]))
	if now.Unix() >= expiry {
		return false
	}
	return hmac.Equal(b[8:], sessionMAC(sec, expiry))
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, sec *config.Security, remember bool) {
	life := sessionShort
	if remember {
		life = sessionLong
	}
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    newSessionValue(sec, time.Now().Add(life)),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	}
	if remember {
		c.MaxAge = int(life / time.Second)
	}
	http.SetCookie(w, c)
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

// hashPassword returns "pbkdf2-sha256$<iterations>$<salt>$<hash>".
func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

// hashSlots caps password checks running at once: each is deliberately
// slow, and a flood of sign-ins must not take every CPU from the printers.
var hashSlots = make(chan struct{}, 2)

// hashWait is how long a sign-in waits for a slot.
var hashWait = 5 * time.Second

// errSignInBusy: every slot stayed taken, so the check never ran. It is not a
// wrong password and must not count as one.
var errSignInBusy = errors.New("The Bridge is busy checking other sign-ins. Try again in a few seconds.")

func checkPassword(pw, stored string) (bool, error) {
	select {
	case hashSlots <- struct{}{}:
	case <-time.After(hashWait):
		return false, errSignInBusy
	}
	defer func() { <-hashSlots }()
	return passwordMatches(pw, stored), nil
}

func passwordMatches(pw, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false
	}
	salt, err1 := hex.DecodeString(parts[2])
	want, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Sign-in throttle: after 5 wrong passwords from one address, each further
// try waits out a lock that doubles from 30 s up to 15 minutes. A correct
// password clears it.
type loginTries struct {
	fails int
	until time.Time
}

var (
	loginMu   sync.Mutex
	loginByIP = map[string]*loginTries{}

	// Across every address: globalFailMax wrong passwords inside globalFailWindow
	// pause all sign-ins for globalPause, however many addresses they came from.
	// A spread-out guesser never trips the per-address lock.
	globalFails []time.Time
	globalUntil time.Time
)

const (
	globalFailMax    = 30
	globalFailWindow = 10 * time.Minute
	globalPause      = time.Minute
)

// ipKey is the key a sign-in try is counted under: the address itself, or the
// /64 for IPv6, since one host usually holds a whole /64 and can pick any
// address in it.
func ipKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap().WithZone("")
	if a.Is6() && !a.IsLoopback() { // ::1 stays itself, so loopback is recognised
		p, err := a.Prefix(64)
		if err == nil {
			return p.String()
		}
	}
	return a.String()
}

// globalWaitLocked is the pause left on all sign-ins, 0 when none. The caller
// holds loginMu.
func globalWaitLocked(ip string, now time.Time) time.Duration {
	// This computer is never paused: a LAN attacker must not be able to lock
	// the owner out of their own machine.
	if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().IsLoopback() {
		return 0
	}
	if now.Before(globalUntil) {
		return globalUntil.Sub(now)
	}
	return 0
}

// countGlobalLocked records one wrong password in the all-address window and
// starts the pause when it is full.
func countGlobalLocked(now time.Time) {
	kept := globalFails[:0]
	for _, t := range globalFails {
		if now.Sub(t) < globalFailWindow {
			kept = append(kept, t)
		}
	}
	globalFails = append(kept, now)
	if len(globalFails) >= globalFailMax {
		globalUntil = now.Add(globalPause)
		globalFails = nil
	}
}

// uncountGlobalLocked takes back the newest count (a correct password, or a
// check that never ran).
func uncountGlobalLocked() {
	if n := len(globalFails); n > 0 {
		globalFails = globalFails[:n-1]
	}
}

// clientIP is the address the sign-in throttle counts tries against, and
// nothing else: it never decides whether a request is trusted (that is
// loopbackClient). It goes by the connection, except behind a reverse proxy on
// this computer: there every visitor arrives from loopback, so one visitor's
// wrong passwords would lock everyone out, the owner too. For a loopback
// connection it takes the last X-Forwarded-For entry, the one that proxy
// added itself; the entries before it come from the client and are ignored.
// From any other address the header is ignored, so a LAN client cannot dodge
// its own lock by sending one.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil && a.Unmap().IsLoopback() {
		if fwd := lastForwardedFor(r.Header.Values("X-Forwarded-For")); fwd != "" {
			return fwd
		}
	}
	return host
}

// lastForwardedFor returns the last entry of the last X-Forwarded-For line as
// a bare IP address, or "" when there is none or it is not an IP address.
func lastForwardedFor(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	s := lines[len(lines)-1]
	if i := strings.LastIndexByte(s, ','); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimSpace(s)
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"))
	if err != nil {
		return ""
	}
	return a.Unmap().WithZone("").String()
}

func loginLockedFor(ip string, now time.Time) time.Duration {
	ip = ipKey(ip)
	loginMu.Lock()
	defer loginMu.Unlock()
	wait := globalWaitLocked(ip, now)
	if t := loginByIP[ip]; t != nil && now.Before(t.until) {
		wait = max(wait, t.until.Sub(now))
	}
	return wait
}

// beginLogin is the check before a password is tried: it returns the wait
// when the address is locked, and otherwise counts the try as a failure
// right away, so parallel tries cannot all get past the lock while their
// slow hashes run. A correct password then clears it (noteLogin ok).
func beginLogin(ip string, now time.Time) time.Duration {
	ip = ipKey(ip)
	loginMu.Lock()
	defer loginMu.Unlock()
	if w := globalWaitLocked(ip, now); w > 0 {
		return w
	}
	if t := loginByIP[ip]; t != nil && now.Before(t.until) {
		return t.until.Sub(now)
	}
	recordFailLocked(ip, now)
	return 0
}

// undoLoginTry takes back the try beginLogin counted, for a check that never
// ran (errSignInBusy): it was not a wrong password.
func undoLoginTry(ip string) {
	ip = ipKey(ip)
	loginMu.Lock()
	defer loginMu.Unlock()
	uncountGlobalLocked()
	t := loginByIP[ip]
	if t == nil {
		return
	}
	// beginLogin only counts a try once any earlier lock has run out, so the
	// lock that is set now came from this try alone.
	t.fails--
	t.until = time.Time{}
	if t.fails <= 0 {
		delete(loginByIP, ip)
	}
}

func noteLogin(ip string, ok bool, now time.Time) {
	ip = ipKey(ip)
	loginMu.Lock()
	defer loginMu.Unlock()
	if ok {
		if loginByIP[ip] != nil {
			uncountGlobalLocked() // the try beginLogin counted was not a wrong one
		}
		delete(loginByIP, ip)
		return
	}
	recordFailLocked(ip, now)
}

// recordFailLocked counts one wrong password. The caller holds loginMu.
func recordFailLocked(ip string, now time.Time) {
	t := loginByIP[ip]
	if t == nil {
		t = &loginTries{}
		loginByIP[ip] = t
	}
	countGlobalLocked(now)
	t.fails++
	if t.fails >= 5 {
		lock := 30 * time.Second << min(t.fails-5, 5)
		t.until = now.Add(min(lock, 15*time.Minute))
	}
	if len(loginByIP) > 1000 { // a scan of many addresses must not grow this forever
		for k, v := range loginByIP {
			if now.After(v.until) {
				delete(loginByIP, k)
			}
		}
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if !requireJSON(w, r) {
		return false
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "The request was not valid JSON.")
		return false
	}
	return true
}

func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	sec := securitySnapshot()
	json.NewEncoder(w).Encode(map[string]bool{
		"password_set": sec != nil,
		"signed_in":    sec == nil || authorized(r, sec),
	})
}

func handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	sec := securitySnapshot()
	if sec == nil {
		json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		return
	}
	ip, now := clientIP(r), time.Now()
	if wait := beginLogin(ip, now); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("Too many wrong passwords. Try again in %s.", roundWait(wait)))
		return
	}
	ok, err := checkPassword(req.Password, sec.PasswordHash)
	if err != nil {
		undoLoginTry(ip)
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if ok {
		noteLogin(ip, true, now)
	}
	if !ok {
		log.Printf("[security] wrong dashboard password from %s", ip)
		writeErr(w, http.StatusUnauthorized, "That password is not right.")
		return
	}
	setSessionCookie(w, r, sec, req.Remember)
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

func roundWait(d time.Duration) string {
	if d < time.Minute {
		return strconv.Itoa(int(d.Seconds())+1) + " seconds"
	}
	m := int(d.Minutes() + 0.99)
	if m == 1 {
		return "1 minute"
	}
	return strconv.Itoa(m) + " minutes"
}

func handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	clearSessionCookie(w)
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// handleLoginPage serves the sign-in page, or the dashboard when there is
// nothing to sign in to.
func handleLoginPage(w http.ResponseWriter, r *http.Request) {
	sec := securitySnapshot()
	if sec == nil || authorized(r, sec) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(loginHTML)
}

type securityView struct {
	PasswordSet bool        `json:"password_set"`
	Tokens      []tokenView `json:"tokens"`
	// FramingSet is false for a config from before the framing setting: the
	// old behaviour holds until the user saves a list. FramingAllow is the
	// origins allowed to frame the dashboard.
	FramingSet   bool     `json:"framing_set"`
	FramingAllow []string `json:"framing_allow"`
	// TokensRevoked is how many tokens a first password just removed.
	TokensRevoked int `json:"tokens_revoked,omitempty"`
}

type tokenView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Hint      string `json:"hint"`
	CreatedAt int64  `json:"created_at"`
	Scope     string `json:"scope"`
}

func currentSecurityView() securityView {
	configMutex.RLock()
	defer configMutex.RUnlock()
	v := securityView{Tokens: []tokenView{}, FramingAllow: []string{}}
	if s := configStore.Security; s != nil {
		v.PasswordSet = s.PasswordHash != ""
		for _, t := range s.Tokens {
			scope := t.Scope
			if scope == "" {
				scope = config.ScopeFull
			}
			v.Tokens = append(v.Tokens, tokenView{ID: t.ID, Name: t.Name, Hint: t.Hint, CreatedAt: t.CreatedAt, Scope: scope})
		}
		if s.Framing != nil {
			v.FramingSet = true
			v.FramingAllow = append(v.FramingAllow, s.Framing.Allow...)
		}
	}
	return v
}

var errWrongCurrent = errors.New("The current password is not right.")

// handleSecurity: GET the view; POST {current, new} sets or changes the
// password; POST {current, remove: true} removes it.
func handleSecurity(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(currentSecurityView())
	case http.MethodPost:
		var req struct {
			Current string `json:"current"`
			New     string `json:"new"`
			Remove  bool   `json:"remove"`
			// KeepTokens keeps the API tokens a first password would revoke.
			KeepTokens bool `json:"keep_tokens"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		ip, now := clientIP(r), time.Now()
		if wait := loginLockedFor(ip, now); wait > 0 {
			writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("Too many wrong passwords. Try again in %s.", roundWait(wait)))
			return
		}
		if !req.Remove {
			if utf8.RuneCountInString(req.New) < minPasswordLen {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("Use at least %d characters.", minPasswordLen))
				return
			}
			if len(req.New) > 256 {
				writeErr(w, http.StatusBadRequest, "That password is too long.")
				return
			}
		}
		// The hashing is slow on purpose, so it runs outside the config lock;
		// the hash it checked against must still be the stored one.
		prevHash := ""
		if sec := securitySnapshot(); sec != nil {
			prevHash = sec.PasswordHash
			if wait := beginLogin(ip, now); wait > 0 {
				writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("Too many wrong passwords. Try again in %s.", roundWait(wait)))
				return
			}
			ok, err := checkPassword(req.Current, prevHash)
			if err != nil {
				undoLoginTry(ip)
				writeErr(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			if !ok {
				writeErr(w, http.StatusForbidden, errWrongCurrent.Error())
				return
			}
		}
		var hash string
		if !req.Remove {
			h, err := hashPassword(req.New)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "Could not set the password: "+err.Error())
				return
			}
			hash = h
		}
		var signIn *config.Security
		revoked := 0
		err := mutateConfig(func(c *config.Config) error {
			stored := ""
			if c.Security != nil {
				stored = c.Security.PasswordHash
			}
			if stored != prevHash {
				return errWrongCurrent // changed meanwhile: check again with the new one
			}
			if c.Security == nil {
				c.Security = &config.Security{}
			}
			if req.Remove {
				c.Security.PasswordHash, c.Security.SessionKey = "", ""
				return nil
			}
			if prevHash == "" && !req.KeepTokens {
				// Tokens made while there was no password were never guarded
				// by one; they must not start working now.
				revoked = len(c.Security.Tokens)
				c.Security.Tokens = nil
			}
			c.Security.PasswordHash = hash
			c.Security.SessionKey = randomHex(32) // signs out every other session
			cp := *c.Security
			signIn = &cp
			return nil
		})
		if errors.Is(err, errWrongCurrent) {
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		if err != nil {
			writeSaveFailed(w, err)
			return
		}
		noteLogin(ip, true, now)
		if signIn != nil {
			setSessionCookie(w, r, signIn, true) // keep this browser signed in
			log.Printf("[security] dashboard password set")
			if revoked > 0 {
				log.Printf("[security] %d API token(s) made before the password were revoked", revoked)
			}
		} else {
			clearSessionCookie(w)
			log.Printf("[security] dashboard password removed")
		}
		v := currentSecurityView()
		v.TokensRevoked = revoked
		json.NewEncoder(w).Encode(v)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleTokens: POST {name} creates a token and returns it once; DELETE
// /api/security/tokens/{id} revokes one.
func handleTokens(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	id := strings.TrimPrefix(r.URL.Path, "/api/security/tokens")
	id = strings.Trim(id, "/")
	switch {
	case r.Method == http.MethodPost && id == "":
		var req struct {
			Name  string `json:"name"`
			Scope string `json:"scope"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		// A token is a way past the password, so with no password there is
		// nothing for it to be a key to, and nobody should be handed one that
		// would start working the day a password is set.
		if securitySnapshot() == nil {
			writeErr(w, http.StatusConflict, "Set a dashboard password first. An API token only works once a password is set.")
			return
		}
		scope := config.ScopeRead
		switch req.Scope {
		case "", config.ScopeRead:
		case config.ScopeFull:
			scope = config.ScopeFull
		default:
			writeErr(w, http.StatusBadRequest, `The scope must be "read" or "full".`)
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = "API token"
		}
		if utf8.RuneCountInString(name) > 60 {
			writeErr(w, http.StatusBadRequest, "Keep the name under 60 characters.")
			return
		}
		raw := make([]byte, 32)
		rand.Read(raw)
		tok := tokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
		t := config.APIToken{ID: randomHex(8), Name: name, Hash: sha256Hex(tok), Hint: tok[len(tok)-4:], CreatedAt: time.Now().Unix(), Scope: scope}
		err := mutateConfig(func(c *config.Config) error {
			if c.Security == nil || c.Security.PasswordHash == "" {
				return errors.New("Set a dashboard password first. An API token only works once a password is set.")
			}
			if len(c.Security.Tokens) >= 50 {
				return errors.New("There are already 50 tokens. Revoke one first.")
			}
			c.Security.Tokens = append(c.Security.Tokens, t)
			return nil
		})
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		log.Printf("[security] API token %q created", name)
		json.NewEncoder(w).Encode(map[string]any{"token": tok, "view": currentSecurityView()})
	case r.Method == http.MethodDelete && id != "":
		found := false
		err := mutateConfig(func(c *config.Config) error {
			if c.Security == nil {
				return nil
			}
			kept := c.Security.Tokens[:0:0]
			for _, t := range c.Security.Tokens {
				if t.ID == id {
					found = true
					continue
				}
				kept = append(kept, t)
			}
			c.Security.Tokens = kept
			return nil
		})
		if err != nil {
			writeSaveFailed(w, err)
			return
		}
		if !found {
			writeErr(w, http.StatusNotFound, "No such token.")
			return
		}
		json.NewEncoder(w).Encode(currentSecurityView())
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleSignOutEverywhere ends every session, including a 30-day "remember me"
// cookie on a phone that was lost: a new session key makes every earlier
// cookie fail, as a password change does. The browser that asked stays in.
func handleSignOutEverywhere(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if securitySnapshot() == nil {
		writeErr(w, http.StatusConflict, "There is no dashboard password, so nobody is signed in.")
		return
	}
	var signIn *config.Security
	err := mutateConfig(func(c *config.Config) error {
		if c.Security == nil || c.Security.PasswordHash == "" {
			return errors.New("There is no dashboard password, so nobody is signed in.")
		}
		c.Security.SessionKey = randomHex(32)
		cp := *c.Security
		signIn = &cp
		return nil
	})
	if err != nil {
		if signIn == nil {
			writeErr(w, http.StatusBadRequest, err.Error())
		} else {
			writeSaveFailed(w, err)
		}
		return
	}
	setSessionCookie(w, r, signIn, true)
	log.Printf("[security] every dashboard session was signed out")
	json.NewEncoder(w).Encode(currentSecurityView())
}

// handleFraming: POST {allow: ["https://homeassistant.local:8123"]} sets the
// origins that may frame the dashboard. Saving it also moves a config from
// before this setting onto the new behaviour (frame-ancestors always sent).
func handleFraming(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Allow []string `json:"allow"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.Allow) > 20 {
		writeErr(w, http.StatusBadRequest, "Keep the list to 20 addresses.")
		return
	}
	var allow []string
	seen := map[string]bool{}
	for _, o := range req.Allow {
		if strings.TrimSpace(o) == "" {
			continue
		}
		c, ok := cleanFrameOrigin(o)
		if !ok {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("%q is not an address like https://homeassistant.local:8123.", o))
			return
		}
		if !seen[c] {
			seen[c] = true
			allow = append(allow, c)
		}
	}
	err := mutateConfig(func(c *config.Config) error {
		if c.Security == nil {
			c.Security = &config.Security{}
		}
		c.Security.Framing = &config.Framing{Allow: allow}
		return nil
	})
	if err != nil {
		writeSaveFailed(w, err)
		return
	}
	json.NewEncoder(w).Encode(currentSecurityView())
}

// resetPasswordFromCLI removes the dashboard password from config.json, for
// someone locked out. The API tokens go with it: they were made under that
// password, and a new one must not bring them back.
func resetPasswordFromCLI() error {
	cfg, err := config.LoadConfig()
	if err != nil {
		return err
	}
	if cfg.Security == nil || cfg.Security.PasswordHash == "" {
		reportResetResult("No dashboard password is set.")
		return nil
	}
	cfg.Security.PasswordHash, cfg.Security.SessionKey = "", ""
	cfg.Security.Tokens = nil
	if err := config.SaveConfig(cfg); err != nil {
		return err
	}
	reportResetResult("The dashboard password was removed. Start the Bridge again (stop it first if it is running) and set a new one in Settings, Security and sharing.")
	return nil
}

func init() {
	http.HandleFunc("/login", handleLoginPage)
	http.HandleFunc("/api/auth/status", handleAuthStatus)
	http.HandleFunc("/api/auth/login", handleAuthLogin)
	http.HandleFunc("/api/auth/logout", handleAuthLogout)
	http.HandleFunc("/api/security", handleSecurity)
	http.HandleFunc("/api/security/signout-all", handleSignOutEverywhere)
	http.HandleFunc("/api/security/framing", handleFraming)
	http.HandleFunc("/api/security/tokens", handleTokens)
	http.HandleFunc("/api/security/tokens/", handleTokens)
}

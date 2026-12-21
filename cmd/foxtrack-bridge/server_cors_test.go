package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The FoxTrack web app calls the local bridge first for pause/resume/stop/light
// and falls back to the cloud queue when that fails. With no CORS headers the
// browser rejected every response, so the fast path always "failed" after the
// bridge had already executed the command, and the queued copy then ran it a
// second time. These tests pin the headers that make the fast path honest.

func TestAllowWebOrigin_EchoesFoxTrackOrigin(t *testing.T) {
	for _, origin := range []string{
		"https://foxtrack.studio",
		"https://www.foxtrack.studio",
		"https://foxtrack-beta.lovable.app",
	} {
		req := httptest.NewRequest("POST", "/api/control/X1C/pause", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()

		allowWebOrigin(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %q: Allow-Origin = %q, want it echoed back", origin, got)
		}
	}

	req := httptest.NewRequest("POST", "/api/control/X1C/pause", nil)
	req.Header.Set("Origin", "https://foxtrack.studio")
	rec := httptest.NewRecorder()

	allowWebOrigin(rec, req)

	h := rec.Header()
	// Chrome refuses a public HTTPS page reaching a loopback address without this.
	if got := h.Get("Access-Control-Allow-Private-Network"); got != "true" {
		t.Errorf("Allow-Private-Network = %q, want true", got)
	}
	if got := h.Get("Vary"); got != "Origin" {
		t.Errorf("Vary = %q, want Origin so caches do not mix origins", got)
	}
}

// /api/control has no auth of its own. A wildcard would let any page the user
// happens to visit read their printer state and drive their printers.
func TestAllowWebOrigin_RefusesUnknownOrigin(t *testing.T) {
	for _, origin := range []string{
		"https://evil.example",
		"https://foxtrack.studio.evil.example",
		"http://foxtrack.studio",
		"https://notfoxtrack.studio",
		// lovable.app is a shared host, so the beta entry must stay an exact
		// match: a *.lovable.app wildcard would hand every project on it our
		// printers.
		"https://other-project.lovable.app",
		"https://foxtrack-beta.lovable.app.evil.example",
		"http://foxtrack-beta.lovable.app",
	} {
		req := httptest.NewRequest("POST", "/api/control/X1C/pause", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()

		allowWebOrigin(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("origin %q was allowed (%q); it must not be", origin, got)
		}
	}
}

// A loopback dev server grants nothing new: any process already on this machine
// can reach the bridge's unauthenticated API directly.
func TestAllowWebOrigin_AllowsLoopbackDevServer(t *testing.T) {
	for _, origin := range []string{"http://localhost:3000", "http://127.0.0.1:5173"} {
		req := httptest.NewRequest("POST", "/api/control/X1C/pause", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()

		allowWebOrigin(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %q: Allow-Origin = %q, want it echoed", origin, got)
		}
	}
}

func TestAllowWebOrigin_NoOriginHeaderIsNotCORS(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/camera/X1C", nil)
	rec := httptest.NewRecorder()

	allowWebOrigin(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("a same-origin request needs no CORS header, got %q", got)
	}
}

// /api/control picks the printer by name, which two Bridges can share, so the
// FoxTrack site may not call it from the browser: no CORS headers, and a
// cross-origin request is refused (FoxTrack falls back to its command queue).
func TestHandleControl_RefusesCrossOrigin(t *testing.T) {
	for _, method := range []string{"OPTIONS", "POST"} {
		for _, origin := range []string{"https://foxtrack.studio", "https://evil.example", "null"} {
			req := httptest.NewRequest(method, "http://192.168.1.10:8080/api/control/X1C/stop", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()

			handleControl(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Errorf("%s from %s: status = %d, want 403", method, origin, rec.Code)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s from %s: Allow-Origin = %q, want none", method, origin, got)
			}
			if strings.Contains(rec.Body.String(), `"status":"ok"`) {
				t.Errorf("%s from %s: the command ran: %s", method, origin, rec.Body)
			}
		}
	}
}

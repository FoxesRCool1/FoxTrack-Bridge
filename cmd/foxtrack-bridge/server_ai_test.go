//go:build headless

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"foxtrack-bridge/ai"
	"foxtrack-bridge/config"
	mqttpkg "foxtrack-bridge/mqtt"
)

// isolateConfigDir points config.ConfigDir() at a temp directory so a handler
// that saves cannot touch the developer's real config.json.
func isolateConfigDir(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// jsonPost builds a POST the way the dashboard sends it, with a JSON body type.
func jsonPost(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func aiPrinters() []config.Printer {
	return []config.Printer{
		{ID: "p1", Name: "Test Printer A", IP: "192.0.2.22", Serial: "01P00TEST0000A1", LANCode: "12345678"},
		{ID: "p2", Name: "Test Printer B", MoonrakerURL: "http://192.0.2.30:7125"},
	}
}

// The v2.2.0 hazard in a new place: saving the assistant's settings must not be
// able to take the printer list with it.
func TestHandleAISettings_SavePreservesPrinters(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{APIKey: "fox", Printers: aiPrinters()}
	configMutex.Unlock()

	body := `{"enabled":true,"preset":"openai","model":"gpt-4o-mini","api_key":"sk-secret-value","allow_camera":false}`
	req := jsonPost("/api/ai/settings", body)
	rec := httptest.NewRecorder()
	handleAISettings(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	configMutex.RLock()
	defer configMutex.RUnlock()
	if len(configStore.Printers) != 2 {
		t.Fatalf("printers = %d, want 2: an AI settings save wiped the printer list", len(configStore.Printers))
	}
	if configStore.APIKey != "fox" {
		t.Errorf("FoxTrack key = %q, want it preserved", configStore.APIKey)
	}
	if configStore.AI == nil || configStore.AI.APIKey != "sk-secret-value" {
		t.Errorf("AI key was not stored")
	}
}

// The provider key must never reach a response body, on any path.
func TestHandleAISettings_ResponseNeverCarriesTheKey(t *testing.T) {
	isolateConfigDir(t)
	const secret = "sk-do-not-leak-this-value"
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "gpt-4o-mini", APIKey: secret},
	}
	configMutex.Unlock()

	for _, tc := range []struct {
		name string
		req  *http.Request
	}{
		{"get", httptest.NewRequest(http.MethodGet, "/api/ai/settings", nil)},
		{"post", jsonPost("/api/ai/settings", `{"enabled":true,"preset":"openai","model":"gpt-4o-mini"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handleAISettings(rec, tc.req)
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("response leaked the provider key: %s", rec.Body.String())
			}
			var view redactedAI
			if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !view.APIKeySet {
				t.Error("api_key_set = false, want true")
			}
		})
	}
}

// An omitted api_key means "keep the stored one". Without this a user who edits
// the model name loses the key they cannot see.
func TestHandleAISettings_OmittedKeyKeepsStoredKey(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "old", APIKey: "sk-keep-me"},
	}
	configMutex.Unlock()

	req := jsonPost("/api/ai/settings", `{"enabled":true,"preset":"openai","model":"new"}`)
	handleAISettings(httptest.NewRecorder(), req)

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.APIKey != "sk-keep-me" {
		t.Errorf("APIKey = %q, want it kept", configStore.AI.APIKey)
	}
	if configStore.AI.Model != "new" {
		t.Errorf("Model = %q, want %q", configStore.AI.Model, "new")
	}
}

// An explicit empty string is the only way to clear the key.
func TestHandleAISettings_ExplicitEmptyKeyClearsIt(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters(), AI: &config.AI{APIKey: "sk-old"}}
	configMutex.Unlock()

	req := jsonPost("/api/ai/settings", `{"preset":"openai","model":"m","api_key":""}`)
	handleAISettings(httptest.NewRecorder(), req)

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.APIKey != "" {
		t.Errorf("APIKey = %q, want empty", configStore.AI.APIKey)
	}
}

func TestHandleAISettings_RejectsUnknownPreset(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	req := jsonPost("/api/ai/settings", `{"preset":"definitely-not-a-provider","model":"m"}`)
	rec := httptest.NewRecorder()
	handleAISettings(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// A page on another origin can send text/plain without a CORS preflight. The
// assistant endpoints must refuse it, or any site the user visits could change
// the provider settings or spend their credit.
func TestAIEndpoints_RefuseNonJSONBody(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "m", APIKey: "sk-keep-me"},
	}
	configMutex.Unlock()

	for _, tc := range []struct {
		path    string
		handler http.HandlerFunc
		body    string
	}{
		{"/api/ai/settings", handleAISettings, `{"enabled":true,"preset":"custom","base_url":"http://192.0.2.1/v1","model":"m"}`},
		{"/api/ai/models", handleAIModels, `{"preset":"custom","base_url":"http://192.0.2.1/v1"}`},
		{"/api/ai/chat", handleAIChat, `{"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "text/plain")
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("status = %d, want 415", rec.Code)
			}
		})
	}

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.Preset != "openai" || configStore.AI.APIKey != "sk-keep-me" {
		t.Errorf("settings changed by a refused request: %+v", *configStore.AI)
	}
}

// Changing the provider without a new key must drop the saved key, or the next
// chat sends (say) the OpenAI key to whatever server the new base URL names.
func TestHandleAISettings_EndpointChangeDropsKey(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "m", APIKey: "sk-openai"},
	}
	configMutex.Unlock()

	handleAISettings(httptest.NewRecorder(), jsonPost("/api/ai/settings", `{"enabled":true,"preset":"custom","base_url":"http://192.0.2.1/v1","model":"m"}`))

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.APIKey != "" {
		t.Errorf("APIKey = %q, want it dropped when the endpoint changed", configStore.AI.APIKey)
	}
	if configStore.AI.Preset != "custom" {
		t.Errorf("Preset = %q, want custom", configStore.AI.Preset)
	}
}

// A new key sent with the endpoint change is kept.
func TestHandleAISettings_EndpointChangeWithNewKeyKeepsIt(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "m", APIKey: "sk-openai"},
	}
	configMutex.Unlock()

	handleAISettings(httptest.NewRecorder(), jsonPost("/api/ai/settings", `{"enabled":true,"preset":"gemini","model":"m","api_key":"g-new"}`))

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.APIKey != "g-new" {
		t.Errorf("APIKey = %q, want g-new", configStore.AI.APIKey)
	}
}

// The model picker falls back to the stored key only for the endpoint it was
// saved for. Any other URL gets no key at all.
func TestHandleAIModels_StoredKeyOnlyGoesToItsOwnEndpoint(t *testing.T) {
	isolateConfigDir(t)
	const secret = "sk-never-send-elsewhere"
	var gotAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	}))
	defer srv.Close()

	// Stored for OpenAI; the request names a different server.
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "m", APIKey: secret},
	}
	configMutex.Unlock()
	handleAIModels(httptest.NewRecorder(), jsonPost("/api/ai/models", `{"preset":"custom","base_url":"`+srv.URL+`/v1"}`))
	for _, h := range gotAuth {
		if strings.Contains(h, secret) {
			t.Fatalf("stored key sent to a different endpoint: %q", h)
		}
	}

	// Stored for this very server: the fallback still works.
	gotAuth = nil
	configMutex.Lock()
	configStore.AI = &config.AI{Enabled: true, Preset: "custom", BaseURL: srv.URL + "/v1/", Model: "m", APIKey: secret}
	configMutex.Unlock()
	rec := httptest.NewRecorder()
	handleAIModels(rec, jsonPost("/api/ai/models", `{"preset":"custom","base_url":"`+srv.URL+`/v1"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if len(gotAuth) == 0 || !strings.Contains(gotAuth[0], secret) {
		t.Errorf("stored key not used for its own endpoint: %q", gotAuth)
	}
}

func TestHandleAIModels_BadRequestsAre400(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	for name, body := range map[string]string{
		"no preset":             `{}`,
		"unknown preset":        `{"preset":"nope"}`,
		"hosted preset, no key": `{"preset":"openai"}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handleAIModels(rec, jsonPost("/api/ai/models", body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// The other half of the config-compat rule: a Settings save through
// /api/config must not disturb the assistant block, key included.
func TestResolveConfigUpdate_PreservesAISettings(t *testing.T) {
	old := &config.Config{
		APIKey:   "fox",
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "gpt-4o-mini", APIKey: "sk-secret", AllowCamera: true},
	}
	got, err := resolveConfigUpdate(old, []byte(`{"api_key":"newfox","auto_update":true}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.AI == nil {
		t.Fatal("AI block was dropped by a partial config save")
	}
	if got.AI.APIKey != "sk-secret" {
		t.Errorf("AI.APIKey = %q, want it preserved", got.AI.APIKey)
	}
	if !got.AI.AllowCamera {
		t.Error("AI.AllowCamera was lost")
	}
	if len(got.Printers) != 2 {
		t.Errorf("printers = %d, want 2", len(got.Printers))
	}
}

// The dashboard round-trips the redacted config through /api/config. That view
// has no api_key field, so the echo must not blank the stored one.
func TestApplyStoredSecrets_RedactedAIEchoKeepsKey(t *testing.T) {
	old := &config.Config{AI: &config.AI{Preset: "openai", Model: "m", APIKey: "sk-secret"}}
	incoming := &config.Config{AI: &config.AI{Preset: "openai", Model: "m"}} // no key, as the UI sends
	applyStoredSecrets(incoming, old)
	if incoming.AI.APIKey != "sk-secret" {
		t.Errorf("APIKey = %q, want it restored from storage", incoming.AI.APIKey)
	}
}

func TestClone_DeepCopiesAISettings(t *testing.T) {
	original := &config.Config{AI: &config.AI{Preset: "openai", Model: "m", APIKey: "sk"}}
	clone := original.Clone()
	clone.AI.APIKey = "changed"
	if original.AI.APIKey != "sk" {
		t.Error("Clone shares the AI block with the original")
	}
}

func TestAIConfigured_RequiresModelAndProvider(t *testing.T) {
	cases := []struct {
		name string
		ai   *config.AI
		want bool
	}{
		{"nil", nil, false},
		{"disabled", &config.AI{Preset: "openai", Model: "m", APIKey: "k"}, false},
		{"no model", &config.AI{Enabled: true, Preset: "openai", APIKey: "k"}, false},
		{"hosted without key", &config.AI{Enabled: true, Preset: "openai", Model: "m"}, false},
		{"hosted complete", &config.AI{Enabled: true, Preset: "openai", Model: "m", APIKey: "k"}, true},
		{"local needs no key", &config.AI{Enabled: true, Preset: "local", Model: "m", BaseURL: "http://127.0.0.1:11434/v1"}, true},
		{"local without base url", &config.AI{Enabled: true, Preset: "local", Model: "m"}, false},
	}
	for _, tc := range cases {
		if got := tc.ai.Configured(); got != tc.want {
			t.Errorf("%s: Configured() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHandleAIChat_RefusesWhenNotConfigured(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	req := jsonPost("/api/ai/chat", `{"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	handleAIChat(rec, req)
	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("status = %d, want 412", rec.Code)
	}
}

// --- tool executor ---------------------------------------------------------

// toolValue runs a tool and returns its result as a generic map.
func toolValue(t *testing.T, name, args string) map[string]any {
	t.Helper()
	res, err := executeAITool(context.Background(), name, args)
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", name, err)
	}
	encoded, err := json.Marshal(res.Value)
	if err != nil {
		t.Fatalf("%s: marshal: %v", name, err)
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("%s: unmarshal: %v", name, err)
	}
	return out
}

func TestExecuteAITool_UnknownToolIsAResultNotAnError(t *testing.T) {
	got := toolValue(t, "delete_everything", `{}`)
	if got["error"] != "unknown_tool" {
		t.Errorf("error = %v, want unknown_tool", got["error"])
	}
}

func TestExecuteAITool_BadArgumentsAreAResultNotAnError(t *testing.T) {
	got := toolValue(t, "get_printer_status", `{not json`)
	if got["error"] != "bad_arguments" {
		t.Errorf("error = %v, want bad_arguments", got["error"])
	}
}

func TestExecuteAITool_UnknownPrinterIsAResultNotAnError(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	for _, tool := range []string{"get_printer_status", "test_printer_connection"} {
		got := toolValue(t, tool, `{"printer_name":"Imaginary"}`)
		if got["error"] != "unknown_printer" {
			t.Errorf("%s: error = %v, want unknown_printer", tool, got["error"])
		}
	}
}

func TestExecuteAITool_ListPrintersReportsKind(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	got := toolValue(t, "list_printers", `{}`)
	rows, ok := got["printers"].([]any)
	if !ok || len(rows) != 2 {
		t.Fatalf("printers = %v, want 2 rows", got["printers"])
	}
	kinds := map[string]string{}
	for _, r := range rows {
		row := r.(map[string]any)
		kinds[row["name"].(string)] = row["kind"].(string)
	}
	if kinds["Test Printer A"] != "bambu-lan" {
		t.Errorf("Test Printer A kind = %q, want bambu-lan", kinds["Test Printer A"])
	}
	if kinds["Test Printer B"] != "klipper" {
		t.Errorf("Test Printer B kind = %q, want klipper", kinds["Test Printer B"])
	}
}

// A printer the Bridge cannot reach carries the Bridge's own HTTP error in its
// state. The model must be told that is a connection error, not a firmware
// code to look up, and that the printer is not reporting.
func TestExecuteAITool_DisconnectedPrinterIsAConnectionError(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()
	const httpErr = `Get "http://192.0.2.30:7125/printer/objects/query": context deadline exceeded`
	mqttpkg.UpdatePrinterState("Test Printer B", mqttpkg.TelemetryData{Status: "disconnected", Error: httpErr})
	defer mqttpkg.ResetPrinterStateForTest("Test Printer B")

	got := toolValue(t, "get_printer_status", `{"printer_name":"Test Printer B"}`)
	if got["reporting"] != false {
		t.Errorf("reporting = %v, want false", got["reporting"])
	}
	if _, ok := got["printer_error"]; ok {
		t.Errorf("printer_error present; a Bridge connection error is not a firmware code: %v", got)
	}
	if got["connection_error"] != httpErr {
		t.Errorf("connection_error = %v, want the Bridge's error", got["connection_error"])
	}
	if note, _ := got["connection_error_note"].(string); !strings.Contains(note, "Bridge") {
		t.Errorf("connection_error_note = %q, want it to say the error comes from the Bridge", note)
	}

	list := toolValue(t, "list_printers", `{}`)
	for _, r := range list["printers"].([]any) {
		row := r.(map[string]any)
		if row["name"] == "Test Printer B" && row["reporting"] != false {
			t.Errorf("list_printers: Test Printer B reporting = %v, want false", row["reporting"])
		}
	}
}

// The camera is off by default, and the refusal has to be a readable result so
// the model can tell the user where the switch is.
func TestExecuteAITool_CameraRefusedWhenNotAllowed(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters(), AI: &config.AI{Enabled: true, AllowCamera: false}}
	configMutex.Unlock()

	got := toolValue(t, "view_printer_camera", `{"printer_name":"Test Printer A"}`)
	if got["error"] != "not_permitted" {
		t.Errorf("error = %v, want not_permitted", got["error"])
	}
}

// A hidden camera is off limits to the assistant too, and list_printers must
// not offer it.
func TestExecuteAITool_CameraHiddenIsNoCamera(t *testing.T) {
	printers := aiPrinters()
	printers[0].CameraHidden = true
	configMutex.Lock()
	configStore = &config.Config{Printers: printers, AI: &config.AI{Enabled: true, AllowCamera: true}}
	configMutex.Unlock()

	got := toolValue(t, "view_printer_camera", `{"printer_name":"Test Printer A"}`)
	if got["error"] != "no_camera" {
		t.Errorf("error = %v, want no_camera", got["error"])
	}
	list := toolValue(t, "list_printers", `{}`)
	for _, r := range list["printers"].([]any) {
		row := r.(map[string]any)
		if row["name"] == "Test Printer A" && row["camera_available"] != false {
			t.Errorf("hidden camera: camera_available = %v, want false", row["camera_available"])
		}
	}
}

// The provider is not a place for a printer's login: list_printers and the
// connection test show the address without user:pass@.
func TestExecuteAITool_PrinterURLCarriesNoLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	login := strings.Replace(srv.URL, "http://", "http://bob:hunter2@", 1)
	configMutex.Lock()
	configStore = &config.Config{Printers: []config.Printer{{ID: "p9", Name: "Loginjet", MoonrakerURL: login}}}
	configMutex.Unlock()

	for _, tool := range []string{"list_printers", "test_printer_connection"} {
		args := `{"printer_name":"Loginjet"}`
		if tool == "list_printers" {
			args = `{}`
		}
		raw, _ := json.Marshal(toolValue(t, tool, args))
		if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "bob") {
			t.Errorf("%s leaks the login: %s", tool, raw)
		}
		if !strings.Contains(string(raw), strings.TrimPrefix(srv.URL, "http://")) {
			t.Errorf("%s lost the address: %s", tool, raw)
		}
	}
}

func TestToolsFor_CameraToolOnlyOfferedWhenAllowed(t *testing.T) {
	has := func(tools []ai.Tool, name string) bool {
		for _, tool := range tools {
			if tool.Function.Name == name {
				return true
			}
		}
		return false
	}
	if has(ai.ToolsFor(false), "view_printer_camera") {
		t.Error("camera tool offered with the permission off")
	}
	if !has(ai.ToolsFor(true), "view_printer_camera") {
		t.Error("camera tool missing with the permission on")
	}
}

// A log line can carry a LAN access code or an API key verbatim. None of them
// may reach the model.
func TestToolRecentLogs_RedactsStoredSecrets(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{
		APIKey:   "fox-token-abcdef",
		Printers: []config.Printer{{Name: "Test Printer A", LANCode: "12345678"}},
		AI:       &config.AI{APIKey: "sk-provider-key-1234"},
	}
	configMutex.Unlock()

	logBufMu.Lock()
	logBuf = []string{
		"[Test Printer A] connect failed with code 12345678",
		"[relay] rejected token fox-token-abcdef",
		"[assistant] provider key sk-provider-key-1234 refused",
	}
	logBufMu.Unlock()
	t.Cleanup(func() {
		logBufMu.Lock()
		logBuf = nil
		logBufMu.Unlock()
	})

	got := toolRecentLogs("", 40)
	encoded, _ := json.Marshal(got)
	for _, secret := range []string{"12345678", "fox-token-abcdef", "sk-provider-key-1234"} {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("log output leaked %q: %s", secret, encoded)
		}
	}
	if !strings.Contains(string(encoded), "[redacted]") {
		t.Error("nothing was redacted at all")
	}
}

func TestToolRecentLogs_FiltersByPrinter(t *testing.T) {
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	logBufMu.Lock()
	logBuf = []string{"[Test Printer A] hello", "[Test Printer B] hello", "[Test Printer A] again"}
	logBufMu.Unlock()
	t.Cleanup(func() {
		logBufMu.Lock()
		logBuf = nil
		logBufMu.Unlock()
	})

	got := toolRecentLogs("Test Printer A", 40)
	lines := got["lines"].([]string)
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2: %v", len(lines), lines)
	}
}

// The help library is the assistant's only source for how the Bridge works, so
// an empty or unsearchable one is a silent failure.
func TestHelpLibrary_AnswersTheCommonSymptoms(t *testing.T) {
	cases := map[string]string{
		"my printer is offline":        "connection-problems",
		"how do I add a bambu printer": "add-bambu-lan",
		"moonraker url":                "add-klipper",
		"where is config.json":         "config-files",
	}
	for query, wantID := range cases {
		hits := ai.SearchHelp(query)
		if len(hits) == 0 {
			t.Errorf("%q: no help found", query)
			continue
		}
		if hits[0].ID != wantID {
			t.Errorf("%q: first hit = %q, want %q", query, hits[0].ID, wantID)
		}
	}
}

func TestSystemPrompt_ForbidsGuessingPrinterErrorCodes(t *testing.T) {
	// The one rule with no judgement call in it: a guessed error code sends
	// someone to take a working printer apart.
	for _, want := range []string{"Never guess what a code means", "read-only", "Never invent a printer"} {
		if !strings.Contains(ai.SystemPrompt, want) {
			t.Errorf("system prompt no longer says %q", want)
		}
	}
}

// The failure watch settings are saved and read back like the rest of the
// assistant settings.
func TestHandleAISettings_WatchFailuresStoredAndReturned(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()

	rec := httptest.NewRecorder()
	handleAISettings(rec, jsonPost("/api/ai/settings", `{"enabled":true,"preset":"openai","model":"m","allow_camera":true,"watch_failures":true,"watch_every_min":10}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	configMutex.RLock()
	defer configMutex.RUnlock()
	if !configStore.AI.WatchFailures {
		t.Errorf("WatchFailures = false, want true")
	}
	if configStore.AI.WatchEveryMin != 10 {
		t.Errorf("WatchEveryMin = %d, want 10", configStore.AI.WatchEveryMin)
	}

	getRec := httptest.NewRecorder()
	handleAISettings(getRec, httptest.NewRequest(http.MethodGet, "/api/ai/settings", nil))
	var view redactedAI
	if err := json.Unmarshal(getRec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !view.WatchFailures {
		t.Errorf("GET WatchFailures = false, want true")
	}
	if view.WatchEveryMin != 10 {
		t.Errorf("GET WatchEveryMin = %d, want 10", view.WatchEveryMin)
	}
}

// The check interval is clamped by the reader, so the endpoint refuses values
// outside 2..60 rather than silently storing them.
func TestHandleAISettings_WatchEveryMinOutOfRangeRefused(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters(), AI: &config.AI{WatchFailures: true, WatchEveryMin: 10}}
	configMutex.Unlock()

	for _, every := range []int{1, 61} {
		rec := httptest.NewRecorder()
		handleAISettings(rec, jsonPost("/api/ai/settings", `{"enabled":true,"preset":"openai","model":"m","watch_failures":true,"watch_every_min":`+itoa(every)+`}`))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("watch_every_min %d: status = %d, want 400: %s", every, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Check every 2 to 60 minutes.") {
			t.Errorf("watch_every_min %d: error = %q, want the range message", every, rec.Body.String())
		}
	}

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.WatchEveryMin != 10 {
		t.Errorf("WatchEveryMin = %d, want it unchanged by a refused save", configStore.AI.WatchEveryMin)
	}
}

// A POST that omits the watch settings keeps the stored values, the same way
// an omitted api_key keeps the stored key.
func TestHandleAISettings_OmittedWatchSettingsKeepStoredValues(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	configStore = &config.Config{
		Printers: aiPrinters(),
		AI:       &config.AI{Enabled: true, Preset: "openai", Model: "old", APIKey: "sk-keep-me", WatchFailures: true, WatchEveryMin: 15},
	}
	configMutex.Unlock()

	req := jsonPost("/api/ai/settings", `{"enabled":true,"preset":"openai","model":"new"}`)
	handleAISettings(httptest.NewRecorder(), req)

	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.AI.APIKey != "sk-keep-me" {
		t.Errorf("APIKey = %q, want it kept", configStore.AI.APIKey)
	}
	if !configStore.AI.WatchFailures {
		t.Errorf("WatchFailures = false, want it kept")
	}
	if configStore.AI.WatchEveryMin != 15 {
		t.Errorf("WatchEveryMin = %d, want it kept", configStore.AI.WatchEveryMin)
	}
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

//go:build headless

package main

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"foxtrack-bridge/config"
)

// secretish names a config field that holds a credential, by its JSON name.
// Add a new secret to allSecrets (secrets.go) and, where it should leave the
// Bridge blank, to exportableConfig (config_transfer.go).
var secretish = regexp.MustCompile(`(?i)(key|token|password|secret|lan_code|mqtt_username)`)

// notSecret are field names that match secretish and are not credentials: the
// stored hash of the dashboard password, the signing key of sessions (neither
// can be used by someone who reads a log) and the issued-at time of a token.
var notSecret = map[string]bool{
	"password_hash": true, "session_key": true, "token_issued_at": true, "token_expires_at": true,
}

// fillMarkers sets every string field under v to a unique marker, one element
// per slice and a new value per pointer, and records each field's JSON name by
// marker.
func fillMarkers(v reflect.Value, path string, out map[string]string) {
	switch v.Kind() {
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fillMarkers(v.Elem(), path, out)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			fillMarkers(v.Field(i), path+"."+name, out)
		}
	case reflect.Slice:
		el := reflect.New(v.Type().Elem()).Elem()
		fillMarkers(el, path+"[]", out)
		v.Set(reflect.Append(reflect.MakeSlice(v.Type(), 0, 1), el))
	case reflect.String:
		m := "MARK" + strings.NewReplacer(".", "_", "[", "", "]", "").Replace(path) + "XYZ"
		v.SetString(m)
		out[path] = m
	}
}

func TestAllSecretsCoverConfig(t *testing.T) {
	var cfg config.Config
	markers := map[string]string{}
	fillMarkers(reflect.ValueOf(&cfg).Elem(), "", markers)
	// A channel kind whose URL is itself the credential.
	cfg.Notifications.Channels[0].Kind = "discord"
	markers[".notifications.channels[].url"] = cfg.Notifications.Channels[0].URL

	got := map[string]bool{}
	for _, s := range allSecrets(&cfg) {
		got[s] = true
	}
	checked := 0
	for path, marker := range markers {
		name := path[strings.LastIndex(path, ".")+1:]
		if !secretish.MatchString(name) || notSecret[name] {
			continue
		}
		checked++
		if !got[marker] {
			t.Errorf("%s looks like a secret but allSecrets does not list it: add it to allSecrets (cmd/foxtrack-bridge/secrets.go) and to exportableConfig, or to notSecret in this test if it is not one", path)
		}
	}
	if checked < 12 {
		t.Fatalf("only %d secret-looking fields found; the walk is not reaching the config", checked)
	}
}

// Every "<thing>_set" flag the dashboard is shown stands for a secret it must
// not be shown. A new flag fails here until someone has checked allSecrets
// covers the secret behind it.
func TestEverySetFlagIsAccountedFor(t *testing.T) {
	covered := map[string]string{
		"lan_code_set": "Printer.LANCode", "api_key_set": "Printer.APIKey, AI.APIKey, FoxTrack key, virtual printer key",
		"foxtrack2_api_key_set": "FoxTrack2APIKey", "home_assistant_token_set": "Printer.HomeAssistantToken",
		"plug_secret_set": "Plug.LocalKey/Password/Token", "token_set": "NotifyChannel.Token", "url_set": "discord/slack URL",
		"password_set": "SMTP and MQTT passwords", "moonraker_url_login_set": "URL logins", "webcam_url_login_set": "URL logins",
		"prusalink_url_login_set": "URL logins", "home_assistant_url_login_set": "URL logins", "octoprint_url_login_set": "URL logins",
	}
	for _, typ := range []reflect.Type{
		reflect.TypeOf(redactedPrinter{}), reflect.TypeOf(redactedConfig{}), reflect.TypeOf(redactedAI{}),
		reflect.TypeOf(redactedVirtualPrinter{}), reflect.TypeOf(notifyChannelView{}), reflect.TypeOf(notifySMTPView{}),
		reflect.TypeOf(mqttExportView{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			name := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
			if strings.HasSuffix(name, "_set") && covered[name] == "" {
				t.Errorf("%s.%s is a new *_set flag: make sure allSecrets and exportableConfig cover the secret behind it, then list it here", typ.Name(), name)
			}
		}
	}
}

func TestAllSecretsFindURLLogins(t *testing.T) {
	cfg := &config.Config{
		Printers: []config.Printer{{
			Name: "V", MoonrakerURL: "http://klipperuser:Sup3rSecret@voron.local:7125", WebcamURL: "http://cam:camPass99@voron.local/s",
			Plug: &config.Plug{Kind: "tuya", LocalKey: "tuyalocalkey123", Password: "plugpass123", Token: "plugtoken123", Address: "http://u:plugaddrpw@10.0.0.9"},
		}},
		BambuCloud: &config.BambuCloud{AccessToken: "cloudtoken1", MQTTUsername: "u_123456789", Email: "me@example.com"},
		Notifications: &config.Notifications{Channels: []config.NotifyChannel{
			{Kind: "telegram", Token: "123456:botsecret"}, {Kind: "email", SMTP: &config.SMTP{Password: "smtppass123"}},
			{Kind: "webhook", URL: "https://hooks.example/abc123secret"},
		}},
		MQTTExport: &config.MQTTExport{Password: "mqttexportpw"},
		Spoolman:   &config.Spoolman{URL: "http://sp:spoolpass1@10.0.0.4:7912"},
		AI:         &config.AI{APIKey: "sk-ai-secret-key", BaseURL: "https://u:aipassword1@ai.example/v1"},
	}
	got := strings.Join(allSecrets(cfg), "\n")
	for _, want := range []string{"klipperuser", "Sup3rSecret", "camPass99", "tuyalocalkey123", "plugpass123", "plugtoken123", "plugaddrpw",
		"cloudtoken1", "u_123456789", "123456:botsecret", "smtppass123", "https://hooks.example/abc123secret", "mqttexportpw", "spoolpass1", "sk-ai-secret-key", "aipassword1"} {
		if !strings.Contains(got, want) {
			t.Errorf("allSecrets misses %q", want)
		}
	}
	// What the backup exports holds none of them.
	b, _ := json.Marshal(exportableConfig(cfg))
	for _, s := range exportSecrets(cfg) {
		if strings.Contains(string(b), s) {
			t.Errorf("the export still holds %q", s)
		}
	}
}

func TestAIToolRedactsEverySecretInLogs(t *testing.T) {
	cfg := &config.Config{
		Printers:      []config.Printer{{Name: "Fox", Plug: &config.Plug{Kind: "kasa", Password: "plugpass123"}, HomeAssistantToken: "hatoken-abcdef"}},
		BambuCloud:    &config.BambuCloud{MQTTUsername: "u_123456789"},
		Notifications: &config.Notifications{Channels: []config.NotifyChannel{{Kind: "telegram", Token: "123456:botsecret"}, {Kind: "email", SMTP: &config.SMTP{Password: "smtppass123"}}}},
		MQTTExport:    &config.MQTTExport{Password: "mqttexportpw"},
	}
	configMutex.Lock()
	prev := configStore
	configStore = cfg
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })
	secrets := logSecrets()
	line := "connect failed: Fox plugpass123 hatoken-abcdef u_123456789 123456:botsecret smtppass123 mqttexportpw"
	for _, s := range secrets {
		line = strings.ReplaceAll(line, s, "[redacted]")
	}
	for _, s := range []string{"plugpass123", "hatoken-abcdef", "u_123456789", "123456:botsecret", "smtppass123", "mqttexportpw"} {
		if strings.Contains(line, s) {
			t.Errorf("%q would reach the assistant", s)
		}
	}
}

func TestConfigExportOmitsSecrets(t *testing.T) {
	// exportableConfig blanks every known field; a leak could only come from a
	// new field it misses, which TestAllSecretsCoverConfig catches first (and the
	// export itself refuses to be made). This checks a normal export still works.
	cfg := &config.Config{Printers: []config.Printer{{ID: "p1", Name: "Fox", LANCode: "81f1aafd", APIKey: "klipperkey123"}}}
	configMutex.Lock()
	prev := configStore
	configStore = cfg
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })
	w := httptest.NewRecorder()
	handleConfigExport(w, httptest.NewRequest("GET", "/api/config/export", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "81f1aafd") || strings.Contains(w.Body.String(), "klipperkey123") {
		t.Fatalf("export: %d %s", w.Code, w.Body)
	}
}

// A Bambu account email that is also a plug user name, an email channel's
// address or the SMTP user/from is an identifier, not something the backup
// blanks: the backup must still be made.
func TestConfigExportWithSharedIdentifiers(t *testing.T) {
	const email = "owner@example.com"
	cfg := &config.Config{
		Printers: []config.Printer{{
			ID: "p1", Name: "Fox", MoonrakerURL: "http://ownerlogin:pw123456@fox.local:7125",
			Plug: &config.Plug{Kind: "tapo", Address: "10.0.0.8", Username: email, Password: "tapopass123"},
		}},
		BambuCloud: &config.BambuCloud{Email: email, AccessToken: "cloudtoken1", MQTTUsername: "u_123456789"},
		Notifications: &config.Notifications{Channels: []config.NotifyChannel{{
			ID: "c1", Kind: "email", Target: email,
			SMTP: &config.SMTP{Host: "smtp.example.com", Username: email, From: email, Password: "smtppass123"},
		}, {ID: "c2", Kind: "webhook", Target: "ownerlogin"}}},
	}
	configMutex.Lock()
	prev := configStore
	configStore = cfg
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = prev; configMutex.Unlock() })
	w := httptest.NewRecorder()
	handleConfigExport(w, httptest.NewRequest("GET", "/api/config/export", nil))
	if w.Code != 200 {
		t.Fatalf("export = %d: %s", w.Code, w.Body)
	}
	for _, s := range []string{"tapopass123", "smtppass123", "cloudtoken1", "pw123456"} {
		if strings.Contains(w.Body.String(), s) {
			t.Errorf("export holds %q", s)
		}
	}
	// The identifiers stay in the assistant's log redaction.
	got := strings.Join(allSecrets(cfg), "\n")
	if !strings.Contains(got, email) || !strings.Contains(got, "ownerlogin") {
		t.Errorf("allSecrets lost the identifiers: %q", got)
	}
}

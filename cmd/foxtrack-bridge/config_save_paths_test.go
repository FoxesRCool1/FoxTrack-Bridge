//go:build headless

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"foxtrack-bridge/cloud"
	"foxtrack-bridge/config"
	"foxtrack-bridge/internal/cfgtest"
)

// fullStoredConfig is a config with every exported field at every depth set to
// a non-zero value (by reflection, so a field added tomorrow is covered), then
// shaped so the handlers accept it: unique printer names and IDs, a Klipper
// printer that is not busy, and a cloud printer for the IP callback.
func fullStoredConfig() *config.Config {
	c := &config.Config{}
	cfgtest.NewFiller(0).Fill(reflect.ValueOf(c).Elem(), "Config")
	for i := range c.Printers {
		p := &c.Printers[i]
		p.ID = []string{"id-a", "id-b"}[i%2]
		p.Name = []string{"Alpha", "Beta"}[i%2]
		p.Connection = ""
		p.MoonrakerURL = "http://127.0.0.1:1"
		p.IP, p.Serial = "192.0.2.1", "SER"+p.ID
	}
	// A plug is normalized on every save (fields its kind does not use are
	// dropped), so store it already normalized; the two kinds between them keep
	// most plug fields non-zero. config's Clone test covers every plug field.
	c.Printers[0].Plug.Kind, c.Printers[1].Plug.Kind = config.PlugTuya, config.PlugESPHome
	for i := range c.Printers {
		c.Printers[i].Plug = normalizePlug(c.Printers[i].Plug)
	}
	c.Printers[1].Connection = config.ConnectionCloud
	c.Printers[1].Serial = "CLOUDSER"
	c.BambuCloud.ExpiresAt = 5 // long expired: no real connection is opened
	return withUnknownKeys(c)
}

// withUnknownKeys returns c as ParseConfig reads it from a file that also holds
// keys this build has no field for, at the top level and on every printer.
func withUnknownKeys(c *config.Config) *config.Config {
	data, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(data, &raw)
	var printers []map[string]json.RawMessage
	_ = json.Unmarshal(raw["printers"], &printers)
	for _, p := range printers {
		p["future_printer_key"] = json.RawMessage(`{"a":[1,2]}`)
	}
	raw["printers"], _ = json.Marshal(printers)
	raw["future_top_key"] = json.RawMessage(`"keep me"`)
	data, _ = json.Marshal(raw)
	out, err := config.ParseConfig(data)
	if err != nil {
		panic(err)
	}
	return out
}

// checkUnknownKeysOnDisk fails unless config.json still has the top-level
// unknown key and the unknown key of every original printer still present.
func checkUnknownKeysOnDisk(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(config.ConfigDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(data, &raw)
	if _, ok := raw["future_top_key"]; !ok {
		t.Error("the unknown top-level key was dropped from config.json")
	}
	var printers []map[string]json.RawMessage
	_ = json.Unmarshal(raw["printers"], &printers)
	for _, p := range printers {
		id := strings.Trim(string(p["id"]), `"`)
		if _, ok := p["future_printer_key"]; (id == "id-a" || id == "id-b") && !ok {
			t.Errorf("printer %s lost its unknown key in config.json", id)
		}
	}
}

// savedOnDisk reads config.json the way a restart would, without any of
// LoadConfig's repairs, so it shows exactly what was written.
func savedOnDisk(t *testing.T) *config.Config {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(config.ConfigDir(), "config.json"))
	if err != nil {
		t.Fatalf("config.json was not written: %v", err)
	}
	var c config.Config
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatalf("config.json does not parse: %v", err)
	}
	return &c
}

// TestEverySavePathKeepsEveryOtherField runs each way the Bridge changes its
// config with a change that touches one block (or none) and checks every other
// field, at every depth, is unchanged in memory and on disk.
func TestEverySavePathKeepsEveryOtherField(t *testing.T) {
	post := func(h http.HandlerFunc, method, path, body string) func() {
		return func() {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("%s %s = %d: %s", method, path, rec.Code, rec.Body)
			}
		}
	}
	cases := []struct {
		name    string
		run     func()
		changed []string // top-level fields the operation is allowed to change
	}{
		{"mutateConfig no-op", func() {
			if err := mutateConfig(func(c *config.Config) error { return nil }); err != nil {
				t.Error(err)
			}
		}, nil},
		{"POST /api/config empty body", post(handleConfig, "POST", "/api/config", `{}`), nil},
		{"POST /api/config settings only", post(handleConfig, "POST", "/api/config", `{"auto_update":true}`), nil},
		{"PATCH camera_hidden", post(handlePrinterByName, "PATCH", "/api/printers/id-a", `{"camera_hidden":true}`), nil},
		{"PUT printer no change", post(handlePrinterByName, "PUT", "/api/printers/id-a", `{}`), nil},
		{"POST printer", post(handlePrinters, "POST", "/api/printers", `{"name":"Gamma","moonraker_url":"http://127.0.0.2:1"}`), []string{"Printers"}},
		{"DELETE printer", post(handlePrinterByName, "DELETE", "/api/printers/id-a", ``), []string{"Printers"}},
		{"AI settings", post(handleAISettings, "POST", "/api/ai/settings", `{"enabled":true,"preset":"custom","base_url":"http://127.0.0.1:1","model":"m"}`), []string{"AI"}},
		{"cloud sign-in", func() {
			if err := storeCloudSession(&cloud.Session{Region: "global", Email: "e@x", Token: "t", Username: "u_1", IssuedAt: 1, ExpiresAt: 5}); err != nil {
				t.Error(err)
			}
		}, []string{"BambuCloud"}},
		{"cloud unlink", post(handleCloudUnlink, "POST", "/api/bambu-cloud/unlink", ``), []string{"BambuCloud"}},
		{"cloud token expired", func() { expireCloudToken() }, []string{"BambuCloud"}},
		{"cloud printer IP", func() { onCloudIP("CLOUDSER", "192.0.2.77") }, []string{"Printers"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigDir(t)
			start := fullStoredConfig()
			ref := fullStoredConfig()
			configMutex.Lock()
			configStore = start
			configMutex.Unlock()

			tc.run()

			after := liveConfig()
			if d := cfgtest.Diff(start, ref); len(d) != 0 {
				t.Errorf("the config a reader held before the change was edited in place: %v", d)
			}
			for _, name := range cfgtest.TopLevelChanged(ref, after) {
				if name != "WrittenBy" && !contains(tc.changed, name) { // stamped on every save
					t.Errorf("%s changed: %v", name, cfgtest.Diff(ref, after))
				}
			}
			disk := savedOnDisk(t)
			disk.WrittenBy = after.WrittenBy
			if d := cfgtest.Diff(after, disk); len(d) != 0 {
				t.Errorf("config.json differs from the live config: %v", d)
			}
			checkUnknownKeysOnDisk(t)
		})
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

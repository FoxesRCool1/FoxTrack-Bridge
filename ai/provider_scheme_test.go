package ai

import "testing"

func TestBaseURLScheme(t *testing.T) {
	cases := []struct {
		url    string
		key    bool
		wantOK bool
	}{
		{"https://api.example.com/v1", true, true},
		{"https://api.example.com/v1", false, true},
		{"http://localhost:11434/v1", false, true},
		{"http://127.0.0.1:8080/v1", false, true},
		{"http://192.168.1.50:11434/v1", false, true},
		{"http://10.1.2.3/v1", false, true},
		{"http://ollama-box:11434/v1", false, true},
		{"http://gpu.local:11434/v1", false, true},
		{"http://localhost:11434/v1", true, false},    // a key never goes over http
		{"http://192.168.1.50:11434/v1", true, false}, // not even on the LAN
		{"http://api.example.com/v1", false, false},   // public host over http
		{"http://8.8.8.8/v1", false, false},
		{"ftp://localhost/v1", false, false},
		{"localhost:11434/v1", false, false},
	}
	for _, c := range cases {
		key := ""
		if c.key {
			key = "sk-test-key"
		}
		_, err := Settings{Preset: PresetCustom, BaseURL: c.url, APIKey: key}.ResolveBaseURL()
		if (err == nil) != c.wantOK {
			t.Errorf("%s (key=%v): err = %v, want ok=%v", c.url, c.key, err, c.wantOK)
		}
	}
	// A hosted preset is fixed https and never checked against BaseURL.
	if _, err := (Settings{Preset: PresetOpenAI, BaseURL: "http://evil.example"}).ResolveBaseURL(); err != nil {
		t.Errorf("preset: %v", err)
	}
}

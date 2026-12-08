package config

import (
	"encoding/json"
	"os"
)

// PeekListenLocalOnly reads listen_local_only from the config file without
// loading it: the port opens before the config is loaded, and loading has side
// effects (migrations) that must wait. A missing or unreadable file is false,
// the default of every interface.
func PeekListenLocalOnly() bool {
	for _, path := range []string{configPath(), legacyConfigPath()} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var v struct {
			ListenLocalOnly bool `json:"listen_local_only"`
		}
		return json.Unmarshal(data, &v) == nil && v.ListenLocalOnly
	}
	return false
}

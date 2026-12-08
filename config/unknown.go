package config

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"sync"
)

// Unknown keys. A config.json written by a newer build can hold keys this build
// has no field for. ParseConfig keeps them (top level and per printer) in
// unexported fields and MarshalJSON writes them back, so saving with an older
// build and then upgrading again does not lose those settings. A key this
// build knows always wins over a kept one.

var (
	knownKeysOnce sync.Once
	knownConfig   map[string]bool
	knownPrinter  map[string]bool
)

// jsonKeys lists the lower-cased JSON key names of a struct's exported fields.
func jsonKeys(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[strings.ToLower(name)] = true
	}
	return out
}

func initKnownKeys() {
	knownKeysOnce.Do(func() {
		knownConfig = jsonKeys(reflect.TypeOf(Config{}))
		knownPrinter = jsonKeys(reflect.TypeOf(Printer{}))
	})
}

// ParseConfig reads a config.json body into a Config and keeps the keys this
// build does not know. Request bodies use plain json.Unmarshal instead: keys a
// client echoes back are not settings and must not be stored.
func ParseConfig(data []byte) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	initKnownKeys()
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return &cfg, nil
	}
	cfg.extra = unknownOf(raw, knownConfig)
	var rawPrinters []json.RawMessage
	if json.Unmarshal(raw["printers"], &rawPrinters) == nil && len(rawPrinters) == len(cfg.Printers) {
		for i, rp := range rawPrinters {
			var pm map[string]json.RawMessage
			if json.Unmarshal(rp, &pm) == nil {
				cfg.Printers[i].extra = unknownOf(pm, knownPrinter)
			}
		}
	}
	return &cfg, nil
}

func unknownOf(raw map[string]json.RawMessage, known map[string]bool) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	for k, v := range raw {
		if known[strings.ToLower(k)] {
			continue
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

func cloneRaw(m map[string]json.RawMessage) map[string]json.RawMessage {
	if m == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

// withExtra appends the kept keys to a marshalled JSON object. Keys the object
// already has (known fields) win.
func withExtra(obj []byte, extra map[string]json.RawMessage, known map[string]bool) ([]byte, error) {
	if len(extra) == 0 || len(obj) < 2 || obj[len(obj)-1] != '}' {
		return obj, nil
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if !known[strings.ToLower(k)] {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return obj, nil
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.Write(obj[:len(obj)-1])
	first := len(bytes.TrimSpace(obj[1:len(obj)-1])) == 0
	for _, k := range keys {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(extra[k])
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// MarshalJSON writes the known fields and then the kept unknown keys.
func (c Config) MarshalJSON() ([]byte, error) {
	type plain Config
	b, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	initKnownKeys()
	return withExtra(b, c.extra, knownConfig)
}

// MarshalJSON writes the known fields and then the kept unknown keys.
func (p Printer) MarshalJSON() ([]byte, error) {
	type plain Printer
	b, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	initKnownKeys()
	return withExtra(b, p.extra, knownPrinter)
}

// CarryUnknown gives newCfg the unknown keys of old that it does not have
// itself: top level, and per printer matched by ID (by name for a printer with
// no ID). Callers that build a config from a request body use it so a settings
// save never drops what an older build could not read. old is not changed.
func CarryUnknown(newCfg, old *Config) {
	if newCfg == nil || old == nil {
		return
	}
	newCfg.extra = mergeRaw(newCfg.extra, old.extra)
	for i := range newCfg.Printers {
		np := &newCfg.Printers[i]
		for j := range old.Printers {
			op := &old.Printers[j]
			if (np.ID != "" && np.ID == op.ID) || (np.ID == "" && np.Name == op.Name) {
				np.extra = mergeRaw(np.extra, op.extra)
				break
			}
		}
	}
}

// mergeRaw returns dst plus the keys of src that dst lacks, as a fresh map.
func mergeRaw(dst, src map[string]json.RawMessage) map[string]json.RawMessage {
	if len(src) == 0 {
		return dst
	}
	out := cloneRaw(dst)
	if out == nil {
		out = map[string]json.RawMessage{}
	}
	for k, v := range src {
		if _, ok := out[k]; !ok {
			out[k] = append(json.RawMessage(nil), v...)
		}
	}
	return out
}

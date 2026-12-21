package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"foxtrack-bridge/internal/cfgtest"
)

// fullConfig sets every exported field at every depth to a non-zero value, so
// a field added to Config, Printer, Plug or a feature block is covered with no
// change to the tests below.
func fullConfig(seed int) *Config {
	c := &Config{}
	cfgtest.NewFiller(seed).Fill(reflect.ValueOf(c).Elem(), "Config")
	return c
}

func TestCloneCopiesEveryFieldAndSharesNothing(t *testing.T) {
	orig, ref := fullConfig(0), fullConfig(0)
	if d := cfgtest.Diff(orig, ref); len(d) != 0 {
		t.Fatalf("filler is not deterministic: %v", d)
	}
	clone := orig.Clone()
	if d := cfgtest.Diff(orig, clone); len(d) != 0 {
		t.Errorf("Clone dropped or changed: %v", d)
	}
	if s := cfgtest.Shared(orig, clone); len(s) != 0 {
		t.Errorf("Clone shares memory with the original: %v", s)
	}
	// Write through every pointer, slice and map of the clone.
	cfgtest.NewFiller(1000).Fill(reflect.ValueOf(clone).Elem(), "Config")
	if d := cfgtest.Diff(orig, ref); len(d) != 0 {
		t.Errorf("editing the clone changed the original: %v", d)
	}
}

func TestKeepFeatureBlocksKeepsEveryFeatureBlock(t *testing.T) {
	old := fullConfig(0)
	got := &Config{}
	KeepFeatureBlocks(got, old)
	// Every pointer block other than the ones POST /api/config owns must come
	// across; one this misses is wiped by every Settings save.
	owned := map[string]bool{"BambuCloud": true, "AI": true, "VirtualPrinter": true}
	rv, gv := reflect.ValueOf(old).Elem(), reflect.ValueOf(got).Elem()
	for i := 0; i < rv.NumField(); i++ {
		sf := rv.Type().Field(i)
		if !sf.IsExported() || sf.Type.Kind() != reflect.Pointer || owned[sf.Name] {
			continue
		}
		if !reflect.DeepEqual(rv.Field(i).Interface(), gv.Field(i).Interface()) {
			t.Errorf("KeepFeatureBlocks did not keep %s", sf.Name)
		}
	}
	empty := fullConfig(5)
	KeepFeatureBlocks(empty, nil)
	ev := reflect.ValueOf(empty).Elem()
	for i := 0; i < ev.NumField(); i++ {
		sf := ev.Type().Field(i)
		if sf.IsExported() && sf.Type.Kind() == reflect.Pointer && !owned[sf.Name] && !ev.Field(i).IsNil() {
			t.Errorf("KeepFeatureBlocks(nil) left %s set", sf.Name)
		}
	}
}

func TestCloneKeepsUnknownKeys(t *testing.T) {
	c, err := ParseConfig([]byte(`{"printers":[{"name":"A","future_p":{"x":1}}],"future_top":[1,2]}`))
	if err != nil {
		t.Fatal(err)
	}
	clone := c.Clone()
	out, _ := json.Marshal(clone)
	if !strings.Contains(string(out), `"future_top":[1,2]`) || !strings.Contains(string(out), `"future_p":{"x":1}`) {
		t.Errorf("Clone lost unknown keys: %s", out)
	}
	if s := cfgtest.Shared(c, clone); len(s) != 0 {
		t.Errorf("Clone shares memory with the original: %v", s)
	}
}

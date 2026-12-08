package mqttexport

import (
	"strings"
	"testing"
	"time"

	"foxtrack-bridge/config"
	mqttpkg "foxtrack-bridge/mqtt"
)

func fastTicks(t *testing.T) {
	tickEvery, settleAfter = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { tickEvery, settleAfter = 3*time.Second, 2*time.Second })
}

func runExporter(t *testing.T, mc config.MQTTExport) (*fakeBroker, *Exporter) {
	t.Helper()
	fastTicks(t)
	b := newBroker(t, "", "")
	ex := New(Host{
		Printers: func() []config.Printer { return []config.Printer{bambu} },
		States:   func() map[string]*mqttpkg.TelemetryData { return nil },
	})
	mc.Enabled, mc.Broker, mc.Discovery, mc.BridgeID = true, b.addr(), true, "abcd1234"
	c, err := Resolve(mc)
	if err != nil {
		t.Fatal(err)
	}
	ex.Apply(c)
	t.Cleanup(func() { ex.Apply(config.MQTTExport{}) })
	waitFor(t, "the connection", func() bool { ok, _ := ex.Status(); return ok })
	waitFor(t, "the discovery sweep subscription", func() bool { return b.subscribedTo(sweepFilter(c)) })
	return b, ex
}

// With commands off the Bridge never subscribes to the command topic, and it
// advertises no pause, resume, stop or light entity.
func TestCommandsOffDoNotSubscribeOrAdvertise(t *testing.T) {
	off := false
	b, _ := runExporter(t, config.MQTTExport{AllowCommands: &off})
	c, _ := Resolve(config.MQTTExport{BridgeID: "abcd1234"})
	if b.subscribedTo(commandFilter(c)) {
		t.Fatal("subscribed to the command topic with commands off")
	}
	waitFor(t, "discovery", func() bool { return b.hasTopic("homeassistant/sensor/ftb_abcd1234/p1_status/config") })
	for _, comp := range []string{"button/ftb_abcd1234/p1_stop", "button/ftb_abcd1234/p1_pause", "light/ftb_abcd1234/p1_light"} {
		if b.hasTopic("homeassistant/" + comp + "/config") {
			t.Errorf("command entity %s advertised with commands off", comp)
		}
	}
}

// A config from before allow_commands has no such key: commands stay on, with
// their entities, exactly as before.
func TestOldConfigStillSubscribesAndAdvertises(t *testing.T) {
	b, _ := runExporter(t, config.MQTTExport{}) // AllowCommands nil, as in an old config.json
	c, _ := Resolve(config.MQTTExport{BridgeID: "abcd1234"})
	waitFor(t, "the command subscription", func() bool { return b.subscribedTo(commandFilter(c)) })
	waitFor(t, "the stop button", func() bool { return b.hasTopic("homeassistant/button/ftb_abcd1234/p1_stop/config") })
}

func TestParseCommandRefusedWhenOff(t *testing.T) {
	off := false
	c, _ := Resolve(config.MQTTExport{AllowCommands: &off, BridgeID: "x"})
	if _, _, ok := ParseCommand(c, "foxtrack_bridge/p1/command", "stop", false); ok {
		t.Fatal("a command was parsed with commands off")
	}
	if !strings.Contains(commandFilter(c), "command") {
		t.Fatal("sanity")
	}
}

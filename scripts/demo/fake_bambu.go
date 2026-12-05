//go:build ignore

// fake_bambu is a stand-in for four Bambu Lab printers, for taking README
// screenshots with made-up data. It speaks just enough MQTT 3.1.1 over TLS for
// the Bridge: it accepts any login, then publishes one printer report per
// serial on device/<serial>/report. It binds to loopback only and never talks
// to a real printer.
//
//	go run scripts/demo/fake_bambu.go            # listens on 127.0.0.1-127.0.0.4, port 8883
//
// Each printer in the demo config uses one of those loopback addresses as its
// "IP". See scripts/demo/README.md.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"log"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

type tray struct {
	Color, Type string
}

type printer struct {
	IP, Serial, Machine string
	State, File         string // gcode_state, subtask_name
	Percent, Minutes    int
	Nozzle, NozzleSet   float64
	Bed, BedSet         float64
	LightOn             bool
	Trays               []tray // empty: no AMS
	Active              string // tray_now
	External            *tray  // external spool
	Hours               float64
}

var printers = []printer{
	{IP: "127.0.0.1", Serial: "TESTSERIAL000A", Machine: "P1S", State: "RUNNING", File: "test_bracket_top_8",
		Percent: 47, Minutes: 104, Nozzle: 220, NozzleSet: 220, Bed: 65, BedSet: 65, LightOn: true,
		Trays:  []tray{{"F2EFE6", "PLA"}, {"1C1C1C", "PLA"}, {"E87722", "PETG"}, {"8A9A5B", "PLA"}},
		Active: "2", Hours: 1284},
	{IP: "127.0.0.2", Serial: "TESTSERIAL000B", Machine: "X1C", State: "FINISH", File: "test_cable_clip",
		Percent: 100, Nozzle: 41, Bed: 38,
		Trays:  []tray{{"2A4B8D", "PLA"}, {"F2EFE6", "PLA"}, {"C8372D", "ABS"}, {"D9C3A0", "PLA"}},
		Active: "255", Hours: 2310},
	{IP: "127.0.0.3", Serial: "TESTSERIAL000C", Machine: "A1", State: "IDLE",
		Nozzle: 26, Bed: 25, LightOn: true, External: &tray{"6B93A8", "PLA"}, Active: "254", Hours: 416},
	{IP: "127.0.0.4", Serial: "TESTSERIAL000D", Machine: "P1S", State: "RUNNING", File: "test_organizer_v3",
		Percent: 82, Minutes: 38, Nozzle: 250, NozzleSet: 250, Bed: 80, BedSet: 80, LightOn: true,
		Trays:  []tray{{"F2EFE6", "PETG"}, {"3A3A3A", "PETG"}, {"A0693F", "PLA"}, {"5E8A4F", "PLA"}},
		Active: "0", Hours: 873},
}

func (p printer) report() []byte {
	mode := "off"
	if p.LightOn {
		mode = "on"
	}
	pr := map[string]any{
		"msg": 0, "gcode_state": p.State, "subtask_name": p.File,
		"mc_percent": p.Percent, "mc_remaining_time": p.Minutes,
		"nozzle_temper": p.Nozzle, "nozzle_target_temper": p.NozzleSet,
		"bed_temper": p.Bed, "bed_target_temper": p.BedSet,
		"lights_report": []map[string]string{{"node": "chamber_light", "mode": mode}},
		"spd_lvl":       2, "cooling_fan_speed": "0", "machine_type": p.Machine,
		"total_run_time": int64(p.Hours * 3600), "mc_print_error_code": "0",
	}
	if p.State == "RUNNING" {
		pr["gcode_file"] = p.File + ".gcode.3mf"
	}
	var ams []map[string]any
	if len(p.Trays) > 0 {
		var ts []map[string]any
		for i, t := range p.Trays {
			ts = append(ts, map[string]any{"id": string(rune('0' + i)), "tray_color": t.Color + "FF",
				"tray_type": t.Type, "remain": 80, "tray_weight": "1000"})
		}
		ams = []map[string]any{{"id": "0", "tray": ts}}
		pr["ams"] = map[string]any{"ams": ams, "tray_now": p.Active}
	}
	if p.External != nil {
		pr["vt_tray"] = map[string]any{"id": "254", "tray_color": p.External.Color + "FF",
			"tray_type": p.External.Type, "remain": 100, "tray_weight": "1000"}
	}
	b, _ := json.Marshal(map[string]any{"print": pr})
	return b
}

func selfSigned() tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake-bambu"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		log.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func serve(conn net.Conn, p printer) {
	defer conn.Close()
	var wmu sync.Mutex
	write := func(cp packets.ControlPacket) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = cp.Write(conn)
	}
	publish := func() {
		pub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
		pub.TopicName = "device/" + p.Serial + "/report"
		pub.Payload = p.report()
		write(pub)
	}
	stop := make(chan struct{})
	defer close(stop)
	for {
		cp, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		switch pk := cp.(type) {
		case *packets.ConnectPacket:
			ack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
			write(ack)
		case *packets.SubscribePacket:
			ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			ack.MessageID = pk.MessageID
			for range pk.Topics {
				ack.ReturnCodes = append(ack.ReturnCodes, 0)
			}
			write(ack)
			publish()
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(5 * time.Second):
						publish()
					}
				}
			}()
		case *packets.PublishPacket:
			if strings.HasSuffix(pk.TopicName, "/request") {
				publish() // the Bridge's pushall
			}
		case *packets.PingreqPacket:
			write(packets.NewControlPacket(packets.Pingresp))
		case *packets.DisconnectPacket:
			return
		}
	}
}

func main() {
	cfg := &tls.Config{Certificates: []tls.Certificate{selfSigned()}}
	for _, p := range printers {
		ln, err := tls.Listen("tcp", p.IP+":8883", cfg)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("fake %s %s on %s:8883", p.Machine, p.Serial, p.IP)
		go func(p printer) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go serve(c, p)
			}
		}(p)
	}
	select {}
}

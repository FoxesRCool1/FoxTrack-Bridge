#!/usr/bin/env python3
"""Write a demo Bridge config folder with four made-up printers.

usage: seed.py <home-dir>

The Bridge keeps its files in <home-dir>/.config/FoxTrack-Bridge when started
with HOME=<home-dir> XDG_CONFIG_HOME=<home-dir>/.config. Everything here is
invented: names, serials, access codes, file names and prints.
"""
import json, os, sys, time, calendar

home = sys.argv[1]
d = os.path.join(home, ".config", "FoxTrack-Bridge")
os.makedirs(d, exist_ok=True)

printers = [
    {"id": "demo-a", "name": "Test Printer A", "ip": "127.0.0.1", "serial": "TESTSERIAL000A", "lan_code": "00000000"},
    {"id": "demo-b", "name": "Test Printer B", "ip": "127.0.0.2", "serial": "TESTSERIAL000B", "lan_code": "00000000"},
    {"id": "demo-c", "name": "Test Printer C", "ip": "127.0.0.3", "serial": "TESTSERIAL000C", "lan_code": "00000000"},
    {"id": "demo-d", "name": "Test Printer D", "ip": "127.0.0.4", "serial": "TESTSERIAL000D", "lan_code": "00000000"},
]


def ts(y, m, dd, hh, mm):
    return calendar.timegm((y, m, dd, hh, mm, 0, 0, 0, 0))


def rec(printer, file, start, minutes, result, grams, note=""):
    r = {
        "printer_name": printer, "file_name": file, "nozzle_temp": 220, "bed_temp": 65,
        "start_time": start, "end_time": start + minutes * 60, "duration": minutes * 60,
        "result": result, "percent_at_end": 100 if result == "finished" else 60,
        "filaments": [{"slot": 0, "material": "PLA", "grams": grams}],
    }
    if note:
        r["note"] = note
    return r


A, B, C, D = (p["name"] for p in printers)
history = [
    rec(A, "test_bracket_top_7", ts(2026, 11, 5, 1, 0), 146, "finished", 50),
    rec(A, "test_bracket_side_7", ts(2026, 11, 2, 1, 0), 155, "finished", 53),
    rec(A, "test_stand_v2", ts(2026, 10, 31, 1, 0), 90, "finished", 31, "Matte black, 0.16 mm layers."),
    rec(B, "test_cable_clip_x12", ts(2026, 11, 4, 1, 0), 44, "finished", 15),
    rec(B, "test_divider_a", ts(2026, 11, 3, 1, 0), 51, "error", 18, "AMS jam on slot 3."),
    rec(B, "test_gear_15t", ts(2026, 10, 31, 1, 0), 30, "finished", 10),
    rec(C, "test_calibration_cube", ts(2026, 11, 3, 1, 0), 18, "finished", 6),
    rec(C, "test_hook", ts(2026, 11, 1, 1, 0), 10, "cancelled", 4, "Stopped: first layer lifted."),
    rec(D, "test_planter_small", ts(2026, 11, 5, 1, 0), 120, "finished", 41, "A test note."),
    rec(D, "test_lamp_spiral", ts(2026, 11, 2, 1, 0), 210, "finished", 71, "Vase mode with the 0.6 mm nozzle."),
]

oct1 = ts(2026, 10, 1, 0, 0)
tasks = [
    {"id": "m1", "printer_id": "demo-a", "name": "Lubricate the Z rods", "interval_hours": 200, "last_done_at": oct1},
    {"id": "m2", "printer_id": "demo-a", "name": "Clean the carbon rods", "interval_hours": 100, "last_done_at": ts(2026, 11, 3, 0, 0)},
    {"id": "m3", "printer_id": "demo-b", "name": "Replace the nozzle", "interval_hours": 500, "last_done_at": oct1},
    {"id": "m4", "printer_id": "demo-d", "name": "Check belt tension", "interval_hours": 150, "last_done_at": oct1},
]

cfg = {
    "api_key": "",
    "printers": printers,
    "notifications": {
        "channels": [
            {"id": "n1", "name": "Test Discord", "kind": "discord", "enabled": True, "url": "https://discord.invalid/api/webhooks/0/test"},
            {"id": "n2", "name": "Test ntfy", "kind": "ntfy", "enabled": True, "url": "https://ntfy.invalid/test-topic"},
            {"id": "n3", "name": "Test Telegram", "kind": "telegram", "enabled": False, "token": "", "target": ""},
        ],
        "quiet_start": "22:30", "quiet_end": "07:00", "almost_done_minutes": 10,
    },
    "costs": {"currency": "$", "filament_per_kg": 20.8},
    "maintenance": {"tasks": tasks},
}
queue = {"demo-c": [
    {"id": "q1", "file_name": "test_stand_v3.gcode.3mf", "added_at": 1790000000},
    {"id": "q2", "file_name": "test_holder.gcode.3mf", "added_at": 1790000100},
]}

for name, obj in (("config.json", cfg), ("history.json", history), ("queue.json", queue)):
    with open(os.path.join(d, name), "w") as f:
        json.dump(obj, f, indent=2)
print("wrote", d)

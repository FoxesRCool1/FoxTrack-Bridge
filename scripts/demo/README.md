# Demo data for README screenshots

Everything here is made up: printer names (Test Printer A to D), serials, access codes, file names and prints. Nothing connects to a real printer; the fake broker binds to 127.0.0.1 to 127.0.0.4 only.

1. `go run scripts/demo/fake_bambu.go` (fake Bambu printers on port 8883)
2. `python3 scripts/demo/seed.py /tmp/demo-home` (fake config, history, queue)
3. Build and start the Bridge: `CGO_ENABLED=0 go build -tags headless -o bridge ./cmd/foxtrack-bridge`, then `HOME=/tmp/demo-home XDG_CONFIG_HOME=/tmp/demo-home/.config FOXTRACK_BRIDGE_PORT=18099 ./bridge`
4. `PLAYWRIGHT_CORE=<path to playwright-core> node scripts/demo/screenshots.cjs http://127.0.0.1:18099 docs/images`

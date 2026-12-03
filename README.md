# LumiCore

**Extensible, cross-platform Aqara platform sidecar (pure Go) + Home Assistant Marketplace integration.**

LumiCore augments your **local** HomeKit / Matter / Zigbee Aqara integrations with cloud-only capabilities that Aqara does not expose locally — starting with **Aqara Presence Sensor FP2** multi-person room counting, radar target filtering, zone backups, and cloud settings — built on a pluggable Go `DeviceDriver` architecture so contributors can add new Aqara products via PR with **zero Python changes**.

---

## Architecture

```
Local HomeKit / Matter / Zigbee (instant, 100% local presence & zones)
                         │
                         ▼ (occupancy state stream)
┌──────────────────────────────────────────────────────────────────────┐
│  LumiCore Go Daemon (pure Go stdlib, CGO_ENABLED=0, ~7 MB binary)    │
│  • Pluggable DeviceDriver Registry (FP2 built-in; PRs welcome!)      │
│  • Occupancy-gated Aqara Cloud leases + rate-limit circuit breaker   │
│  • Spatial/temporal multi-person filter (fixes FP2 split-dot ghosts) │
│  • Single-flight atomic 0600 session store + optional MQTT Discovery │
│  • Local HTTP REST + WebSocket API (:8765)                           │
└──────────────────────────┬───────────────────────────────────────────┘
                           │ WS push + declarative EntitySpecs
                           ▼
┌──────────────────────────────────────────────────────────────────────┐
│  Home Assistant Marketplace Integration (custom_components/lumicore) │
│  • Reads supported models & EntitySpecs dynamically from Go daemon   │
│  • Auto-discovers matching local Aqara devices in HA Device Registry │
│  • Creates companion entities (People Count, Multiple People, etc.)  │
│  • Degrades cleanly to `unavailable` on cloud loss (Bayesian-safe)   │
└──────────────────────────────────────────────────────────────────────┘
```

---

## Why LumiCore? (Solving the 3 Hard Problems)

1. **No 24/7 Cloud Hammering or Rate-Limit Bans:**
   LumiCore streams Aqara's live radar push WebSocket (`rid 4.22.700` + 60s `4.22.85` heartbeat) **only while your local HomeKit/Matter sensor says the room is occupied** (plus a configurable 45s cooldown), or while an explicit viewer lease is active. If Aqara returns HTTP 429 or repeated errors, a per-device circuit breaker backs off automatically (60s → 10m).
2. **Accurate Multi-Person Counting (Not Raw Radar Noise):**
   Raw FP2 targets suffer from split-dot reflections, edge ghosts, and interference zones. LumiCore masks interference/edge blocks using your FP2's real 16×20 zone map, clusters targets closer than `2.0` blocks (1.0 m) into one person, and applies asymmetric dwell hysteresis (`+3s` to increase, `-8s` to decrease) + stale-target expiration (`15s`).
3. **Graceful Degradation & Safe Auth:**
   Your local HomeKit integration stays untouched and instant. If Aqara's cloud session expires or drops, LumiCore uses a single-flight atomic `0600` token refresh (retry once on error `108`, then stop hammering), triggers HA's native **Reauth** flow, and marks cloud-dependent entities **`unavailable`** (never fake `0` or `off`) so downstream Bayesian helpers and automations never mis-trigger.

---

## Supported Aqara Devices

| Driver | Models | Capabilities |
|---|---|---|
| `fp2` | `PS-S02D`, `PS-S02E`, `PS-T02E` | Filtered `People Count`, `Raw Target Count`, `Multiple People` binary sensor, `Cloud Status`, `Sensitivity` / `Approach Distance` / `AI Person Detection` controls, `Start AI Learning`, `Backup Zones` (16×20 map) |

Want to add another Aqara product (FP1E, U200, G4, M3, etc.)? See [CONTRIBUTING.md](CONTRIBUTING.md) — adding a new Go driver automatically exposes its entities in Home Assistant without touching Python.

---

## Installation

### Home Assistant OS / Supervised (Recommended — Automatic Container Setup)

Just like Music Assistant or Matter Server, the LumiCore Marketplace integration automatically installs, configures (`Start on boot` + `Watchdog`), and starts the lightweight multi-arch Go container (`ghcr.io/charles-d-burton/lumicore`) via Home Assistant Supervisor — no manual daemon startup required.

1. In Home Assistant, open **Settings → Marketplace** (or **HACS → Integrations**).
2. Add `https://github.com/charles-d-burton/lumicore` as a custom repository (category: **Integration**) and install **LumiCore**.
3. Restart Home Assistant.
4. Go to **Settings → Devices & Services → Add Integration → LumiCore**:
   - Leave **Use the official LumiCore App** checked and click **Submit** — Home Assistant Supervisor automatically pulls and starts the prebuilt LumiCore container.
   - Sign into Aqara Cloud once (your password is sent directly to Aqara Cloud via LumiCore and never stored in Home Assistant).
5. LumiCore automatically matches your existing HomeKit/Matter Aqara devices by serial number and model, streams local occupancy to gate cloud leases, and creates companion entities.

### Docker / External Host (Optional)

If you run Home Assistant Container/Core without Supervisor, run the prebuilt multi-arch container or native Go binary anywhere on your network and uncheck **Use the official LumiCore App** during setup:

```bash
docker run -d --name lumicore --restart unless-stopped \
  -p 8765:8765 -v lumicore-data:/data \
  ghcr.io/charles-d-burton/lumicore:latest
```

Or build a cross-platform binary directly (`linux/darwin/windows × amd64/arm64`):

```bash
make build              # Native binary -> ./bin/lumicore
make dist               # All 6 targets
./bin/lumicore drivers  # List registered Aqara device drivers
./bin/lumicore serve --listen 0.0.0.0:8765 --state-dir ~/.lumicore
```

---

## Wiring into a Home Assistant Bayesian Sensor

LumiCore exposes a whole-home `binary_sensor.lumicore_multiple_people_detected` and per-room `binary_sensor.<room>_lumicore_multiple_people`. Because these transition to **`unavailable`** whenever Aqara Cloud is disconnected, Home Assistant's built-in **Bayesian** helper automatically ignores them during outages and falls back to your local sensors:

```yaml
# Example observation in your Multiple People Home Bayesian helper
- platform: state
  entity_id: binary_sensor.lumicore_multiple_people_detected
  to_state: "on"
  prob_given_true: 0.75
  prob_given_false: 0.05
```

---

## Optional: Standalone MQTT Discovery Mode

Run LumiCore completely headless with any MQTT broker (including Mosquitto):

```bash
./bin/lumicore serve \
  --listen 127.0.0.1:8765 \
  --mqtt-host 192.168.1.10 \
  --mqtt-port 1883 \
  --mqtt-user homeassistant \
  --mqtt-pass secret
```

LumiCore publishes HA MQTT Discovery configs with a Last Will (`lumicore/status` → `offline`) so entities go `unavailable` cleanly if the daemon stops.

---

## Development & Testing

```bash
go vet ./...
go test -race -v ./...
make dist
python3 -m py_compile custom_components/lumicore/*.py
```

---

## Credits & License

- Aqara Cloud authentication, resource IDs (`RID`), 16×20 FP2 zone decoding, and push WebSocket protocol adapted from [`sfortis/fp2-companion`](https://github.com/sfortis/fp2-companion) (MIT License).
- Licensed under the [MIT License](LICENSE).

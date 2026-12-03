# LumiCore App

Runs the extensible **LumiCore** Go sidecar daemon for Aqara devices alongside your local HomeKit/Matter integrations.

## Features

- **Pluggable Aqara device drivers** (`fp2` included; new Aqara models drop in cleanly via PR).
- **Filtered multi-person FP2 room tracking** (`people_count`, `multiple_people`, per-zone counts) built to feed Home Assistant's **Bayesian** binary sensor.
- **Occupancy-gated cloud leases & circuit breaker** — only opens the Aqara live push socket while rooms are occupied.
- **FP2 settings & zone backups** without touching local HomeKit presence.

## Setup

1. Start this App from **Settings → Apps → LumiCore**.
2. Install the **LumiCore** integration from **Settings → Marketplace** (or set `mqtt_host` for standalone MQTT Discovery).
3. Add **LumiCore** in **Settings → Devices & Services**, point it at `http://local-lumicore:8765`, and sign in with your Aqara account and country.

## 0.5.0

### Automatic Furniture & Room Layout Detection
- **Seating & Rest Detection:** Clusters high stationary-dwell cells (`≥ 25s`) into inferred furniture footprints (`Chair / Desk Seat`, `Couch / Seating Area`, `Bed / Large Lounge`) with a 1-click **`+ Zone`** button in LumiCore Studio to pre-fill the Zone Editor.
- **Solid Obstacle / Large Furniture Detection:** Uses a 16×20 border flood-fill over walked floor and Edge walls to distinguish enclosed unvisited interior voids (tables, kitchen islands, dressers) from empty space outside the room.
- **Furniture Overlay in Studio:** Added a **Furniture** toggle in LumiCore Studio displaying purple dwell heatmaps for seating/rest spots and cross-hatched overlays for detected solid obstacles, plus exposed layout insights through the pluggable `devices.Learner` API.

## 0.4.4

### Door Studio & Dwell Decay
- **Manual Door Drawing (`+ Draw Door`):** Added a `+ Draw Door` button in LumiCore Studio so you can paint or edit your Entrance/Exit doorway (`regionType: 2`) directly on the 16×20 grid anytime and save it straight to your FP2 (with automatic pre-save backup).
- **Active Sitting-Dwell Heatmap Decay:** Sitting/lingering in a cell actively erodes any stray door heatmap hits there (every 5s of stationary dwell decays hits on that cell), while per-cell saturation caps keep `doors.json` bounded without ever decaying real doorways during absence/vacations.

## 0.4.3

### Auto-Door Discovery Overhaul
- **Stationary Dwell Rejection:** Tracks stationary dwell time per grid cell so desks, beds, couches, and standing spots (≥ 25s stationary dwell) are rejected instead of being misclassified as doorways.
- **Velocity-Gated Entries & Exits + Trajectory Projection:** Compensates for 0.5–1.0s FP2 radar/cloud frame lag by projecting walking exit/entry trajectories ~0.5–0.6s toward the doorway threshold (stopping at Aqara Edge/Wall blocks). Only counts entries when the stream was already live for ≥ 4s and the person walks away immediately, and only counts exits when actively walking during the final 5s.
- **Perimeter & Edge-Zone Boost:** Boosts cells on the boundary of visited space or adjacent to Aqara Edge/Wall zones (`regionType: 3`).
- **Accurate Cross-Room Handoffs:** Uses the exact timestamp the radar dot vanished (`tr.lastAt`) instead of HomeKit's delayed clear timestamp, so Bedroom ↔ Living Room ↔ Kitchen portals match reliably.

## 0.4.2

### Mobile & Grid Improvements
- Enlarged the 16×20 radar grid canvas (`max-width: 760px`, ~84% more cell area) and added a 1-click **Expand / Compact** toggle for full-width editing on desktop.
- Reorganized the mobile layout so devices appear as a compact horizontal swipe strip at the top, followed immediately by the full-width 16×20 radar grid, then zones, then device controls (with larger touch targets).
- Added native touch-drag painting (`pointermove` + `elementFromPoint`) so dragging a finger across cells paints and erases smoothly on iOS/Android Home Assistant Companion apps while preserving normal page scrolling when not editing a zone.

## 0.4.1

### UI Improvements
- Restyled **LumiCore Studio** to match Home Assistant's native Light and Dark themes (`#fafafa` / `#ffffff` Light, `#111111` / `#1c1c1c` Dark, HA `#03a9f4` accent, Roboto typography).
- Automatically inherits Home Assistant's live CSS theme variables when opened via Ingress (including custom HA themes) with a quick `Theme: Auto / Light / Dark` toggle in the header.
- Smooth animated movement for live person dots on the 16×20 radar grid: streams throttled ~4–5 Hz in-zone position updates whenever a person moves `≥ 0.15` blocks (with zero extra Aqara API calls) and glides persistent target dots smoothly via CSS transitions instead of jumping between zones.

## 0.4.0

### New Features
- **Auto-Door Discovery & Cross-Room Portals:** Tracks walking radar paths (ignoring stationary reflections and ignored pet zones) to build a persistent 16×20 entry/exit heatmap, detect connected doorways across rooms, speed up exits through known doors, and apply suggested doorways as Aqara Entrance/Exit zones (`regionType: 2`) in one click.
- **Pluggable `devices.Learner` Interface:** Abstracted sensor learning into an optional Go driver interface (`GET /api/v1/devices/{did}/learning`, `POST .../learning/apply`, `POST .../learning/reset`) so future Aqara device drivers can add behavioral or environmental learning cleanly.
- **HomeKit ↔ Aqara Zone Auto-Correlation:** Empirically correlates local HomeKit occupancy sensors with Aqara Cloud zones via co-occurrence scoring (plus name matching and manual pinning in Studio), and can automatically sync HomeKit display names when zones are renamed without breaking `entity_id`s.
- **Ignored Zones (Pet / Fan Protection):** Exclude specific detection zones (such as `Cat Desk`) from `People Count` and `Total People Count` in LumiCore Studio while keeping local HomeKit sensors working normally.
- **1-Step App Auto-Updates:** Marketplace integration updates now automatically check and update the LumiCore App container on startup, and new installs enable `Auto update` alongside `Start on boot` and `Watchdog`.

### Reliability Fixes
- Persisted registered Aqara devices to `/data/lumicore/devices.json` across container updates/restarts.
- Integration automatically re-syncs options, devices, and live local occupancy whenever the WebSocket reconnects after a container restart.

## 0.2.0

### New Features
- **LumiCore Studio Web UI (Home Assistant Ingress):** Interactive 16×20 FP2 zone editor with click-and-drag painting, create/edit/delete zones with automatic pre-save backups, on-demand live radar streaming, and FP2 settings controls.
- Added custom LumiCore brand icons for the Home Assistant App Store and Marketplace.

### Fixes
- Switched the integration's Supervisor client to Home Assistant's managed `get_supervisor_client(hass)` and `homeassistant.helpers.hassio.is_hassio`, removing direct `SUPERVISOR_TOKEN` API calls and eliminating the Supervisor deprecation repair warning.

## 0.1.0

- Initial release of LumiCore: pure-Go Aqara companion daemon with pluggable `devices.Driver` architecture, FP2 multi-person spatial/temporal filtering, occupancy-gated cloud streaming with rate-limit circuit breaker, single-flight token refresh, zone backups, and dynamic Home Assistant Marketplace integration.

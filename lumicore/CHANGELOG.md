## 0.7.9

### Home Assistant Core 2026.12 / 2027.x Compatibility
- **Eliminated HA Device Registry Deprecation Warnings:** Updated the LumiCore custom integration to resolve all three Home Assistant Core 2026.12 deprecation warnings (scheduled for removal in 2027.8, 2027.9, and 2027.12):
  - Links child presence devices to the LumiCore Hub via `via_device_id` instead of deprecated `via_device`.
  - Iterates `device_registry.devices` directly instead of calling deprecated `.values()`.
  - Passes `suggested_area` directly to the `DeviceInfo` dataclass constructor instead of dict-style item assignment.

## 0.7.8

### High-Confidence Perimeter-Only Doorways & Distinct Zone Colors
- **No More Mid-Room Doors:** Auto-door discovery now strictly requires learned doorways to sit on the room's perimeter (grid border, next to an `Edge` wall, or along the outer walkable boundary) and uses a 4-ray room-enclosure check to eliminate false doors in open floor spaces, next to unwalked sofa/table gaps, or beside interior interference zones like ceiling fans — immediately cleaning up persisted mid-room hits on startup.
- **High-Confidence Suspected Door Display (`>= 75%`):** Suspected door blocks on the 16×20 grid heatmap and in **Doors & Entrances** are now only displayed once a doorway reaches high confidence (`>= 75%` with a strong core peak), hiding low-confidence 1–2 hit noise while keeping secondary doors visible in multi-door rooms.
- **Distinct Detection Zone Colors:** LumiCore Studio now assigns deterministic, higher-contrast colors across detection zones on the 16×20 grid.

## 0.7.5

### Open-Archway Transits & Ghost-Proof Furniture
- **Bidirectional Cross-Room Handoffs:** Fast room-to-room transits across open thresholds (like Living Room ↔ Kitchen, where you enter the next room before the 2.5s exit timeout finishes) now match in both directions and emit `room_transition` events reliably.
- **Occupancy-Gated Entry & Portal Learning:** Walking inward from a perimeter doorway during occupancy-gated cloud warmup now learns entry doorways and cross-room portals while motionless mid-room spawns remain ignored.
- **Ghost-Proof Seating & Clean Floor Map:** Motionless FP2 phantom reflections (`maxTravel < 1.0` block) can no longer accrue furniture dwell; `dwell_heatmap` now shows only confirmed `>= 60s` seating spots, and walking through cells gently decays stale dwell.
- **Furniture-Only Reset:** Added a **Reset** button to **Detected Furniture** in Studio to wipe stale furniture dwell while keeping all learned doors.

## 0.7.1

### Doorway Preservation & Release Sync
- **Brief Doorway Pauses No Longer Erase Doors:** Raised stationary seating dwell onset from 3s to 12s and seating threshold from 25s to 45s so pausing in a doorway or FP2 exit lag never wipes doorway hits or converts a doorway into furniture.
- **Self-Healing Perimeter Doorways:** Confirmed walking exits and cross-room handoffs gently decay stale dwell on perimeter doorway cells so previously blocked doors recover automatically without resetting learning.
- **Inter-Zone Doorway Preservation:** Scoped zone-interior checks per detection zone so doorways on the boundary between two adjacent zones stay intact.
- **Version-Sync CI & Binary Version Injection:** Enforced `config.yaml` / `manifest.json` / tag alignment in GitHub Actions and injected the release version into the compiled Go binary.

## 0.7.0

### Zone-Aware Doorway Discovery, Zero Furniture Overlap & Lock-Free Architecture
- **No Doors in Zone Interiors:** Auto-door discovery now tracks all detection, edge, interference, and entrance zones and strictly rejects cells surrounded inside a detection zone (preventing false doorways in the middle of a bed or seating area while keeping real perimeter doorways).
- **Zero Door/Furniture Overlap:** Enforced strict mutual exclusion across `SuggestedDoors`, `doors.Heatmap`, explicit `Entrance / Exit` zones, `Seating`, `Obstacles`, and `DwellHeatmap`, removed the handoff-hit exemption on seating dwell, and stopped 3×3 doorway halos from firing false transitions on adjacent seating/interior cells.
- **Warmup Handoff Guard:** Late-join captures during occupancy-gated cloud warmup still emit cross-room transition events without polluting doorway heatmaps on mid-room spawn cells.
- **Lock-Free Channel Architecture & Go 1.27:** Introduced a reusable `internal/stream.Store` actor + `atomic.Pointer` snapshot engine for `DoorLearner` and `ZoneCorrelator`, deduplicated persistence and 2D driver helpers, and upgraded the Go toolchain to 1.27.

## 0.6.0

### Universal 2D mmWave Presence Support (Any Local 2D Radar Sensor)
- **Built-in `local2d` Driver (100% Local, Zero Cloud Required):** Automatically discovers any Home Assistant 2D mmWave presence sensor exposing `target_N_x` / `target_N_y` coordinate entities (including **Everything Presence Lite**, **Apollo MTR-1**, **ESPHome HLK-LD2450**, and **Screek 2A**) as well as custom feeds pushed via `POST /api/v1/devices/{did}/targets` or WebSocket (`mm`, `cm`, `m`, or `grid` coordinates).
- **Local 16×20 Virtual Zones & Backups:** Draw detection zones, ignored pet zones, and doorways (`+ Draw Door`) for any local 2D mmWave sensor in LumiCore Studio — persisted locally under `/data/lumicore/local_zones/` with automatic backups.
- **Full Mixed-Vendor Intelligence:** Local 2D sensors share the exact same split-dot filter, dwell hysteresis, Auto-Door Discovery, **cross-room portals across mixed sensor brands** (e.g., Aqara FP2 ↔ ESPHome LD2450), and Automatic Furniture & Obstacle Detection.
- **Optional Aqara Cloud Setup:** Added a **Skip Aqara Cloud (Local 2D mmWave sensors only)** option in the Home Assistant config flow so users without Aqara hardware can run LumiCore 100% offline.

### Live Door & Room Transitions + Overlap Double-Count Suppression
- **Per-Room & Cross-Room Transition Events:** Fires native Home Assistant `event` entities (`event.<room>_door_transition`, `event.lumicore_room_transition`), `binary_sensor.<room>_in_door_transition`, `binary_sensor.lumicore_in_overlapping_transition`, `lumicore_transition` bus events, and a live **Transitions** ticker in LumiCore Studio.
- **Overlap Double-Count Suppression:** Prevents whole-home `Total People Count` and `Multiple People Detected` from double-counting a single person standing in an overlapping doorway between two sensors (matched via learned portals or shared Entrance/Exit zone names).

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

# Changelog

All notable changes to **LumiCore** are documented in this file.
*(The Home Assistant App changelog is also mirrored in [`lumicore/CHANGELOG.md`](lumicore/CHANGELOG.md) so Home Assistant Supervisor displays release notes directly in the Apps UI.)*

## [0.7.9] - 2026-12-21

### Fixed
- **Home Assistant Core 2026.12 / 2027.x Deprecation Warnings:**
  - Replaced deprecated `via_device` identifier tuple linkage with `via_device_id` on child `DeviceInfo` objects (with automatic fallback for older HA versions) by registering/resolving the parent LumiCore Hub device in `LumiCoreCoordinator.async_start()` before platforms load (HA 2027.8 removal).
  - Replaced deprecated `dev_reg.devices.values()` mapping lookup in `coordinator.py` with direct iteration over `dev_reg.devices` (HA 2027.9 removal).
  - Passed `suggested_area` as a `DeviceInfo(...)` constructor keyword argument instead of dict-style `dev_info["suggested_area"] = ...` assignment (HA 2027.12 removal).

## [0.7.8] - 2026-12-07

### Fixed
- **Strict Room-Perimeter Doorway Filtering:** `DoorLearner` now strictly requires non-explicit doorways to lie on the room's perimeter (grid border, adjacent to an `Edge` wall, or touching exterior unvisited space) and adds a 4-ray room-enclosure check across walked floor, interior obstacles, and non-border detection zones. Mid-room dropouts, cells beside unwalked sofa/table gaps, interior interference zones (e.g., ceiling fans), and persisted mid-room hits are rejected with score `0`, while perimeter doorways and L-shaped inner walls remain supported.
- **High-Confidence-Only Suspected Door Display:** Suspected doorways and grid heatmap blocks now require high confidence (`>= 75%` and core peak score `>= 10`). `DoorReport.Heatmap` and LumiCore Studio's Door Heatmap overlay only display blocks belonging to high-confidence suggested doorways, with per-cluster fringe trimming so heavily used primary doors no longer hide secondary doorways.
- **Perimeter-Gated Handoff & Endpoint Recording:** Cross-room entry handoff credits now wait for inward walking travel (`earlyTravel >= 1.4` blocks) and project backward to the room perimeter, and fallback endpoint hits only record on perimeter cells.

### Changed
- **Distinct Detection Zone Colors:** Assigned deterministic, high-contrast per-zone colors to detection zones in LumiCore Studio so adjacent zones are easier to distinguish on the 16×20 grid.

## [0.7.5] - 2026-12-04

### Fixed
- **Open-Archway Cross-Room Transits (Bidirectional Handoff):** `finalizeTrack` now checks active tracks in adjacent rooms via `matchCrossRoomExit`, catching fast room-to-room transits (such as Living Room ↔ Kitchen) where the person appears in the next room before the previous room's 2.5s track timeout expires. Occupancy-gated walking entries (`earlyTravel >= 1.4` blocks from a perimeter doorway) now also credit doorway entries and deferred cross-room handoffs instead of being discarded during stream warmup.
- **Ghost-Proof Furniture Discovery:** Stationary dwell now buffers on each track until the target actually walks in or walks away (`maxTravel >= 1.0` block), preventing motionless FP2 phantom targets from creating fake seating furniture. Raised confirmed seating / `dwell_heatmap` display floor to 60s and added walk-through dwell decay (`-3s` per pass) so walkways self-clean.

### Added
- **Clear Furniture Reset (`POST /api/v1/devices/{did}/furniture/reset`):** Added a **Reset** button on the **Detected Furniture** panel in LumiCore Studio to clear stale furniture dwell without losing learned doorways.

## [0.7.1] - 2026-12-04

### Fixed
- **Doorway Preservation & Self-Healing Dwell:** Raised stationary dwell onset from 3s to 12s and seating threshold from 25s to 45s so brief doorway pauses and FP2 exit-lag no longer erase doorway hits or turn real doorways into seating furniture. Walking exits and cross-room handoffs on perimeter cells gently decay stale dwell so previously affected doorways self-heal automatically.
- **Per-Zone Interior Check:** Scoped detection-zone interior filtering to individual zones so doorways sitting on the boundary between two adjacent detection zones stay intact.

### Added
- **CI Version-Sync Enforcement & `make release`:** Added `scripts/check-version.sh`, tag/version verification in GitHub Actions before publishing App images, Docker `VERSION` ldflags injection, and `make release VERSION=X.Y.Z` to bump, commit, tag, and push atomically.

## [0.7.0] - 2026-12-04

### Fixed
- **Zone-Aware Auto-Door Discovery:** `DoorLearner` now tracks detection, edge, interference, and entrance zones, disqualifying strictly interior detection-zone cells (such as the middle of a bed) and late-join occupancy-gated warmup handoff spawns from becoming doorways.
- **Strict Door & Furniture Mutual Exclusion:** Eliminated all overlap between doors (`SuggestedDoors`, `doors.Heatmap`, explicit `Entrance / Exit` zones) and furniture (`Seating`, `Obstacles`, `DwellHeatmap`), removed the `HandoffHits` loophole on high-dwell seating cells, and prevented 3×3 learned-door halos from firing transitions on seating/interior cells.

### Changed
- **Lock-Free Channel State Engine (`internal/stream`):** Refactored `DoorLearner` and `ZoneCorrelator` onto a reusable single-owner channel actor with `atomic.Pointer` snapshots, shared atomic JSON persistence (`internal/persist`), deduplicated 2D driver helpers, and upgraded to Go 1.27.

## [0.6.0] - 2026-12-03

### Added
- **Universal 2D mmWave Presence Support (`local2d` driver):** Auto-discovers any Home Assistant 2D radar sensor with `target_N_x`/`target_N_y` coordinate sensors (Everything Presence Lite, Apollo MTR-1, ESPHome HLK-LD2450, Screek 2A) and supports direct coordinate ingestion over HTTP (`POST /api/v1/devices/{did}/targets`) and WebSocket (`mm`, `cm`, `m`, `grid`).
- **Local 16×20 Virtual Zones:** Non-cloud 2D radar sensors now support full 16×20 zone painting, ignored pet zones, `+ Draw Door`, automatic doorway/furniture discovery, and cross-room portals alongside Aqara FP2s — stored locally with zero cloud dependency.
- **Optional Aqara Cloud Login:** Users with local 2D mmWave sensors can skip Aqara Cloud authentication during setup and run LumiCore 100% locally.
- **Live Door & Room Transition Reporting:** Added native Home Assistant `event` entities (`event.<room>_door_transition` for `door_zone_entered`/`door_zone_exited`/`entered`/`exited` with `direction` and `door_name`, and hub `event.lumicore_room_transition` for `room_transition`/`overlap_started`/`overlap_ended`), `binary_sensor.<room>_in_door_transition`, `binary_sensor.lumicore_in_overlapping_transition`, `lumicore_transition` HA bus events, `GET /api/v1/transitions`, and a live **Transitions** feed in LumiCore Studio.
- **Overlap Double-Count Suppression:** Automatically deduplicates whole-home `Total People Count` and `Multiple People Detected` when two linked or identically named overlapping doorway zones simultaneously detect the same person mid-crossing (enabled by default, toggleable in Options).

## [0.5.0] - 2026-12-03

### Added
- **Automatic Furniture & Room Layout Detection:** Infers seating/rest spots (`Chair / Desk Seat`, `Couch / Seating Area`, `Bed / Large Lounge`) from stationary dwell and large solid obstacles (`Table / Cabinet`, `Large Furniture / Table`) via enclosed-void border flood-fill over walked floor and Edge zones — reusing the bounded 16×20 matrix with zero extra Aqara API calls.
- **Furniture Overlay & 1-Click `+ Zone` in LumiCore Studio:** Toggle **Furniture** on the 16×20 grid to see dwell heatmaps and hatched obstacles, and convert any discovered seating spot into a new FP2 zone with one click.

## [0.4.4] - 2026-12-03

### Added
- **`+ Draw Door` in LumiCore Studio:** Manually paint or edit Entrance/Exit (`regionType: 2`) doorways directly on the 16×20 grid and save them straight to your FP2 with automatic pre-save backups.
- **Active Sitting-Dwell Heatmap Decay:** Stationary dwell actively erodes stray door heatmap hits on cells where you sit too long (every 5s), with per-cell saturation caps (`100` hits / `300s` dwell) and zero decay from inactivity.

## [0.4.3] - 2026-12-03

### Fixed
- **Auto-Door Discovery accuracy overhaul:** Added stationary dwell rejection (excludes desks, beds, and couches), stream-warmup guard (stops occupancy-gated late-join mid-room captures from logging as entries), velocity gating + 0.6s trajectory projection to compensate for FP2 radar lag near doorways, perimeter/edge-zone boosting, and exact vanish-timestamp (`tr.lastAt`) cross-room handoff matching.

## [0.4.2] - 2026-12-03

### Changed
- Enlarged the 16×20 radar grid canvas (`max-width: 760px`, ~84% more cell area) and added an **Expand / Compact** full-width toggle in LumiCore Studio.
- Made LumiCore Studio mobile-first on smaller screens: horizontal swipeable device bar at top, full-width 16×20 grid immediately below, touch-friendly controls, and smooth finger-drag zone painting (`pointermove` + `elementFromPoint`) that preserves normal scrolling when not editing.

## [0.4.1] - 2026-12-03

### Changed
- Restyled **LumiCore Studio** to match Home Assistant's native Light and Dark color schemes (`#fafafa` / `#ffffff` Light, `#111111` / `#1c1c1c` Dark, HA `#03a9f4` accent, Roboto typography), automatically syncing live Home Assistant theme variables inside Ingress with an `Auto / Light / Dark` toggle.
- Added smooth animated target gliding on the 16×20 radar grid: streams throttled ~4–5 Hz in-zone position updates whenever a person moves `≥ 0.15` blocks (zero extra Aqara API calls) and reuses persistent CSS-transitioned target dots instead of jumping between zones.

## [0.4.0] - 2026-12-03

### Added
- **Auto-Door Discovery & Cross-Room Portals:** Learns doorway locations from walking radar tracks (excluding stationary ghosts and ignored pet zones), detects connected rooms via cross-room handoffs, adds a **Door Heatmap** overlay and 1-click **Apply as Entrance/Exit Zone** button in LumiCore Studio, and accelerates room-clear dwell when exiting through a doorway.
- **Pluggable `devices.Learner` Interface:** Optional Go interface allowing any Aqara device driver to implement behavioral or environmental learning with automatic `/api/v1/devices/{did}/learning` API endpoints.
- **HomeKit ↔ Aqara Zone Auto-Correlation:** Empirically correlates local HomeKit occupancy entities with Aqara Cloud zones over time (with manual pinning in Studio) and optionally syncs HomeKit display names when zones are renamed without altering `entity_id`s.
- **Ignored Zones (Pet / Fan Protection):** Mark detection zones (such as `Cat Desk`) as ignored for people counting in LumiCore Studio while keeping local HomeKit sensors active.
- **1-Step Automatic App Updates:** Updating LumiCore in Home Assistant Marketplace automatically updates the background Supervisor App container on startup, and new installs enable `Auto update` by default.

### Fixed
- Persisted registered Aqara devices across App container restarts (`/data/lumicore/devices.json`) and added automatic re-sync in the Home Assistant coordinator on WebSocket reconnect.

## [0.2.0] - 2026-12-03

### Added
- **LumiCore Studio Web UI** via Home Assistant Ingress (`Open Web UI` / sidebar): interactive 16×20 FP2 zone editor, automatic pre-save zone backups, live radar viewer leases, and FP2 settings controls.
- Custom LumiCore brand icons for Home Assistant Marketplace and Supervisor Apps.

### Fixed
- Replaced direct `SUPERVISOR_TOKEN` HTTP calls with Home Assistant's managed `get_supervisor_client(hass)` + `homeassistant.helpers.hassio.is_hassio` to eliminate the Supervisor deprecation warning on HA 2026+.
- Fixed deterministic HTTP header ordering for `Clientid` in `app/view/subscribe`.

## [0.1.0] - 2026-12-03

### Added
- Initial release: zero-dependency pure-Go Aqara platform sidecar, pluggable `devices.Driver` registry with built-in FP2 driver, occupancy-gated cloud streaming + circuit breaker, spatial/temporal multi-person filtering, atomic `0600` session management, multi-arch GHCR container publishing, and dynamic Home Assistant Marketplace integration.

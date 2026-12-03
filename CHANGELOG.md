# Changelog

All notable changes to **LumiCore** are documented in this file.
*(The Home Assistant App changelog is also mirrored in [`lumicore/CHANGELOG.md`](lumicore/CHANGELOG.md) so Home Assistant Supervisor displays release notes directly in the Apps UI.)*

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

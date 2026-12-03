# LumiCore

**Universal 2D mmWave presence intelligence platform for Home Assistant — brings filtered multi-person room counting, interactive 16×20 zone editing, automatic doorway & furniture discovery, and HomeKit/local zone correlation to Aqara FP2 AND any local 2D mmWave radar sensor (Everything Presence Lite, Apollo MTR-1, ESPHome HLK-LD2450, Screek 2A, or custom coordinate feeds).**

---

## How LumiCore Works

LumiCore runs as a tiny, zero-dependency Go container managed automatically alongside Home Assistant, paired with a thin Home Assistant Marketplace integration:

- **Your local sensors stay 100% local:** HomeKit, Matter, and Zigbee remain your instant primary presence sensors. LumiCore augments them with companion entities (`People Count`, `Multiple People`, `Cloud Status`, FP2 tuning controls, zone backups) rather than replacing them.
- **Built-in Web Studio (`Open Web UI` / Sidebar):** Paint and edit FP2 16×20 zones directly in Home Assistant with automatic pre-save backups, watch live radar targets, link zones to HomeKit entities, ignore pet zones, and view learned doorways.
- **Extensible by design:** New Aqara products plug in via Go's `devices.Driver` (and optional `devices.Learner`) interfaces — Home Assistant discovers new models and entities dynamically without Python changes.

---

## Protecting Your Aqara Account from Rate Limits & Cloud Bans

Aqara's cloud API is **not** designed for continuous 24/7 polling or open push sockets on idle rooms. LumiCore enforces multiple safeguards so it stays polite and reliable:

1. **Occupancy-Gated Cloud Streaming (ON by default):**
   LumiCore watches your **local** HomeKit/Matter presence sensors and **only** subscribes to Aqara's live radar push stream (`rid 4.22.700` + 60s heartbeat) while a room is actually occupied — plus a 45-second cooldown after it clears. When a room is empty, LumiCore unsubscribes and closes the cloud socket (`Cloud Status: idle`).
2. **Scoped Viewer Leases in LumiCore Studio:**
   Clicking **Stream Live Radar** in the Web UI acquires a temporary 75-second viewer lease so you can see live dots even in an empty room while editing zones — and automatically releases the lease the moment you switch rooms or close the browser tab.
3. **Automatic Circuit Breaker & Exponential Backoff:**
   If Aqara returns rate-limit errors or repeated transport failures, a circuit breaker pauses cloud requests automatically with jittered exponential backoff instead of hammering the API.
4. **Single-Flight Token Refresh (No Auth Loops):**
   Aqara immediately revokes old tokens on refresh. LumiCore serializes refreshes under a lock, saves session tokens atomically with `0600` permissions, preserves `PhoneId`, retries expired-token code `108` **at most once**, and triggers Home Assistant's native **Reauth** flow if credentials expire.
5. **Graceful `unavailable` Degradation (Bayesian-Safe):**
   If Aqara Cloud is offline or logged out, cloud-dependent sensors transition to **`unavailable`** (never fake `0` or `off`), so Home Assistant's Bayesian helpers and automations safely ignore them and fall back to your local sensors.

---

## Key Features & How to Use Them

### 1. Filtered Multi-Person Counting (Fixing Raw FP2 Ghosts)
Raw FP2 radar often splits one sitting person into two targets or picks up fans, curtains, and pets. LumiCore cleans the stream before publishing `People Count` and `Multiple People`:
- **Zone Masking:** Automatically masks targets inside Aqara **Interference** and **Edge** zones using your FP2's real 16×20 map.
- **Ignored Zones (Pet / Fan Protection):** Mark any detection zone (such as `Cat Desk`) as **Ignore for People Count** in LumiCore Studio. Your local HomeKit sensor for that zone keeps working for pet automations, while LumiCore excludes targets there from `People Count` and `Total People Count`.
- **Spatial Clustering:** Merges split-dot targets closer than `min_separation_blocks` (default `2.0` blocks ≈ 1.0 m) into a single person.
- **Asymmetric Dwell & Door-Aware Fast Exit:** Requires sustained dwell before increasing/decreasing counts to eliminate flicker — and shortens decrease dwell automatically when a person walks out through a known or discovered doorway.

Tune all filter parameters anytime under **Settings → Devices & Services → LumiCore → Configure**.

### 2. LumiCore Studio (16×20 Zone Editor)
Open **Settings → Apps → LumiCore → Open Web UI** (or enable **Show in sidebar**):
- Matches Home Assistant's native **Light and Dark** themes automatically and adapts cleanly to phones & tablets (with touch-drag zone painting and an **Expand** toggle for larger cells).
- Select any FP2 sensor to watch smooth live radar target movement on its 16×20 grid and adjust settings (`Sensitivity`, `Approach Distance`, `AI Person Detection`, `AI Learning`, `Backup Zones`).
- Click any zone (or **+ New Zone**) to click/drag cells to paint or erase. LumiCore automatically saves a timestamped JSON backup before every zone edit or deletion.

### 3. HomeKit ↔ Aqara Zone Auto-Correlation
HomeKit exposes FP2 zones as generic occupancy sensors without Aqara's zone names. LumiCore automatically correlates them over time:
- Every time a local HomeKit zone sensor turns `on` while LumiCore detects a radar target in an Aqara zone, LumiCore scores the match (plus name matching and manual overrides in Studio).
- Once linked, renaming a zone in **LumiCore Studio** can automatically update the correlated HomeKit entity's **display name** in Home Assistant — **without changing its `entity_id`**, so none of your automations break.

### 4. Auto-Door Discovery & Cross-Room Portals
Instead of manually guessing which grid squares line up with a hallway or doorway, LumiCore passively learns doorway locations from your normal walking patterns over time:
- **Velocity-Gated Walks & Lag Projection:** Only tracks where someone is actively walking (`≥ 1.4` blocks of movement in the entry/exit window) are counted — static ghosts and mid-room track drops are ignored. Because FP2 radar and cloud pushes lag by ~0.5–1.0s (about 1–2 blocks at walking speed), LumiCore projects your walking velocity vector forward on exit (`+0.6s`) and backward on entry (`-0.5s`), stopping at Aqara **Edge/Wall** blocks (`regionType: 3`), so hits land on the actual doorway threshold.
- **Occupancy-Warmup Guard:** Because occupancy-gated streaming takes ~2–4s to open when you enter an empty room, tracks born during the first 4 seconds of a new stream are excluded from entry scoring so mid-room late captures never register as doors.
- **Active Sitting-Dwell Decay (Never Decays from Inactivity):** LumiCore persists a compact sparse grid (`1..320` cells in `/data/lumicore/doors.json`) with per-cell saturation caps so it never grows unbounded and never forgets your doors while you're away. Instead, sitting or standing still in a cell actively erodes any accidental door hits on that cell (every 5s of stationary dwell decays hits, and ≥ 25s rejects the cell as a seating/living area).
- **Perimeter Boost & Cross-Room Portals:** Cells on the outer edge of visited space (or bordering Aqara Edge zones) receive a doorway boost. When a walking track vanishes in one FP2 and a new track appears in another room's FP2 within ±10s, LumiCore boosts both cells and labels the connected room (`↔ Kitchen`, etc.).
- **Auto or Manual Door Placement:** You can either let it learn over a day or two (~8+ walks) and click **Apply**, or click **`+ Draw Door`** in LumiCore Studio anytime to paint your doorway directly on the 16×20 map and save it as an Aqara **Entrance/Exit** zone (`regionType: 2`, with an automatic backup first). Confirmed doorways also speed up room-clear dwell when someone walks out through them.

### 5. Automatic Furniture & Room Layout Detection
Using the same bounded 16×20 occupancy matrix (`DwellSeconds` + `VisitedBlocks` in `/data/lumicore/doors.json`, with zero extra API calls), LumiCore passively maps your room's furniture:
- **Seating & Rest Spots (Chairs, Desks, Couches, Beds):** Cells where someone dwells stationary for ≥ 25 seconds are clustered by footprint and dwell time into seating/rest spots. Click **`+ Zone`** on any detected spot in LumiCore Studio to pre-fill those exact cells in the Zone Editor.
- **Solid Obstacles (Tables, Islands, Dressers):** Once ≥ 18 walkable floor cells are mapped, LumiCore runs a border flood-fill to separate empty space outside your walls from enclosed unvisited interior voids — highlighting tables, islands, and large furniture with a hatched overlay when you toggle **Furniture** in Studio.

### 6. Live Door & Room Transition Events + Overlap Double-Count Suppression
Trigger Home Assistant automations the instant someone crosses a doorway or moves between rooms:
- **Single-Door Transitions (`event.<room>_door_transition` & `binary_sensor.<room>_in_door_transition`):** Fires `door_zone_entered`, `door_zone_exited`, `entered`, and `exited` with `direction` (`entering` / `leaving` / `canceled`) and `door_name` whenever someone steps into or through an Entrance/Exit or learned doorway zone.
- **Cross-Room & Overlapping Doorway Transitions (`event.lumicore_room_transition` & `binary_sensor.lumicore_in_overlapping_transition`):** Fires `room_transition`, `overlap_started`, and `overlap_ended` with `from_room`, `to_room`, `from_door`, `to_door`, `handoff_ms`, and `overlap` — plus a `lumicore_transition` Home Assistant bus event for advanced automations.
- **Overlap Double-Count Suppression (enabled by default):** When two adjacent sensors share an overlapping doorway (linked automatically via learned portals or by giving both Entrance/Exit zones the same name), LumiCore subtracts duplicate overlap counts from whole-home `Total People Count` and `Multiple People Detected` so walking through a shared doorway never spikes your house count from 1 to 2. Toggleable anytime in **Integration Options**.

---

## Getting Started in Home Assistant

1. Install **LumiCore** via **Settings → Marketplace** (or **HACS → Integrations**) by adding `https://github.com/charles-d-burton/lumicore` as an Integration repository, then restart Home Assistant.
2. Go to **Settings → Devices & Services → + Add Integration → LumiCore**:
   - Keep **Use the official LumiCore App** checked — Supervisor installs, enables **Start on boot**, **Watchdog**, and **Auto update**, and starts the background container automatically.
   - Sign into your Aqara Cloud account once (your password is sent directly to Aqara Cloud and is never saved in Home Assistant).
3. LumiCore automatically discovers your existing HomeKit/Matter Aqara sensors and creates companion entities.
   - Future Marketplace updates automatically update the background App container on restart; with **Auto update** enabled on the App, Go/UI updates apply automatically in the background.

### Using with Home Assistant's Bayesian Helper
For rock-solid "multiple people home" detection, add `binary_sensor.lumicore_multiple_people_detected` and your per-room `binary_sensor.<room>_lumicore_multiple_people` entities as **State** (`on`) observations inside a Home Assistant **Bayesian** helper (**Settings → Devices & Services → Helpers → Bayesian**). Because they go `unavailable` during cloud outages, the Bayesian helper seamlessly falls back to your local sensors.

---

## Supported Sensors & Extending LumiCore

| Driver | Models / Sources | Cloud Required? | Capabilities & Learning |
|---|---|---|---|
| `local2d` | **Any 2D mmWave sensor** in HA exposing `target_N_x` / `target_N_y` (`mm`, `cm`, `m`, or `grid`): **Everything Presence Lite**, **Apollo MTR-1**, **ESPHome HLK-LD2450**, **Screek 2A**, or custom HTTP/WS (`POST /api/v1/devices/{did}/targets`) | **No (100% Local)** | Filtered `People Count`, `Multiple People`, local 16×20 virtual zones & backups, ignored pet zones, Auto-Door Discovery, Cross-Room Portals, Automatic Furniture & Obstacle Detection |
| `fp2` | **Aqara Presence Sensor FP2** (`PS-S02D`, `PS-S02E`, `PS-T02E`) | Optional (only for FP2) | All of the above + Aqara Cloud settings (`Sensitivity`, `Approach Distance`, `AI Person Detection`, `AI Learning`), HomeKit ↔ Aqara Zone Auto-Correlation |

You can run **local 2D mmWave sensors only** (skip Aqara Cloud during setup), **Aqara FP2s only**, or **both side-by-side** — cross-room doorway portals and whole-home `Total People Count` work seamlessly across mixed sensor brands!

Want to add support for another smart-home sensor or a custom behavioral learner? See [CONTRIBUTING.md](CONTRIBUTING.md) — drivers implement `devices.Driver` and optionally `devices.Learner` in pure Go with zero Python changes required.

---

## Credits & License

- Aqara Cloud authentication, resource IDs (`RID`), 16×20 FP2 zone decoding, and push WebSocket protocol adapted from [`sfortis/fp2-companion`](https://github.com/sfortis/fp2-companion) (MIT License).
- Licensed under the [MIT License](LICENSE).

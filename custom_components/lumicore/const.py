"""Constants for LumiCore."""

from __future__ import annotations

import hashlib

DOMAIN = "lumicore"

PLATFORMS = ["sensor", "binary_sensor", "event", "select", "switch", "button"]

# Fallback models if the daemon isn't reachable during initial scan; normally
# populated dynamically from GET /api/v1/drivers so new Go drivers work with zero Python edits.
DEFAULT_SUPPORTED_MODELS = ("PS-S02D", "PS-S02E", "PS-T02E")

# Home Assistant Supervisor App (Add-on) metadata
ADDON_REPO_URL = "https://github.com/charles-d-burton/lumicore"
ADDON_SHORT_SLUG = "lumicore"
ADDON_REPO_HASH = hashlib.sha1(ADDON_REPO_URL.lower().encode()).hexdigest()[:8]
ADDON_SLUG = f"{ADDON_REPO_HASH}_{ADDON_SHORT_SLUG}"
ADDON_PORT = 8765

CONF_USE_ADDON = "use_addon"
CONF_ADDON_SLUG = "addon_slug"
CONF_DAEMON_URL = "daemon_url"
CONF_API_TOKEN = "api_token"
CONF_ACCOUNT = "account"
CONF_PASSWORD = "password"
CONF_COUNTRY = "country"

OPT_OCCUPANCY_GATED = "occupancy_gated"
OPT_OVERLAP_DEDUP = "overlap_dedup"
OPT_MIN_SEPARATION = "min_separation_blocks"
OPT_DWELL_INCREASE = "dwell_increase_sec"
OPT_DWELL_DECREASE = "dwell_decrease_sec"
OPT_STALE_TIMEOUT = "stale_timeout_sec"
OPT_AUTO_SYNC_ZONE_NAMES = "auto_sync_zone_names"

EVENT_TRANSITION = "lumicore_transition"

DEFAULT_DAEMON_URL = f"http://{ADDON_SLUG.replace('_', '-')}:{ADDON_PORT}"
DEFAULT_COUNTRY = "US"

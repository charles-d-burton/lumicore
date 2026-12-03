"""Constants for LumiCore."""

from __future__ import annotations

DOMAIN = "lumicore"

PLATFORMS = ["sensor", "binary_sensor", "select", "switch", "button"]

# Fallback models if the daemon isn't reachable during initial scan; normally
# populated dynamically from GET /api/v1/drivers so new Go drivers work with zero Python edits.
DEFAULT_SUPPORTED_MODELS = ("PS-S02D", "PS-S02E", "PS-T02E")

CONF_DAEMON_URL = "daemon_url"
CONF_API_TOKEN = "api_token"
CONF_ACCOUNT = "account"
CONF_PASSWORD = "password"
CONF_COUNTRY = "country"

OPT_OCCUPANCY_GATED = "occupancy_gated"
OPT_MIN_SEPARATION = "min_separation_blocks"
OPT_DWELL_INCREASE = "dwell_increase_sec"
OPT_DWELL_DECREASE = "dwell_decrease_sec"
OPT_STALE_TIMEOUT = "stale_timeout_sec"

DEFAULT_DAEMON_URL = "http://local-lumicore:8765"
DEFAULT_COUNTRY = "US"

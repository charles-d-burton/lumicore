"""Config, Reauth, and Options flow for LumiCore."""

from __future__ import annotations

import logging
from typing import Any

import aiohttp
import voluptuous as vol

from homeassistant import config_entries
from homeassistant.core import callback
from homeassistant.data_entry_flow import FlowResult
from homeassistant.helpers.aiohttp_client import async_get_clientsession
from homeassistant.helpers.selector import (
    BooleanSelector,
    NumberSelector,
    NumberSelectorConfig,
    NumberSelectorMode,
    SelectSelector,
    SelectSelectorConfig,
    SelectSelectorMode,
    TextSelector,
    TextSelectorConfig,
    TextSelectorType,
)

from .const import (
    CONF_ACCOUNT,
    CONF_API_TOKEN,
    CONF_COUNTRY,
    CONF_DAEMON_URL,
    CONF_PASSWORD,
    DEFAULT_COUNTRY,
    DEFAULT_DAEMON_URL,
    DOMAIN,
    OPT_DWELL_DECREASE,
    OPT_DWELL_INCREASE,
    OPT_MIN_SEPARATION,
    OPT_OCCUPANCY_GATED,
    OPT_STALE_TIMEOUT,
)

_LOGGER = logging.getLogger(__name__)

COUNTRIES = [
    "US",
    "CA",
    "GB",
    "DE",
    "FR",
    "NL",
    "ES",
    "IT",
    "SE",
    "AU",
    "JP",
    "KR",
    "SG",
    "CN",
    "RU",
    "OTHER",
]


async def _daemon_request(
    session: aiohttp.ClientSession,
    base_url: str,
    api_token: str,
    method: str,
    path: str,
    payload: dict[str, Any] | None = None,
) -> tuple[int, dict[str, Any]]:
    url = base_url.rstrip("/") + path
    headers = {"Authorization": f"Bearer {api_token}"} if api_token else {}
    async with session.request(
        method,
        url,
        json=payload,
        headers=headers,
        timeout=aiohttp.ClientTimeout(total=15),
    ) as resp:
        data = await resp.json(content_type=None)
        return resp.status, data if isinstance(data, dict) else {}


class LumiCoreConfigFlow(config_entries.ConfigFlow, domain=DOMAIN):
    """Handle a config flow for LumiCore."""

    VERSION = 1

    def __init__(self) -> None:
        self._daemon_url: str = DEFAULT_DAEMON_URL
        self._api_token: str = ""
        self._reauth_entry: config_entries.ConfigEntry | None = None

    async def async_step_user(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        errors: dict[str, str] = {}
        if user_input is not None:
            self._daemon_url = str(user_input[CONF_DAEMON_URL]).strip().rstrip("/")
            self._api_token = str(user_input.get(CONF_API_TOKEN) or "").strip()
            session = async_get_clientsession(self.hass)
            try:
                status, _ = await _daemon_request(
                    session, self._daemon_url, self._api_token, "GET", "/api/v1/health"
                )
                if status != 200:
                    errors["base"] = "cannot_connect"
                else:
                    auth_status, auth_data = await _daemon_request(
                        session,
                        self._daemon_url,
                        self._api_token,
                        "GET",
                        "/api/v1/auth/status",
                    )
                    if auth_status == 401:
                        errors["base"] = "invalid_token"
                    elif auth_status != 200:
                        errors["base"] = "cannot_connect"
                    else:
                        await self.async_set_unique_id(self._daemon_url)
                        self._abort_if_unique_id_configured()
                        if auth_data.get("signed_in"):
                            return self._create_entry()
                        return await self.async_step_aqara_login()
            except (aiohttp.ClientError, TimeoutError):
                errors["base"] = "cannot_connect"
            except Exception:  # noqa: BLE001
                _LOGGER.exception("Unexpected error connecting to LumiCore daemon")
                errors["base"] = "unknown"

        schema = vol.Schema(
            {
                vol.Required(CONF_DAEMON_URL, default=self._daemon_url): TextSelector(
                    TextSelectorConfig(type=TextSelectorType.URL)
                ),
                vol.Optional(CONF_API_TOKEN, default=self._api_token): TextSelector(
                    TextSelectorConfig(type=TextSelectorType.PASSWORD)
                ),
            }
        )
        return self.async_show_form(step_id="user", data_schema=schema, errors=errors)

    async def async_step_aqara_login(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Sign into Aqara Cloud via the LumiCore daemon (credentials are NOT stored in HA)."""
        errors: dict[str, str] = {}
        if user_input is not None:
            account = str(user_input.get(CONF_ACCOUNT) or "").strip()
            password = str(user_input.get(CONF_PASSWORD) or "")
            country = str(user_input.get(CONF_COUNTRY) or DEFAULT_COUNTRY).strip().upper()
            session = async_get_clientsession(self.hass)
            try:
                status, data = await _daemon_request(
                    session,
                    self._daemon_url,
                    self._api_token,
                    "POST",
                    "/api/v1/auth/login",
                    {"account": account, "password": password, "country": country},
                )
                if status == 200 and data.get("signed_in"):
                    if self._reauth_entry is not None:
                        await self.hass.config_entries.async_reload(
                            self._reauth_entry.entry_id
                        )
                        return self.async_abort(reason="reauth_successful")
                    return self._create_entry()
                if status == 401:
                    errors["base"] = "invalid_auth"
                else:
                    errors["base"] = "cannot_connect"
            except (aiohttp.ClientError, TimeoutError):
                errors["base"] = "cannot_connect"
            except Exception:  # noqa: BLE001
                _LOGGER.exception("Unexpected error during Aqara Cloud sign-in")
                errors["base"] = "unknown"

        schema = vol.Schema(
            {
                vol.Required(CONF_ACCOUNT): TextSelector(
                    TextSelectorConfig(type=TextSelectorType.EMAIL)
                ),
                vol.Required(CONF_PASSWORD): TextSelector(
                    TextSelectorConfig(type=TextSelectorType.PASSWORD)
                ),
                vol.Required(CONF_COUNTRY, default=DEFAULT_COUNTRY): SelectSelector(
                    SelectSelectorConfig(
                        options=COUNTRIES, mode=SelectSelectorMode.DROPDOWN
                    )
                ),
            }
        )
        return self.async_show_form(
            step_id="aqara_login", data_schema=schema, errors=errors
        )

    async def async_step_reauth(
        self, entry_data: dict[str, Any]
    ) -> FlowResult:
        """Handle reauthentication when the Aqara Cloud session expires."""
        self._reauth_entry = self.hass.config_entries.async_get_entry(
            self.context["entry_id"]
        )
        self._daemon_url = str(entry_data.get(CONF_DAEMON_URL) or DEFAULT_DAEMON_URL)
        self._api_token = str(entry_data.get(CONF_API_TOKEN) or "")
        return await self.async_step_aqara_login()

    def _create_entry(self) -> FlowResult:
        return self.async_create_entry(
            title=f"LumiCore ({self._daemon_url})",
            data={
                CONF_DAEMON_URL: self._daemon_url,
                CONF_API_TOKEN: self._api_token,
            },
            options={
                OPT_OCCUPANCY_GATED: True,
                OPT_MIN_SEPARATION: 2.0,
                OPT_DWELL_INCREASE: 3,
                OPT_DWELL_DECREASE: 8,
                OPT_STALE_TIMEOUT: 15,
            },
        )

    @staticmethod
    @callback
    def async_get_options_flow(
        config_entry: config_entries.ConfigEntry,
    ) -> LumiCoreOptionsFlow:
        return LumiCoreOptionsFlow(config_entry)


class LumiCoreOptionsFlow(config_entries.OptionsFlow):
    """Configure occupancy gating and multi-person spatial/temporal filter tuning."""

    def __init__(self, config_entry: config_entries.ConfigEntry) -> None:
        self._config_entry = config_entry

    async def async_step_init(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        if user_input is not None:
            return self.async_create_entry(title="", data=user_input)

        opts = self._config_entry.options
        schema = vol.Schema(
            {
                vol.Required(
                    OPT_OCCUPANCY_GATED,
                    default=opts.get(OPT_OCCUPANCY_GATED, True),
                ): BooleanSelector(),
                vol.Required(
                    OPT_MIN_SEPARATION,
                    default=opts.get(OPT_MIN_SEPARATION, 2.0),
                ): NumberSelector(
                    NumberSelectorConfig(
                        min=0.5, max=6.0, step=0.25, mode=NumberSelectorMode.BOX
                    )
                ),
                vol.Required(
                    OPT_DWELL_INCREASE,
                    default=opts.get(OPT_DWELL_INCREASE, 3),
                ): NumberSelector(
                    NumberSelectorConfig(
                        min=0, max=30, step=1, mode=NumberSelectorMode.BOX
                    )
                ),
                vol.Required(
                    OPT_DWELL_DECREASE,
                    default=opts.get(OPT_DWELL_DECREASE, 8),
                ): NumberSelector(
                    NumberSelectorConfig(
                        min=0, max=60, step=1, mode=NumberSelectorMode.BOX
                    )
                ),
                vol.Required(
                    OPT_STALE_TIMEOUT,
                    default=opts.get(OPT_STALE_TIMEOUT, 15),
                ): NumberSelector(
                    NumberSelectorConfig(
                        min=5, max=120, step=1, mode=NumberSelectorMode.BOX
                    )
                ),
            }
        )
        return self.async_show_form(step_id="init", data_schema=schema)

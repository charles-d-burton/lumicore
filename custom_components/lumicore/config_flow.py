"""Config, Supervisor App auto-install, Reauth, and Options flow for LumiCore."""

from __future__ import annotations

import asyncio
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
    CONF_ADDON_SLUG,
    CONF_API_TOKEN,
    CONF_COUNTRY,
    CONF_DAEMON_URL,
    CONF_PASSWORD,
    CONF_USE_ADDON,
    DEFAULT_COUNTRY,
    DEFAULT_DAEMON_URL,
    DOMAIN,
    OPT_AUTO_SYNC_ZONE_NAMES,
    OPT_DWELL_DECREASE,
    OPT_DWELL_INCREASE,
    OPT_MIN_SEPARATION,
    OPT_OCCUPANCY_GATED,
    OPT_OVERLAP_DEDUP,
    OPT_STALE_TIMEOUT,
)
from .supervisor import (
    LumiCoreSupervisorError,
    async_install_and_start_addon,
    is_supervisor_available,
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
    """Handle a config flow for LumiCore (with Supervisor App auto-install on HAOS)."""

    VERSION = 1

    def __init__(self) -> None:
        self._use_addon: bool = False
        self._addon_slug: str = ""
        self._daemon_url: str = DEFAULT_DAEMON_URL
        self._api_token: str = ""
        self._reauth_entry: config_entries.ConfigEntry | None = None
        self._install_task: asyncio.Task[None] | None = None
        self._install_error: str | None = None

    async def async_step_user(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Choose automatic Supervisor App container management on HAOS, or external daemon URL."""
        if not is_supervisor_available(self.hass):
            return await self.async_step_manual()

        if user_input is not None:
            self._use_addon = bool(user_input.get(CONF_USE_ADDON, True))
            if self._use_addon:
                return await self.async_step_install_addon()
            return await self.async_step_manual()

        schema = vol.Schema(
            {
                vol.Required(CONF_USE_ADDON, default=True): BooleanSelector(),
            }
        )
        return self.async_show_form(step_id="user", data_schema=schema)

    async def async_step_install_addon(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Install and start the LumiCore App container via Home Assistant Supervisor."""
        if self._install_task is None:
            self._install_error = None
            self._install_task = self.hass.async_create_task(self._async_run_install())

        if not self._install_task.done():
            return self.async_show_progress(
                step_id="install_addon",
                progress_action="install_addon",
                progress_task=self._install_task,
            )

        self._install_task = None
        if self._install_error:
            return self.async_show_progress_done(next_step_id="install_failed")
        return self.async_show_progress_done(next_step_id="post_install")

    async def _async_run_install(self) -> None:
        try:
            status = await async_install_and_start_addon(self.hass)
            self._addon_slug = status.slug
            self._daemon_url = status.url
            self._api_token = ""
        except LumiCoreSupervisorError as err:
            _LOGGER.error("LumiCore App install/start failed: %s", err)
            self._install_error = "addon_install_failed"
        except Exception:  # noqa: BLE001
            _LOGGER.exception("Unexpected error installing LumiCore App")
            self._install_error = "addon_install_failed"

    async def async_step_install_failed(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Abort cleanly if Supervisor could not install/start the LumiCore App."""
        return self.async_abort(reason=self._install_error or "addon_install_failed")

    async def async_step_post_install(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Verify health/auth status on the newly started Supervisor App and proceed to Aqara login."""
        await self.async_set_unique_id(self._addon_slug or self._daemon_url)
        self._abort_if_unique_id_configured()

        session = async_get_clientsession(self.hass)
        try:
            auth_status, auth_data = await _daemon_request(
                session, self._daemon_url, self._api_token, "GET", "/api/v1/auth/status"
            )
            if auth_status == 200 and auth_data.get("signed_in"):
                return self._create_entry()
        except (aiohttp.ClientError, TimeoutError):
            return self.async_abort(reason="addon_start_failed")

        return await self.async_step_aqara_login()

    async def async_step_manual(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Connect to an externally hosted LumiCore Docker container or binary."""
        errors: dict[str, str] = {}
        if user_input is not None:
            self._use_addon = False
            self._addon_slug = ""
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
        return self.async_show_form(
            step_id="manual", data_schema=schema, errors=errors
        )

    async def async_step_aqara_login(
        self, user_input: dict[str, Any] | None = None
    ) -> FlowResult:
        """Sign into Aqara Cloud via LumiCore, or skip if using local 2D mmWave sensors only."""
        errors: dict[str, str] = {}
        if user_input is not None:
            if user_input.get("skip_aqara") and self._reauth_entry is None:
                return self._create_entry()
            account = str(user_input.get(CONF_ACCOUNT) or "").strip()
            password = str(user_input.get(CONF_PASSWORD) or "")
            country = str(user_input.get(CONF_COUNTRY) or DEFAULT_COUNTRY).strip().upper()
            if not account or not password:
                errors["base"] = "invalid_auth"
            else:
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

        fields: dict[Any, Any] = {
            vol.Optional(CONF_ACCOUNT, default=""): TextSelector(
                TextSelectorConfig(type=TextSelectorType.EMAIL)
            ),
            vol.Optional(CONF_PASSWORD, default=""): TextSelector(
                TextSelectorConfig(type=TextSelectorType.PASSWORD)
            ),
            vol.Required(CONF_COUNTRY, default=DEFAULT_COUNTRY): SelectSelector(
                SelectSelectorConfig(
                    options=COUNTRIES, mode=SelectSelectorMode.DROPDOWN
                )
            ),
        }
        if self._reauth_entry is None:
            fields[vol.Optional("skip_aqara", default=False)] = BooleanSelector()
        schema = vol.Schema(fields)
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
        self._use_addon = bool(entry_data.get(CONF_USE_ADDON, False))
        self._addon_slug = str(entry_data.get(CONF_ADDON_SLUG) or "")
        self._daemon_url = str(entry_data.get(CONF_DAEMON_URL) or DEFAULT_DAEMON_URL)
        self._api_token = str(entry_data.get(CONF_API_TOKEN) or "")
        return await self.async_step_aqara_login()

    def _create_entry(self) -> FlowResult:
        title = "LumiCore" if self._use_addon else f"LumiCore ({self._daemon_url})"
        return self.async_create_entry(
            title=title,
            data={
                CONF_USE_ADDON: self._use_addon,
                CONF_ADDON_SLUG: self._addon_slug,
                CONF_DAEMON_URL: self._daemon_url,
                CONF_API_TOKEN: self._api_token,
            },
            options={
                OPT_OCCUPANCY_GATED: True,
                OPT_MIN_SEPARATION: 2.0,
                OPT_DWELL_INCREASE: 3,
                OPT_DWELL_DECREASE: 8,
                OPT_STALE_TIMEOUT: 15,
                OPT_AUTO_SYNC_ZONE_NAMES: True,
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
                    OPT_OVERLAP_DEDUP,
                    default=opts.get(OPT_OVERLAP_DEDUP, True),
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
                vol.Required(
                    OPT_AUTO_SYNC_ZONE_NAMES,
                    default=opts.get(OPT_AUTO_SYNC_ZONE_NAMES, True),
                ): BooleanSelector(),
            }
        )
        return self.async_show_form(step_id="init", data_schema=schema)

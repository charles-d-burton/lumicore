"""LumiCore Home Assistant Marketplace integration."""

from __future__ import annotations

import logging

from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import ConfigEntryNotReady

from .const import CONF_ADDON_SLUG, CONF_DAEMON_URL, CONF_USE_ADDON, DOMAIN, PLATFORMS
from .coordinator import LumiCoreCoordinator
from .supervisor import LumiCoreSupervisorError, async_ensure_addon_running

_LOGGER = logging.getLogger(__name__)


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    """Set up LumiCore from a config entry, auto-starting the Supervisor App if managed."""
    if entry.data.get(CONF_USE_ADDON):
        try:
            status = await async_ensure_addon_running(
                hass, entry.data.get(CONF_ADDON_SLUG)
            )
            if status.url != entry.data.get(CONF_DAEMON_URL):
                hass.config_entries.async_update_entry(
                    entry,
                    data={
                        **entry.data,
                        CONF_ADDON_SLUG: status.slug,
                        CONF_DAEMON_URL: status.url,
                    },
                )
        except LumiCoreSupervisorError as err:
            raise ConfigEntryNotReady(str(err)) from err

    coordinator = LumiCoreCoordinator(hass, entry)
    hass.data.setdefault(DOMAIN, {})[entry.entry_id] = coordinator

    await coordinator.async_start()
    entry.async_on_unload(entry.add_update_listener(_async_options_updated))
    await hass.config_entries.async_forward_entry_setups(entry, PLATFORMS)
    return True


async def _async_options_updated(hass: HomeAssistant, entry: ConfigEntry) -> None:
    """Push updated filter/gating options live to the LumiCore Go daemon."""
    coordinator: LumiCoreCoordinator = hass.data[DOMAIN][entry.entry_id]
    await coordinator.async_sync_options()


async def async_unload_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    """Unload a LumiCore config entry."""
    unload_ok = await hass.config_entries.async_unload_platforms(entry, PLATFORMS)
    if unload_ok:
        coordinator: LumiCoreCoordinator = hass.data[DOMAIN].pop(entry.entry_id)
        await coordinator.async_stop()
    return unload_ok

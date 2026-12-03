"""Select platform for LumiCore dynamic driver configuration controls."""

from __future__ import annotations

from typing import Any

from homeassistant.components.select import SelectEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.dispatcher import async_dispatcher_connect
from homeassistant.helpers.entity_platform import AddEntitiesCallback

from .const import DOMAIN
from .coordinator import LumiCoreCoordinator, signal_devices_changed
from .entity import LumiCoreDeviceEntity


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    coordinator: LumiCoreCoordinator = hass.data[DOMAIN][entry.entry_id]
    known: set[tuple[str, str]] = set()

    @callback
    def _sync_devices() -> None:
        new_entities: list[SelectEntity] = []
        for did, dev in coordinator.hub.get("devices", {}).items():
            driver_name = str(dev.get("meta", {}).get("driver") or "")
            driver = coordinator.driver_info(driver_name)
            for spec in driver.get("entities", []):
                if spec.get("platform") != "select":
                    continue
                pair = (did, str(spec["key"]))
                if pair in known:
                    continue
                known.add(pair)
                new_entities.append(LumiCoreDriverSelect(coordinator, did, spec))
        if new_entities:
            async_add_entities(new_entities)

    _sync_devices()
    entry.async_on_unload(
        async_dispatcher_connect(
            hass, signal_devices_changed(entry.entry_id), _sync_devices
        )
    )


class LumiCoreDriverSelect(LumiCoreDeviceEntity, SelectEntity):
    """Dynamic select entity backed by a Go driver command."""

    def __init__(
        self, coordinator: LumiCoreCoordinator, did: str, spec: dict[str, Any]
    ) -> None:
        super().__init__(coordinator, did, spec)
        self._attr_options = [str(o) for o in spec.get("options", [])]
        self._command = str(spec.get("command") or "")

    @property
    def current_option(self) -> str | None:
        val = self._raw_value
        if val is None:
            return None
        s = str(val)
        return s if s in self._attr_options else None

    async def async_select_option(self, option: str) -> None:
        if not self._command:
            return
        await self.coordinator.async_send_command(
            self._did, self._command, {"option": option}
        )

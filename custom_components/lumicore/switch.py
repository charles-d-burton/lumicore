"""Switch platform for LumiCore (hub occupancy gating + dynamic driver switches)."""

from __future__ import annotations

from typing import Any

from homeassistant.components.switch import SwitchEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import EntityCategory
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.dispatcher import async_dispatcher_connect
from homeassistant.helpers.entity_platform import AddEntitiesCallback

from .const import DOMAIN
from .coordinator import LumiCoreCoordinator, signal_devices_changed
from .entity import LumiCoreDeviceEntity, LumiCoreHubEntity


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    coordinator: LumiCoreCoordinator = hass.data[DOMAIN][entry.entry_id]
    known: set[tuple[str, str]] = set()

    async_add_entities([LumiCoreOccupancyGatedSwitch(coordinator)])

    @callback
    def _sync_devices() -> None:
        new_entities: list[SwitchEntity] = []
        for did, dev in coordinator.hub.get("devices", {}).items():
            driver_name = str(dev.get("meta", {}).get("driver") or "")
            driver = coordinator.driver_info(driver_name)
            for spec in driver.get("entities", []):
                if spec.get("platform") != "switch":
                    continue
                pair = (did, str(spec["key"]))
                if pair in known:
                    continue
                known.add(pair)
                new_entities.append(LumiCoreDriverSwitch(coordinator, did, spec))
        if new_entities:
            async_add_entities(new_entities)

    _sync_devices()
    entry.async_on_unload(
        async_dispatcher_connect(
            hass, signal_devices_changed(entry.entry_id), _sync_devices
        )
    )


class LumiCoreOccupancyGatedSwitch(LumiCoreHubEntity, SwitchEntity):
    """Toggle occupancy-gated cloud streaming (recommended ON to avoid Aqara rate limits)."""

    _attr_entity_category = EntityCategory.CONFIG
    _attr_icon = "mdi:cloud-lock"

    def __init__(self, coordinator: LumiCoreCoordinator) -> None:
        super().__init__(
            coordinator, "occupancy_gated", "Occupancy-Gated Cloud Streaming"
        )

    @property
    def is_on(self) -> bool:
        return bool(self.coordinator.hub.get("occupancy_gated", True))

    async def async_turn_on(self, **kwargs: Any) -> None:
        await self.coordinator.async_request(
            "POST", "/api/v1/config", {"occupancy_gated": True}
        )

    async def async_turn_off(self, **kwargs: Any) -> None:
        await self.coordinator.async_request(
            "POST", "/api/v1/config", {"occupancy_gated": False}
        )


class LumiCoreDriverSwitch(LumiCoreDeviceEntity, SwitchEntity):
    """Dynamic switch entity backed by a Go driver command."""

    def __init__(
        self, coordinator: LumiCoreCoordinator, did: str, spec: dict[str, Any]
    ) -> None:
        super().__init__(coordinator, did, spec)
        self._command = str(spec.get("command") or "")

    @property
    def is_on(self) -> bool | None:
        val = self._raw_value
        return None if val is None else bool(val)

    async def async_turn_on(self, **kwargs: Any) -> None:
        if self._command:
            await self.coordinator.async_send_command(
                self._did, self._command, {"value": True}
            )

    async def async_turn_off(self, **kwargs: Any) -> None:
        if self._command:
            await self.coordinator.async_send_command(
                self._did, self._command, {"value": False}
            )

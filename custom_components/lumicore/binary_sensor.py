"""Binary sensor platform for LumiCore (hub multi-person + dynamic driver binary sensors)."""

from __future__ import annotations

from typing import Any

from homeassistant.components.binary_sensor import (
    BinarySensorDeviceClass,
    BinarySensorEntity,
)
from homeassistant.config_entries import ConfigEntry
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

    async_add_entities([LumiCoreMultiplePeopleBinarySensor(coordinator)])

    @callback
    def _sync_devices() -> None:
        new_entities: list[BinarySensorEntity] = []
        for did, dev in coordinator.hub.get("devices", {}).items():
            driver_name = str(dev.get("meta", {}).get("driver") or "")
            driver = coordinator.driver_info(driver_name)
            for spec in driver.get("entities", []):
                if spec.get("platform") != "binary_sensor":
                    continue
                pair = (did, str(spec["key"]))
                if pair in known:
                    continue
                known.add(pair)
                new_entities.append(LumiCoreDriverBinarySensor(coordinator, did, spec))
        if new_entities:
            async_add_entities(new_entities)

    _sync_devices()
    entry.async_on_unload(
        async_dispatcher_connect(
            hass, signal_devices_changed(entry.entry_id), _sync_devices
        )
    )


class LumiCoreMultiplePeopleBinarySensor(LumiCoreHubEntity, BinarySensorEntity):
    """Whole-home multi-person indicator; goes unavailable on cloud loss so Bayesian helpers ignore safely."""

    _attr_device_class = BinarySensorDeviceClass.OCCUPANCY
    _attr_icon = "mdi:account-group"

    def __init__(self, coordinator: LumiCoreCoordinator) -> None:
        super().__init__(coordinator, "multiple_people", "Multiple People Detected")

    @property
    def available(self) -> bool:
        return self.coordinator.connected and bool(
            self.coordinator.hub.get("session", {}).get("signed_in", False)
        )

    @property
    def is_on(self) -> bool:
        return bool(self.coordinator.hub.get("multiple_people", False))


class LumiCoreDriverBinarySensor(LumiCoreDeviceEntity, BinarySensorEntity):
    """Dynamic binary sensor instantiated from a Go driver EntitySpec."""

    def __init__(
        self, coordinator: LumiCoreCoordinator, did: str, spec: dict[str, Any]
    ) -> None:
        super().__init__(coordinator, did, spec)
        dc = str(spec.get("device_class") or "").lower()
        if dc:
            try:
                self._attr_device_class = BinarySensorDeviceClass(dc)
            except ValueError:
                pass

    @property
    def is_on(self) -> bool | None:
        val = self._raw_value
        return None if val is None else bool(val)

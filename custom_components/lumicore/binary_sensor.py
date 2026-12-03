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

    async_add_entities(
        [
            LumiCoreMultiplePeopleBinarySensor(coordinator),
            LumiCoreOverlapTransitionBinarySensor(coordinator),
        ]
    )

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
        if not self.coordinator.connected:
            return False
        if self.coordinator.hub.get("session", {}).get("signed_in", False):
            return True
        return any(
            bool(dev.get("tracking", {}).get("available", False))
            for dev in self.coordinator.hub.get("devices", {}).values()
        )

    @property
    def is_on(self) -> bool:
        return bool(self.coordinator.hub.get("multiple_people", False))

    @property
    def extra_state_attributes(self) -> dict[str, Any]:
        return {
            "total_people_count": int(self.coordinator.hub.get("total_people_count", 0)),
            "overlap_dedup_count": int(self.coordinator.hub.get("overlap_dedup_count", 0)),
            "active_overlaps": self.coordinator.hub.get("active_overlaps") or [],
        }


class LumiCoreOverlapTransitionBinarySensor(LumiCoreHubEntity, BinarySensorEntity):
    """True while someone is simultaneously inside overlapping transition zones of two rooms."""

    _attr_device_class = BinarySensorDeviceClass.MOTION
    _attr_icon = "mdi:transit-connection-variant"

    def __init__(self, coordinator: LumiCoreCoordinator) -> None:
        super().__init__(coordinator, "overlap_transition", "In Overlapping Transition")

    @property
    def is_on(self) -> bool:
        return bool(self.coordinator.hub.get("active_overlaps"))

    @property
    def extra_state_attributes(self) -> dict[str, Any]:
        return {
            "active_overlaps": self.coordinator.hub.get("active_overlaps") or [],
            "overlap_dedup": bool(self.coordinator.hub.get("overlap_dedup", True)),
            "overlap_dedup_count": int(self.coordinator.hub.get("overlap_dedup_count", 0)),
        }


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

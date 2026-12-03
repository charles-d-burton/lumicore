"""Sensor platform for LumiCore (hub aggregates + dynamic driver sensors)."""

from __future__ import annotations

from typing import Any

from homeassistant.components.sensor import (
    SensorDeviceClass,
    SensorEntity,
    SensorStateClass,
)
from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.dispatcher import async_dispatcher_connect
from homeassistant.helpers.entity_platform import AddEntitiesCallback

from .const import DOMAIN
from .coordinator import LumiCoreCoordinator, signal_devices_changed
from .entity import LumiCoreDeviceEntity, LumiCoreHubEntity

_STATE_CLASSES = {
    "measurement": SensorStateClass.MEASUREMENT,
    "total": SensorStateClass.TOTAL,
    "total_increasing": SensorStateClass.TOTAL_INCREASING,
}


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    coordinator: LumiCoreCoordinator = hass.data[DOMAIN][entry.entry_id]
    known: set[tuple[str, str]] = set()

    async_add_entities([LumiCoreTotalPeopleSensor(coordinator)])

    @callback
    def _sync_devices() -> None:
        new_entities: list[SensorEntity] = []
        for did, dev in coordinator.hub.get("devices", {}).items():
            driver_name = str(dev.get("meta", {}).get("driver") or "")
            driver = coordinator.driver_info(driver_name)
            for spec in driver.get("entities", []):
                if spec.get("platform") != "sensor":
                    continue
                pair = (did, str(spec["key"]))
                if pair in known:
                    continue
                known.add(pair)
                new_entities.append(LumiCoreDriverSensor(coordinator, did, spec))
        if new_entities:
            async_add_entities(new_entities)

    _sync_devices()
    entry.async_on_unload(
        async_dispatcher_connect(
            hass, signal_devices_changed(entry.entry_id), _sync_devices
        )
    )


class LumiCoreTotalPeopleSensor(LumiCoreHubEntity, SensorEntity):
    """Aggregate people count across all LumiCore live-tracking rooms."""

    _attr_state_class = SensorStateClass.MEASUREMENT
    _attr_icon = "mdi:home-account"

    def __init__(self, coordinator: LumiCoreCoordinator) -> None:
        super().__init__(coordinator, "total_people_count", "Total People Count")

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
    def native_value(self) -> int:
        return int(self.coordinator.hub.get("total_people_count", 0))

    @property
    def extra_state_attributes(self) -> dict[str, Any]:
        rooms: dict[str, int] = {}
        for dev in self.coordinator.hub.get("devices", {}).values():
            meta = dev.get("meta", {})
            tracking = dev.get("tracking", {})
            if tracking.get("available"):
                rooms[str(meta.get("name") or meta.get("did"))] = int(
                    tracking.get("people_count", 0)
                )
        return {
            "rooms": rooms,
            "overlap_dedup": bool(self.coordinator.hub.get("overlap_dedup", True)),
            "overlap_dedup_count": int(self.coordinator.hub.get("overlap_dedup_count", 0)),
            "active_overlaps": self.coordinator.hub.get("active_overlaps") or [],
            "signed_in": bool(
                self.coordinator.hub.get("session", {}).get("signed_in", False)
            ),
            "drivers": [
                d.get("name") for d in self.coordinator.hub.get("drivers", [])
            ],
        }


class LumiCoreDriverSensor(LumiCoreDeviceEntity, SensorEntity):
    """Dynamic sensor entity instantiated from a Go driver EntitySpec."""

    def __init__(
        self, coordinator: LumiCoreCoordinator, did: str, spec: dict[str, Any]
    ) -> None:
        super().__init__(coordinator, did, spec)
        sc = _STATE_CLASSES.get(str(spec.get("state_class") or "").lower())
        if sc is not None:
            self._attr_state_class = sc
        dc = str(spec.get("device_class") or "").lower()
        if dc:
            try:
                self._attr_device_class = SensorDeviceClass(dc)
            except ValueError:
                pass

    @property
    def native_value(self) -> Any:
        return self._raw_value

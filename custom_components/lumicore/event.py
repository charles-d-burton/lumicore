"""Event platform for LumiCore (per-room doorway transitions + hub cross-room transitions)."""

from __future__ import annotations

from typing import Any

from homeassistant.components.event import EventEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.dispatcher import async_dispatcher_connect
from homeassistant.helpers.entity_platform import AddEntitiesCallback

from .const import DOMAIN
from .coordinator import (
    LumiCoreCoordinator,
    signal_devices_changed,
    signal_transition,
)
from .entity import LumiCoreBaseEntity, LumiCoreHubEntity

DOOR_EVENT_TYPES = [
    "door_zone_entered",
    "door_zone_exited",
    "entered",
    "exited",
]

ROOM_EVENT_TYPES = [
    "room_transition",
    "overlap_started",
    "overlap_ended",
]


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    coordinator: LumiCoreCoordinator = hass.data[DOMAIN][entry.entry_id]
    known_dids: set[str] = set()

    async_add_entities([LumiCoreRoomTransitionEvent(coordinator)])

    @callback
    def _sync_devices() -> None:
        new_entities: list[EventEntity] = []
        for did, dev in coordinator.hub.get("devices", {}).items():
            if did in known_dids:
                continue
            driver_name = str(dev.get("meta", {}).get("driver") or "")
            driver = coordinator.driver_info(driver_name)
            if not driver.get("supports_live_track", True):
                continue
            known_dids.add(did)
            new_entities.append(LumiCoreDoorTransitionEvent(coordinator, did))
        if new_entities:
            async_add_entities(new_entities)

    _sync_devices()
    entry.async_on_unload(
        async_dispatcher_connect(
            hass, signal_devices_changed(entry.entry_id), _sync_devices
        )
    )


class LumiCoreRoomTransitionEvent(LumiCoreHubEntity, EventEntity):
    """Hub-level event entity firing on cross-room handoffs and overlapping doorway transitions."""

    _attr_event_types = ROOM_EVENT_TYPES
    _attr_icon = "mdi:swap-horizontal"

    def __init__(self, coordinator: LumiCoreCoordinator) -> None:
        super().__init__(coordinator, "room_transition", "Room Transition")

    async def async_added_to_hass(self) -> None:
        await super().async_added_to_hass()
        self.async_on_remove(
            async_dispatcher_connect(
                self.hass,
                signal_transition(self.coordinator.entry.entry_id),
                self._handle_transition,
            )
        )

    @callback
    def _handle_transition(self, ev: dict[str, Any]) -> None:
        ev_type = str(ev.get("type") or "")
        if ev_type not in ROOM_EVENT_TYPES:
            return
        attrs = {
            k: v
            for k, v in ev.items()
            if k not in ("type",) and v not in (None, "")
        }
        self._trigger_event(ev_type, attrs)
        self.async_write_ha_state()


class LumiCoreDoorTransitionEvent(LumiCoreBaseEntity, EventEntity):
    """Per-room event entity firing on single-door entries, exits, and transition zone crossings."""

    _attr_event_types = DOOR_EVENT_TYPES
    _attr_icon = "mdi:door-open"

    def __init__(self, coordinator: LumiCoreCoordinator, did: str) -> None:
        super().__init__(coordinator)
        self._did = did
        meta = coordinator.hub.get("devices", {}).get(did, {}).get("meta", {})
        driver_info = coordinator.driver_info(str(meta.get("driver") or ""))
        serial = str(meta.get("serial") or did)
        name = str(meta.get("name") or f"Presence {serial[-4:]}")
        model = str(meta.get("model") or driver_info.get("display_name") or "Presence Sensor")
        area = str(meta.get("area") or "")

        self._attr_unique_id = f"{did}_door_transition"
        self._attr_name = "Door Transition"
        dev_info = DeviceInfo(
            identifiers={(DOMAIN, did)},
            name=f"{name} (LumiCore)",
            manufacturer="Aqara" if meta.get("driver") == "fp2" else "LumiCore",
            model=model,
            serial_number=serial,
            via_device=(DOMAIN, f"hub_{coordinator.entry.entry_id}"),
        )
        if area:
            dev_info["suggested_area"] = area
        self._attr_device_info = dev_info

    @property
    def available(self) -> bool:
        return self.coordinator.connected and self._did in self.coordinator.hub.get("devices", {})

    async def async_added_to_hass(self) -> None:
        await super().async_added_to_hass()
        self.async_on_remove(
            async_dispatcher_connect(
                self.hass,
                signal_transition(self.coordinator.entry.entry_id),
                self._handle_transition,
            )
        )

    @callback
    def _handle_transition(self, ev: dict[str, Any]) -> None:
        if ev.get("did") != self._did:
            return
        ev_type = str(ev.get("type") or "")
        if ev_type not in DOOR_EVENT_TYPES:
            return
        attrs = {
            k: v
            for k, v in ev.items()
            if k not in ("type",) and v not in (None, "")
        }
        self._trigger_event(ev_type, attrs)
        self.async_write_ha_state()

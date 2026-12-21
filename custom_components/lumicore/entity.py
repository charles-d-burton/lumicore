"""Base entity classes for LumiCore hub and dynamic driver-defined device entities."""

from __future__ import annotations

from typing import Any

from homeassistant.const import EntityCategory
from homeassistant.core import callback
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.dispatcher import async_dispatcher_connect
from homeassistant.helpers.entity import Entity

from .const import DOMAIN
from .coordinator import LumiCoreCoordinator, signal_updated

_CATEGORY_MAP = {
    "config": EntityCategory.CONFIG,
    "diagnostic": EntityCategory.DIAGNOSTIC,
}

_SUPPORTS_VIA_DEVICE_ID = (
    "via_device_id" in getattr(DeviceInfo, "__dataclass_fields__", ())
    or "via_device_id" in getattr(DeviceInfo, "__annotations__", ())
)


def build_child_device_info(
    coordinator: LumiCoreCoordinator,
    *,
    did: str,
    name: str,
    manufacturer: str,
    model: str,
    serial: str,
    area: str = "",
) -> DeviceInfo:
    """Build DeviceInfo for a child device linked to the LumiCore Hub."""
    dev_kwargs: dict[str, Any] = {
        "identifiers": {(DOMAIN, did)},
        "name": f"{name} (LumiCore)",
        "manufacturer": manufacturer,
        "model": model,
        "serial_number": serial,
    }
    if _SUPPORTS_VIA_DEVICE_ID:
        if coordinator.hub_device_id:
            dev_kwargs["via_device_id"] = coordinator.hub_device_id
    else:
        dev_kwargs["via_device"] = (DOMAIN, f"hub_{coordinator.entry.entry_id}")
    if area:
        dev_kwargs["suggested_area"] = area
    return DeviceInfo(**dev_kwargs)


class LumiCoreBaseEntity(Entity):
    """Shared lifecycle & dispatcher subscription for LumiCore entities."""

    _attr_has_entity_name = True
    _attr_should_poll = False

    def __init__(self, coordinator: LumiCoreCoordinator) -> None:
        self.coordinator = coordinator

    async def async_added_to_hass(self) -> None:
        self.async_on_remove(
            async_dispatcher_connect(
                self.hass,
                signal_updated(self.coordinator.entry.entry_id),
                self._handle_update,
            )
        )

    @callback
    def _handle_update(self) -> None:
        self.async_write_ha_state()


class LumiCoreHubEntity(LumiCoreBaseEntity):
    """Entity attached to the top-level LumiCore Hub device."""

    def __init__(self, coordinator: LumiCoreCoordinator, key: str, name: str) -> None:
        super().__init__(coordinator)
        self._attr_unique_id = f"{coordinator.entry.entry_id}_hub_{key}"
        self._attr_name = name
        self._attr_device_info = DeviceInfo(
            identifiers={(DOMAIN, f"hub_{coordinator.entry.entry_id}")},
            name="LumiCore",
            manufacturer="Aqara (LumiCore)",
            model="LumiCore Aqara Platform Hub",
        )

    @property
    def available(self) -> bool:
        return self.coordinator.connected


class LumiCoreDeviceEntity(LumiCoreBaseEntity):
    """Entity dynamically instantiated from a Go driver's EntitySpec."""

    def __init__(
        self,
        coordinator: LumiCoreCoordinator,
        did: str,
        spec: dict[str, Any],
    ) -> None:
        super().__init__(coordinator)
        self._did = did
        self._spec = spec
        self._key: str = str(spec["key"])
        self._requires_cloud: bool = bool(spec.get("requires_cloud", False))

        meta = self._device_state.get("meta", {})
        driver_info = coordinator.driver_info(str(meta.get("driver") or ""))
        serial = str(meta.get("serial") or did)
        name = str(meta.get("name") or f"Aqara {serial[-4:]}")
        model = str(meta.get("model") or driver_info.get("display_name") or "Aqara Device")
        area = str(meta.get("area") or "")

        self._attr_unique_id = f"{did}_{self._key}"
        self._attr_name = str(spec.get("name") or self._key.replace("_", " ").title())
        if spec.get("icon"):
            self._attr_icon = str(spec["icon"])
        cat = _CATEGORY_MAP.get(str(spec.get("entity_category") or "").lower())
        if cat is not None:
            self._attr_entity_category = cat

        self._attr_device_info = build_child_device_info(
            coordinator,
            did=did,
            name=name,
            manufacturer="Aqara",
            model=model,
            serial=serial,
            area=area,
        )

    @property
    def _device_state(self) -> dict[str, Any]:
        return self.coordinator.hub.get("devices", {}).get(self._did, {})

    @property
    def _raw_value(self) -> Any:
        return self._device_state.get("values", {}).get(self._key)

    @property
    def extra_state_attributes(self) -> dict[str, Any] | None:
        attrs = self._device_state.get("attributes", {}).get(self._key)
        return attrs if isinstance(attrs, dict) else None

    @property
    def available(self) -> bool:
        if not self.coordinator.connected:
            return False
        dev = self._device_state
        if not dev:
            return False
        if not self._requires_cloud:
            return True
        if not self.coordinator.hub.get("session", {}).get("signed_in", False):
            return False
        return bool(dev.get("tracking", {}).get("available", True))

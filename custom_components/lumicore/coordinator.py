"""Coordinator bridging local Aqara devices in HA to the LumiCore Go daemon."""

from __future__ import annotations

import asyncio
import json
import logging
from typing import Any

import aiohttp

from homeassistant.config_entries import ConfigEntry
from homeassistant.const import STATE_ON
from homeassistant.core import CALLBACK_TYPE, Event, HomeAssistant, callback
from homeassistant.helpers import area_registry as ar, device_registry as dr, entity_registry as er
from homeassistant.helpers.aiohttp_client import async_get_clientsession
from homeassistant.helpers.dispatcher import async_dispatcher_send
from homeassistant.helpers.event import async_track_state_change_event

from .const import (
    CONF_API_TOKEN,
    CONF_DAEMON_URL,
    DEFAULT_SUPPORTED_MODELS,
    DOMAIN,
    OPT_AUTO_SYNC_ZONE_NAMES,
    OPT_DWELL_DECREASE,
    OPT_DWELL_INCREASE,
    OPT_MIN_SEPARATION,
    OPT_OCCUPANCY_GATED,
    OPT_STALE_TIMEOUT,
)

_LOGGER = logging.getLogger(__name__)


def signal_updated(entry_id: str) -> str:
    return f"{DOMAIN}_{entry_id}_updated"


def signal_devices_changed(entry_id: str) -> str:
    return f"{DOMAIN}_{entry_id}_devices_changed"


class LumiCoreCoordinator:
    """Connects to the LumiCore Go sidecar over HTTP + WebSocket and streams local occupancy."""

    def __init__(self, hass: HomeAssistant, entry: ConfigEntry) -> None:
        self.hass = hass
        self.entry = entry
        self.base_url: str = str(entry.data[CONF_DAEMON_URL]).rstrip("/")
        self.api_token: str = str(entry.data.get(CONF_API_TOKEN) or "")
        self.session: aiohttp.ClientSession = async_get_clientsession(hass)

        self.connected: bool = False
        self.hub: dict[str, Any] = {
            "session": {"signed_in": False},
            "occupancy_gated": True,
            "total_people_count": 0,
            "multiple_people": False,
            "drivers": [],
            "devices": {},
        }
        self._drivers_by_name: dict[str, dict[str, Any]] = {}
        self._ws: aiohttp.ClientWebSocketResponse | None = None
        self._ws_task: asyncio.Task[None] | None = None
        self._unsubs: list[CALLBACK_TYPE] = []
        self._did_to_local_entities: dict[str, list[str]] = {}
        self._reauth_triggered = False
        self._has_connected_once = False

    def _headers(self) -> dict[str, str]:
        if self.api_token:
            return {"Authorization": f"Bearer {self.api_token}"}
        return {}

    def driver_info(self, driver_name: str) -> dict[str, Any]:
        return self._drivers_by_name.get(driver_name, {})

    def _index_drivers(self, drivers: list[dict[str, Any]]) -> None:
        self._drivers_by_name = {
            str(d.get("name")): d for d in drivers if isinstance(d, dict) and d.get("name")
        }

    async def async_start(self) -> None:
        await self.async_sync_options()
        await self.async_discover_and_register_devices()
        self._ws_task = self.hass.async_create_background_task(
            self._ws_loop(), name=f"{DOMAIN}_ws_{self.entry.entry_id}"
        )

    async def async_stop(self) -> None:
        for unsub in self._unsubs:
            unsub()
        self._unsubs.clear()
        if self._ws is not None and not self._ws.closed:
            await self._ws.close()
        if self._ws_task is not None:
            self._ws_task.cancel()
            try:
                await self._ws_task
            except asyncio.CancelledError:
                pass
            self._ws_task = None

    async def async_request(
        self, method: str, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        url = f"{self.base_url}{path}"
        async with self.session.request(
            method,
            url,
            json=payload,
            headers=self._headers(),
            timeout=aiohttp.ClientTimeout(total=20),
        ) as resp:
            data = await resp.json(content_type=None)
            if resp.status >= 400:
                msg = data.get("error", f"HTTP {resp.status}") if isinstance(data, dict) else f"HTTP {resp.status}"
                raise aiohttp.ClientResponseError(
                    resp.request_info, resp.history, status=resp.status, message=str(msg)
                )
            return data if isinstance(data, dict) else {}

    async def async_send_command(
        self, did: str, command: str, payload: dict[str, Any] | None = None
    ) -> None:
        await self.async_request(
            "POST",
            f"/api/v1/devices/{did}/command",
            {"command": command, "payload": payload or {}},
        )

    async def async_sync_options(self) -> None:
        opts = self.entry.options
        if not opts:
            return
        payload = {
            k: opts[k]
            for k in (
                OPT_OCCUPANCY_GATED,
                OPT_MIN_SEPARATION,
                OPT_DWELL_INCREASE,
                OPT_DWELL_DECREASE,
                OPT_STALE_TIMEOUT,
            )
            if k in opts
        }
        if not payload:
            return
        try:
            self.hub = await self.async_request("POST", "/api/v1/config", payload)
            self._index_drivers(self.hub.get("drivers", []))
            async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))
        except Exception as err:  # noqa: BLE001
            _LOGGER.warning("Failed to push options to LumiCore daemon: %s", err)

    async def async_discover_and_register_devices(self) -> None:
        """Query supported models from LumiCore drivers, match local HA devices, and stream occupancy."""
        supported_models: set[str] = set(DEFAULT_SUPPORTED_MODELS)
        try:
            drv_resp = await self.async_request("GET", "/api/v1/drivers")
            self._index_drivers(drv_resp.get("drivers", []))
            models = drv_resp.get("supported_models") or []
            if models:
                supported_models = {str(m).upper() for m in models}
        except Exception as err:  # noqa: BLE001
            _LOGGER.debug("Could not query LumiCore drivers yet: %s", err)

        dev_reg = dr.async_get(self.hass)
        ent_reg = er.async_get(self.hass)
        area_reg = ar.async_get(self.hass)

        for unsub in self._unsubs:
            unsub()
        self._unsubs.clear()
        self._did_to_local_entities.clear()

        devices_payload: list[dict[str, Any]] = []
        for device in dev_reg.devices.values():
            model = str(device.model or "").strip().upper()
            if model not in supported_models or not device.serial_number:
                continue
            # Skip our own LumiCore devices to prevent self-discovery loops.
            if any(ident[0] == DOMAIN for ident in device.identifiers):
                continue
            serial = device.serial_number.strip().upper()
            if len(serial) != 12:
                continue
            did = f"lumi1.{serial.lower()}"
            area_name = ""
            if device.area_id:
                area = area_reg.async_get_area(device.area_id)
                if area:
                    area_name = area.name

            local_ent_entries = [
                ent
                for ent in er.async_entries_for_device(ent_reg, device.id)
                if ent.domain == "binary_sensor" and ent.disabled_by is None
            ]
            local_binary = [ent.entity_id for ent in local_ent_entries]
            self._did_to_local_entities[did] = local_binary

            local_entities_meta = []
            for ent in local_ent_entries:
                st_obj = self.hass.states.get(ent.entity_id)
                friendly = (
                    ent.name
                    or (st_obj.attributes.get("friendly_name") if st_obj else None)
                    or ent.original_name
                    or ent.entity_id
                )
                local_entities_meta.append(
                    {
                        "entity_id": ent.entity_id,
                        "name": str(friendly),
                        "state": st_obj.state if st_obj is not None else "unknown",
                    }
                )

            devices_payload.append(
                {
                    "serial": serial,
                    "model": model,
                    "name": device.name_by_user or device.name or f"Aqara {serial[-4:]}",
                    "area": area_name,
                    "occupied": self._is_did_occupied(did),
                    "local_entities": local_entities_meta,
                }
            )
            if local_binary:
                self._unsubs.append(
                    async_track_state_change_event(
                        self.hass, local_binary, self._make_occupancy_handler(did)
                    )
                )

        if devices_payload:
            try:
                await self.async_request("POST", "/api/v1/devices", {"devices": devices_payload})
            except Exception as err:  # noqa: BLE001
                _LOGGER.warning("Failed to register Aqara devices with LumiCore: %s", err)

        try:
            self.hub = await self.async_request("GET", "/api/v1/devices")
            self._index_drivers(self.hub.get("drivers", []))
            self.connected = True
            async_dispatcher_send(self.hass, signal_devices_changed(self.entry.entry_id))
            async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))
        except Exception as err:  # noqa: BLE001
            _LOGGER.warning("Initial fetch from LumiCore daemon failed: %s", err)

    def _is_did_occupied(self, did: str) -> bool:
        for entity_id in self._did_to_local_entities.get(did, []):
            st = self.hass.states.get(entity_id)
            if st is not None and st.state == STATE_ON:
                return True
        return False

    def _make_occupancy_handler(self, did: str):
        @callback
        def _handle(event: Event) -> None:
            ent_id = str(event.data.get("entity_id") or "")
            new_state = event.data.get("new_state")
            ent_occ = (
                (new_state.state == STATE_ON) if new_state is not None else None
            )
            self.hass.async_create_task(
                self._async_push_occupancy(
                    did, self._is_did_occupied(did), ent_id, ent_occ
                )
            )

        return _handle

    async def _async_push_occupancy(
        self,
        did: str,
        occupied: bool,
        entity_id: str = "",
        entity_occupied: bool | None = None,
    ) -> None:
        msg: dict[str, Any] = {
            "type": "occupancy",
            "did": did,
            "occupied": occupied,
        }
        if entity_id:
            msg["entity_id"] = entity_id
            if entity_occupied is not None:
                msg["entity_occupied"] = entity_occupied

        if self._ws is not None and not self._ws.closed:
            try:
                await self._ws.send_json(msg)
                return
            except Exception:  # noqa: BLE001
                pass
        try:
            body = {k: v for k, v in msg.items() if k != "type"}
            await self.async_request(
                "POST", f"/api/v1/devices/{did}/occupancy", body
            )
        except Exception as err:  # noqa: BLE001
            _LOGGER.debug("Failed to push occupancy for %s: %s", did, err)

    async def _ws_loop(self) -> None:
        ws_url = self.base_url.replace("https://", "wss://", 1).replace("http://", "ws://", 1) + "/api/v1/ws"
        backoff = 2
        while True:
            try:
                async with self.session.ws_connect(ws_url, headers=self._headers(), heartbeat=30) as ws:
                    self._ws = ws
                    self.connected = True
                    backoff = 2
                    if self._has_connected_once:
                        self.hass.async_create_task(self._async_resync_after_reconnect())
                    self._has_connected_once = True
                    async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))

                    async for msg in ws:
                        if msg.type == aiohttp.WSMsgType.TEXT:
                            self._handle_ws_message(msg.data)
                        elif msg.type in (aiohttp.WSMsgType.CLOSED, aiohttp.WSMsgType.ERROR):
                            break
            except asyncio.CancelledError:
                raise
            except Exception as err:  # noqa: BLE001
                _LOGGER.debug("LumiCore WS disconnected: %s", err)
            finally:
                self._ws = None
                if self.connected:
                    self.connected = False
                    async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))

            await asyncio.sleep(backoff)
            backoff = min(backoff * 2, 30)

    async def _async_resync_after_reconnect(self) -> None:
        """Re-push options, devices, and current local occupancy when the LumiCore container restarts."""
        await self.async_sync_options()
        await self.async_discover_and_register_devices()

    @callback
    def _handle_ws_message(self, raw: str) -> None:
        try:
            msg = json.loads(raw)
        except ValueError:
            return
        msg_type = msg.get("type")
        if msg_type == "snapshot" and isinstance(msg.get("hub"), dict):
            old_dids = set(self.hub.get("devices", {}).keys())
            self.hub = msg["hub"]
            self._index_drivers(self.hub.get("drivers", []))
            if set(self.hub.get("devices", {}).keys()) != old_dids:
                async_dispatcher_send(self.hass, signal_devices_changed(self.entry.entry_id))
            self._check_reauth()
            async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))
        elif msg_type == "device_updated" and isinstance(msg.get("device"), dict):
            dev = msg["device"]
            did = dev.get("meta", {}).get("did")
            if did:
                devices = self.hub.setdefault("devices", {})
                existed = did in devices
                devices[did] = dev
                if "total_people_count" in msg:
                    self.hub["total_people_count"] = msg["total_people_count"]
                if "multiple_people" in msg:
                    self.hub["multiple_people"] = msg["multiple_people"]
                if not existed:
                    async_dispatcher_send(self.hass, signal_devices_changed(self.entry.entry_id))
                self._check_reauth()
                async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))
        elif msg_type == "zone_renamed":
            self._handle_zone_renamed(msg)

    @callback
    def _handle_zone_renamed(self, msg: dict[str, Any]) -> None:
        """Optionally sync correlated HomeKit entity display names when a zone is renamed in Studio."""
        if not self.entry.options.get(OPT_AUTO_SYNC_ZONE_NAMES, True):
            return
        linked_id = str(msg.get("linked_entity_id") or "").strip()
        new_name = str(msg.get("name") or "").strip()
        if not linked_id or not new_name:
            return
        ent_reg = er.async_get(self.hass)
        if ent_reg.async_get(linked_id) is None:
            return
        _LOGGER.info(
            "Syncing correlated HomeKit entity %s display name to %r",
            linked_id,
            new_name,
        )
        ent_reg.async_update_entity(linked_id, name=new_name)

    def _check_reauth(self) -> None:
        if self.hub.get("session", {}).get("signed_in", False):
            self._reauth_triggered = False
            return
        if self._reauth_triggered:
            return
        for dev in self.hub.get("devices", {}).values():
            if dev.get("tracking", {}).get("cloud_status") == "no_session":
                self._reauth_triggered = True
                self.entry.async_start_reauth(self.hass)
                return

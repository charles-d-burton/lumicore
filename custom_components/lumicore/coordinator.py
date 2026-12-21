"""Coordinator bridging local Aqara devices in HA to the LumiCore Go daemon."""

from __future__ import annotations

import asyncio
import json
import logging
import re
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
    EVENT_TRANSITION,
    OPT_AUTO_SYNC_ZONE_NAMES,
    OPT_DWELL_DECREASE,
    OPT_DWELL_INCREASE,
    OPT_MIN_SEPARATION,
    OPT_OCCUPANCY_GATED,
    OPT_OVERLAP_DEDUP,
    OPT_STALE_TIMEOUT,
)

_LOGGER = logging.getLogger(__name__)

# Matches standard 2D mmWave target coordinate sensors across ESPHome LD2450,
# Everything Presence Lite, Apollo MTR-1, Screek 2A, and custom radar integrations.
_TARGET_COORD_RE = re.compile(
    r"target[_\s-]*(\d+)[_\s-]*(x|y)(?:[_\s-]*(?:coord|coordinate|pos|position))?$",
    re.IGNORECASE,
)


def signal_updated(entry_id: str) -> str:
    return f"{DOMAIN}_{entry_id}_updated"


def signal_devices_changed(entry_id: str) -> str:
    return f"{DOMAIN}_{entry_id}_devices_changed"


def signal_transition(entry_id: str) -> str:
    return f"{DOMAIN}_{entry_id}_transition"


class LumiCoreCoordinator:
    """Connects to the LumiCore Go sidecar over HTTP + WebSocket and streams local occupancy."""

    def __init__(self, hass: HomeAssistant, entry: ConfigEntry) -> None:
        self.hass = hass
        self.entry = entry
        self.base_url: str = str(entry.data[CONF_DAEMON_URL]).rstrip("/")
        self.api_token: str = str(entry.data.get(CONF_API_TOKEN) or "")
        self.session: aiohttp.ClientSession = async_get_clientsession(hass)

        self.connected: bool = False
        self.hub_device_id: str | None = None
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
        self._did_to_xy_targets: dict[str, dict[int, dict[str, str]]] = {}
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

    def _ensure_hub_device(self) -> str:
        """Register or fetch the parent LumiCore Hub device and store its registry ID."""
        dev_reg = dr.async_get(self.hass)
        hub_device = dev_reg.async_get_or_create(
            config_entry_id=self.entry.entry_id,
            identifiers={(DOMAIN, f"hub_{self.entry.entry_id}")},
            name="LumiCore",
            manufacturer="Aqara (LumiCore)",
            model="LumiCore Aqara Platform Hub",
        )
        self.hub_device_id = hub_device.id
        return hub_device.id

    async def async_start(self) -> None:
        self._ensure_hub_device()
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
                OPT_OVERLAP_DEDUP,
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
        self._did_to_xy_targets.clear()

        devices_payload: list[dict[str, Any]] = []
        for item in dev_reg.devices:
            device = dev_reg.async_get(item) if isinstance(item, str) else item
            if device is None:
                continue
            # Skip our own LumiCore devices to prevent self-discovery loops.
            if any(ident[0] == DOMAIN for ident in device.identifiers):
                continue

            dev_entities = list(er.async_entries_for_device(ent_reg, device.id))
            model = str(device.model or "").strip().upper()
            serial_raw = str(device.serial_number or "").strip().upper()

            is_aqara_match = (
                model in supported_models
                and model not in ("LOCAL-2D", "LD2450", "HLK-LD2450", "EVERYTHING-PRESENCE-LITE", "MTR-1", "SCREEK-2A")
                and len(serial_raw) == 12
            )

            # Check if this device exposes 2D mmWave target X/Y coordinate sensors (LD2450, EPL, MTR-1, etc.)
            xy_targets: dict[int, dict[str, str]] = {}
            if not is_aqara_match:
                for ent in dev_entities:
                    if ent.domain != "sensor" or ent.disabled_by is not None:
                        continue
                    for candidate in (ent.entity_id, ent.original_name or "", ent.name or ""):
                        m = _TARGET_COORD_RE.search(candidate)
                        if m:
                            tid = int(m.group(1))
                            axis = m.group(2).lower()
                            xy_targets.setdefault(tid, {})[axis] = ent.entity_id
                            break
                xy_targets = {
                    tid: axes
                    for tid, axes in xy_targets.items()
                    if "x" in axes and "y" in axes
                }

            if not is_aqara_match and not xy_targets:
                continue

            if is_aqara_match:
                serial = serial_raw
                did = f"lumi1.{serial.lower()}"
                driver_override = ""
            else:
                serial = f"local2d.{device.id[:12]}"
                did = serial
                driver_override = "local2d"
                model = model or "LOCAL-2D"

            area_name = ""
            if device.area_id:
                area = area_reg.async_get_area(device.area_id)
                if area:
                    area_name = area.name

            local_ent_entries = [
                ent
                for ent in dev_entities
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
                    "driver": driver_override,
                    "name": device.name_by_user or device.name or f"Presence {serial[-4:]}",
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
            if xy_targets:
                self._did_to_xy_targets[did] = xy_targets
                coord_ids = [
                    eid for axes in xy_targets.values() for eid in (axes["x"], axes["y"])
                ]
                self._unsubs.append(
                    async_track_state_change_event(
                        self.hass, coord_ids, self._make_targets_handler(did)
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

    def _make_targets_handler(self, did: str):
        @callback
        def _handle(_event: Event) -> None:
            targets = self._collect_local_targets(did)
            self.hass.async_create_task(self._async_push_targets(did, targets))

        return _handle

    def _collect_local_targets(self, did: str) -> list[dict[str, Any]]:
        targets: list[dict[str, Any]] = []
        for tid, axes in sorted(self._did_to_xy_targets.get(did, {}).items()):
            sx = self.hass.states.get(axes["x"])
            sy = self.hass.states.get(axes["y"])
            if sx is None or sy is None:
                continue
            try:
                x_val = float(sx.state)
                y_val = float(sy.state)
            except (TypeError, ValueError):
                continue
            # LD2450/ESPHome reports (0, 0) for inactive target slots
            if x_val == 0.0 and y_val == 0.0:
                continue
            unit = str(
                sx.attributes.get("unit_of_measurement")
                or sy.attributes.get("unit_of_measurement")
                or "mm"
            ).strip().lower()
            if unit not in ("mm", "cm", "m", "grid"):
                unit = "mm"
            targets.append({"id": tid, "x": x_val, "y": y_val, "unit": unit})
        return targets

    async def _async_push_targets(
        self, did: str, targets: list[dict[str, Any]]
    ) -> None:
        if self._ws is not None and not self._ws.closed:
            try:
                await self._ws.send_json(
                    {"type": "targets", "did": did, "targets": targets}
                )
                return
            except Exception:  # noqa: BLE001
                pass
        try:
            await self.async_request(
                "POST", f"/api/v1/devices/{did}/targets", {"targets": targets}
            )
        except Exception as err:  # noqa: BLE001
            _LOGGER.debug("Failed to push targets for %s: %s", did, err)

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
                if "overlap_dedup_count" in msg:
                    self.hub["overlap_dedup_count"] = msg["overlap_dedup_count"]
                if "active_overlaps" in msg:
                    self.hub["active_overlaps"] = msg["active_overlaps"]
                if not existed:
                    async_dispatcher_send(self.hass, signal_devices_changed(self.entry.entry_id))
                self._check_reauth()
                async_dispatcher_send(self.hass, signal_updated(self.entry.entry_id))
        elif msg_type == "transition" and isinstance(msg.get("event"), dict):
            ev = msg["event"]
            if "total_people_count" in msg:
                self.hub["total_people_count"] = msg["total_people_count"]
            if "multiple_people" in msg:
                self.hub["multiple_people"] = msg["multiple_people"]
            if "overlap_dedup_count" in msg:
                self.hub["overlap_dedup_count"] = msg["overlap_dedup_count"]
            if "active_overlaps" in msg:
                self.hub["active_overlaps"] = msg["active_overlaps"]
            history = self.hub.setdefault("recent_transitions", [])
            if isinstance(history, list):
                history.append(ev)
                if len(history) > 25:
                    del history[:-25]
            self.hass.bus.async_fire(EVENT_TRANSITION, ev)
            async_dispatcher_send(self.hass, signal_transition(self.entry.entry_id), ev)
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

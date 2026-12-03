"""Home Assistant Supervisor App (container) lifecycle management for LumiCore.

Uses Home Assistant's built-in `get_supervisor_client(hass)` (aiohasupervisor) and
`homeassistant.helpers.hassio.is_hassio` so it never reads SUPERVISOR_TOKEN directly
and triggers zero Supervisor repair warnings on HA 2026+.
"""

from __future__ import annotations

import asyncio
from dataclasses import dataclass
import logging
from typing import Any

import aiohttp

from homeassistant.core import HomeAssistant
from homeassistant.helpers.aiohttp_client import async_get_clientsession

from .const import ADDON_PORT, ADDON_REPO_URL, ADDON_SHORT_SLUG, ADDON_SLUG

_LOGGER = logging.getLogger(__name__)


class LumiCoreSupervisorError(Exception):
    """Raised when Supervisor App installation or startup fails."""


@dataclass
class AddonStatus:
    slug: str
    installed: bool
    running: bool
    hostname: str
    update_available: bool = False

    @property
    def url(self) -> str:
        host = self.hostname or self.slug.replace("_", "-")
        return f"http://{host}:{ADDON_PORT}"


def is_supervisor_available(hass: HomeAssistant) -> bool:
    """Return True if running on Home Assistant OS / Supervised."""
    try:
        from homeassistant.helpers.hassio import is_hassio  # noqa: PLC0415

        if is_hassio(hass):
            return True
    except Exception:  # noqa: BLE001
        pass
    return "hassio" in hass.config.components


def _get_supervisor_client(hass: HomeAssistant) -> Any:
    """Return Home Assistant's managed aiohasupervisor client (no SUPERVISOR_TOKEN env use)."""
    try:
        from homeassistant.components.hassio import get_supervisor_client  # noqa: PLC0415

        return get_supervisor_client(hass)
    except Exception as err:
        raise LumiCoreSupervisorError(
            f"Home Assistant Supervisor client is unavailable: {err}"
        ) from err


def _normalize_repo(url: str) -> str:
    return url.strip().rstrip("/").lower()


async def async_ensure_repository(hass: HomeAssistant) -> None:
    """Ensure the LumiCore App repository is registered in Supervisor's App Store."""
    client = _get_supervisor_client(hass)
    target = _normalize_repo(ADDON_REPO_URL)
    try:
        store_info = await client.store.info()
        for repo in getattr(store_info, "repositories", None) or []:
            source = getattr(repo, "source", "") or (
                repo.get("source", "") if isinstance(repo, dict) else ""
            )
            if _normalize_repo(str(source)) == target:
                return
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Could not inspect existing Supervisor repositories: %s", err)

    _LOGGER.info("Adding LumiCore App repository %s to Supervisor", ADDON_REPO_URL)
    try:
        await client.store.add_repository(ADDON_REPO_URL)
    except Exception as err:
        if "already" not in str(err).lower():
            raise LumiCoreSupervisorError(
                f"Failed to add LumiCore repository to Supervisor: {err}"
            ) from err

    try:
        await client.store.reload()
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Supervisor store reload warning: %s", err)


async def async_discover_addon_slug(hass: HomeAssistant) -> str:
    """Locate the installed or store slug for the LumiCore App (handles repo hash or local)."""
    client = _get_supervisor_client(hass)
    candidates = [ADDON_SLUG, f"local_{ADDON_SHORT_SLUG}"]

    try:
        installed = await client.addons.list()
        for addon in installed or []:
            slug = str(getattr(addon, "slug", ""))
            if slug in candidates or slug.endswith(f"_{ADDON_SHORT_SLUG}"):
                return slug
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Could not list installed Supervisor apps: %s", err)

    try:
        store_info = await client.store.info()
        for addon in getattr(store_info, "addons", None) or []:
            slug = str(getattr(addon, "slug", ""))
            if slug in candidates or slug.endswith(f"_{ADDON_SHORT_SLUG}"):
                return slug
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Could not list Supervisor store apps: %s", err)

    return ADDON_SLUG


async def async_get_addon_status(hass: HomeAssistant, slug: str) -> AddonStatus:
    """Query Supervisor for installation state, running state, and internal DNS hostname."""
    client = _get_supervisor_client(hass)
    try:
        info = await client.addons.addon_info(slug)
        version = getattr(info, "version", None)
        version_latest = getattr(info, "version_latest", None)
        update_avail = bool(getattr(info, "update_available", False)) or (
            bool(version) and bool(version_latest) and str(version) != str(version_latest)
        )
        state = str(getattr(info, "state", "")).lower()
        hostname = str(getattr(info, "hostname", "") or slug.replace("_", "-"))
        return AddonStatus(
            slug=slug,
            installed=bool(version),
            running=state == "started",
            hostname=hostname,
            update_available=update_avail,
        )
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Supervisor addon_info(%s) unavailable: %s", slug, err)
        return AddonStatus(
            slug=slug,
            installed=False,
            running=False,
            hostname=slug.replace("_", "-"),
        )


async def async_wait_for_health(
    hass: HomeAssistant, base_url: str, timeout_sec: float = 60.0
) -> None:
    """Poll LumiCore's /api/v1/health endpoint until the container is ready."""
    session = async_get_clientsession(hass)
    url = base_url.rstrip("/") + "/api/v1/health"
    deadline = asyncio.get_running_loop().time() + timeout_sec
    last_err: Exception | None = None

    while asyncio.get_running_loop().time() < deadline:
        try:
            async with session.get(
                url, timeout=aiohttp.ClientTimeout(total=3)
            ) as resp:
                if resp.status == 200:
                    return
        except (aiohttp.ClientError, TimeoutError) as err:
            last_err = err
        await asyncio.sleep(1.5)

    raise LumiCoreSupervisorError(
        f"LumiCore App container did not become healthy at {url} within {int(timeout_sec)}s"
        + (f" ({last_err})" if last_err else "")
    )


async def async_install_and_start_addon(
    hass: HomeAssistant, preferred_slug: str | None = None
) -> AddonStatus:
    """Register repo, install LumiCore App if needed, enable boot/watchdog, start, and wait until healthy."""
    if not is_supervisor_available(hass):
        raise LumiCoreSupervisorError("Home Assistant Supervisor is not available")

    client = _get_supervisor_client(hass)
    await async_ensure_repository(hass)
    slug = preferred_slug or await async_discover_addon_slug(hass)
    status = await async_get_addon_status(hass, slug)

    if not status.installed:
        _LOGGER.info("Installing LumiCore App container (%s) via Supervisor", slug)
        try:
            if hasattr(client.store, "install_addon"):
                await client.store.install_addon(slug)
            else:
                await client.addons.install_addon(slug)
        except Exception as err:
            raise LumiCoreSupervisorError(
                f"Failed to install LumiCore App ({slug}): {err}"
            ) from err
        status = await async_get_addon_status(hass, slug)

    try:
        from aiohasupervisor.models import AddonBoot, AddonsOptions  # noqa: PLC0415

        await client.addons.set_addon_options(
            slug, AddonsOptions(boot=AddonBoot.AUTO, watchdog=True, auto_update=True)
        )
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Could not set LumiCore App boot/watchdog/auto_update options: %s", err)

    if not status.running:
        _LOGGER.info("Starting LumiCore App container (%s)", slug)
        try:
            await client.addons.start_addon(slug)
        except Exception as err:
            raise LumiCoreSupervisorError(
                f"Failed to start LumiCore App ({slug}): {err}"
            ) from err
        status = await async_get_addon_status(hass, slug)

    await async_wait_for_health(hass, status.url)
    return status


async def _async_update_addon_if_available(
    hass: HomeAssistant, client: Any, slug: str
) -> AddonStatus:
    """Reload the Supervisor store and auto-update the LumiCore App if a newer image is published."""
    try:
        await client.store.reload()
    except Exception as err:  # noqa: BLE001
        _LOGGER.debug("Supervisor store reload skipped: %s", err)

    status = await async_get_addon_status(hass, slug)
    if not status.installed or not status.update_available:
        return status

    _LOGGER.info("Auto-updating LumiCore App container (%s) to latest version", slug)
    try:
        if hasattr(client.store, "update_addon"):
            await client.store.update_addon(slug)
        elif hasattr(client.addons, "update_addon"):
            await client.addons.update_addon(slug)
        return await async_get_addon_status(hass, slug)
    except Exception as err:  # noqa: BLE001
        _LOGGER.warning(
            "LumiCore App auto-update failed (continuing with installed version): %s", err
        )
        return status


async def async_ensure_addon_running(
    hass: HomeAssistant, slug: str | None = None
) -> AddonStatus:
    """Called at HA startup to ensure a previously configured LumiCore App is up to date, running, and healthy."""
    if not is_supervisor_available(hass):
        raise LumiCoreSupervisorError("Home Assistant Supervisor is not available")

    client = _get_supervisor_client(hass)
    resolved_slug = slug or await async_discover_addon_slug(hass)
    status = await async_get_addon_status(hass, resolved_slug)

    if not status.installed:
        return await async_install_and_start_addon(hass, resolved_slug)

    status = await _async_update_addon_if_available(hass, client, resolved_slug)

    if not status.running:
        _LOGGER.info("Starting stopped LumiCore App container (%s)", resolved_slug)
        try:
            await client.addons.start_addon(resolved_slug)
        except Exception as err:
            raise LumiCoreSupervisorError(
                f"Failed to start LumiCore App ({resolved_slug}): {err}"
            ) from err
        status = await async_get_addon_status(hass, resolved_slug)

    await async_wait_for_health(hass, status.url, timeout_sec=45.0)
    return status

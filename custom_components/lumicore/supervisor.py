"""Home Assistant Supervisor App (container) lifecycle management for LumiCore.

Talks directly to the Home Assistant Supervisor REST API using SUPERVISOR_TOKEN so it
works reliably across HAOS 2025/2026+ releases without depending on internal hassio
wrapper imports. Automatically registers the LumiCore App repository, installs the
prebuilt GHCR container, enables start-on-boot + watchdog, starts it, and resolves its
internal Docker hostname.
"""

from __future__ import annotations

import asyncio
from dataclasses import dataclass
import logging
import os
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

    @property
    def url(self) -> str:
        host = self.hostname or self.slug.replace("_", "-")
        return f"http://{host}:{ADDON_PORT}"


def _supervisor_token() -> str:
    return (
        os.environ.get("SUPERVISOR_TOKEN")
        or os.environ.get("HASSIO_TOKEN")
        or ""
    ).strip()


def _supervisor_base_url() -> str:
    host = (
        os.environ.get("SUPERVISOR")
        or os.environ.get("HASSIO")
        or "supervisor"
    ).strip()
    if host.startswith(("http://", "https://")):
        return host.rstrip("/")
    return f"http://{host.rstrip('/')}"


def is_supervisor_available(hass: HomeAssistant) -> bool:
    """Return True if running on Home Assistant OS / Supervised."""
    if _supervisor_token():
        return True
    try:
        from homeassistant.helpers.hassio import is_hassio  # noqa: PLC0415

        if is_hassio(hass):
            return True
    except Exception:  # noqa: BLE001
        pass
    return "hassio" in hass.config.components


async def _supervisor_request(
    hass: HomeAssistant,
    method: str,
    path: str,
    payload: dict[str, Any] | None = None,
    timeout_sec: float = 60.0,
) -> dict[str, Any]:
    """Call the Home Assistant Supervisor REST API and return its `data` object."""
    token = _supervisor_token()
    if not token:
        raise LumiCoreSupervisorError(
            "SUPERVISOR_TOKEN is not available in this Home Assistant environment"
        )
    url = f"{_supervisor_base_url()}{path}"
    headers = {"Authorization": f"Bearer {token}"}
    session = async_get_clientsession(hass)
    try:
        async with session.request(
            method,
            url,
            json=payload,
            headers=headers,
            timeout=aiohttp.ClientTimeout(total=timeout_sec),
        ) as resp:
            body = await resp.json(content_type=None)
            if not isinstance(body, dict):
                body = {}
            if resp.status >= 400 or body.get("result") == "error":
                msg = body.get("message") or f"HTTP {resp.status}"
                raise LumiCoreSupervisorError(f"Supervisor {method} {path}: {msg}")
            data = body.get("data")
            return data if isinstance(data, dict) else {}
    except LumiCoreSupervisorError:
        raise
    except (aiohttp.ClientError, TimeoutError) as err:
        raise LumiCoreSupervisorError(
            f"Unable to communicate with Supervisor ({method} {path}): {err}"
        ) from err


def _normalize_repo(url: str) -> str:
    return url.strip().rstrip("/").lower()


async def async_ensure_repository(hass: HomeAssistant) -> None:
    """Ensure the LumiCore App repository is registered in Supervisor's App Store."""
    target = _normalize_repo(ADDON_REPO_URL)
    try:
        store = await _supervisor_request(hass, "GET", "/store")
        for repo in store.get("repositories") or []:
            source = repo.get("source", "") if isinstance(repo, dict) else ""
            if _normalize_repo(str(source)) == target:
                return
    except LumiCoreSupervisorError as err:
        _LOGGER.debug("Could not inspect existing Supervisor repositories: %s", err)

    _LOGGER.info("Adding LumiCore App repository %s to Supervisor", ADDON_REPO_URL)
    try:
        await _supervisor_request(
            hass,
            "POST",
            "/store/repositories",
            {"repository": ADDON_REPO_URL},
            timeout_sec=90.0,
        )
    except LumiCoreSupervisorError as err:
        if "already" not in str(err).lower():
            raise

    try:
        await _supervisor_request(hass, "POST", "/store/reload", timeout_sec=60.0)
    except LumiCoreSupervisorError as err:
        _LOGGER.debug("Supervisor store reload warning: %s", err)


async def async_discover_addon_slug(hass: HomeAssistant) -> str:
    """Locate the installed or store slug for the LumiCore App (handles repo hash or local)."""
    candidates = [ADDON_SLUG, f"local_{ADDON_SHORT_SLUG}"]

    for path in ("/addons", "/store"):
        try:
            data = await _supervisor_request(hass, "GET", path)
            for addon in data.get("addons") or []:
                slug = str(addon.get("slug", "")) if isinstance(addon, dict) else ""
                if slug in candidates or slug.endswith(f"_{ADDON_SHORT_SLUG}"):
                    return slug
        except LumiCoreSupervisorError as err:
            _LOGGER.debug("Could not query Supervisor %s: %s", path, err)

    return ADDON_SLUG


async def async_get_addon_status(hass: HomeAssistant, slug: str) -> AddonStatus:
    """Query Supervisor for installation state, running state, and internal DNS hostname."""
    try:
        info = await _supervisor_request(hass, "GET", f"/addons/{slug}/info")
        version = info.get("version")
        state = str(info.get("state") or "").lower()
        hostname = str(info.get("hostname") or slug.replace("_", "-"))
        return AddonStatus(
            slug=slug,
            installed=bool(version),
            running=state == "started",
            hostname=hostname,
        )
    except LumiCoreSupervisorError as err:
        _LOGGER.debug("Supervisor addon info(%s) unavailable: %s", slug, err)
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

    await async_ensure_repository(hass)
    slug = preferred_slug or await async_discover_addon_slug(hass)
    status = await async_get_addon_status(hass, slug)

    if not status.installed:
        _LOGGER.info("Installing LumiCore App container (%s) via Supervisor", slug)
        await _supervisor_request(
            hass, "POST", f"/store/addons/{slug}/install", timeout_sec=300.0
        )
        status = await async_get_addon_status(hass, slug)

    try:
        await _supervisor_request(
            hass,
            "POST",
            f"/addons/{slug}/options",
            {"boot": "auto", "watchdog": True},
        )
    except LumiCoreSupervisorError as err:
        _LOGGER.debug("Could not set LumiCore App boot/watchdog options: %s", err)

    if not status.running:
        _LOGGER.info("Starting LumiCore App container (%s)", slug)
        await _supervisor_request(
            hass, "POST", f"/addons/{slug}/start", timeout_sec=60.0
        )
        status = await async_get_addon_status(hass, slug)

    await async_wait_for_health(hass, status.url)
    return status


async def async_ensure_addon_running(
    hass: HomeAssistant, slug: str | None = None
) -> AddonStatus:
    """Called at HA startup to ensure a previously configured LumiCore App is running and healthy."""
    if not is_supervisor_available(hass):
        raise LumiCoreSupervisorError("Home Assistant Supervisor is not available")

    resolved_slug = slug or await async_discover_addon_slug(hass)
    status = await async_get_addon_status(hass, resolved_slug)

    if not status.installed:
        return await async_install_and_start_addon(hass, resolved_slug)

    if not status.running:
        _LOGGER.info("Starting stopped LumiCore App container (%s)", resolved_slug)
        await _supervisor_request(
            hass, "POST", f"/addons/{resolved_slug}/start", timeout_sec=60.0
        )
        status = await async_get_addon_status(hass, resolved_slug)

    await async_wait_for_health(hass, status.url, timeout_sec=45.0)
    return status

"""YouTube Music on a Pulsar speaker, controlled from Home Assistant."""

from __future__ import annotations

import logging
from pathlib import Path

from homeassistant.config_entries import ConfigEntry
from homeassistant.const import Platform
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import ConfigEntryNotReady, HomeAssistantError

from .api import YtmClient, YtmError
from .const import CONF_HOST, CONF_URL, DOMAIN, SENTENCE_FILE, SENTENCE_MARKER
from .voice import register, unregister

_LOGGER = logging.getLogger(__name__)
PLATFORMS = [Platform.MEDIA_PLAYER, Platform.SWITCH]


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    """Connect to one station."""
    client = YtmClient(hass, entry.data[CONF_URL])
    try:
        await client.info()
    except YtmError as err:
        raise ConfigEntryNotReady(str(err)) from err

    store = hass.data.setdefault(DOMAIN, {"entries": {}})
    store["entries"][entry.entry_id] = {"client": client, "host": _entry_host(entry.data)}
    if not store.get("voice"):
        # Claim this before the await. A second station can set up at the
        # same time, and another register() overwrites the same intent names.
        store["voice"] = True
        register(hass)
        try:
            await _install_sentences(hass)
        except Exception:
            unregister(hass)
            store["voice"] = False
            raise

    await hass.config_entries.async_forward_entry_setups(entry, PLATFORMS)
    return True


async def async_unload_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    """Drop one station. Voice phrases stay while any station remains."""
    unloaded = await hass.config_entries.async_unload_platforms(entry, PLATFORMS)
    if not unloaded:
        return False
    store = hass.data.get(DOMAIN) or {}
    store.get("entries", {}).pop(entry.entry_id, None)
    if store.get("entries"):
        return True
    unregister(hass)
    await _remove_sentences(hass)
    hass.data.pop(DOMAIN, None)
    return True


def _normalize_host(value: str) -> str:
    """Host without a scheme, port, or path."""
    host = value.strip().lower()
    if not host:
        return ""
    host = host.removeprefix("http://").removeprefix("https://")
    host = host.split("/")[0]
    if host.startswith("[") and "]" in host:
        return host[1 : host.index("]")]
    if host.count(":") == 1:
        return host.split(":", 1)[0]
    return host


def _entry_host(data: dict) -> str:
    host = data.get(CONF_HOST) or data.get("host") or ""
    if not host:
        host = data.get(CONF_URL) or data.get("url") or ""
    return _normalize_host(str(host))


def _voice_hosts(hass: HomeAssistant, intent_obj) -> set[str]:
    """Addresses of the speaker that heard the phrase."""
    if intent_obj is None:
        return set()
    device_ids: list[str] = []
    for name in ("device_id", "satellite_id"):
        value = getattr(intent_obj, name, None)
        if value and value not in device_ids:
            device_ids.append(value)
    if not device_ids:
        return set()
    from homeassistant.helpers import device_registry as dr

    registry = dr.async_get(hass)
    hosts: set[str] = set()
    seen: set[str] = set()
    pending = list(device_ids)
    while pending:
        device_id = pending.pop()
        if not device_id or device_id in seen:
            continue
        seen.add(device_id)
        device = registry.async_get(device_id)
        if device is None:
            continue
        via = getattr(device, "via_device_id", None)
        if via:
            pending.append(via)
        entry_ids = set()
        entry_id = getattr(device, "config_entry_id", None)
        if entry_id:
            entry_ids.add(entry_id)
        for extra in getattr(device, "config_entries", ()) or ():
            entry_ids.add(extra)
        for entry_id in entry_ids:
            entry = hass.config_entries.async_get_entry(entry_id)
            if entry is None:
                continue
            host = _entry_host(entry.data)
            if host:
                hosts.add(host)
    return hosts


def player(hass: HomeAssistant, intent_obj=None):
    """Media player for this voice request."""
    entity, _message = target(hass, intent_obj)
    return entity


def target(hass: HomeAssistant, intent_obj=None):
    """Player, and a spoken reason when there is nothing to control.

    The speaker that heard the phrase is matched by its address.
    A different station is not used when that speaker has no YouTube entry.
    """
    available = [
        item
        for item in hass.data.get(DOMAIN, {}).get("entries", {}).values()
        if item.get("player") is not None
    ]
    if not available:
        return None, "Ютуб не настроен"
    hosts = _voice_hosts(hass, intent_obj)
    if hosts:
        for item in available:
            if item.get("host") in hosts:
                _LOGGER.info(
                    "Голос ютуба с %s на %s",
                    ", ".join(sorted(hosts)),
                    item["host"],
                )
                return item["player"], None
        _LOGGER.info(
            "Голос ютуба с %s, подключены %s",
            ", ".join(sorted(hosts)),
            ", ".join(item.get("host") or "?" for item in available),
        )
        return None, "На этой колонке ютуб не подключён"
    return available[0]["player"], None


async def _install_sentences(hass: HomeAssistant) -> None:
    source = Path(__file__).parent / "custom_sentences" / "ru" / SENTENCE_FILE
    destination = Path(hass.config.path("custom_sentences", "ru", SENTENCE_FILE))
    text = source.read_text(encoding="utf-8")

    def write() -> bool:
        destination.parent.mkdir(parents=True, exist_ok=True)
        if destination.is_file() and destination.read_text(encoding="utf-8") == text:
            return False
        destination.write_text(text, encoding="utf-8")
        return True

    changed = await hass.async_add_executor_job(write)
    if not changed:
        return
    await _reload_conversation(hass)


async def _remove_sentences(hass: HomeAssistant) -> None:
    destination = Path(hass.config.path("custom_sentences", "ru", SENTENCE_FILE))

    def remove() -> bool:
        if not destination.is_file():
            return False
        text = destination.read_text(encoding="utf-8")
        if SENTENCE_MARKER not in text:
            return False
        destination.unlink()
        return True

    if await hass.async_add_executor_job(remove):
        await _reload_conversation(hass)


async def _reload_conversation(hass: HomeAssistant) -> None:
    if not hass.services.has_service("conversation", "reload"):
        _LOGGER.info(
            "Фразы YouTube записаны. Перезапустите Home Assistant, чтобы ассистент их услышал"
        )
        return
    try:
        await hass.services.async_call("conversation", "reload", blocking=True)
    except HomeAssistantError:
        _LOGGER.info(
            "Фразы YouTube записаны. Перезапустите Home Assistant, чтобы ассистент их услышал"
        )

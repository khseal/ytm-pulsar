"""Intent platform.

Home Assistant loads this module and calls async_setup_intents.
The handlers live in voice.py so this name does not hide homeassistant.helpers.intent.

The phrases are registered from async_setup_entry, and removed when the last
station is unloaded. Registering them here as well makes Home Assistant
overwrite the same names, including YtmPulsarRandom, YtmPulsarForward,
YtmPulsarRewind, YtmPulsarSpeakerOn, and YtmPulsarSpeakerOff.
"""

from homeassistant.core import HomeAssistant


async def async_setup_intents(_hass: HomeAssistant) -> None:
    """Leave registration to the config entry so each name is registered once."""

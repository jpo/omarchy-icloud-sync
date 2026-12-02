"""Desktop notification helper for Omarchy / Linux via notify-send."""

from __future__ import annotations

import logging
import shutil
import subprocess
import time
from typing import Literal

LOGGER = logging.getLogger(__name__)

Urgency = Literal["low", "normal", "critical"]


class Notifier:
    """Rate-limited desktop notifier using notify-send (non-fatal if unavailable)."""

    def __init__(
        self, *, app_name: str = "icloud-sync", min_interval_seconds: float = 300.0
    ) -> None:
        self.app_name = app_name
        self.min_interval_seconds = min_interval_seconds
        self._last_sent: dict[str, float] = {}

    def send(
        self,
        title: str,
        body: str,
        *,
        urgency: Urgency = "normal",
        category_key: str | None = None,
    ) -> bool:
        """Send a desktop notification if notify-send is available and not rate-limited."""
        if category_key is not None:
            now = time.monotonic()
            last = self._last_sent.get(category_key, 0.0)
            if now - last < self.min_interval_seconds:
                return False
            self._last_sent[category_key] = now

        binary = shutil.which("notify-send")
        if not binary:
            LOGGER.debug("notify-send not found; skipping notification: %s", title)
            return False

        try:
            subprocess.run(
                [
                    binary,
                    "--app-name",
                    self.app_name,
                    "--urgency",
                    urgency,
                    title,
                    body,
                ],
                check=False,
                timeout=5,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            return True
        except Exception as exc:  # pragma: no cover - defensive on headless setups
            LOGGER.debug("Failed to send desktop notification: %s", exc)
            return False

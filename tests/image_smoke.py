#!/usr/bin/env python3
"""Render checks run INSIDE a built image (see .github/workflows/image-check.yml).

Exercises the Pillow paths the overlays use with the image's own Python,
Pillow and fonts: the weather card (including the visibility text), single and
stacked weather alerts with the flash frame, and the "We'll Be Right Back"
card. No network: the weather data and the alerts are fixed below.

    python3 /src/tests/image_smoke.py OUT_DIR

Not named test_*: unittest discovery on a plain host (no fonts, no /config)
must not pick it up.
"""
import os
import sys

sys.path.insert(0, "/")          # the image keeps its modules at /
import PIL
from PIL import Image
import weather


def visible(img):
    """True when the image has any non-transparent pixel."""
    return img.getchannel("A").getbbox() is not None if img.mode == "RGBA" else img.getbbox() is not None


def main(out):
    os.makedirs(out, exist_ok=True)
    print(f"Python {sys.version.split()[0]}, Pillow {PIL.__version__}")
    failures = []

    def check(name, ok, detail=""):
        print(f"  {'PASS' if ok else 'FAIL'}  {name}{(' - ' + detail) if detail else ''}")
        if not ok:
            failures.append(name)

    # Reported, not failed: which font the overlays really get. weather.py
    # falls back to Pillow's built-in font when FONT_PATH is missing.
    path = getattr(weather.get_font(40), "path", None)
    print(f"  NOTE  overlay font: {path if isinstance(path, str) else 'Pillow built-in default'}"
          f" (FONT_PATH {weather.FONT_PATH} {'exists' if os.path.exists(weather.FONT_PATH) else 'MISSING'})")

    weather.get_weather_openmeteo = lambda: {
        "current": {"time": "2026-12-01T14:00", "temperature_2m": -3.4, "apparent_temperature": -9.1,
                    "relative_humidity_2m": 81, "surface_pressure": 1012.6, "wind_speed_10m": 24.0,
                    "wind_direction_10m": 290, "weather_code": 71, "is_day": 1, "visibility": 3400},
        "hourly": {"time": ["2026-12-01T14:00"], "precipitation_probability": [60]},
        "daily": {"temperature_2m_max": [-1.0], "temperature_2m_min": [-8.0]},
    }
    card = weather.generate_weather_layer()
    check("weather card with visibility text", card is not None and visible(card))
    if card is not None:
        card.save(os.path.join(out, "weather.png"))

    one = [("Snow squall warning, Barrie - Orillia - Midland", "red", "Issued 12:30", "WARNING", "severe")]
    two = one + [("Special weather statement, Barrie - Orillia - Midland", "grey", "Issued 09:10",
                  "STATEMENT", "minor")]
    for name, alerts in (("alert-single", one), ("alert-stacked", two)):
        for flash in ("on", "off"):
            img, _h, _flash, _ = weather.generate_alert_layer(alerts=alerts, flash_state=flash)
            check(f"{name} ({flash})", img is not None and visible(img))
            if img is not None:
                img.save(os.path.join(out, f"{name}-{flash}.png"))

    brb = os.path.join(out, "fallback.png")
    weather.generate_fallback(brb, 2560, 1440, "We'll Be Right Back")
    ok = os.path.exists(brb)
    with Image.open(brb) if ok else Image.new("RGB", (1, 1)) as im:
        check("We'll Be Right Back card", ok and im.size == (2560, 1440) and im.getbbox() is not None,
              f"{im.size}")

    print("FAILED: " + ", ".join(failures) if failures else "all render checks passed")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] if len(sys.argv) > 1 else "/tmp/smoke-render"))

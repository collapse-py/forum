#!/usr/bin/env python3
"""從 frontend/asset/logo.png 產生 iOS AppIcon 與 LaunchScreen 圖片。

需求：Python 3 + Pillow（`pip install pillow`）。

AppIcon 必須是不含 alpha 通道的 1024x1024 PNG（App Store Connect 會拒絕帶透明
通道的圖示），因此這裡把 logo 疊在白底上並輸出 RGB。Splash 保留透明背景，讓
LaunchScreen.storyboard 的 systemBackgroundColor 在淺色/深色模式下都能透出來。
"""

from pathlib import Path

from PIL import Image

ROOT = Path(__file__).resolve().parent
LOGO = ROOT.parent / "asset" / "logo.png"
APP_ICON = ROOT / "App" / "App" / "Assets.xcassets" / "AppIcon.appiconset" / "AppIcon-512@2x.png"
SPLASH_DIR = ROOT / "App" / "App" / "Assets.xcassets" / "Splash.imageset"
SPLASH_FILES = [
    SPLASH_DIR / "splash-2732x2732.png",
    SPLASH_DIR / "splash-2732x2732-1.png",
    SPLASH_DIR / "splash-2732x2732-2.png",
]


def cropped_logo() -> Image.Image:
    logo = Image.open(LOGO).convert("RGBA")
    bbox = logo.getbbox()
    if bbox is None:
        raise SystemExit(f"{LOGO} 是空白的")
    return logo.crop(bbox)


def fit(logo: Image.Image, width: int) -> Image.Image:
    height = round(logo.height * width / logo.width)
    return logo.resize((width, height), Image.LANCZOS)


def make_icon(logo: Image.Image) -> None:
    canvas = Image.new("RGB", (1024, 1024), "white")
    scaled = fit(logo, 737)
    x = (canvas.width - scaled.width) // 2
    y = (canvas.height - scaled.height) // 2
    canvas.paste(scaled, (x, y), scaled)
    canvas.save(APP_ICON, "PNG", optimize=True)


def make_splash(logo: Image.Image) -> None:
    canvas = Image.new("RGBA", (2732, 2732), (255, 255, 255, 0))
    scaled = fit(logo, 765)
    x = (canvas.width - scaled.width) // 2
    y = (canvas.height - scaled.height) // 2
    canvas.alpha_composite(scaled, (x, y))
    for path in SPLASH_FILES:
        canvas.save(path, "PNG", optimize=True)


def main() -> None:
    logo = cropped_logo()
    make_icon(logo)
    make_splash(logo)
    print(f"AppIcon: {APP_ICON}")
    for path in SPLASH_FILES:
        print(f"Splash:  {path}")


if __name__ == "__main__":
    main()

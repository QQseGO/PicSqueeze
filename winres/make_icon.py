"""Generate the PicSqueeze app icon PNGs used by go-winres."""
from pathlib import Path
import numpy as np
from PIL import Image, ImageDraw, ImageFilter

OUT = Path(__file__).resolve().parent
S = 1024


def make():
    yy, xx = np.mgrid[0:S, 0:S].astype(np.float32) / (S - 1)
    # Three-stop gradient matching the SVG brand mark.
    c0 = np.array([215, 255, 119], dtype=np.float32)
    c1 = np.array([158, 240, 167], dtype=np.float32)
    c2 = np.array([90, 217, 255], dtype=np.float32)
    t = np.clip((xx * 0.62 + yy * 0.55), 0, 1)
    a = np.clip(t / 0.55, 0, 1)[..., None]
    b = np.clip((t - 0.55) / 0.45, 0, 1)[..., None]
    rgb = c0 * (1 - a) + c1 * a
    rgb = rgb * (1 - b) + c2 * b
    # Gentle top-left highlight.
    shine = np.clip(1 - np.sqrt((xx - 0.2) ** 2 + (yy - 0.12) ** 2) / 0.75, 0, 1)[..., None]
    rgb = np.clip(rgb + shine * 22, 0, 255).astype(np.uint8)

    mask = Image.new("L", (S, S), 0)
    md = ImageDraw.Draw(mask)
    md.rounded_rectangle((42, 42, S - 42, S - 42), radius=286, fill=255)
    img = Image.fromarray(rgb, "RGB").convert("RGBA")
    # Soft drop shadow beneath the rounded tile.
    shadow = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    ImageDraw.Draw(shadow).rounded_rectangle((60, 98, S - 60, S - 22), radius=286, fill=(0, 0, 0, 110))
    shadow = shadow.filter(ImageFilter.GaussianBlur(24))
    base = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    base.alpha_composite(shadow)
    img.putalpha(mask)
    base.alpha_composite(img)

    # Lightning bolt geometry from assets/index.html (44x44 viewBox).
    k = S / 44.0
    pts = [(23.6, 8.5), (13.2, 24.0), (20.3, 24.0), (19.1, 35.5), (30.8, 19.0), (23.2, 19.0)]
    bolt = Image.new("L", (S, S), 0)
    bd = ImageDraw.Draw(bolt)
    poly = [(x * k, y * k) for x, y in pts]
    bd.polygon(poly, fill=255)
    # Slight inset shadow / highlight gives depth without hurting 16px legibility.
    glow = bolt.filter(ImageFilter.GaussianBlur(9))
    glow_layer = Image.new("RGBA", (S, S), (0, 0, 0, 0))
    glow_layer.putalpha(glow.point(lambda v: int(v * 0.25)))
    base.alpha_composite(glow_layer)
    dark = Image.new("RGBA", (S, S), (8, 19, 14, 255))
    dark.putalpha(bolt)
    base.alpha_composite(dark)
    # Small specular edge on the upper-left stroke.
    highlight = Image.new("RGBA", (S, S), (255, 255, 255, 0))
    hd = ImageDraw.Draw(highlight)
    hd.line(poly[0:2], fill=(255, 255, 255, 80), width=10)
    base.alpha_composite(highlight)
    return base


def main():
    img = make()
    img.resize((256, 256), Image.Resampling.LANCZOS).save(OUT / "icon.png")
    img.resize((32, 32), Image.Resampling.LANCZOS).save(OUT / "icon16.png")
    img.resize((64, 64), Image.Resampling.LANCZOS).save(OUT / "icon64.png")
    print("icons written")


if __name__ == "__main__":
    main()

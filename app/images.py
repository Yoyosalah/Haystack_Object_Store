
import io
from PIL import Image, UnidentifiedImageError

PNG_MAGIC = b"\x89PNG\r\n\x1a\n"


class InvalidImageError(ValueError):
    """Raised when the uploaded payload is not a valid PNG."""


def _encode_webp(img: Image.Image, quality: int, lossless: bool = False) -> bytes:
    buf = io.BytesIO()
    img.save(buf, format="WEBP", quality=quality, lossless=lossless)
    return buf.getvalue()


def process_png_sync(raw: bytes) -> tuple[bytes, bytes]:
    """Validate PNG bytes and return (full_webp, thumb_webp) with len(thumb) < len(full)."""
    if not raw.startswith(PNG_MAGIC):
        raise InvalidImageError("Missing PNG magic header")

    try:
        img = Image.open(io.BytesIO(raw))
        if img.format != "PNG":
            raise InvalidImageError("Image is not PNG")
        img.load()
    except (UnidentifiedImageError, OSError, SyntaxError) as exc:
        raise InvalidImageError(f"Invalid PNG image: {exc}") from exc

    # Normalize palette/grayscale-alpha/CMYK modes for WebP encoding
    if img.mode in ("P", "PA", "LA"):
        img = img.convert("RGBA")
    elif img.mode not in ("RGB", "RGBA"):
        img = img.convert("RGB")

    # Full size: longest side capped at 1280px (never upscale), quality 85
    full_img = img.copy()
    if max(full_img.size) > 1280:
        full_img.thumbnail((1280, 1280), Image.Resampling.LANCZOS)
    full_bytes = _encode_webp(full_img, quality=85)

    # Thumb size: fit inside 160x160 (never upscale), quality 50
    thumb_img = img.copy()
    if max(thumb_img.size) > 160:
        thumb_img.thumbnail((160, 160), Image.Resampling.LANCZOS)
    quality = 50
    thumb_bytes = _encode_webp(thumb_img, quality=quality)

    # Guarantee thumb is strictly smaller than full, even for tiny images
    while len(thumb_bytes) >= len(full_bytes):
        w, h = thumb_img.size
        if w == 1 and h == 1 and quality <= 1:
            break
        new_w = max(1, w // 2)
        new_h = max(1, h // 2)
        if (new_w, new_h) != (w, h):
            thumb_img = thumb_img.resize((new_w, new_h), Image.Resampling.LANCZOS)
        quality = max(1, quality - 15)
        thumb_bytes = _encode_webp(thumb_img, quality=quality)

    if len(thumb_bytes) >= len(full_bytes):
        full_bytes = _encode_webp(full_img, quality=95, lossless=True)

    return full_bytes, thumb_bytes

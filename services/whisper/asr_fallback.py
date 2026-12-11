"""Multi-ASR fallback logic.

Primary:  local faster-whisper on GPU (server 53)
Fallback: ASR Proxy on server 133 (http://172.30.0.133:8050/v1/audio/transcriptions)

When the primary (whisper) fails with a GPU/CUDA error, the file is sent to
the remote ASR proxy.  The proxy returns JSON with segments; we convert those
segments to standard SRT format.

Env vars:
  ASR_PROXY_URL   (default http://172.30.0.133:8050/v1/audio/transcriptions)
  ASR_PROXY_MODEL (default asr-ismc-fa)
  ASR_TIMEOUT     (default 300 seconds)
"""
import json
import os
import logging
import requests

log = logging.getLogger("asr_fallback")

ASR_PROXY_URL = os.getenv(
    "ASR_PROXY_URL", "http://172.30.0.133:8050/v1/audio/transcriptions"
)
ASR_PROXY_MODEL = os.getenv("ASR_PROXY_MODEL", "asr-ismc-fa")
ASR_TIMEOUT = int(os.getenv("ASR_TIMEOUT", "300"))


def is_cuda_error(exc: Exception) -> bool:
    """Return True when the exception looks like a GPU/CUDA failure."""
    msg = str(exc).lower()
    keywords = [
        "cuda",
        "out of memory",
        "invalid device",
        "no kernel",
        "gpu",
        "cudnn",
    ]
    return any(kw in msg for kw in keywords)


def _parse_timestamp(ts: str) -> str:
    """Convert 'H:MM:SS.mmm' or 'MM:SS.mmm' to SRT 'HH:MM:SS,mmm'."""
    ts = ts.strip()
    parts = ts.split(":")
    if len(parts) == 3:
        h, m, s = parts
    elif len(parts) == 2:
        h, m, s = "0", parts[0], parts[1]
    else:
        h, m, s = "0", "0", parts[0]
    # s may contain milliseconds
    if "." in s:
        s, ms = s.split(".", 1)
        ms = ms[:3].ljust(3, "0")
    else:
        ms = "000"
    return f"{int(h):02d}:{int(m):02d}:{int(s):02d},{ms}"


def segments_to_srt(segments: list) -> str:
    """Convert ASR proxy JSON segments to SRT text."""
    blocks = []
    for i, seg in enumerate(segments, 1):
        start = _parse_timestamp(seg.get("start", "0:00:0.000"))
        end = _parse_timestamp(seg.get("end", "0:00:0.000"))
        text = seg.get("text", "").strip()
        blocks.append(f"{i}\n{start} --> {end}\n{text}\n")
    return "\n".join(blocks)


def transcribe_via_proxy(audio_path: str) -> str:
    """Send an audio file to the remote ASR proxy and return SRT text.

    Raises RuntimeError on failure.
    """
    log.info("fallback: sending %s to ASR proxy %s (model=%s)",
             os.path.basename(audio_path), ASR_PROXY_URL, ASR_PROXY_MODEL)

    with open(audio_path, "rb") as f:
        files = {"file": (os.path.basename(audio_path), f, "audio/mpeg")}
        data = {"model": ASR_PROXY_MODEL}
        resp = requests.post(
            ASR_PROXY_URL,
            files=files,
            data=data,
            timeout=ASR_TIMEOUT,
        )

    if resp.status_code != 200:
        raise RuntimeError(
            f"ASR proxy returned HTTP {resp.status_code}: {resp.text[:300]}"
        )

    result = resp.json()
    # The proxy returns {"text": "...", "language": "...", "segments": [...]}
    segments = result.get("segments", [])
    if not segments:
        # Fall back to the full text as a single block
        text = result.get("text", "").strip()
        if not text:
            raise RuntimeError("ASR proxy returned no text or segments")
        return "1\n00:00:00,000 --> 00:00:05,000\n" + text + "\n"

    srt = segments_to_srt(segments)
    log.info("fallback: ASR proxy returned %d segments, %d bytes SRT",
             len(segments), len(srt))
    return srt

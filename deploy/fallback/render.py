"""Рендерит фразы резервного режима голосом Gemini TTS в сырой PCM 24 кГц.

Запускается на Pi: ключ берётся из server.env, результат кладётся в
/home/ap/marusya/fallback/<key>.pcm (16 бит, моно, 24 кГц — формат ответа
провайдера, который колонка и так проигрывает).
"""

import base64
import json
import os
import struct
import sys
import time
import urllib.error
import urllib.request

MODEL = "gemini-2.5-flash-preview-tts"
VOICE = "Kore"
OUT = os.environ.get("FALLBACK_OUT", "/home/ap/marusya/fallback")
# Пауза между запросами и выдержка после 429: у free-плана лимит TTS очень
# узкий, поэтому рендер идёт медленно, но без ручных повторов.
DELAY = float(os.environ.get("FALLBACK_DELAY", "12"))
BACKOFF = float(os.environ.get("FALLBACK_BACKOFF", "60"))

HOURS = {
    0: "Сейчас двенадцать часов ночи.",
    1: "Сейчас час.",
    2: "Сейчас два часа.",
    3: "Сейчас три часа.",
    4: "Сейчас четыре часа.",
    5: "Сейчас пять часов.",
    6: "Сейчас шесть часов.",
    7: "Сейчас семь часов.",
    8: "Сейчас восемь часов.",
    9: "Сейчас девять часов.",
    10: "Сейчас десять часов.",
    11: "Сейчас одиннадцать часов.",
    12: "Сейчас полдень.",
    13: "Сейчас час дня.",
    14: "Сейчас два часа дня.",
    15: "Сейчас три часа дня.",
    16: "Сейчас четыре часа дня.",
    17: "Сейчас пять часов вечера.",
    18: "Сейчас шесть часов вечера.",
    19: "Сейчас семь часов вечера.",
    20: "Сейчас восемь часов вечера.",
    21: "Сейчас девять часов вечера.",
    22: "Сейчас десять часов вечера.",
    23: "Сейчас одиннадцать часов вечера.",
}

# Однословные фразы TTS иногда не озвучивает вовсе (finishReason OTHER, аудио
# нет), поэтому короткие ответы сформулированы чуть длиннее — смысл тот же.
PHRASES = {
    "on": "Готово, включила.",
    "off": "Готово, выключила.",
    "done": "Сделано.",
    "paused": "Поставила на паузу.",
    "resumed": "Продолжаю.",
    "stopped": "Остановила музыку.",
    "next": "Следующий трек.",
    "previous": "Включаю предыдущий трек.",
    "louder": "Сделала громче.",
    "quieter": "Сделала тише.",
    "unknown": "Не поняла, повторите.",
    "failed": "Не получилось.",
    "retry": "Пробую вернуться в обычный режим.",
}
PHRASES.update({"hour_%02d" % h: text for h, text in HOURS.items()})


def api_key():
    for line in open(os.path.expanduser("~/marusya/server.env")):
        if line.startswith("GEMINI_API_KEY=") or line.startswith("MARUSYA_GEMINI_KEY=") \
                or line.startswith("GOOGLE_API_KEY="):
            return line.split("=", 1)[1].strip()
    raise SystemExit("нет ключа Gemini в server.env")


def synth(key, text):
    # Без обёртки модель иногда решает «ответить текстом» вместо озвучки
    # (400 «Model tried to generate text») или отдаёт пустой ответ, особенно
    # на короткой фразе. «Произнеси дословно» убирает оба случая.
    body = {
        "contents": [{"parts": [{"text": "Произнеси дословно, без пояснений: «%s»" % text}]}],
        "generationConfig": {
            "responseModalities": ["AUDIO"],
            "speechConfig": {"voiceConfig": {"prebuiltVoiceConfig": {"voiceName": VOICE}}},
        },
    }
    req = urllib.request.Request(
        "https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s" % (MODEL, key),
        data=json.dumps(body).encode(), method="POST")
    req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=60) as r:
        res = json.loads(r.read())
    try:
        part = res["candidates"][0]["content"]["parts"][0]
    except (KeyError, IndexError):
        print("  ответ без аудио: %s" % json.dumps(res, ensure_ascii=False)[:300], flush=True)
        return None
    data = base64.b64decode(part["inlineData"]["data"])
    return pcm_of_wav(data)


def pcm_of_wav(data):
    """Достаёт PCM из RIFF: у Gemini WAV с fmt и data, иногда с LIST."""
    if data[:4] != b"RIFF":
        return data  # уже сырой PCM
    pos = 12
    rate = channels = bits = None
    while pos + 8 <= len(data):
        name = data[pos:pos + 4]
        size = struct.unpack("<I", data[pos + 4:pos + 8])[0]
        body = data[pos + 8:pos + 8 + size]
        if name == b"fmt ":
            _fmt, channels, rate, _br, _ba, bits = struct.unpack("<HHIIHH", body[:16])
        elif name == b"data":
            if (rate, channels, bits) != (24000, 1, 16):
                raise SystemExit("неожиданный формат: %s Гц, %s каналов, %s бит" % (rate, channels, bits))
            return body
        pos += 8 + size + (size & 1)
    raise SystemExit("в WAV нет data")


def main():
    key = api_key()
    os.makedirs(OUT, exist_ok=True)
    todo = [(k, t) for k, t in PHRASES.items() if not os.path.exists(os.path.join(OUT, k + ".pcm"))]
    print("фраз: %d, к рендеру: %d" % (len(PHRASES), len(todo)), flush=True)
    for i, (name, text) in enumerate(todo, 1):
        pcm = None
        for attempt in range(1, 6):
            try:
                pcm = synth(key, text)
                break
            except urllib.error.HTTPError as e:
                detail = e.read().decode(errors="replace")[:300]
                print("%s: HTTP %s (попытка %d) %s" % (name, e.code, attempt, detail[:160]), flush=True)
                if e.code not in (429, 400):
                    raise
                wait = BACKOFF * attempt
                print("  жду %.0f с" % wait, flush=True)
                time.sleep(wait)
        if not pcm:
            print("%2d/%d %-10s пропущено" % (i, len(todo), name), flush=True)
            continue
        with open(os.path.join(OUT, name + ".pcm"), "wb") as f:
            f.write(pcm)
        print("%2d/%d %-10s %.2f с" % (i, len(todo), name, len(pcm) / 48000), flush=True)
        time.sleep(DELAY)
    print("готово")


if __name__ == "__main__":
    main()

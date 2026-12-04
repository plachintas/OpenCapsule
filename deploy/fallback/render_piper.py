"""Рендерит фразы резервного режима локально, голосом Piper.

Нужно, когда квота Gemini TTS не позволяет озвучить три десятка фраз: голос
будет не тот, что у ассистента, зато рендер бесплатный, мгновенный и не
зависит от сети. Результат — 16 бит, моно, 24 кГц, как ответ провайдера.

Запуск: wake-training/.venv/bin/python render_piper.py <каталог>
"""

import importlib.util
import os
import subprocess
import sys
import tempfile
import wave

from piper import PiperVoice

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, "..", "..", "..", ".."))
VOICE = os.path.join(ROOT, "wake-training", "voices", "ru_RU-irina-medium.onnx")


def phrases():
    spec = importlib.util.spec_from_file_location("render_gemini", os.path.join(HERE, "render.py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod.PHRASES


def main(out):
    os.makedirs(out, exist_ok=True)
    voice = PiperVoice.load(VOICE)
    todo = phrases()
    for i, (name, text) in enumerate(sorted(todo.items()), 1):
        with tempfile.NamedTemporaryFile(suffix=".wav", delete=False) as tmp:
            wav = tmp.name
        with wave.open(wav, "wb") as w:
            voice.synthesize_wav(text, w)
        subprocess.run(["ffmpeg", "-y", "-loglevel", "error", "-i", wav,
                        "-ar", "24000", "-ac", "1", "-f", "s16le",
                        os.path.join(out, name + ".pcm")], check=True)
        os.unlink(wav)
        size = os.path.getsize(os.path.join(out, name + ".pcm"))
        print("%2d/%d %-10s %s — %.2f с" % (i, len(todo), name, text, size / 48000), flush=True)


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else os.path.join(HERE, "audio"))

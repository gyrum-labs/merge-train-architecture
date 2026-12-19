#!/usr/bin/env python3
"""Synthesize per-slide narration for the VISlide deck with ElevenLabs.

Reads the talk track from notes.md (one "## N — Title" section per slide) and
writes narr/<n>.mp3 beside the deck. The key is read from the local env file
and never printed.
"""
import html as H
import json
import os
import re
import urllib.request

PRES = "/tmp/opencode/pres"
ENVFILES = [os.path.expanduser(p) for p in ("~/work/book/.env", "~/work/code-health/.env")]
VOICE_ID = "onwK4e9ZLuTAKqWW03F9"  # Daniel — professional male narrator
API = "https://api.elevenlabs.io/v1/text-to-speech"


def load_key():
    for path in ENVFILES:
        try:
            for line in open(path):
                line = line.strip()
                if line.startswith("ELEVENLABS_API_KEY="):
                    key = line.split("=", 1)[1].strip().strip('"').strip("'")
                    if key.startswith("sk_"):
                        return key
        except FileNotFoundError:
            continue
    raise SystemExit("no sk_ ELEVENLABS_API_KEY found in " + ", ".join(ENVFILES))


def slide_notes():
    md = open(os.path.join(PRES, "notes.md")).read()
    bodies = re.findall(r"^## \d+ — .*?\n\n(.*?)(?=\n## |\Z)", md, flags=re.S | re.M)
    return [H.unescape(b.strip()) for b in bodies]


def synth(key, text, out_path):
    body = json.dumps({
        "text": text,
        "model_id": "eleven_multilingual_v2",
        "voice_settings": {"stability": 0.5, "similarity_boost": 0.75, "style": 0.3,
                           "use_speaker_boost": True},
    }).encode()
    req = urllib.request.Request(
        API + "/" + VOICE_ID, data=body,
        headers={"xi-api-key": key, "Content-Type": "application/json"}, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=180) as r:
            data = r.read()
            if r.status != 200 or len(data) < 1000:
                return False, "HTTP %s (%d B)" % (r.status, len(data))
            open(out_path, "wb").write(data)
            return True, "%d KB" % (len(data) // 1024)
    except Exception as e:  # noqa: BLE001 - report any transport/API error verbatim
        return False, str(e)[:140]


def main():
    key = load_key()
    notes = slide_notes()
    os.makedirs(os.path.join(PRES, "narr"), exist_ok=True)
    ok = 0
    for i, text in enumerate(notes, 1):
        good, detail = synth(key, text, os.path.join(PRES, "narr", "%d.mp3" % i))
        print("slide %2d: %s %s" % (i, "OK" if good else "FAIL", detail))
        ok += 1 if good else 0
    print("synthesized %d/%d" % (ok, len(notes)))


if __name__ == "__main__":
    main()

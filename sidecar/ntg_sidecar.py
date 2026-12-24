#!/usr/bin/env python3
import array
import asyncio
import base64
import io
import json
import math
import os
import signal
import subprocess
import time
import urllib.request
import uuid
import wave
from pathlib import Path

from telethon import TelegramClient
from telethon.sessions import StringSession
from telethon.crypto import AuthKey
from telethon.tl.functions.account import UpdateStatusRequest

from pytgcalls import PyTgCalls
from pytgcalls.types import ChatUpdate, Direction, MediaStream, RecordStream, StreamFrames

SOCK = os.environ.get("NTG_SOCK", "/root/ntg-sidecar/sidecar.sock")
RECORD_DIR = Path(os.environ.get("NTG_RECORD_DIR", "/root/ntg-sidecar/records")).expanduser()
GREETING_FILE = os.environ.get("NTG_GREETING_FILE")
ACCOUNT = os.environ.get("NTG_ACCOUNT", "main")
CONFIG = Path(os.environ.get("NTG_CONFIG", "~/.tgmcp/config.json")).expanduser()
SESSION_FILE = Path(os.environ.get("NTG_SESSION_FILE", f"/root/ntg-sidecar/{ACCOUNT}.session")).expanduser()

SRC_RATE = 48000  # incoming PCM s16le mono rate
RMS_THRESHOLD = 500.0  # int16 RMS energy gate

CALL_CFG = {}
ASR_CFG = {}

STATE = {
    "state": "idle",
    "chat_id": None,
    "record_path": None,
    "record_bytes": 0,
    "monitor": None,
    "pcm_buf": bytearray(),
    "pcm_fh": None,
    "speaking_until": 0.0,
    "last_transcript": None,
    "last_reply": None,
    "in_pcm_bytes": 0,
}


def log(msg):
    print(f"[{time.strftime('%Y-%m-%d %H:%M:%S')}] {msg}", flush=True)


def load_account():
    with open(CONFIG) as f:
        cfg = json.load(f)
    for acc in cfg.get("accounts", []):
        if acc.get("name") == ACCOUNT:
            return acc
    raise RuntimeError(f"account {ACCOUNT} not found")


def build_session(session_dir):
    def opt_get(opt, key):
        for k, v in opt.items():
            if k.lower() == key.lower():
                return v
        return None

    with open(Path(session_dir).expanduser() / "session.json") as f:
        d = json.load(f)["Data"]
    dc = d["DC"]
    ip = None
    port = 443
    for opt in d["Config"]["DCOptions"]:
        if opt_get(opt, "ID") == dc and not opt_get(opt, "Ipv6"):
            ip = opt_get(opt, "IPAddress")
            port = opt_get(opt, "Port") or 443
            break
    if not ip:
        raise RuntimeError(f"no ipv4 endpoint for dc {dc}")
    session = StringSession()
    session.set_dc(dc, ip, int(port))
    session.auth_key = AuthKey(base64.b64decode(d["AuthKey"]))
    return session


def load_session(acct):
    if SESSION_FILE.exists():
        return StringSession(SESSION_FILE.read_text().strip())
    return build_session(acct["session_dir"])


def record_size():
    p = STATE["record_path"]
    if not p:
        return STATE["record_bytes"]
    try:
        return p.stat().st_size
    except OSError:
        return STATE["record_bytes"]


def load_pipeline_config():
    with open(CONFIG) as f:
        cfg = json.load(f)
    call = dict(cfg.get("call") or {})
    asr = dict(cfg.get("asr") or {})
    for acc in cfg.get("accounts", []):
        if acc.get("name") == ACCOUNT:
            call.update(acc.get("call") or {})
            asr.update(acc.get("asr") or {})
            break
    CALL_CFG.update(call)
    ASR_CFG.update(asr)


def _multipart(fields, files):
    boundary = "----ntg" + uuid.uuid4().hex
    parts = []
    for name, value in fields.items():
        if value is None:
            continue
        parts.append(
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"\r\n\r\n{value}\r\n".encode()
        )
    for name, (filename, content, ctype) in files.items():
        parts.append(
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"; filename=\"{filename}\"\r\nContent-Type: {ctype}\r\n\r\n".encode()
        )
        parts.append(content)
        parts.append(b"\r\n")
    parts.append(f"--{boundary}--\r\n".encode())
    return boundary, b"".join(parts)


def pcm_rms(pcm_bytes):
    samples = array.array("h")
    samples.frombytes(pcm_bytes[: len(pcm_bytes) - (len(pcm_bytes) % 2)])
    if not samples:
        return 0.0
    acc = 0
    for x in samples:
        acc += x * x
    return math.sqrt(acc / len(samples))


def pcm_to_wav_16k(pcm_bytes, src_rate=SRC_RATE):
    samples = array.array("h")
    samples.frombytes(pcm_bytes[: len(pcm_bytes) - (len(pcm_bytes) % 2)])
    factor = max(1, src_rate // 16000)
    out = samples[::factor]
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(out.tobytes())
    return buf.getvalue()


def post_asr(wav_bytes):
    endpoint = ASR_CFG.get("endpoint")
    if not endpoint:
        raise RuntimeError("asr.endpoint not configured")
    boundary, body = _multipart(
        {"model": ASR_CFG.get("model"), "language": ASR_CFG.get("language")},
        {"file": ("segment.wav", wav_bytes, "audio/wav")},
    )
    headers = {"Content-Type": f"multipart/form-data; boundary={boundary}"}
    if ASR_CFG.get("api_key"):
        headers["Authorization"] = f"Bearer {ASR_CFG['api_key']}"
    req = urllib.request.Request(endpoint, data=body, headers=headers, method="POST")
    with urllib.request.urlopen(req, timeout=120) as r:
        resp = json.loads(r.read().decode())
    return resp.get("text", "") or ""


def post_chat(transcript):
    ar = CALL_CFG.get("auto_reply") or {}
    endpoint = ar.get("endpoint")
    if not endpoint:
        raise RuntimeError("auto_reply.endpoint not configured")
    payload = {
        "model": ar.get("model"),
        "messages": [
            {"role": "system", "content": "你是千石ユノ，简短中文回复"},
            {"role": "user", "content": transcript},
        ],
    }
    headers = {"Content-Type": "application/json"}
    if ar.get("api_key"):
        headers["Authorization"] = f"Bearer {ar['api_key']}"
    req = urllib.request.Request(
        endpoint, data=json.dumps(payload).encode(), headers=headers, method="POST"
    )
    with urllib.request.urlopen(req, timeout=120) as r:
        resp = json.loads(r.read().decode())
    return resp["choices"][0]["message"]["content"] or ""


def post_tts(text):
    base = CALL_CFG.get("tts_url")
    if not base:
        raise RuntimeError("call.tts_url not configured")
    url = base.rstrip("/") + "/v1/audio/speech"
    payload = {"model": "tts-1", "input": text, "voice": "zh-CN-XiaoxiaoNeural"}
    req = urllib.request.Request(
        url,
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=120) as r:
        return r.read()


def audio_duration(path, default=4.0):
    try:
        out = subprocess.run(
            ["ffprobe", "-v", "error", "-show_entries", "format=duration",
             "-of", "default=nw=1:nk=1", str(path)],
            capture_output=True, text=True, timeout=10,
        )
        d = float(out.stdout.strip())
        if d > 0:
            return d
    except Exception:
        pass
    try:
        return max(1.0, Path(path).stat().st_size / 4000.0)
    except Exception:
        return default


async def play_and_guard(app, chat_id, path, default_dur=4.0):
    dur = audio_duration(path, default_dur)
    STATE["speaking_until"] = time.time() + dur + 1.0
    try:
        await app.play(chat_id, MediaStream(str(path)))
    except Exception as e:
        log(f"play error: {e!r}")


async def process_segment(app, chat_id, pcm_bytes):
    try:
        rms = pcm_rms(pcm_bytes)
        if rms < RMS_THRESHOLD:
            log(f"segment skip silent rms={rms:.0f}")
            return
        loop = asyncio.get_running_loop()
        wav = pcm_to_wav_16k(pcm_bytes)
        transcript = (await loop.run_in_executor(None, post_asr, wav)).strip()
        STATE["last_transcript"] = transcript
        log(f"asr transcript: {transcript!r}")
        if not transcript:
            return
        ar = CALL_CFG.get("auto_reply") or {}
        if not ar.get("enabled"):
            return
        reply = (await loop.run_in_executor(None, post_chat, transcript)).strip()
        STATE["last_reply"] = reply
        log(f"auto reply: {reply!r}")
        if not reply:
            return
        mp3 = await loop.run_in_executor(None, post_tts, reply)
        out = RECORD_DIR / f"reply-{int(time.time())}.mp3"
        out.write_bytes(mp3)
        await play_and_guard(app, chat_id, str(out))
    except Exception as e:
        log(f"segment pipeline error: {e!r}")


def handle_stream_frames(app, update):
    if STATE["state"] != "in_call":
        return
    if getattr(update, "direction", None) != Direction.INCOMING:
        return
    now = time.time()
    speaking = now < STATE.get("speaking_until", 0.0)
    fh = STATE.get("pcm_fh")
    wrote = False
    for fr in getattr(update, "frames", None) or []:
        data = getattr(fr, "frame", None)
        if not data:
            continue
        if fh is not None:
            try:
                fh.write(data)
                wrote = True
            except Exception:
                pass
        STATE["in_pcm_bytes"] += len(data)
        if speaking:
            continue
        STATE["pcm_buf"].extend(data)
    if wrote and fh is not None:
        try:
            fh.flush()
        except Exception:
            pass
    seg_bytes = int(CALL_CFG.get("segment_sec", 4)) * SRC_RATE * 2
    chat_id = STATE["chat_id"]
    while len(STATE["pcm_buf"]) >= seg_bytes and chat_id is not None:
        chunk = bytes(STATE["pcm_buf"][:seg_bytes])
        del STATE["pcm_buf"][:seg_bytes]
        asyncio.create_task(process_segment(app, chat_id, chunk))


async def monitor_record():
    while STATE["state"] == "in_call":
        await asyncio.sleep(5)
        size = record_size()
        STATE["record_bytes"] = size
        log(f"record file size: {size} bytes")


async def start_incoming(app, chat_id):
    if STATE["state"] != "idle":
        log(f"ignore incoming, current state={STATE['state']}")
        return
    RECORD_DIR.mkdir(parents=True, exist_ok=True)
    rec = RECORD_DIR / f"call-{int(time.time())}.pcm"
    try:
        fh = open(rec, "wb")
    except Exception as e:
        log(f"open pcm file error: {e!r}")
        fh = None
    STATE.update(
        state="in_call", chat_id=chat_id, record_path=rec, record_bytes=0,
        pcm_buf=bytearray(), pcm_fh=fh, speaking_until=0.0,
        last_transcript=None, last_reply=None, in_pcm_bytes=0,
    )
    log(f"incoming call from chat_id={chat_id}, recording pcm -> {rec}")
    greeting = Path(GREETING_FILE).expanduser() if GREETING_FILE else None
    if greeting and greeting.exists():
        await play_and_guard(app, chat_id, str(greeting), default_dur=4.0)
    else:
        STATE["speaking_until"] = time.time() + 4.0
        try:
            await app.play(chat_id)
        except Exception as e:
            log(f"play error: {e!r}")
    try:
        await app.record(chat_id, RecordStream(audio=True))
    except Exception as e:
        log(f"record error: {e!r}")
    STATE["monitor"] = asyncio.create_task(monitor_record())


async def end_call(chat_id, reason):
    if STATE["state"] == "idle":
        return
    if STATE["monitor"]:
        STATE["monitor"].cancel()
    fh = STATE.get("pcm_fh")
    if fh is not None:
        try:
            fh.flush()
            fh.close()
        except Exception:
            pass
    size = STATE.get("in_pcm_bytes", 0) or record_size()
    log(f"call ended ({reason}) chat_id={chat_id} final pcm size: {size} bytes")
    STATE.update(
        state="idle", chat_id=None, record_path=None, record_bytes=size,
        monitor=None, pcm_fh=None, pcm_buf=bytearray(), speaking_until=0.0,
    )


def register(app):
    @app.on_update()
    async def _on_update(client, update):
        try:
            if isinstance(update, StreamFrames):
                handle_stream_frames(app, update)
                return
            if not isinstance(update, ChatUpdate):
                return
            status, cid = update.status, update.chat_id
            if status & ChatUpdate.Status.INCOMING_CALL:
                await start_incoming(app, cid)
            elif status & (ChatUpdate.Status.DISCARDED_CALL | ChatUpdate.Status.BUSY_CALL):
                await end_call(cid, "remote end")
        except Exception as e:
            log(f"on_update error: {e!r}")


async def dispatch(app, req):
    cmd = req.get("cmd") or req.get("action") or req.get("type")
    if cmd == "status":
        return {
            "state": STATE["state"],
            "chat_id": STATE["chat_id"],
            "record_bytes": record_size(),
            "last_transcript": STATE.get("last_transcript"),
            "last_reply": STATE.get("last_reply"),
            "in_pcm_bytes": STATE.get("in_pcm_bytes", 0),
        }
    if cmd == "hangup":
        cid = req.get("chat_id", STATE["chat_id"])
        if cid is None:
            return {"ok": False, "error": "no active chat"}
        cid = int(cid)
        try:
            await app.leave_call(cid)
        except Exception as e:
            log(f"leave_call error: {e!r}")
        await end_call(cid, "local hangup")
        return {"ok": True, "chat_id": cid}
    if cmd == "call":
        uid = int(req["user_id"])
        await app.play(uid)
        STATE.update(state="calling", chat_id=uid)
        log(f"outgoing call to user_id={uid}")
        return {"ok": True, "chat_id": uid}
    if cmd == "speak":
        f = req.get("file")
        cid = req.get("chat_id", STATE["chat_id"])
        if cid is None:
            return {"ok": False, "error": "no active chat"}
        if not f or not Path(f).expanduser().exists():
            return {"ok": False, "error": "file not found"}
        await app.play(int(cid), MediaStream(str(Path(f).expanduser())))
        return {"ok": True}
    return {"ok": False, "error": "unknown command"}


async def handle_client(app, reader, writer):
    try:
        while True:
            line = (await reader.readline()).strip()
            if not line:
                break
            try:
                resp = await dispatch(app, json.loads(line))
            except Exception as e:
                resp = {"ok": False, "error": repr(e)}
            writer.write((json.dumps(resp) + "\n").encode())
            await writer.drain()
    except Exception as e:
        log(f"socket error: {e!r}")
    finally:
        try:
            writer.close()
            await writer.wait_closed()
        except Exception:
            pass


async def heartbeat(client):
    while True:
        try:
            await client(UpdateStatusRequest(offline=False))
        except Exception as e:
            log(f"heartbeat error: {e!r}")
        await asyncio.sleep(60)


async def main():
    from telethon.tl import alltlobjects
    alltlobjects.LAYER = int(os.environ.get("NTG_LAYER", "232"))
    acct = load_account()
    client = TelegramClient(load_session(acct), acct["api_id"], acct["api_hash"])
    await client.connect()
    if not await client.is_user_authorized():
        log("session not authorized")
    me = await client.get_me()
    log(f"logged in: id={me.id} username={me.username}")

    app = PyTgCalls(client)
    register(app)
    await app.start()
    log("PyTgCalls started")

    RECORD_DIR.mkdir(parents=True, exist_ok=True)
    asyncio.create_task(heartbeat(client))

    sock_path = Path(SOCK)
    sock_path.parent.mkdir(parents=True, exist_ok=True)
    if sock_path.exists():
        sock_path.unlink()
    server = await asyncio.start_unix_server(lambda r, w: handle_client(app, r, w), path=str(sock_path))
    log(f"socket listening at {sock_path}")

    stop = asyncio.Event()
    for sig in (signal.SIGTERM, signal.SIGINT):
        try:
            asyncio.get_running_loop().add_signal_handler(sig, stop.set)
        except NotImplementedError:
            pass
    await stop.wait()

    log("shutting down")
    server.close()
    await server.wait_closed()
    try:
        sock_path.unlink()
    except OSError:
        pass
    try:
        await app.stop()
    except Exception:
        pass
    try:
        await client.disconnect()
    except Exception:
        pass


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except Exception as e:
        log(f"fatal: {e!r}")

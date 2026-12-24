#!/usr/bin/env python3
import asyncio
import base64
import json
import os
from pathlib import Path

from telethon import TelegramClient
from telethon.sessions import StringSession
from telethon.crypto import AuthKey
from telethon.tl.functions.auth import ExportAuthorizationRequest, ImportAuthorizationRequest
from telethon.tl.functions.account import GetAuthorizationsRequest

ACCOUNT = os.environ.get("NTG_ACCOUNT", "main")
CONFIG = Path(os.environ.get("NTG_CONFIG", "~/.tgmcp/config.json")).expanduser()
SESSION_FILE = Path(os.environ.get("NTG_SESSION_FILE", f"/root/ntg-sidecar/{ACCOUNT}.session")).expanduser()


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
    return session, d


def dc_ipv4(d, target_dc):
    for opt in d["Config"]["DCOptions"]:
        for k, v in opt.items():
            if k.lower() == "id" and v == target_dc:
                ip = None
                ipv6 = False
                for kk, vv in opt.items():
                    lk = kk.lower()
                    if lk == "ipaddress":
                        ip = vv
                    elif lk == "ipv6":
                        ipv6 = vv
                if ip and not ipv6:
                    return ip
    return None


async def bootstrap():
    acct = load_account()
    src, data = build_session(acct["session_dir"])
    dc = src.dc_id

    # ExportAuthorization cannot target the current DC (DcIdInvalid); export to
    # a different DC and import there.
    target_dc = 2 if dc != 2 else 4
    target_ip = dc_ipv4(data, target_dc)
    if not target_ip:
        raise RuntimeError(f"no ipv4 endpoint for target dc {target_dc}")

    client1 = TelegramClient(src, acct["api_id"], acct["api_hash"])
    await client1.connect()
    try:
        me = await client1.get_me()
        if me is None:
            raise RuntimeError("source session not authorized")
        exported = await client1(ExportAuthorizationRequest(dc_id=target_dc))
        # Keep client1 connected until import + verification finish; only then
        # tear it down, so the source session stays alive throughout.
        new_session = StringSession()
        new_session.set_dc(target_dc, target_ip, 443)
        # ImportAuthorization must register the same auth key on the target DC, so
        # reuse the source session's AuthKey (same object/bytes) instead of a fresh one.
        new_session.auth_key = src.auth_key

        client2 = TelegramClient(new_session, acct["api_id"], acct["api_hash"])
        await client2.connect()
        try:
            authorization = await client2(ImportAuthorizationRequest(id=exported.id, bytes=exported.bytes))
            client2._authorized = True
            is_authorized = await client2.is_user_authorized()
            auth_key_empty = not new_session.auth_key
            try:
                auths = await client2(GetAuthorizationsRequest())
                auths_count = len(auths.authorizations)
            except Exception as e:
                auths_count = f"error({e!r})"
            print(
                f"debug: is_user_authorized={is_authorized} auth_key_empty={auth_key_empty} "
                f"authorizations={auths_count}",
                flush=True,
            )
            expected_id = authorization.user.id
            session_str = new_session.save()

            SESSION_FILE.parent.mkdir(parents=True, exist_ok=True)
            fd = os.open(str(SESSION_FILE), os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            try:
                os.write(fd, session_str.encode())
            finally:
                os.close(fd)
            os.chmod(str(SESSION_FILE), 0o600)
        finally:
            await client2.disconnect()

        # get_me() can be None right after ImportAuthorization even though the
        # authorization is valid, so verify by reconnecting from the saved string.
        verify_session = StringSession(SESSION_FILE.read_text().strip())
        client3 = TelegramClient(verify_session, acct["api_id"], acct["api_hash"])
        await client3.connect()
        try:
            me3 = await client3.get_me()
            verify_id = getattr(me3, "id", None)
            if me3 is None or verify_id != expected_id:
                try:
                    SESSION_FILE.unlink()
                except FileNotFoundError:
                    pass
                raise RuntimeError(f"session verify failed: id {verify_id} != {expected_id}")
            uid, username = verify_id, me3.username
        finally:
            await client3.disconnect()
    finally:
        await client1.disconnect()

    print(f"bootstrap ok: id={uid} username={username}", flush=True)


if __name__ == "__main__":
    asyncio.run(bootstrap())

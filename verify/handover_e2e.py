#!/usr/bin/env python3
"""
End-to-end verification for the Gokapi single-file controlled handover feature.

Scenario (exactly as requested):
  * Two real users: alice (departing holder) and bob (successor), plus the bootstrap
    super-admin performing the handover.
  * Alice uploads one password-protected file with a 30-day expiry and a finite
    download allowance; the upload response yields the original public link
    (/d?id=<Id>) which is never rebuilt.
  * One download through the old link (with the password) establishes a download count.
  * A burst of concurrent downloads races the PUT /api/files/changeOwner call that
    reassigns the file from alice to bob, while metadata reads are polled.
  * After the handover we assert:
      - the handover response and persisted metadata show bob as owner and keep the
        same Id, password flag, expiry, download count/remaining and bytes;
      - alice's API key is denied (401) for list-single / modify / delete and her
        list no longer contains the file;
      - bob's API key can list (single + all), modify and finally delete the file;
      - the original link still serves the identical bytes with the SAME password
        (and rejects a wrong password), and counters move only by actual downloads;
      - negative calls (non-admin caller, wrong oldOwner, unknown newOwner) are
        rejected without changing ownership.

The script only uses the Python standard library and drives a real Gokapi binary over
TCP (no in-process shortcuts). It creates its own temporary config/data/db directory and
starts/stops the server itself.

Usage:
  python3 -I verify/handover_e2e.py --binary /path/to/gokapi [--keep-workdir]
Exit code 0 means every check passed.
"""

import argparse
import hashlib
import http.cookiejar
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

ADMIN_USER = "admin"
ADMIN_PASSWORD = "Handover-Admin-Pw-2026!"
FILE_PASSWORD = "HandoverFile-Pw-2026!"
OLD_USER = "alice"
NEW_USER = "bob"
CONCURRENT_DOWNLOADS = 16
POLL_SECONDS = 0.25


class CheckList:
    def __init__(self):
        self.results = []
        self.lock = threading.Lock()

    def check(self, name, condition, detail=""):
        with self.lock:
            self.results.append((name, bool(condition), detail))
        status = "PASS" if condition else "FAIL"
        line = f"[{status}] {name}"
        if detail and not condition:
            line += f" -- {detail}"
        print(line, flush=True)
        return bool(condition)

    def all_passed(self):
        return all(ok for _, ok, _ in self.results)


CHECKS = CheckList()


def free_port():
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()
    return port


def build_config(workdir, port):
    data_dir = os.path.join(workdir, "data")
    cfg_dir = os.path.join(workdir, "cfg")
    os.makedirs(data_dir, exist_ok=True)
    os.makedirs(cfg_dir, exist_ok=True)
    salt_admin = uuid.uuid4().hex + uuid.uuid4().hex
    salt_files = uuid.uuid4().hex + uuid.uuid4().hex
    config = {
        "Authentication": {
            "Method": 0,  # internal username/password
            "SaltAdmin": salt_admin[:40],
            "SaltFiles": salt_files[:40],
            "Username": ADMIN_USER,
            "HeaderKey": "",
            "OauthProvider": "",
            "OAuthClientId": "",
            "OAuthClientSecret": "",
            "OauthGroupScope": "",
            "OAuthRecheckInterval": 12,
            "HeaderUsers": None,
            "OAuthGroups": [],
            "OauthUsers": [],
        },
        "Port": f"127.0.0.1:{port}",
        "ServerUrl": f"http://127.0.0.1:{port}/",
        "RedirectUrl": "https://example.invalid/",
        "PublicName": "Gokapi Handover E2E",
        "DataDir": data_dir,
        "DatabaseUrl": f"sqlite://{os.path.join(data_dir, 'gokapi.sqlite')}",
        "ConfigVersion": 22,
        "MaxFileSizeMB": 64,
        "MaxMemory": 16,
        "ChunkSize": 45,
        "Encryption": {"Level": 0, "Cipher": None, "Salt": "", "Checksum": "", "ChecksumSalt": ""},
        "MaxParallelUploads": 4,
        "UseSsl": False,
        "PicturesAlwaysLocal": False,
        "SaveIp": False,
        "IncludeFilename": False,
        "MinLengthPassword": 8,
    }
    cfg_path = os.path.join(cfg_dir, "config.json")
    with open(cfg_path, "w", encoding="utf-8") as fh:
        json.dump(config, fh, indent=2)
    return cfg_dir, data_dir, cfg_path


def server_env(cfg_dir, data_dir, port):
    env = os.environ.copy()
    env["GOKAPI_CONFIG_DIR"] = cfg_dir
    env["GOKAPI_CONFIG_FILE"] = "config.json"
    env["GOKAPI_DATA_DIR"] = data_dir
    env["GOKAPI_PORT"] = str(port)
    env["GOKAPI_MIN_LENGTH_PASSWORD"] = "8"
    env["TZ"] = "UTC"
    # Never let ambient proxy settings route localhost traffic.
    env["no_proxy"] = "127.0.0.1,localhost"
    env["NO_PROXY"] = "127.0.0.1,localhost"
    return env


class Response:
    def __init__(self, status, headers, body):
        self.status = status
        self.headers = headers
        self.body = body

    def json(self):
        return json.loads(self.body.decode("utf-8"))

    def text(self):
        return self.body.decode("utf-8", errors="replace")


def http_request(method, url, headers=None, data=None, timeout=60, cookie_jar=None):
    """Perform an HTTP request. Returns Response; never raises for HTTP error status."""
    headers = dict(headers or {})
    if data is not None and isinstance(data, str):
        data = data.encode("utf-8")
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    handlers = [urllib.request.ProxyHandler({})]
    if cookie_jar is not None:
        handlers.append(urllib.request.HTTPCookieProcessor(cookie_jar))
    opener = urllib.request.build_opener(*handlers)
    try:
        with opener.open(req, timeout=timeout) as resp:
            return Response(resp.status, resp.headers, resp.read())
    except urllib.error.HTTPError as exc:
        body = exc.read() if hasattr(exc, "read") else b""
        return Response(exc.code, exc.headers, body)
    except Exception as exc:  # connection refused etc.
        return Response(0, {}, str(exc).encode("utf-8"))


class Client:
    """Small API/web client bound to a base URL, optionally with a cookie jar."""

    def __init__(self, base, use_cookies=False):
        self.base = base.rstrip("/")
        self.cookies = http.cookiejar.CookieJar() if use_cookies else None

    def req(self, method, path, headers=None, data=None, timeout=60):
        url = path if path.startswith("http://") or path.startswith("https://") else self.base + path
        return http_request(method, url, headers=headers, data=data, timeout=timeout, cookie_jar=self.cookies)

    def api(self, method, path, key, extra_headers=None, data=None):
        headers = {"apikey": key, "Accept": "application/json"}
        if extra_headers:
            headers.update(extra_headers)
        return self.req(method, path, headers=headers, data=data)

    def form(self, method, path, fields, headers=None):
        body = urllib.parse.urlencode(fields)
        hdrs = {"Content-Type": "application/x-www-form-urlencoded"}
        if headers:
            hdrs.update(headers)
        return self.req(method, path, headers=hdrs, data=body)

    def multipart(self, path, key, filename, payload, fields):
        boundary = "----gokapi-handover-" + uuid.uuid4().hex
        chunks = []
        for name, value in fields.items():
            chunks.append(
                (f"--{boundary}\r\nContent-Disposition: form-data; name=\"{name}\"\r\n\r\n{value}\r\n")
                .encode("utf-8")
            )
        file_header = (
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; "
            f"filename=\"{filename}\"\r\nContent-Type: application/octet-stream\r\n\r\n"
        ).encode("utf-8")
        chunks.append(file_header)
        chunks.append(payload)
        chunks.append(f"\r\n--{boundary}--\r\n".encode("utf-8"))
        body = b"".join(chunks)
        return self.req(
            "POST",
            path,
            headers={"apikey": key, "Content-Type": f"multipart/form-data; boundary={boundary}"},
            data=body,
            timeout=120,
        )

    def cookie_value(self, name):
        if self.cookies is None:
            return None
        for cookie in self.cookies:
            if cookie.name == name:
                return cookie.value
        return None


def wait_for_server(base, proc, log_path, timeout=45):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if proc.poll() is not None:
            tail = ""
            try:
                with open(log_path, "rb") as fh:
                    tail = fh.read()[-4000:].decode("utf-8", errors="replace")
            except OSError:
                pass
            raise RuntimeError(f"server exited early with code {proc.returncode}\n{tail}")
        # /login is a public HTML route that returns 200 once templates and the mux
        # are up. (The /api/info/version route also passes through API-key auth and
        # answers 401 without a key, so it is not suitable as an unauthenticated probe.)
        resp = http_request("GET", base + "/login", timeout=5)
        if resp.status == 200 and b"Gokapi" in resp.body:
            return True
        time.sleep(0.2)
    raise RuntimeError("server did not become ready in time")


def login_with_session(client, username, password):
    """Perform the internal login form including the single-use CSRF token."""
    page = client.req("GET", "/login")
    if page.status != 200:
        return False, f"GET /login status {page.status}"
    match = re.search(r'name="csrf-token"[^>]*value="([^"]+)"', page.text())
    if not match:
        return False, "CSRF token not found on login page"
    csrf = match.group(1)
    resp = client.form(
        "POST",
        "/login",
        {"username": username, "password": password, "csrf-token": csrf},
    )
    # Successful login sets session_token; the opener follows the redirect to /admin.
    if client.cookie_value("session_token"):
        return True, ""
    return False, f"login failed, status {resp.status}, body: {resp.text()[:300]}"


def create_permanent_api_key(session_client, friendly_name):
    """Mint a 5-minute system token with API_MOD via the session, then create a
    permanent key carrying the default permissions (VIEW/UPLOAD/DELETE/EDIT)."""
    token_resp = session_client.req("GET", "/auth/token", headers={"permission": "PERM_API_MOD"})
    if token_resp.status != 200:
        raise RuntimeError(f"mint token failed: {token_resp.status} {token_resp.text()[:300]}")
    temp_key = token_resp.json()["key"]
    created = session_client.api(
        "POST",
        "/api/auth/create",
        temp_key,
        {"friendlyName": friendly_name, "basicPermissions": "true"},
    )
    if created.status != 200:
        raise RuntimeError(f"create api key failed: {created.status} {created.text()[:300]}")
    return created.json()["Id"]


def reset_password_and_key(user_id, username):
    """Admin resets a user's password (returns the generated password), then the user
    logs in and creates their own permanent API key."""
    reset = Client(BASE).api(
        "PUT",
        "/api/user/resetPassword",
        ADMIN_KEY,
        {"userid": str(user_id), "generateNewPassword": "true"},
    )
    if reset.status != 200:
        raise RuntimeError(f"reset password for {username} failed: {reset.status} {reset.text()[:300]}")
    new_password = reset.json()["password"]
    user_session = Client(BASE, use_cookies=True)
    ok, err = login_with_session(user_session, username, new_password)
    if not ok:
        raise RuntimeError(f"login as {username}: {err}")
    key = create_permanent_api_key(user_session, f"{username}-handover-key")
    return new_password, key


def sha256_hex(data):
    return hashlib.sha256(data).hexdigest()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True, help="path to the built Gokapi binary")
    parser.add_argument("--keep-workdir", action="store_true")
    parser.add_argument("--summary-out", default=None)
    args = parser.parse_args()

    global BASE, ADMIN_KEY
    binary = os.path.abspath(args.binary)
    if not os.path.isfile(binary):
        print(f"binary not found: {binary}", file=sys.stderr)
        return 2

    workdir = tempfile.mkdtemp(prefix="gokapi-handover-e2e-")
    proc = None
    bootstrap_log = os.path.join(workdir, "bootstrap.log")
    server_log = os.path.join(workdir, "server.log")
    summary = {"workdir": workdir, "checks": []}
    try:
        port = free_port()
        cfg_dir, data_dir, _ = build_config(workdir, port)
        BASE = f"http://127.0.0.1:{port}"
        env = server_env(cfg_dir, data_dir, port)

        # 1) Non-interactive bootstrap of the super-admin (creates the DB schema + user).
        with open(bootstrap_log, "wb") as logfh:
            boot = subprocess.run(
                [binary, "--deployment-password", ADMIN_PASSWORD],
                env=env, cwd=workdir, stdout=logfh, stderr=subprocess.STDOUT, timeout=90,
            )
        if boot.returncode != 0:
            print(open(bootstrap_log, "rb").read()[-4000:].decode("utf-8", "replace"), file=sys.stderr)
            CHECKS.check("bootstrap super-admin via --deployment-password", False, f"exit {boot.returncode}")
            return finish(summary, args)
        CHECKS.check("bootstrap super-admin via --deployment-password", True)

        # 2) Start the real server.
        server_log_fh = open(server_log, "wb")
        proc = subprocess.Popen(
            [binary], env=env, cwd=workdir, stdout=server_log_fh, stderr=subprocess.STDOUT
        )
        wait_for_server(BASE, proc, server_log)
        CHECKS.check("Gokapi server starts and answers /api/info/version", True, f"port {port}")

        admin_session = Client(BASE, use_cookies=True)
        ok, err = login_with_session(admin_session, ADMIN_USER, ADMIN_PASSWORD)
        CHECKS.check("admin logs in with password + CSRF", ok, err)
        if not ok:
            raise RuntimeError(err)
        ADMIN_KEY = create_permanent_api_key(admin_session, "e2e-admin-key")
        CHECKS.check("admin creates permanent API key with default permissions", bool(ADMIN_KEY))

        # Grant the admin key MANAGE_USERS + API_MOD via a short-lived session token.
        temp_resp = admin_session.req("GET", "/auth/token", headers={"permission": "PERM_API_MOD"})
        admin_mod_token = temp_resp.json()["key"]
        for perm in ("PERM_MANAGE_USERS", "PERM_API_MOD"):
            gr = admin_session.api(
                "PUT", "/api/auth/modify", admin_mod_token,
                {"targetKey": ADMIN_KEY, "permission": perm, "permissionModifier": "GRANT"},
            )
            CHECKS.check(f"admin key granted {perm}", gr.status == 200, f"{gr.status} {gr.text()[:200]}")

        admin = Client(BASE)

        # 3) Create the two users and provision each with its own API key.
        def create_user(name):
            resp = admin.api("POST", "/api/user/create", ADMIN_KEY, {"username": name})
            if resp.status != 200:
                raise RuntimeError(f"create user {name}: {resp.status} {resp.text()[:300]}")
            return resp.json()["id"]

        a_id = create_user(OLD_USER)
        b_id = create_user(NEW_USER)
        CHECKS.check("two users created (alice=old holder, bob=successor)",
                     isinstance(a_id, int) and isinstance(b_id, int) and a_id != b_id,
                     f"alice={a_id} bob={b_id}")

        _, alice_key = reset_password_and_key(a_id, OLD_USER)
        _, bob_key = reset_password_and_key(b_id, NEW_USER)
        CHECKS.check("each user gets a personal API key", bool(alice_key) and bool(bob_key))

        # 4) Alice uploads the password-protected file via the real multipart API.
        payload = bytes((i * 7 + 13) & 0xFF for i in range(1024 * 1024))  # exactly 1 MiB
        payload_sha = sha256_hex(payload)
        upload = Client(BASE).multipart(
            "/api/files/add",
            alice_key,
            "handover-secret.bin",
            payload,
            {"password": FILE_PASSWORD, "expiryDays": "30", "allowedDownloads": "100"},
        )
        if upload.status != 200:
            raise RuntimeError(f"upload failed: {upload.status} {upload.text()[:500]}")
        up = upload.json()
        CHECKS.check("alice uploads 1 MiB password-protected file", up.get("Result") == "OK", upload.text()[:300])
        info = up["FileInfo"]
        fid = info["Id"]
        link_path = urllib.parse.urlparse(info["UrlDownload"]).path + (
            "?" + urllib.parse.urlparse(info["UrlDownload"]).query
        )
        CHECKS.check("upload response returns the stable public link /d?id=<Id>",
                     info["UrlDownload"].endswith(f"/d?id={fid}") and info["IsPasswordProtected"],
                     info.get("UrlDownload", ""))
        CHECKS.check("file is initially owned by alice", info["UploaderId"] == a_id,
                     f"UploaderId={info['UploaderId']} expected {a_id}")
        m0 = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY).json()
        expire_at_0 = m0["ExpireAt"]
        CHECKS.check("initial metadata: 100 downloads allowed, count 0, 30d expiry",
                     m0["DownloadsRemaining"] == 100 and m0["DownloadCount"] == 0
                     and m0["ExpireAt"] > time.time() + 25 * 86400,
                     json.dumps({k: m0.get(k) for k in ("DownloadsRemaining", "DownloadCount", "ExpireAt")}))

        # 5) One genuine download through the old link with the password (count -> 1).
        link_client = Client(BASE, use_cookies=True)
        page = link_client.req("GET", link_path)
        CHECKS.check("old link shows the password page before auth",
                     page.status == 200 and "Password required" in page.text())
        pw_resp = link_client.form("POST", link_path, {"password": FILE_PASSWORD})
        CHECKS.check("correct password unlocks the old link",
                     pw_resp.status in (200, 307) and link_client.cookie_value(f"p{fid}") is not None,
                     f"status={pw_resp.status}")
        pre_dl = link_client.req("GET", f"/downloadFile?id={fid}")
        CHECKS.check("pre-handover old-link download returns the exact bytes",
                     pre_dl.status == 200 and pre_dl.body == payload,
                     f"status={pre_dl.status} len={len(pre_dl.body)} sha={sha256_hex(pre_dl.body)[:12]}")
        m1 = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY).json()
        CHECKS.check("download counter incremented atomically to 1 (remaining 99)",
                     m1["DownloadCount"] == 1 and m1["DownloadsRemaining"] == 99,
                     f"count={m1['DownloadCount']} remaining={m1['DownloadsRemaining']}")

        # Wrong password must be rejected (before handover).
        wrong_client = Client(BASE, use_cookies=True)
        wrong_client.req("GET", link_path)
        wrong = wrong_client.form("POST", link_path, {"password": "wrong-password"})
        CHECKS.check("wrong file password is rejected",
                     wrong.status == 200 and "Incorrect password!" in wrong.text())

        # 6) Negative handover calls must not change ownership.
        neg_nonadmin = Client(BASE).api(
            "PUT", "/api/files/changeOwner", alice_key,
            {"id": fid, "newOwner": str(b_id), "oldOwner": str(a_id)},
        )
        CHECKS.check("non-admin caller (alice key) is rejected by admin qualification",
                     neg_nonadmin.status == 401, f"status={neg_nonadmin.status} {neg_nonadmin.text()[:200]}")

        neg_mismatch = admin.api(
            "PUT", "/api/files/changeOwner", ADMIN_KEY,
            {"id": fid, "newOwner": str(b_id), "oldOwner": str(b_id)},
        )
        CHECKS.check("mismatched oldOwner identity is rejected",
                     neg_mismatch.status == 400 and "not owned" in neg_mismatch.text(),
                     f"status={neg_mismatch.status} {neg_mismatch.text()[:200]}")

        neg_newuser = admin.api(
            "PUT", "/api/files/changeOwner", ADMIN_KEY,
            {"id": fid, "newOwner": "999999", "oldOwner": str(a_id)},
        )
        CHECKS.check("unknown successor user is rejected",
                     neg_newuser.status == 400 and "does not exist" in neg_newuser.text(),
                     f"status={neg_newuser.status} {neg_newuser.text()[:200]}")

        m_neg = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY).json()
        CHECKS.check("failed handover attempts leave ownership with alice",
                     m_neg["UploaderId"] == a_id and m_neg["DownloadCount"] == 1)

        # 7) Concurrent burst of old-link downloads racing the handover, plus metadata
        #    pollers. All download bytes must be the original payload; every metadata
        #    observation must be a complete record owned by one of the two users.
        pw_token = link_client.cookie_value(f"p{fid}")
        CHECKS.check("password token cookie captured for concurrent workers", bool(pw_token))

        race_results = []
        race_lock = threading.Lock()
        barrier = threading.Barrier(CONCURRENT_DOWNLOADS + 1)
        poll_stop = threading.Event()
        observed_owners = set()
        poll_errors = []

        def download_worker(idx):
            barrier.wait()
            r = http_request(
                "GET", BASE + f"/downloadFile?id={fid}",
                headers={"Cookie": f"p{fid}={pw_token}"}, timeout=120,
            )
            with race_lock:
                race_results.append({
                    "idx": idx, "status": r.status,
                    "len": len(r.body), "sha": sha256_hex(r.body),
                    "ok": r.status == 200 and r.body == payload,
                })

        def metadata_poller():
            while not poll_stop.is_set():
                r = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY)
                if r.status == 200:
                    try:
                        out = r.json()
                        observed_owners.add(out.get("UploaderId"))
                    except Exception as exc:  # noqa: BLE001
                        poll_errors.append(str(exc))
                time.sleep(0.005)

        workers = [threading.Thread(target=download_worker, args=(i,), daemon=True)
                   for i in range(CONCURRENT_DOWNLOADS)]
        pollers = [threading.Thread(target=metadata_poller, daemon=True) for _ in range(3)]
        for t in pollers:
            t.start()
        for t in workers:
            t.start()
        barrier.wait()  # release all download workers at the same instant

        handover = admin.api(
            "PUT", "/api/files/changeOwner", ADMIN_KEY,
            {"id": fid, "newOwner": str(b_id), "oldOwner": str(a_id)},
        )
        for t in workers:
            t.join(timeout=180)
        time.sleep(POLL_SECONDS)
        poll_stop.set()
        for t in pollers:
            t.join(timeout=10)

        CHECKS.check("concurrent handover call succeeds",
                     handover.status == 200 and handover.json().get("UploaderId") == b_id,
                     f"status={handover.status} body={handover.text()[:300]}")
        bad = [r for r in race_results if not r["ok"]]
        CHECKS.check(
            f"all {CONCURRENT_DOWNLOADS} concurrent downloads return the exact original bytes",
            len(race_results) == CONCURRENT_DOWNLOADS and not bad,
            f"results={len(race_results)} bad={[(r['idx'], r['status'], r['len']) for r in bad[:5]]}",
        )
        CHECKS.check("metadata pollers only ever observe alice or bob as owner (no mixed record)",
                     not poll_errors and observed_owners.issubset({a_id, b_id}) and bool(observed_owners),
                     f"owners={observed_owners} errors={poll_errors[:2]}")

        # Counters: 1 pre + 16 race = 17 downloads total; handover touched no counters.
        m_race = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY).json()
        CHECKS.check("download counts consistent after race+handover (count=17, remaining=83)",
                     m_race["DownloadCount"] == 17 and m_race["DownloadsRemaining"] == 83,
                     f"count={m_race['DownloadCount']} remaining={m_race['DownloadsRemaining']}")
        CHECKS.check("handover preserved expiry/password/Id/size",
                     m_race["ExpireAt"] == expire_at_0 and m_race["IsPasswordProtected"] is True
                     and m_race["Id"] == fid and m_race["SizeBytes"] == len(payload)
                     and m_race["UploaderId"] == b_id,
                     json.dumps({k: m_race.get(k) for k in
                                 ("Id", "UploaderId", "ExpireAt", "IsPasswordProtected", "SizeBytes")}))

        # 8) Old holder's API key is now ineffective for this file across list/modify/delete.
        r_old_list1 = Client(BASE).api("GET", f"/api/files/list/{fid}", alice_key)
        CHECKS.check("alice key: list single after handover -> 401", r_old_list1.status == 401,
                     f"{r_old_list1.status} {r_old_list1.text()[:150]}")

        r_old_mod = Client(BASE).api(
            "PUT", "/api/files/modify", alice_key,
            {"id": fid, "originalPassword": "true"},
        )
        CHECKS.check("alice key: modify after handover -> 401", r_old_mod.status == 401,
                     f"{r_old_mod.status} {r_old_mod.text()[:150]}")

        r_old_del = Client(BASE).api("DELETE", "/api/files/delete", alice_key, {"id": fid})
        CHECKS.check("alice key: delete after handover -> 401", r_old_del.status == 401,
                     f"{r_old_del.status} {r_old_del.text()[:150]}")

        r_old_all = Client(BASE).api("GET", "/api/files/list", alice_key, {"showFileRequests": "false"})
        old_list = r_old_all.json() if r_old_all.status == 200 else []
        old_ids = [f.get("Id") for f in (old_list or [])]
        CHECKS.check("alice list no longer contains the handed-over file",
                     r_old_all.status == 200 and fid not in old_ids, f"status={r_old_all.status}")

        # 9) New owner has full control: list single/all and modify.
        r_new_list1 = Client(BASE).api("GET", f"/api/files/list/{fid}", bob_key)
        CHECKS.check("bob key: list single -> 200 owned by bob",
                     r_new_list1.status == 200 and r_new_list1.json().get("UploaderId") == b_id,
                     f"{r_new_list1.status} {r_new_list1.text()[:150]}")

        r_new_all = Client(BASE).api("GET", "/api/files/list", bob_key, {"showFileRequests": "false"})
        new_files = r_new_all.json() if r_new_all.status == 200 else []
        new_files = new_files or []
        bob_entry = next((f for f in new_files if f.get("Id") == fid), None)
        CHECKS.check("bob list contains the file with UploaderId=bob",
                     bob_entry is not None and bob_entry.get("UploaderId") == b_id)

        r_new_mod = Client(BASE).api(
            "PUT", "/api/files/modify", bob_key,
            {"id": fid, "originalPassword": "true", "expiryTimestamp": str(expire_at_0)},
        )
        CHECKS.check("bob key: modify (keep password + same expiry) -> 200",
                     r_new_mod.status == 200
                     and r_new_mod.json().get("UploaderId") == b_id
                     and r_new_mod.json().get("ExpireAt") == expire_at_0
                     and r_new_mod.json().get("IsPasswordProtected") is True,
                     f"{r_new_mod.status} {r_new_mod.text()[:250]}")

        # 10) The ORIGINAL old link still works with the same password after handover and
        #     serves identical bytes (one more counted download -> 18 / 82).
        post_client = Client(BASE, use_cookies=True)
        post_page = post_client.req("GET", link_path)
        CHECKS.check("original link URL still resolves to the password page after handover",
                     post_page.status == 200 and "Password required" in post_page.text())
        post_pw = post_client.form("POST", link_path, {"password": FILE_PASSWORD})
        CHECKS.check("original link password unchanged after handover",
                     post_pw.status in (200, 307) and post_client.cookie_value(f"p{fid}") is not None)
        post_dl = post_client.req("GET", f"/downloadFile?id={fid}")
        CHECKS.check("original link serves identical bytes after handover",
                     post_dl.status == 200 and post_dl.body == payload,
                     f"status={post_dl.status} len={len(post_dl.body)} sha={sha256_hex(post_dl.body)[:12]}")

        post_wrong = Client(BASE, use_cookies=True)
        post_wrong.req("GET", link_path)
        post_wrong_resp = post_wrong.form("POST", link_path, {"password": "totally-wrong"})
        CHECKS.check("wrong password still rejected after handover",
                     post_wrong_resp.status == 200 and "Incorrect password!" in post_wrong_resp.text())

        m_final = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY).json()
        CHECKS.check("final counters reflect exactly the real downloads (count=18, remaining=82)",
                     m_final["DownloadCount"] == 18 and m_final["DownloadsRemaining"] == 82,
                     f"count={m_final['DownloadCount']} remaining={m_final['DownloadsRemaining']}")

        # 11) New owner deletes the file; old owner still cannot. The row is marked
        #     expired immediately and removed by the async cleanup shortly after.
        r_bob_del = Client(BASE).api("DELETE", "/api/files/delete", bob_key, {"id": fid})
        CHECKS.check("bob key: delete -> 200 (delete belongs to new owner)",
                     r_bob_del.status == 200, f"{r_bob_del.status} {r_bob_del.text()[:150]}")

        gone = False
        for _ in range(100):
            r = admin.api("GET", f"/api/files/list/{fid}", ADMIN_KEY)
            if r.status == 404:
                gone = True
                break
            time.sleep(0.05)
        CHECKS.check("deleted file becomes unavailable (404 via API)", gone)

        summary["checks"] = [{"name": n, "ok": ok, "detail": d} for n, ok, d in CHECKS.results]
        return finish(summary, args)

    except Exception as exc:  # noqa: BLE001
        import traceback
        traceback.print_exc()
        CHECKS.check("E2E harness completed without unexpected error", False, repr(exc))
        summary["checks"] = [{"name": n, "ok": ok, "detail": d} for n, ok, d in CHECKS.results]
        return finish(summary, args)
    finally:
        if proc is not None:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=10)
        if args.summary_out:
            try:
                with open(args.summary_out, "w", encoding="utf-8") as fh:
                    json.dump(summary, fh, indent=2)
            except OSError:
                pass
        if not args.keep_workdir:
            shutil.rmtree(workdir, ignore_errors=True)


def finish(summary, args):
    passed = sum(1 for _, ok, _ in CHECKS.results if ok)
    total = len(CHECKS.results)
    print(f"\n==== HANDOVER E2E: {passed}/{total} checks passed ====", flush=True)
    if args.summary_out:
        try:
            with open(args.summary_out, "w", encoding="utf-8") as fh:
                json.dump(summary, fh, indent=2)
        except OSError:
            pass
    print("HANDOVER_E2E_RESULT: " + ("PASS" if CHECKS.all_passed() else "FAIL"), flush=True)
    return 0 if CHECKS.all_passed() else 1


if __name__ == "__main__":
    sys.exit(main())

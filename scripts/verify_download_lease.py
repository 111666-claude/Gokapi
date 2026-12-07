#!/usr/bin/env python3
"""End-to-end verification for Gokapi download leases.

Drives a running Gokapi instance through the exact scenarios from the task:
  1. Two Range segments of one lease reassemble the original bytes and
     consume exactly one quota / one download count.
  2. A broken-line retry that only carries the lease cookie works and keeps
     the quota at one occupation.
  3. A lease token cannot be borrowed by a client with a different
     User-Agent/IP binding.
  4. Concurrent unfamiliar clients are bounded by the remaining quota.
  5. After a server restart (--restart-check), stale tokens are not accepted
     as the same lease and the durable counters cannot over-issue.

The seeded files must use the deterministic content pattern byte[i] = i % 256
and be created with the temporary seeder used during development (or any
seeder producing that pattern). The script only uses the Python standard
library and runs with `python3 -I` compatible code.

Examples:
  python3 scripts/verify_download_lease.py verify \
      --base-url http://127.0.0.1:53911 \
      --db-path /tmp/gokapi-lease-live/data/gokapi.sqlite \
      --state-file /tmp/gokapi-lease-live/lease-state.json
  # restart the gokapi process, then:
  python3 scripts/verify_download_lease.py restart-check \
      --base-url http://127.0.0.1:53911 \
      --db-path /tmp/gokapi-lease-live/data/gokapi.sqlite \
      --state-file /tmp/gokapi-lease-live/lease-state.json
"""

import argparse
import concurrent.futures
import http.client
import json
import sqlite3
import sys
import threading
import time
from urllib.parse import urlparse

HEADER_LEASE = "X-Gokapi-Download-Lease"
COOKIE_PREFIX = "gokapi_dl_lease_"

_failures = 0
_checks = 0
_print_lock = threading.Lock()


def check(name, condition, detail=""):
    global _failures, _checks
    _checks += 1
    with _print_lock:
        status = "PASS" if condition else "FAIL"
        if not condition:
            _failures += 1
        print(f"[{status}] {name}" + (f" -- {detail}" if detail and not condition else ""))


def expected_byte(index):
    return index % 256


def expected_slice(start, end):
    """Expected inclusive byte range [start, end]."""
    return bytes(expected_byte(i) for i in range(start, end + 1))


class Client:
    def __init__(self, base_url, user_agent):
        parsed = urlparse(base_url)
        self.host = parsed.hostname
        self.port = parsed.port or (443 if parsed.scheme == "https" else 80)
        self.scheme = parsed.scheme
        self.user_agent = user_agent

    def request(self, path, headers=None, timeout=30):
        """Returns (status, headers, body). Does not follow redirects."""
        conn_cls = http.client.HTTPSConnection if self.scheme == "https" else http.client.HTTPConnection
        conn = conn_cls(self.host, self.port, timeout=timeout)
        hdrs = {"User-Agent": self.user_agent, "Connection": "close"}
        if headers:
            hdrs.update(headers)
        try:
            conn.request("GET", path, headers=hdrs)
            resp = conn.getresponse()
            body = resp.read()
            return resp.status, resp.getheaders(), body
        finally:
            conn.close()


def header(headers, name):
    name_lower = name.lower()
    for key, value in headers:
        if key.lower() == name_lower:
            return value
    return ""


def cookies_from(headers):
    """Extract name->value from Set-Cookie headers."""
    result = {}
    for key, value in headers:
        if key.lower() == "set-cookie":
            first = value.split(";", 1)[0]
            if "=" in first:
                k, v = first.split("=", 1)
                result[k.strip()] = v.strip()
    return result


def db_counters(db_path, file_id):
    if not db_path:
        return None
    uri = f"file:{db_path}?mode=ro"
    conn = sqlite3.connect(uri, uri=True, timeout=10)
    try:
        row = conn.execute(
            "SELECT DownloadsRemaining, DownloadCount FROM FileMetaData WHERE Id = ?",
            (file_id,),
        ).fetchone()
    finally:
        conn.close()
    if row is None:
        return None
    return int(row[0]), int(row[1])


def wait_ready(base_url, timeout_s=40):
    client = Client(base_url, "lease-verify-wait")
    deadline = time.time() + timeout_s
    while time.time() < deadline:
        try:
            status, _, _ = client.request("/index", timeout=3)
            if status in (200, 307):
                return True
        except OSError:
            pass
        time.sleep(0.5)
    return False


def scenario_two_ranges(args, state):
    file_id = args.two_id
    size = 200000
    client = Client(args.base_url, "py-lease-client-A")
    path = f"/downloadFile?id={file_id}"

    status, hdrs, body = client.request(path, {"Range": f"bytes=0-{size // 2 - 1}"})
    check("two-range seg1 status 206", status == 206, f"got {status}")
    check("two-range seg1 Content-Range",
          header(hdrs, "Content-Range") == f"bytes 0-{size // 2 - 1}/{size}",
          header(hdrs, "Content-Range"))
    check("two-range seg1 bytes", body == expected_slice(0, size // 2 - 1),
          f"len={len(body)}")
    token = header(hdrs, HEADER_LEASE)
    check("two-range seg1 issues lease token", bool(token))
    cookies = cookies_from(hdrs)
    cookie_name = COOKIE_PREFIX + file_id
    check("two-range seg1 sets lease cookie", cookies.get(cookie_name) == token,
          f"cookie={cookies.get(cookie_name)!r} token={token!r}")

    second_start = size // 2
    status, hdrs2, body2 = client.request(path, {
        "Range": f"bytes={second_start}-{size - 1}",
        HEADER_LEASE: token,
    })
    check("two-range seg2 status 206", status == 206, f"got {status}")
    check("two-range seg2 Content-Range",
          header(hdrs2, "Content-Range") == f"bytes {second_start}-{size - 1}/{size}",
          header(hdrs2, "Content-Range"))
    check("two-range seg2 bytes", body2 == expected_slice(second_start, size - 1),
          f"len={len(body2)}")

    assembled = body + body2
    check("two-range reassembly equals original",
          len(assembled) == size and assembled == expected_slice(0, size - 1),
          f"len={len(assembled)}")

    # Late retry of segment 1 under the same lease.
    status, _, body3 = client.request(path, {
        "Range": f"bytes=0-{size // 2 - 1}",
        HEADER_LEASE: token,
    })
    check("two-range retry seg1 status 206", status == 206, f"got {status}")
    check("two-range retry seg1 bytes", body3 == expected_slice(0, size // 2 - 1))

    counters = db_counters(args.db_path, file_id)
    if counters:
        remaining, count = counters
        check("two-range quota decremented once (remaining 2 of 3)", remaining == 2,
              f"remaining={remaining}")
        check("two-range download count is 1", count == 1, f"count={count}")

    state["two_token"] = token
    state["two_id"] = file_id


def scenario_cookie_retry(args):
    file_id = args.cookie_id
    size = 50000
    client = Client(args.base_url, "py-lease-cookie-client-B")
    path = f"/downloadFile?id={file_id}"

    status, hdrs, seg1 = client.request(path, {"Range": f"bytes=0-{size // 2 - 1}"})
    check("cookie seg1 status 206", status == 206, f"got {status}")
    check("cookie seg1 bytes", seg1 == expected_slice(0, size // 2 - 1))
    cookies = cookies_from(hdrs)
    cookie_name = COOKIE_PREFIX + file_id
    token = cookies.get(cookie_name, "")
    check("cookie channel stores lease cookie", bool(token))

    # Broken-line simulation: open a small range with the same lease cookie
    # (as a browser resume would) and discard it; the retry below is the real
    # resume that reassembles the file.
    broken = Client(args.base_url, "py-lease-cookie-client-B")
    st, _, _ = broken.request(path, {
        "Range": "bytes=0-99",
        "Cookie": f"{cookie_name}={token}",
    })
    check("broken partial request answered", st in (206, 200), f"status={st}")

    # Retry the first segment presenting only the cookie.
    status, _, retry1 = client.request(path, {
        "Range": f"bytes=0-{size // 2 - 1}",
        "Cookie": f"{cookie_name}={token}",
    })
    check("cookie retry seg1 status 206", status == 206, f"got {status}")
    check("cookie retry seg1 bytes", retry1 == expected_slice(0, size // 2 - 1))

    status, _, seg2 = client.request(path, {
        "Range": f"bytes={size // 2}-{size - 1}",
        "Cookie": f"{cookie_name}={token}",
    })
    check("cookie seg2 status 206", status == 206, f"got {status}")
    check("cookie seg2 bytes", seg2 == expected_slice(size // 2, size - 1))
    check("cookie retry reassembly",
          retry1 + seg2 == expected_slice(0, size - 1))

    counters = db_counters(args.db_path, file_id)
    if counters:
        remaining, count = counters
        check("cookie lease consumed one quota (remaining 1 of 2)", remaining == 1,
              f"remaining={remaining}")
        check("cookie lease download count is 1", count == 1, f"count={count}")


def scenario_stranger(args):
    file_id = args.borrow_id
    size = 8000
    owner = Client(args.base_url, "py-lease-owner-C")
    path = f"/downloadFile?id={file_id}"

    status, hdrs, _ = owner.request(path, {"Range": f"bytes=0-{size // 2 - 1}"})
    check("borrow owner status 206", status == 206, f"got {status}")
    owner_token = header(hdrs, HEADER_LEASE)
    check("borrow owner gets token", bool(owner_token))

    stranger = Client(args.base_url, "py-lease-stranger-D")
    status, shdrs, body = stranger.request(path, {
        "Range": f"bytes={size // 2}-{size - 1}",
        HEADER_LEASE: owner_token,
    })
    check("stranger with stolen token is redirected (307)", status == 307,
          f"got {status}")
    location = header(shdrs, "Location")
    check("stranger redirect targets error page", "error" in location, f"Location={location}")
    expected_stranger_bytes = expected_slice(size // 2, size - 1)
    check("stranger receives no owner file bytes",
          expected_stranger_bytes not in body and body != expected_stranger_bytes,
          f"body_len={len(body)}")

    counters = db_counters(args.db_path, file_id)
    if counters:
        remaining, count = counters
        check("borrow file counters unchanged by stranger (0/1)",
              remaining == 0 and count == 1, f"remaining={remaining} count={count}")


def scenario_concurrent(args):
    file_id = args.conc_id
    quota = args.conc_quota
    workers = args.conc_workers
    size = 12000
    path = f"/downloadFile?id={file_id}"

    def one_client(i):
        client = Client(args.base_url, f"py-concurrent-client-{i:02d}")
        status, hdrs, body = client.request(path, timeout=60)
        return {
            "status": status,
            "body": body,
            "token": header(hdrs, HEADER_LEASE),
        }

    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        results = list(pool.map(one_client, range(workers)))

    winners = [r for r in results if r["status"] == 200]
    redirects = [r for r in results if r["status"] == 307]
    others = [r for r in results if r["status"] not in (200, 307)]
    check(f"concurrent winners == quota {quota}", len(winners) == quota,
          f"winners={len(winners)}")
    check(f"concurrent redirects == workers-quota ({workers - quota})",
          len(redirects) == workers - quota, f"redirects={len(redirects)}")
    check("concurrent no other statuses", len(others) == 0,
          f"statuses={[r['status'] for r in results]}")
    tokens = {r["token"] for r in winners if r["token"]}
    check("concurrent winners have distinct lease tokens", len(tokens) == quota,
          f"tokens={len(tokens)}")
    byte_ok = all(r["body"] == expected_slice(0, size - 1) for r in winners)
    check("concurrent winners receive exact full content", byte_ok)

    counters = db_counters(args.db_path, file_id)
    if counters:
        remaining, count = counters
        check("concurrent remaining exhausted (0)", remaining == 0, f"remaining={remaining}")
        check(f"concurrent download count == quota {quota}", count == quota, f"count={count}")


def scenario_restart_check(args, state):
    two_id = state.get("two_id", args.two_id)
    old_token = state.get("two_token", "")
    client = Client(args.base_url, "py-lease-client-A")  # same UA binding as before
    path = f"/downloadFile?id={two_id}"

    # The old token is unknown to the restarted process. The file still has
    # quota, so the client is authorized as a NEW lease: it must get a
    # different token and exactly one new occupation.
    status, hdrs, body = client.request(path, {
        "Range": "bytes=0-999",
        HEADER_LEASE: old_token,
    })
    check("post-restart stale token request serves 206 via new lease",
          status == 206, f"got {status}")
    new_token = header(hdrs, HEADER_LEASE)
    check("post-restart issues a distinct new token",
          bool(new_token) and new_token != old_token,
          f"old={old_token[:12]} new={new_token[:12]}")
    check("post-restart range bytes correct", body == expected_slice(0, 999))

    counters = db_counters(args.db_path, two_id)
    if counters:
        remaining, count = counters
        # Before restart the two-range scenario left 2 remaining / 1 count.
        # The restart check adds exactly one new occupation -> 1 / 2.
        check("post-restart durable counters (remaining 1, count 2)",
              remaining == 1 and count == 2, f"remaining={remaining} count={count}")

    # The new lease supports a follow-up range without further consumption.
    status, _, body2 = client.request(path, {
        "Range": "bytes=1000-1999",
        HEADER_LEASE: new_token,
    })
    check("post-restart new lease second range 206", status == 206, f"got {status}")
    check("post-restart new lease second range bytes", body2 == expected_slice(1000, 1999))
    counters = db_counters(args.db_path, two_id)
    if counters:
        remaining, count = counters
        check("post-restart lease reuse adds no count (1/2)",
              remaining == 1 and count == 2, f"remaining={remaining} count={count}")

    # The exhausted borrow file must stay unavailable after restart.
    borrow_id = args.borrow_id
    stranger = Client(args.base_url, "py-lease-owner-C")
    status, _, _ = stranger.request(f"/downloadFile?id={borrow_id}",
                                   {"Range": "bytes=0-99"})
    check("post-restart exhausted file still rejected (307)", status == 307,
          f"got {status}")
    counters = db_counters(args.db_path, borrow_id)
    if counters:
        remaining, count = counters
        check("post-restart borrow counters unchanged (0/1)",
              remaining == 0 and count == 1, f"remaining={remaining} count={count}")


def main():
    parser = argparse.ArgumentParser(description="Verify Gokapi download leases end to end")
    parser.add_argument("mode", choices=["verify", "restart-check"])
    parser.add_argument("--base-url", default="http://127.0.0.1:53911")
    parser.add_argument("--db-path", default="")
    parser.add_argument("--state-file", default="/tmp/gokapi-lease-live/lease-state.json")
    parser.add_argument("--two-id", default="leaseLiveTwoRange01")
    parser.add_argument("--cookie-id", default="leaseLiveCookie01")
    parser.add_argument("--borrow-id", default="leaseLiveBorrow0001")
    parser.add_argument("--conc-id", default="leaseLiveConcurrent")
    parser.add_argument("--conc-quota", type=int, default=4)
    parser.add_argument("--conc-workers", type=int, default=12)
    args = parser.parse_args()

    if not wait_ready(args.base_url):
        print(f"server at {args.base_url} not ready", file=sys.stderr)
        return 2

    state = {}
    try:
        with open(args.state_file, "r", encoding="utf-8") as fh:
            state = json.load(fh)
    except (OSError, json.JSONDecodeError):
        state = {}

    print(f"== download lease verification mode={args.mode} base={args.base_url} ==")
    if args.mode == "verify":
        scenario_two_ranges(args, state)
        scenario_cookie_retry(args)
        scenario_stranger(args)
        scenario_concurrent(args)
        with open(args.state_file, "w", encoding="utf-8") as fh:
            json.dump(state, fh)
    else:
        scenario_restart_check(args, state)

    print(f"\n{_checks - _failures}/{_checks} checks passed")
    if _failures:
        print(f"{_failures} CHECK(S) FAILED", file=sys.stderr)
        return 1
    print("ALL LEASE VERIFICATION CHECKS PASSED")
    return 0


if __name__ == "__main__":
    sys.exit(main())

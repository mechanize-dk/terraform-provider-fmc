#!/usr/bin/env python3
"""
Acceptance tests for fmc_mze_access_rules (PATCHES.md "Patch 14").

Runs cases A1..A21 against a live FMC (10.1.1 or newer) on a throwaway Access
Control Policy named "perf-ar". The provider is built from this repository and
used through a dev override; no `terraform init` is needed or wanted.

Usage:
    python3 run_test.py -u <user> -p <pass> --url https://<fmc> \\
        [--terraform /path/to/terraform] [--count 230] [--big 3000] \\
        [--tests A1,A2,...] [--keep] \\
        [--churn-username <user2> --churn-password <pass2>]

A19 makes concurrent changes to the policy while an apply runs. The FMC allows
one REST session per user, so a clean run needs a second FMC user
(--churn-username / --churn-password, or FMC_CHURN_USERNAME /
FMC_CHURN_PASSWORD). Without one the concurrent writer shares the provider's
user and the two keep invalidating each other's token.

A21 forces the index race that A19 only provokes by chance: the provider talks
to the FMC through a local proxy (StaleIndexProxy) that holds each positional
call, adds rules above the group with the provider's own token, and then lets
the call through with its now stale ruleIndex. No second user is needed.

Phases (a phase is run when any of its cases is selected):
    main       A1-A7, A10, A14-A21, A12   one resource through its whole life
    interrupt  A11                        apply killed after the bulk POST
    migrate    A8, A9                     fmc_access_rule -> fmc_mze_access_rules
    big        A13                        import id with --big entries
"""

import argparse
import json
import math
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import quote

_VERSION = "1.2.0"

try:
    import requests
    import urllib3

    urllib3.disable_warnings(urllib3.exceptions.InsecureRequestWarning)
except ImportError:
    sys.exit("ERROR: the 'requests' library is required. Install it with: pip install requests")

ACP = "perf-ar"
CATEGORY = "perf-ar"
OTHER_CATEGORY = "perf-ar-other"
PREFIX = "perf-ar"
RES = "fmc_mze_access_rules.tenant"

PHASES = {
    "main": ["A1", "A2", "A3", "A4", "A5", "A6", "A7", "A10", "A14", "A15", "A16", "A17", "A18", "A19", "A21", "A20", "A12"],
    "interrupt": ["A11"],
    "migrate": ["A8", "A9"],
    "big": ["A13"],
}


class TestError(Exception):
    """A test step could not be carried out (as opposed to a failed check)."""


# ─── Reporting ───────────────────────────────────────────────────────────────

RESULTS = []  # (case, ok, text)
NOTES = []  # (case, text) — measurements for the report


def check(case, ok, text):
    RESULTS.append((case, bool(ok), text))
    print(f"  [{'PASS' if ok else 'FAIL'}] {case}: {text}", flush=True)
    return bool(ok)


def note(case, text):
    NOTES.append((case, text))
    print(f"  [NOTE] {case}: {text}", flush=True)


def header(text):
    print(f"\n=== {text} ===", flush=True)


# ─── FMC API ─────────────────────────────────────────────────────────────────


class Fmc:
    def __init__(self, url, user, password):
        self.url, self.user, self.password = url.rstrip("/"), user, password
        self.s = requests.Session()
        self.s.verify = False
        self.login()

    def login(self):
        try:
            r = self.s.post(self.url + "/api/fmc_platform/v1/auth/generatetoken", auth=(self.user, self.password), timeout=60)
        except requests.RequestException as e:
            raise TestError(f"cannot reach the FMC at {self.url}: {e}")
        if r.status_code != 204:
            raise TestError(f"FMC login failed: HTTP {r.status_code} {r.text[:200]}")
        self.s.headers.update({"X-auth-access-token": r.headers["X-auth-access-token"], "Content-Type": "application/json"})
        self.base = f"{self.url}/api/fmc_config/v1/domain/{r.headers['DOMAIN_UUID']}"

    def call(self, method, path, body=None, ok=(200, 201, 204)):
        for attempt in range(8):
            try:
                r = self.s.request(method, self.base + path, data=json.dumps(body) if body is not None else None, timeout=300)
            except requests.RequestException as e:
                raise TestError(f"{method} {path}: {e}")
            if r.status_code == 401:
                self.login()
                continue
            if r.status_code == 429 or (r.status_code == 400 and "parallel" in r.text.lower()):
                time.sleep(10 + 5 * attempt)
                continue
            break
        if ok is not None and r.status_code not in ok:
            raise TestError(f"{method} {path}: HTTP {r.status_code} {r.text[:400]}")
        try:
            return r.status_code, r.json()
        except ValueError:
            return r.status_code, {}

    def version(self):
        try:
            r = self.s.get(self.url + "/api/fmc_platform/v1/info/serverversion", timeout=60)
            return r.json()["items"][0]["serverVersion"]
        except (requests.RequestException, ValueError, KeyError, IndexError) as e:
            raise TestError(f"cannot read the FMC version: {e}")

    def list(self, path, expanded=True):
        out, offset = [], 0
        sep = "&" if "?" in path else "?"
        while True:
            _, j = self.call("GET", f"{path}{sep}limit=1000&offset={offset}&expanded={'true' if expanded else 'false'}")
            items = j.get("items", [])
            out += items
            if len(items) < 1000:
                return out
            offset += 1000

    def find(self, path, name):
        for item in self.list(path, expanded=False):
            if item.get("name") == name:
                return item
        return None

    # Rules of the test policy, top to bottom.
    def rules(self, acp_id):
        return self.list(f"/policy/accesspolicies/{acp_id}/accessrules")

    def move_rule(self, acp_id, rule, where, index, category=CATEGORY):
        body = {k: v for k, v in rule.items() if k not in ("metadata", "links", "commentHistoryList")}
        _, j = self.call("PUT", f"/policy/accesspolicies/{acp_id}/accessrules?bulk=true&{where}={index}&category={quote(category)}", [body])
        return j["items"][0]["id"]


def setup_fmc(fmc):
    """(Re)creates the throwaway policy, categories and referenced objects."""
    existing = fmc.find("/policy/accesspolicies", ACP)
    if existing:
        fmc.call("DELETE", f"/policy/accesspolicies/{existing['id']}")
    _, acp = fmc.call("POST", "/policy/accesspolicies", {"type": "AccessPolicy", "name": ACP, "defaultAction": {"action": "BLOCK"}})
    for category in (OTHER_CATEGORY, CATEGORY):  # OTHER sits above CATEGORY
        fmc.call("POST", f"/policy/accesspolicies/{acp['id']}/categories", {"type": "Category", "name": category})

    def ensure(path, body):
        found = fmc.find(path, body["name"])
        if found:
            return found["id"]
        return fmc.call("POST", path, body)[1]["id"]

    env = {"acp": acp["id"]}
    env["zone_a"] = ensure("/object/securityzones", {"type": "SecurityZone", "name": f"{PREFIX}-zone-a", "interfaceMode": "ROUTED"})
    env["zone_b"] = ensure("/object/securityzones", {"type": "SecurityZone", "name": f"{PREFIX}-zone-b", "interfaceMode": "ROUTED"})
    env["host"] = ensure("/object/hosts", {"type": "Host", "name": f"{PREFIX}-host", "value": "192.0.2.10"})
    env["group"] = ensure("/object/networkgroups", {"type": "NetworkGroup", "name": f"{PREFIX}-group", "literals": [{"type": "Network", "value": "198.51.100.0/24"}]})
    return env


def cleanup_fmc(fmc):
    existing = fmc.find("/policy/accesspolicies", ACP)
    if existing:
        fmc.call("DELETE", f"/policy/accesspolicies/{existing['id']}")
    for path, name in (
        ("/object/networkgroups", f"{PREFIX}-group"),
        ("/object/hosts", f"{PREFIX}-host"),
        ("/object/hosts", f"{PREFIX}-newhost"),
        ("/object/securityzones", f"{PREFIX}-zone-a"),
        ("/object/securityzones", f"{PREFIX}-zone-b"),
    ):
        found = fmc.find(path, name)
        if found:
            fmc.call("DELETE", f"{path}/{found['id']}", ok=None)


# ─── Terraform ───────────────────────────────────────────────────────────────


class Tf:
    def __init__(self, terraform, workdir, env):
        self.terraform, self.dir, self.env = terraform, workdir, env
        os.makedirs(workdir, exist_ok=True)
        self.log = os.path.join(workdir, "tf_debug.log")

    def write(self, config):
        with open(os.path.join(self.dir, "main.tf.json"), "w") as f:
            json.dump(config, f, indent=1)

    def run(self, *args, debug=False, check_rc=None):
        env = dict(self.env)
        if debug:
            if os.path.exists(self.log):
                os.remove(self.log)
            env.update({"TF_LOG": "DEBUG", "TF_LOG_PATH": self.log})
        try:
            p = subprocess.run([self.terraform, *args], cwd=self.dir, env=env, capture_output=True, text=True, timeout=7200)
        except (OSError, subprocess.TimeoutExpired) as e:
            raise TestError(f"terraform {' '.join(args)}: {e}")
        out = p.stdout + p.stderr
        if check_rc is not None and p.returncode not in check_rc:
            raise TestError(f"terraform {' '.join(args)} exited {p.returncode}:\n{out[-3000:]}")
        return p.returncode, out

    def apply(self, expect_ok=True):
        rc, out = self.run("apply", "-auto-approve", "-input=false", "-no-color", debug=True)
        if expect_ok and rc != 0:
            raise TestError(f"terraform apply failed:\n{out[-3000:]}")
        return rc, out

    def plan(self, debug=False):
        """Returns (has_changes, plan_json, text)."""
        rc, out = self.run("plan", "-input=false", "-no-color", "-detailed-exitcode", "-out=tfplan", debug=debug)
        if rc == 1:
            raise TestError(f"terraform plan failed:\n{out[-3000:]}")
        _, shown = self.run("show", "-json", "tfplan", check_rc=(0,))
        return rc == 2, json.loads(shown), out

    def plan_error(self):
        rc, out = self.run("plan", "-input=false", "-no-color")
        return rc != 0, out

    def items(self, address=RES):
        """key -> rule id from state."""
        _, shown = self.run("show", "-json", check_rc=(0,))
        state = json.loads(shown)
        for r in state.get("values", {}).get("root_module", {}).get("resources", []):
            if r["address"] == address:
                return {k: v["id"] for k, v in (r["values"].get("items") or {}).items()}
        return {}

    def requests(self, contains="/accessrules"):
        """(method, url) of every FMC request in the last debug-logged run."""
        if not os.path.exists(self.log):
            return []
        found = []
        with open(self.log, errors="replace") as f:
            for line in f:
                m = re.search(r"HTTP Request: (GET|POST|PUT|DELETE), (\S+?)(?:,|\s|$)", line)
                if m and contains in m.group(2):
                    found.append((m.group(1), m.group(2)))
        return found

    def counts(self):
        c = {"GET": 0, "POST": 0, "PUT": 0, "DELETE": 0}
        for method, _ in self.requests():
            c[method] += 1
        return c


def fmt_counts(c):
    return ", ".join(f"{k} {v}" for k, v in c.items())


# ─── Stale-index proxy (A21) ─────────────────────────────────────────────────


class StaleIndexProxy:
    """
    Plain-HTTP reverse proxy in front of the FMC, used as the provider's FMC_URL.

    Every request is forwarded unchanged. A positional access-rule call (a bulk
    POST or PUT carrying insertBefore/insertAfter) is first held while
    `inject_count` rules are added to OTHER_CATEGORY, which sits above the test
    category. That shifts every ruleIndex below it, so the held call arrives
    with a stale index, exactly what a concurrent writer causes.

    mode: "off" (forward only), "once" (disturb the first positional call) or
    "always" (disturb every positional call).
    """

    HOP_HEADERS = {"connection", "keep-alive", "transfer-encoding", "content-encoding", "content-length", "host", "accept-encoding"}

    def __init__(self, fmc_url, inject_count=3):
        self.fmc_url = fmc_url.rstrip("/")
        self.inject_count = inject_count
        self.mode = "off"
        self.injections = 0  # positional calls that were disturbed
        self.positional = []  # (method, path) of every positional call seen
        self.errors = []
        self._lock = threading.Lock()
        self._serial = 0
        proxy = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt, *args):
                pass

            def _serve(self):
                proxy.forward(self)

            do_GET = do_POST = do_PUT = do_DELETE = _serve

        class Server(ThreadingHTTPServer):
            daemon_threads = True

            def handle_error(self, request, client_address):
                pass  # a client that hangs up is not worth a traceback

        try:
            self.server = Server(("127.0.0.1", 0), Handler)
        except OSError as e:
            raise TestError(f"cannot start the local proxy: {e}")
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()

    def _inject(self, path, token):
        """Adds rules above the test category, using the provider's own session."""
        with self._lock:
            self._serial += 1
            serial = self._serial
        url = self.fmc_url + path.split("/accessrules")[0] + f"/accessrules?bulk=true&category={quote(OTHER_CATEGORY)}"
        body = [{"type": "AccessRule", "name": f"{PREFIX}-stale-{serial}-{k}", "action": "ALLOW", "enabled": True} for k in range(self.inject_count)]
        for attempt in range(6):
            try:
                r = requests.post(url, data=json.dumps(body), verify=False, timeout=300,
                                  headers={"X-auth-access-token": token, "Content-Type": "application/json"})
            except requests.RequestException as e:
                self.errors.append(f"injecting rules failed: {e}")
                return
            if r.status_code in (200, 201):
                with self._lock:
                    self.injections += 1
                return
            if r.status_code == 429 or (r.status_code == 400 and ("parallel" in r.text.lower() or "another operation" in r.text.lower())):
                time.sleep(3 + 2 * attempt)
                continue
            break
        self.errors.append(f"injecting rules failed: HTTP {r.status_code} {r.text[:300]}")

    def forward(self, handler):
        method, path = handler.command, handler.path
        try:
            length = int(handler.headers.get("Content-Length") or 0)
        except ValueError:
            length = 0
        body = handler.rfile.read(length) if length else None
        positional = method in ("POST", "PUT") and "/accessrules" in path and ("insertBefore=" in path or "insertAfter=" in path)
        if positional:
            with self._lock:
                self.positional.append((method, path))
                disturb = self.mode == "always" or (self.mode == "once" and len(self.positional) == 1)
            if disturb:
                self._inject(path, handler.headers.get("X-auth-access-token", ""))
        headers = {k: v for k, v in handler.headers.items() if k.lower() not in self.HOP_HEADERS}
        try:
            r = requests.request(method, self.fmc_url + path, data=body, headers=headers, verify=False, timeout=600)
            status, payload = r.status_code, r.content
            out_headers = [(k, v) for k, v in r.headers.items() if k.lower() not in self.HOP_HEADERS]
        except requests.RequestException as e:
            self.errors.append(f"{method} {path}: {e}")
            status = 502
            payload = json.dumps({"error": {"messages": [{"description": f"test proxy could not reach the FMC: {e}"}]}}).encode()
            out_headers = [("Content-Type", "application/json")]
        try:
            handler.send_response(status)
            for k, v in out_headers:
                handler.send_header(k, v)
            handler.send_header("Content-Length", str(len(payload)))
            handler.end_headers()
            handler.wfile.write(payload)
        except OSError:
            pass  # the provider went away


# ─── Config generation ───────────────────────────────────────────────────────


def rule_key(i):
    return f"rule:app:web->db:tcp_{1000 + i}"


def rule_item(env, i, **overrides):
    port = 1000 + i % 60000
    item = {
        "name": f"{PREFIX}.web->db.tcp_{port} ({i:016x})",
        "action": "ALLOW",
        "description": json.dumps({"ap": "acp", "nm": f"web->db:{port}", "rnd": f"{i:016x}"}),
        "enabled": True,
        "send_syslog": True,
        "send_events_to_fmc": True,
        "log_files": False,
        "log_connection_end": True,
        "intrusion_policy_id": None,
        "source_zones": [{"id": env["zone_a"]}],
        "destination_zones": [{"id": env["zone_b"]}],
        "source_network_objects": [{"id": env["group"], "type": "NetworkGroup"}],
        "destination_network_objects": [{"id": env["host"], "type": "Host"}],
        "destination_network_literals": None,
        "destination_port_literals": [{"type": "PortLiteral", "protocol": "6", "port": str(port)}],
        "applications": None,
        "url_literals": None,
    }
    if i % 10 == 0:  # an "OTA"-style rule: literal destination, syslog severity
        item["destination_network_objects"] = None
        item["destination_network_literals"] = [{"value": "10.0.0.0/8"}]
        item["syslog_severity"] = "ALERT"
    item.update(overrides)
    return item


def base_items(env, count):
    return {rule_key(i): rule_item(env, i) for i in range(1, count + 1)}


def group_item(env, group, rank, tag):
    i = 900000 + abs(hash((group, tag))) % 90000
    item = rule_item(env, i)
    item["name"] = f"{PREFIX}.{group}.{tag}"
    item["order_group"] = group
    item["order_rank"] = rank
    return item


def config(env, items, extra=None):
    cfg = {
        "terraform": {"required_providers": {"fmc": {"source": "CiscoDevNet/fmc"}}},
        "provider": {"fmc": {"insecure": True}},
        "resource": {
            "fmc_mze_access_rules": {"tenant": {"access_control_policy_id": env["acp"], "category_name": CATEGORY, "items": items}}
        },
    }
    for key, value in (extra or {}).items():
        if key == "resource":
            cfg["resource"].update(value)
        else:
            cfg[key] = value
    return cfg


def category_order(fmc, env, category=CATEGORY):
    """Rules of one category, top to bottom."""
    return [r for r in fmc.rules(env["acp"]) if r["metadata"].get("category") == category]


def group_in_order(fmc, env, names_by_rank):
    """names_by_rank: rule names in ascending rank. True when they sit in that order."""
    order = [r["name"] for r in category_order(fmc, env)]
    try:
        positions = [order.index(n) for n in names_by_rank]
    except ValueError:
        return False
    return positions == sorted(positions)


def changed_ids(before, after):
    return sorted(k for k in before if k in after and before[k] != after[k])


# ─── Phase: main ─────────────────────────────────────────────────────────────


def phase_main(fmc, tf, env, count, selected):
    def want(case):
        return case in selected

    items = base_items(env, count)

    header(f"A1 create {count}")
    tf.write(config(env, items))
    tf.apply()
    c = tf.counts()
    check("A1", c["POST"] == math.ceil(count / 1000) and c["PUT"] == 0 and c["DELETE"] == 0, f"bulk POSTs only ({fmt_counts(c)})")
    check("A1", all("bulk=true" in u for m, u in tf.requests() if m == "POST"), "every POST is a bulk POST")
    check("A1", len(category_order(fmc, env)) == count, f"{count} rules in the category")
    changes, _, _ = tf.plan()
    check("A1", not changes, "next plan is empty")

    header("A2 no-op plan")
    changes, _, _ = tf.plan(debug=True)
    c = tf.counts()
    check("A2", not changes, "no diff")
    check("A2", c["POST"] + c["PUT"] + c["DELETE"] == 0, "read-only")
    note("A2", f"requests for a no-op plan of {count} rules: {fmt_counts(c)}")

    ids0 = tf.items()

    if want("A3"):
        header("A3 modify one port")
        key = rule_key(3)
        items[key]["destination_port_literals"] = [{"type": "PortLiteral", "protocol": "6", "port": "8443"}]
        tf.write(config(env, items))
        tf.apply()
        c = tf.counts()
        ids = tf.items()
        check("A3", c["PUT"] == 1 and c["POST"] == 0 and c["DELETE"] == 0, f"exactly 1 PUT ({fmt_counts(c)})")
        check("A3", ids == ids0, "every id unchanged")
        note("A3", f"requests: {fmt_counts(c)}")
        check("A3", not tf.plan()[0], "next plan is empty")

    if want("A4"):
        header("A4 rename one item")
        key = rule_key(4)
        new_name = f"{PREFIX}.renamed-in-place"
        items[key]["name"] = new_name
        tf.write(config(env, items))
        tf.apply()
        c = tf.counts()
        ids = tf.items()
        on_fmc = {r["id"]: r["name"] for r in category_order(fmc, env)}
        check("A4", c["PUT"] == 1 and c["POST"] == 0 and c["DELETE"] == 0, f"in-place PUT ({fmt_counts(c)})")
        check("A4", ids == ids0 and on_fmc.get(ids[key]) == new_name, "same id, new name on the FMC")
        check("A4", not tf.plan()[0], "next plan is empty")

    if want("A5"):
        header("A5 add one, remove one")
        removed, added = rule_key(5), rule_key(count + 1)
        del items[removed]
        items[added] = rule_item(env, count + 1)
        tf.write(config(env, items))
        tf.apply()
        c = tf.counts()
        reqs = [m for m, _ in tf.requests() if m in ("POST", "DELETE")]
        ids = tf.items()
        check("A5", reqs == ["POST", "DELETE"], f"1 POST then 1 DELETE (saw {reqs})")
        check("A5", c["PUT"] == 0, "no PUT")
        check("A5", all(ids[k] == ids0[k] for k in ids if k in ids0), "every other id unchanged")
        check("A5", removed not in ids and added in ids, "state has the new key and not the removed one")
        note("A5", f"requests: {fmt_counts(c)}")
        check("A5", not tf.plan()[0], "next plan is empty")
        ids0 = ids

    if want("A6"):
        header("A6 out-of-band delete")
        key = rule_key(6)
        fmc.call("DELETE", f"/policy/accesspolicies/{env['acp']}/accessrules/{ids0[key]}")
        changes, plan, _ = tf.plan()
        unknown = plan_unknown_keys(plan)
        check("A6", changes and unknown == [key], f"plan re-creates only that key (unknown ids: {unknown})")
        tf.apply()
        c = tf.counts()
        ids = tf.items()
        check("A6", c["POST"] == 1 and c["PUT"] == 0 and c["DELETE"] == 0, f"1 POST ({fmt_counts(c)})")
        check("A6", changed_ids(ids0, ids) == [key], "only that key has a new id")
        check("A6", not tf.plan()[0], "next plan is empty")
        ids0 = ids

    if want("A7"):
        header("A7 out-of-band rename and zone change")
        k_name, k_zone = rule_key(7), rule_key(8)
        by_id = {r["id"]: r for r in category_order(fmc, env)}
        for key, mutate in ((k_name, lambda b: b.update(name=f"{PREFIX}.renamed-on-fmc")), (k_zone, lambda b: b.update(sourceZones={"objects": [{"id": env["zone_b"], "type": "SecurityZone"}]}))):
            body = {k: v for k, v in by_id[ids0[key]].items() if k not in ("metadata", "links", "commentHistoryList")}
            mutate(body)
            fmc.call("PUT", f"/policy/accesspolicies/{env['acp']}/accessrules/{ids0[key]}", body)
        changes, plan, _ = tf.plan()
        check("A7", changes and plan_unknown_keys(plan) == [], "plan shows an in-place update (no id becomes unknown)")
        tf.apply()
        c = tf.counts()
        ids = tf.items()
        by_id = {r["id"]: r for r in category_order(fmc, env)}
        check("A7", c["PUT"] == 2 and c["POST"] == 0 and c["DELETE"] == 0, f"2 PUTs, one per drifted rule ({fmt_counts(c)})")
        check("A7", ids == ids0, "every id unchanged")
        check("A7", by_id[ids[k_name]]["name"] == items[k_name]["name"], "name restored")
        check("A7", [z["id"] for z in by_id[ids[k_zone]].get("sourceZones", {}).get("objects", [])] == [env["zone_a"]], "zone restored")
        check("A7", not tf.plan()[0], "next plan is empty")

    if want("A10"):
        header("A10 item with unknown name and object id")
        key = "rule:unknown-at-plan"
        new_item = rule_item(env, count + 2)
        new_item["name"] = PREFIX + ".new-${substr(terraform_data.rnd.id, 0, 8)}"
        new_item["source_network_objects"] = [{"id": "${fmc_host.new.id}", "type": "Host"}]
        items[key] = new_item
        extra = {"resource": {"terraform_data": {"rnd": {}}, "fmc_host": {"new": {"name": f"{PREFIX}-newhost", "ip": "192.0.2.77"}}}}
        tf.write(config(env, items, extra))
        changes, plan, _ = tf.plan()
        unknown_items = plan_unknown_items(plan)
        check("A10", changes and unknown_items == [key], f"only that item has unknown values in the plan (items with unknowns: {unknown_items})")
        tf.apply()
        ids = tf.items()
        check("A10", all(ids[k] == ids0[k] for k in ids0 if k in ids), "every existing id unchanged")
        check("A10", not tf.plan()[0], "next plan is empty")
        ids0 = ids
    extra_main = {"resource": {"terraform_data": {"rnd": {}}, "fmc_host": {"new": {"name": f"{PREFIX}-newhost", "ip": "192.0.2.77"}}}} if want("A10") else None

    def write(cfg_items):
        tf.write(config(env, cfg_items, extra_main))

    g1 = {f"g1:{t}": group_item(env, "g1", rank, t) for t, rank in (("a", 1), ("b", 2), ("c", 3))}
    g1_names = lambda: [n for _, n in sorted((v["order_rank"], v["name"]) for k, v in items.items() if v.get("order_group") == "g1")]

    if want("A14") or want("A16") or want("A17") or want("A18"):
        header("A14 ungrouped rules plus group g1 (ranks 1,2,3)")
        items.update(g1)
        write(items)
        tf.apply()
        check("A14", group_in_order(fmc, env, g1_names()), "g1 members are in rank order")
        check("A14", not tf.plan()[0], "next plan is empty")
        ids0 = tf.items()

    if want("A15"):
        header("A15 add a rank-2 member to g2 (existing ranks 1 and 3)")
        items["g2:a"] = group_item(env, "g2", 1, "a")
        items["g2:c"] = group_item(env, "g2", 3, "c")
        write(items)
        tf.apply()
        ids0 = tf.items()
        items["g2:b"] = group_item(env, "g2", 2, "b")
        write(items)
        tf.apply()
        c = tf.counts()
        ids = tf.items()
        posts = [u for m, u in tf.requests() if m == "POST"]
        check("A15", group_in_order(fmc, env, [items["g2:a"]["name"], items["g2:b"]["name"], items["g2:c"]["name"]]), "rank 2 sits between rank 1 and rank 3")
        check("A15", len(posts) == 1 and "insertBefore=" in posts[0] and c["PUT"] == 0, f"1 positional POST, no rule moved ({fmt_counts(c)})")
        check("A15", all(ids[k] == ids0[k] for k in ids0), "every existing id unchanged")
        check("A15", not tf.plan()[0], "next plan is empty")
        ids0 = ids

    if want("A16"):
        header("A16 swap the ranks of two g1 members")
        items["g1:a"]["order_rank"], items["g1:b"]["order_rank"] = 2, 1
        write(items)
        changes, plan, text = tf.plan()
        unknown = plan_unknown_keys(plan)
        check("A16", changes and len(unknown) == 1 and unknown[0] in ("g1:a", "g1:b"), f"plan moves the minimal set, 1 member (unknown ids: {unknown})")
        check("A16", "will be moved and get a new id" in text, "plan warns that the moved rule gets a new id")
        tf.apply()
        c = tf.counts()
        ids = tf.items()
        check("A16", group_in_order(fmc, env, g1_names()), "g1 is in the new rank order")
        check("A16", c["PUT"] == 1 and c["POST"] == 0 and c["DELETE"] == 0, f"1 bulk PUT move ({fmt_counts(c)})")
        check("A16", changed_ids(ids0, ids) == unknown, f"only the moved member has a new id ({changed_ids(ids0, ids)})")
        check("A16", not tf.plan()[0], "next plan is empty")
        ids0 = ids

    if want("A17"):
        header("A17 a g1 member moved out of order on the FMC")
        names = g1_names()
        rules = {r["name"]: r for r in category_order(fmc, env)}
        last, first = rules[names[-1]], rules[names[0]]
        fmc.move_rule(env["acp"], last, "insertBefore", first["metadata"]["ruleIndex"])
        check("A17", not group_in_order(fmc, env, names), "precondition: g1 is out of order on the FMC")
        time.sleep(5)
        changes, plan, _ = tf.plan()
        unknown = plan_unknown_keys(plan)
        g1_keys = [k for k, v in items.items() if v.get("order_group") == "g1"]
        check("A17", changes and len(unknown) == 1 and unknown[0] in g1_keys, f"plan moves one g1 member only (unknown ids: {unknown})")
        before = tf.items()
        tf.apply()
        ids = tf.items()
        check("A17", group_in_order(fmc, env, names), "apply restored the order")
        check("A17", all(ids[k] == before[k] for k in ids if k not in g1_keys), "no rule outside g1 changed id")
        check("A17", len(category_order(fmc, env)) == len(items), "no duplicate or missing rule")
        check("A17", not tf.plan()[0], "next plan is empty")
        ids0 = ids

    if want("A18"):
        header("A18 ungrouped rules and a whole group moved on the FMC")
        rules = category_order(fmc, env)
        by_name = {r["name"]: r for r in rules}
        victim = by_name[items[rule_key(2)]["name"]]
        fmc.move_rule(env["acp"], victim, "insertBefore", rules[0]["metadata"]["ruleIndex"])
        for name in g1_names():  # move the whole group, keeping its order, to the end
            rules = category_order(fmc, env)
            by_name = {r["name"]: r for r in rules}
            fmc.move_rule(env["acp"], by_name[name], "insertAfter", rules[-1]["metadata"]["ruleIndex"])
        check("A18", group_in_order(fmc, env, g1_names()), "precondition: g1 moved as a whole, still in rank order")
        time.sleep(5)
        changes, _, text = tf.plan()
        check("A18", not changes, "no diff" if not changes else f"unexpected diff:\n{text[-1500:]}")
        tf.run("apply", "-refresh-only", "-auto-approve", "-input=false", "-no-color", check_rc=(0,))
        ids0 = tf.items()

    if want("A19"):
        header("A19 index race while a member is inserted")
        items["g3:a"] = group_item(env, "g3", 1, "a")
        items["g3:c"] = group_item(env, "g3", 3, "c")
        write(items)
        tf.apply()
        items["g3:b"] = group_item(env, "g3", 2, "b")
        write(items)
        stop = threading.Event()
        if env["churn_user"] == fmc.user:
            note("A19", "no second FMC user given (--churn-username): the concurrent writer shares the provider's user, "
                        "so expect HTTP 401 noise from the one-session-per-user limit")
        churn_fmc = Fmc(fmc.url, env["churn_user"], env["churn_password"])
        churned = [0]

        def churn():
            # Adds and deletes rules in a category above ours, so every ruleIndex
            # in our category keeps shifting.
            n = 0
            while not stop.is_set():
                n += 1
                try:
                    _, j = churn_fmc.call("POST", f"/policy/accesspolicies/{env['acp']}/accessrules?bulk=true&category={quote(OTHER_CATEGORY)}",
                                          [{"type": "AccessRule", "name": f"{PREFIX}-churn-{n}-{k}", "action": "ALLOW", "enabled": True} for k in range(3)])
                    churned[0] += 1
                    time.sleep(0.3)
                    churn_fmc.call("DELETE", f"/policy/accesspolicies/{env['acp']}/accessrules?bulk=true&filter=ids:" + quote(",".join(i["id"] for i in j["items"])))
                    time.sleep(1.0)
                except TestError as e:
                    print(f"    churn: {e}", flush=True)
                    time.sleep(1)

        thread = threading.Thread(target=churn, daemon=True)
        thread.start()
        try:
            rc, out = tf.apply(expect_ok=False)
        finally:
            stop.set()
            thread.join(timeout=120)
        for leftover in category_order(fmc, env, OTHER_CATEGORY):
            fmc.call("DELETE", f"/policy/accesspolicies/{env['acp']}/accessrules/{leftover['id']}", ok=None)
        names = [items["g3:a"]["name"], items["g3:b"]["name"], items["g3:c"]["name"]]
        ordered = group_in_order(fmc, env, names)
        note("A19", f"{churned[0]} concurrent add/delete rounds in category {OTHER_CATEGORY} during the apply; apply exit code {rc}; "
                    f"move PUTs during verify: {tf.counts()['PUT']}")
        if rc != 0:
            note("A19", "apply error: " + " ".join(out[out.find("Error:"):].split())[:600])
        if rc == 0:
            check("A19", ordered, "apply succeeded and the group order holds")
        else:
            check("A19", "g3" in out and names[1] in out, "apply failed naming the group and its rules (never silently wrong)")
            tf.apply()
            check("A19", group_in_order(fmc, env, names), "a second apply restored the order")
        check("A19", not tf.plan()[0], "next plan is empty")

    if want("A21"):
        header("A21 forced index race: stale index on a positional call")
        proxy = StaleIndexProxy(fmc.url)
        tf_proxy = Tf(tf.terraform, tf.dir, dict(tf.env, FMC_URL=proxy.url))

        def drop_injected():
            for leftover in category_order(fmc, env, OTHER_CATEGORY):
                fmc.call("DELETE", f"/policy/accesspolicies/{env['acp']}/accessrules/{leftover['id']}", ok=None)

        def one_of_each(names):
            on_fmc = [r["name"] for r in category_order(fmc, env)]
            return all(on_fmc.count(n) == 1 for n in names) and len(on_fmc) == len(items)

        try:
            # (a) one disturbance: the verify step has to notice and repair.
            items["g4:a"] = group_item(env, "g4", 1, "a")
            items["g4:c"] = group_item(env, "g4", 3, "c")
            write(items)
            tf.apply()
            before = tf.items()
            items["g4:b"] = group_item(env, "g4", 2, "b")
            write(items)
            names = [items["g4:a"]["name"], items["g4:b"]["name"], items["g4:c"]["name"]]
            proxy.mode = "once"
            rc, out = tf_proxy.apply(expect_ok=False)
            proxy.mode = "off"
            if proxy.errors:
                raise TestError("A21 proxy: " + "; ".join(proxy.errors))
            c = tf_proxy.counts()
            with open(tf_proxy.log, errors="replace") as f:
                repair_logged = "is out of order after the apply" in f.read()
            drop_injected()
            ids = tf.items()
            note("A21", f"one stale index: {proxy.injections} positional call disturbed with {proxy.inject_count} rules added above; "
                        f"apply exit code {rc}; requests {fmt_counts(c)}")
            if rc != 0:
                note("A21", "apply error: " + " ".join(out[out.find("Error:"):].split())[:600])
            check("A21", proxy.injections == 1, "the positional POST was held and sent with a stale index")
            check("A21", repair_logged and c["PUT"] >= 1, f"the verify step found the group out of order and re-placed a member ({c['PUT']} move PUT)")
            check("A21", rc == 0 and group_in_order(fmc, env, names), "apply succeeded and the group is in rank order")
            check("A21", all(ids.get(k) == before[k] for k in before), "no existing rule changed id")
            check("A21", one_of_each(names), "no duplicate or missing rule")
            check("A21", not tf.plan()[0], "next plan is empty")

            # (b) every positional call disturbed: the apply must give up loudly.
            items["g5:a"] = group_item(env, "g5", 1, "a")
            items["g5:c"] = group_item(env, "g5", 3, "c")
            write(items)
            tf.apply()
            items["g5:b"] = group_item(env, "g5", 2, "b")
            write(items)
            names = [items["g5:a"]["name"], items["g5:b"]["name"], items["g5:c"]["name"]]
            seen, disturbed = len(proxy.positional), proxy.injections
            proxy.mode = "always"
            rc, out = tf_proxy.apply(expect_ok=False)
            proxy.mode = "off"
            if proxy.errors:
                raise TestError("A21 proxy: " + "; ".join(proxy.errors))
            c = tf_proxy.counts()
            drop_injected()
            flat = " ".join(out.split())
            note("A21", f"every index stale: {proxy.injections - disturbed} of {len(proxy.positional) - seen} positional calls disturbed; "
                        f"apply exit code {rc}; requests {fmt_counts(c)}")
            if rc != 0:
                note("A21", "apply error: " + flat[flat.find("Error:"):][:600])
            check("A21", rc != 0 and "still out of order after 3 attempts" in flat, "apply fails after 3 repair attempts")
            check("A21", '"g5"' in flat and all(n in flat for n in names), "the error names the group and its rules (never silently wrong)")
            check("A21", c["PUT"] == 3, f"exactly 3 repair moves were tried ({c['PUT']} move PUT)")
            check("A21", one_of_each(names), "no duplicate or missing rule after the failed apply")
            time.sleep(5)  # the FMC's name filter lags behind the moves
            tf.apply()
            check("A21", group_in_order(fmc, env, names), "an undisturbed apply restored the order")
            check("A21", not tf.plan()[0], "next plan is empty")
        finally:
            proxy.close()
            drop_injected()

    if want("A20"):
        header("A20 plan-time validation")
        saved = json.loads(json.dumps(items))
        cases = (
            ("duplicate rank in a group", {"v:a": group_item(env, "vg", 1, "a"), "v:b": group_item(env, "vg", 1, "b")}, "Duplicate order_rank"),
            ("group with one member", {"v:a": group_item(env, "vg-typo", 1, "a")}, "single member"),
            ("order_rank without order_group", {"v:a": {**rule_item(env, 800001), "order_rank": 1}}, "Missing order_group"),
            ("order_group without order_rank", {"v:a": {**rule_item(env, 800002), "order_group": "vg"}, "v:b": group_item(env, "vg", 2, "b")}, "Missing order_rank"),
        )
        for label, bad, expect in cases:
            write({**saved, **bad})
            failed, out = tf.plan_error()
            check("A20", failed and expect in out, f"{label}: plan fails with \"{expect}\"")
        write(saved)

    header("A12 destroy")
    rc, out = tf.run("destroy", "-auto-approve", "-input=false", "-no-color", debug=True)
    if rc != 0:
        raise TestError(f"terraform destroy failed:\n{out[-3000:]}")
    deletes = [u for m, u in tf.requests() if m == "DELETE"]
    check("A12", deletes and all("bulk=true" in u for u in deletes), f"bulk delete ({len(deletes)} DELETE for {len(items)} rules)")
    check("A12", len(category_order(fmc, env)) == 0, "the category is empty")


def plan_unknown_keys(plan):
    """Keys of the mze resource whose id is unknown in the plan."""
    for rc in plan.get("resource_changes", []):
        if rc["address"] == RES:
            unknown = (rc["change"].get("after_unknown") or {}).get("items") or {}
            if unknown is True:
                return ["<all>"]
            return sorted(k for k, v in unknown.items() if v is True or (isinstance(v, dict) and v.get("id") is True))
    return []


def plan_unknown_items(plan):
    """Keys of the mze resource that have any unknown value in the plan."""

    def any_true(v):
        if v is True:
            return True
        if isinstance(v, dict):
            return any(any_true(x) for x in v.values())
        if isinstance(v, list):
            return any(any_true(x) for x in v)
        return False

    for rc in plan.get("resource_changes", []):
        if rc["address"] == RES:
            unknown = (rc["change"].get("after_unknown") or {}).get("items") or {}
            if unknown is True:
                return ["<all>"]
            return sorted(k for k, v in unknown.items() if any_true(v))
    return []


# ─── Phase: interrupt (A11) ──────────────────────────────────────────────────


def phase_interrupt(fmc, tf, env, count):
    header(f"A11 apply killed after the bulk POST ({count} rules)")
    items = base_items(env, count)
    tf.write(config(env, items))
    if os.path.exists(tf.log):
        os.remove(tf.log)
    run_env = dict(tf.env, TF_LOG="DEBUG", TF_LOG_PATH=tf.log)
    try:
        proc = subprocess.Popen([tf.terraform, "apply", "-auto-approve", "-input=false", "-no-color"], cwd=tf.dir, env=run_env,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
    except OSError as e:
        raise TestError(f"cannot start terraform: {e}")
    # Kill terraform the moment the provider logs the FMC's answer to the bulk
    # POST: the rules exist, the state has not been written yet.
    killed = False
    deadline = time.time() + 900
    while time.time() < deadline and proc.poll() is None:
        try:
            with open(tf.log, errors="replace") as f:
                landed = "HTTP Response (StatusCode 201)" in f.read()
        except OSError:
            landed = False
        if landed:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
                killed = True
            except ProcessLookupError:
                pass
            break
        time.sleep(0.005)
    try:
        proc.wait(timeout=120)
    except subprocess.TimeoutExpired:
        raise TestError("terraform did not exit after SIGKILL")
    lock = os.path.join(tf.dir, ".terraform.tfstate.lock.info")
    if os.path.exists(lock):
        os.remove(lock)
    if killed and not tf.items():
        note("A11", "terraform was killed (SIGKILL) right after the bulk POST returned, before the state was written")
    else:
        # terraform won the race and saved its state. Dropping the resource from
        # state leaves the same situation: rules on the FMC, none in state.
        tf.run("state", "rm", RES, check_rc=(0,))
        note("A11", "terraform finished before the kill landed; the interruption was simulated by removing the resource from state")
    first = {r["name"]: r["id"] for r in category_order(fmc, env)}
    check("A11", len(first) == count and not tf.items(), f"precondition: {count} rules on the FMC, none in state")

    rc, out = tf.apply(expect_ok=False)
    check("A11", rc == 0, "second apply succeeds" if rc == 0 else f"second apply failed:\n{out[-2000:]}")
    ids = tf.items()
    now = {r["name"]: r["id"] for r in category_order(fmc, env)}
    check("A11", len(now) == count, f"no duplicates ({len(now)} rules on the FMC)")
    check("A11", now == first and sorted(ids.values()) == sorted(first.values()), "the existing rules were adopted with their ids")
    check("A11", "Existing access rule adopted" in out, "a warning names the adopted rules")
    note("A11", f"requests of the adopting apply: {fmt_counts(tf.counts())}")
    check("A11", not tf.plan()[0], "next plan is empty")
    tf.run("destroy", "-auto-approve", "-input=false", "-no-color", check_rc=(0,))


# ─── Phase: migrate (A8, A9) ─────────────────────────────────────────────────


def legacy_config(env, items):
    legacy = {}
    for key, item in items.items():
        legacy[key] = {**item, "access_control_policy_id": env["acp"], "category_name": CATEGORY}
    return {
        "terraform": {"required_providers": {"fmc": {"source": "CiscoDevNet/fmc"}}},
        "provider": {"fmc": {"insecure": True}},
        "locals": {"rules": legacy},
        "resource": {
            "fmc_access_rule": {
                "legacy": {
                    "for_each": "${local.rules}",
                    **{attr: "${each.value." + attr + "}" for attr in next(iter(legacy.values())) if attr != "syslog_severity"},
                    "syslog_severity": '${try(each.value.syslog_severity, null)}',
                }
            }
        },
    }


def import_id(env, key_to_id, items, with_description=True):
    out = {}
    for key, rule_id in key_to_id.items():
        if with_description and items.get(key, {}).get("description") is not None:
            out[key] = {"id": rule_id, "description": items[key]["description"]}
        else:
            out[key] = rule_id
    return json.dumps({"access_control_policy_id": env["acp"], "category_name": CATEGORY, "items": out})


def migration_config(env, items, key_to_id, import_items, removed=True):
    extra = {"import": [{"to": RES, "id": import_id(env, key_to_id, import_items)}]}
    if removed:
        extra["removed"] = [{"from": "fmc_access_rule.legacy", "lifecycle": {"destroy": False}}]
    return config(env, items, extra)


def summarize(plan):
    counts = {"import": 0, "forget": 0, "create": 0, "update": 0, "delete": 0}
    for rc in plan.get("resource_changes", []):
        actions = rc["change"]["actions"]
        if rc["change"].get("importing"):
            counts["import"] += 1
        for action in actions:
            if action in counts:
                counts[action] += 1
    return counts


def phase_migrate(fmc, tf, env, count, selected):
    header(f"A8 migration of {count} fmc_access_rule instances")
    items = base_items(env, count)
    tf.write(legacy_config(env, items))
    rc, out = tf.run("apply", "-auto-approve", "-input=false", "-no-color", "-parallelism=4")
    if rc != 0:
        raise TestError(f"creating the legacy fmc_access_rule instances failed:\n{out[-3000:]}")
    _, shown = tf.run("show", "-json", check_rc=(0,))
    key_to_id = {r["index"]: r["values"]["id"] for r in json.loads(shown)["values"]["root_module"]["resources"] if r["type"] == "fmc_access_rule"}
    if len(key_to_id) != count:
        raise TestError(f"expected {count} legacy rules in state, found {len(key_to_id)}")
    before = {r["name"]: r["id"] for r in category_order(fmc, env)}

    tf.write(migration_config(env, items, key_to_id, items))
    changes, plan, text = tf.plan()
    s = summarize(plan)
    check("A8", s == {"import": 1, "forget": count, "create": 0, "update": 0, "delete": 0}, f"plan is 1 import, {count} forgotten, 0 add/change/destroy (got {s})")
    if s["update"]:
        print(text[-4000:])
    tf.apply()
    c = tf.counts()
    check("A8", c["POST"] + c["PUT"] + c["DELETE"] == 0, f"no FMC change during the migration ({fmt_counts(c)})")
    tf.write(config(env, items))  # import and removed blocks are one-shot
    changes, _, text = tf.plan()
    check("A8", not changes, "next plan is empty" if not changes else f"next plan is not empty:\n{text[-3000:]}")
    after = {r["name"]: r["id"] for r in category_order(fmc, env)}
    check("A8", after == before and tf.items() == key_to_id, "every rule id unchanged")

    if "A9" in selected:
        header("A9 migration plus one add and one remove")
        # Same provider path as a fresh migration: drop the resource from state,
        # then import again with one key missing from the config and one new key.
        tf.run("state", "rm", RES, check_rc=(0,))
        items9 = dict(items)
        removed_key, added_key = rule_key(9), rule_key(count + 9)
        del items9[removed_key]
        items9[added_key] = rule_item(env, count + 9)
        tf.write(migration_config(env, items9, key_to_id, items, removed=False))
        changes, plan, _ = tf.plan()
        s = summarize(plan)
        check("A9", s["import"] == 1 and s["update"] == 1 and s["create"] == 0 and s["delete"] == 0, f"plan is 1 import with an in-place update (got {s})")
        tf.apply()
        c = tf.counts()
        reqs = [m for m, _ in tf.requests() if m in ("POST", "PUT", "DELETE")]
        ids = tf.items()
        check("A9", reqs == ["POST", "DELETE"], f"1 create then 1 delete, nothing else (saw {reqs})")
        check("A9", all(ids[k] == key_to_id[k] for k in ids if k in key_to_id), "every other id unchanged")
        check("A9", removed_key not in ids and added_key in ids, "state has the new key and not the removed one")
        note("A9", f"requests: {fmt_counts(c)}")
        tf.write(config(env, items9))
        check("A9", not tf.plan()[0], "next plan is empty")

    tf.run("destroy", "-auto-approve", "-input=false", "-no-color", check_rc=(0,))


# ─── Phase: big (A13) ────────────────────────────────────────────────────────


def phase_big(fmc, tf, env, big):
    header(f"A13 import id with {big} entries")
    items, key_to_id = {}, {}
    names = {}
    for i in range(1, big + 1):
        key = f"big:{i}"
        items[key] = {"name": f"{PREFIX}-big-{i:05d}", "action": "ALLOW", "destination_port_literals": [{"type": "PortLiteral", "protocol": "6", "port": str(1 + i % 60000)}]}
        names[items[key]["name"]] = key
    keys = list(items)
    for start in range(0, big, 1000):
        body = [{"type": "AccessRule", "name": items[k]["name"], "action": "ALLOW", "enabled": True,
                 "destinationPorts": {"literals": [{"type": "PortLiteral", "protocol": "6", "port": items[k]["destination_port_literals"][0]["port"]}]}}
                for k in keys[start:start + 1000]]
        _, j = fmc.call("POST", f"/policy/accesspolicies/{env['acp']}/accessrules?bulk=true&category={quote(CATEGORY)}", body)
        for rule in j["items"]:
            key_to_id[names[rule["name"]]] = rule["id"]
    if len(key_to_id) != big:
        raise TestError(f"created {len(key_to_id)} of {big} rules")

    the_id = import_id(env, key_to_id, items)
    note("A13", f"import id size: {len(the_id)} bytes for {big} entries")
    tf.write(config(env, items, {"import": [{"to": RES, "id": the_id}]}))
    changes, plan, text = tf.plan(debug=True)
    s = summarize(plan)
    note("A13", f"requests of the importing plan: {fmt_counts(tf.counts())}")
    check("A13", s == {"import": 1, "forget": 0, "create": 0, "update": 0, "delete": 0}, f"accepted: plan is 1 import and nothing else (got {s})")
    if s["update"]:
        print(text[-3000:])
    tf.apply()
    check("A13", tf.items() == key_to_id, f"all {big} ids are in state")
    tf.write(config(env, items))
    check("A13", not tf.plan()[0], "next plan is empty")
    rc, out = tf.run("destroy", "-auto-approve", "-input=false", "-no-color", debug=True)
    if rc != 0:
        raise TestError(f"terraform destroy failed:\n{out[-3000:]}")
    note("A13", f"destroy of {big} rules: {fmt_counts(tf.counts())}")
    check("A13", len(category_order(fmc, env)) == 0, "destroy emptied the category")


# ─── Main ────────────────────────────────────────────────────────────────────


def main():
    ap = argparse.ArgumentParser(description="Acceptance tests for fmc_mze_access_rules")
    ap.add_argument("-u", "--username", default=os.environ.get("FMC_USERNAME"))
    ap.add_argument("-p", "--password", default=os.environ.get("FMC_PASSWORD"))
    ap.add_argument("--url", default=os.environ.get("FMC_URL"))
    ap.add_argument("--terraform", default=shutil.which("terraform") or "terraform")
    ap.add_argument("--count", type=int, default=230, help="rules per case (default 230)")
    ap.add_argument("--big", type=int, default=3000, help="entries in the A13 import id (default 3000)")
    ap.add_argument("--tests", default="", help="comma-separated cases, e.g. A1,A8 (default: all)")
    ap.add_argument("--churn-username", default=os.environ.get("FMC_CHURN_USERNAME"),
                    help="second FMC user for the concurrent writer in A19 (default: the main user)")
    ap.add_argument("--churn-password", default=os.environ.get("FMC_CHURN_PASSWORD"))
    ap.add_argument("--keep", action="store_true", help="keep the FMC objects and the work directory")
    args = ap.parse_args()
    print(f"fmc_mze_access_rules acceptance tests v{_VERSION}")
    if not (args.username and args.password and args.url):
        sys.exit("ERROR: -u, -p and --url (or FMC_USERNAME, FMC_PASSWORD, FMC_URL) are required")
    if bool(args.churn_username) != bool(args.churn_password):
        sys.exit("ERROR: --churn-username and --churn-password must be given together")
    if not shutil.which(args.terraform) and not os.path.isfile(args.terraform):
        sys.exit(f"ERROR: terraform not found ({args.terraform}); pass --terraform /path/to/terraform")
    all_cases = [c for cases in PHASES.values() for c in cases]
    selected = [c.strip().upper() for c in args.tests.split(",") if c.strip()] or all_cases
    unknown = [c for c in selected if c not in all_cases]
    if unknown:
        sys.exit(f"ERROR: unknown case(s): {', '.join(unknown)}")

    repo = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
    work = tempfile.mkdtemp(prefix="mze_access_rules_")
    rc_exit = 1
    fmc = None
    try:
        header("Building provider")
        build = subprocess.run(["go", "build", "-o", os.path.join(work, "terraform-provider-fmc"), "."], cwd=repo, capture_output=True, text=True)
        if build.returncode != 0:
            raise TestError(f"go build failed:\n{build.stderr[-3000:]}")
        tfrc = os.path.join(work, "dev.tfrc")
        with open(tfrc, "w") as f:
            f.write('provider_installation {\n  dev_overrides { "CiscoDevNet/fmc" = "%s" }\n  direct {}\n}\n' % work)
        env = dict(os.environ, TF_CLI_CONFIG_FILE=tfrc, FMC_USERNAME=args.username, FMC_PASSWORD=args.password, FMC_URL=args.url, FMC_INSECURE="true")
        env.pop("TF_LOG", None)

        fmc = Fmc(args.url, args.username, args.password)
        print(f"FMC version: {fmc.version()}")
        header("Preparing the FMC")
        fmc_env = setup_fmc(fmc)
        fmc_env["churn_user"] = args.churn_username or args.username
        fmc_env["churn_password"] = args.churn_password or args.password

        def tf_for(name):
            return Tf(args.terraform, os.path.join(work, name), env)

        if any(c in selected for c in PHASES["main"]):
            phase_main(fmc, tf_for("main"), fmc_env, args.count, selected)
        if "A11" in selected:
            phase_interrupt(fmc, tf_for("interrupt"), fmc_env, args.count)
        if "A8" in selected or "A9" in selected:
            phase_migrate(fmc, tf_for("migrate"), fmc_env, args.count, selected)
        if "A13" in selected:
            phase_big(fmc, tf_for("big"), fmc_env, args.big)

        header("Summary")
        failed = [r for r in RESULTS if not r[1]]
        for case, text in NOTES:
            print(f"  {case}: {text}")
        print(f"\n  {len(RESULTS) - len(failed)} checks passed, {len(failed)} failed")
        for case, _, text in failed:
            print(f"  FAILED {case}: {text}")
        rc_exit = 1 if failed else 0
    except TestError as e:
        print(f"\nERROR: {e}", file=sys.stderr)
        rc_exit = 2
    except (KeyError, IndexError, ValueError, TypeError, OSError, subprocess.SubprocessError) as e:
        # A response or plan did not have the expected shape: report it as a
        # test error instead of a traceback.
        print(f"\nERROR: unexpected data while running the tests: {type(e).__name__}: {e}", file=sys.stderr)
        rc_exit = 2
    except KeyboardInterrupt:
        print("\nInterrupted", file=sys.stderr)
        rc_exit = 130
    finally:
        if args.keep:
            print(f"\nKept: work directory {work}, and the FMC objects named {PREFIX}*")
        else:
            try:
                if fmc is not None:
                    cleanup_fmc(fmc)
            except TestError as e:
                print(f"WARNING: FMC cleanup failed: {e}", file=sys.stderr)
            shutil.rmtree(work, ignore_errors=True)
    sys.exit(rc_exit)


if __name__ == "__main__":
    main()

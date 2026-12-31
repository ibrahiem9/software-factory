"""Build a checklist specification or verify the stored page with Chromium."""

import contextlib
import hashlib
import hmac
import html
import json
import os
import re
import secrets
import sys
import threading
import time
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


def read_spec(raw):
    blocks = re.findall(r"^```json\s*\n(.*?)\n```[ \t]*$", raw, re.M | re.S)
    if len(blocks) != 1:
        raise ValueError("expected a single fenced JSON checklist")
    spec = json.loads(blocks[0])
    if not isinstance(spec, dict) or set(spec) != {"title", "items"}:
        raise ValueError("expected title and items")
    labels = spec["items"]
    if not isinstance(labels, list) or not 1 <= len(labels) <= 60:
        raise ValueError("expected 1–60 checklist items")
    if any(not isinstance(s, str) or not s.strip() or len(s) > 200
           for s in [spec["title"], *labels]) or len(set(labels)) != len(labels):
        raise ValueError("expected distinct item labels and nonempty text up to 200 characters")
    return spec


def render(spec):
    title = html.escape(spec["title"])
    items = "".join(f'<li><label><input type="checkbox"> {html.escape(label)}</label></li>'
                    for label in spec["items"])
    return f"""<!doctype html><html lang="en"><meta charset="utf-8"><title>{title}</title>
<style>body{{max-width:36rem;margin:4rem auto;font:18px system-ui;padding:1rem;color:#162926}}
li{{list-style:none;margin:1em 0}}ul{{padding:0}}input{{accent-color:#16796c}}</style>
<main><h1>{title}</h1><p role="status">0 of {len(spec['items'])} complete</p><ul>{items}</ul></main>
<script>document.addEventListener('change', () => {{
  document.querySelector('[role=status]').textContent =
    document.querySelectorAll('input:checked').length + ' of ' + document.querySelectorAll('input').length + ' complete';
}});</script></html>"""


@contextlib.contextmanager
def preview(markup, token):
    session_cookie = "session=" + secrets.token_urlsafe(32)
    if len(token) < 16:
        raise ValueError("BROWSER_TOKEN must contain at least 16 characters")

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            if self.path != "/session":
                return self.send_error(HTTPStatus.NOT_FOUND)
            if not hmac.compare_digest(self.headers.get("Authorization", "").encode(),
                                       ("Bearer " + token).encode()):
                return self.send_error(HTTPStatus.FORBIDDEN)
            self.send_response(HTTPStatus.NO_CONTENT)
            self.send_header("Set-Cookie", session_cookie + "; Path=/; HttpOnly; SameSite=Strict")
            self.end_headers()

        def do_GET(self):
            if self.path != "/":
                return self.send_error(HTTPStatus.NOT_FOUND)
            if not hmac.compare_digest(self.headers.get("Cookie", "").encode(), session_cookie.encode()):
                return self.send_error(HTTPStatus.UNAUTHORIZED)
            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Security-Policy",
                             "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; "
                             "form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
            self.end_headers()
            self.wfile.write(markup.encode())

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


def verify_browser(spec, markup, token):
    from playwright.sync_api import expect, sync_playwright

    with preview(markup, token) as url, sync_playwright() as client:
        browser = client.chromium.launch(executable_path=os.environ.get("CHROMIUM_PATH"),
                                         env={"HOME": os.getenv("HOME", "/tmp"), "PATH": os.defpath})
        try:
            ctx = browser.new_context(service_workers="block")
            ctx.route("**/*", lambda route: route.continue_() if route.request.url == url + "/"
                      else route.abort())
            page = ctx.new_page()
            if page.goto(url).status != 401 or ctx.request.post(url + "/session").status != 403:
                raise ValueError("preview allowed unauthenticated access")
            login = ctx.request.post(url + "/session", headers={"Authorization": "Bearer " + token})
            if login.status != 204 or page.goto(url).status != 200:
                raise ValueError("preview session login failed")
            expect(page.get_by_role("heading", name=spec["title"], exact=True)).to_be_visible()
            boxes = page.get_by_role("checkbox")
            total = len(spec["items"])
            expect(boxes).to_have_count(total)
            progress = page.get_by_role("status")
            expect(progress).to_have_text(f"0 of {total} complete")
            for i, label in enumerate(spec["items"]):
                box = boxes.nth(i)
                expect(box).to_have_accessible_name(label)
                expect(box).not_to_be_checked()
                box.check()
                expect(progress).to_have_text(f"{i + 1} of {total} complete")
            boxes.last.uncheck()
            expect(progress).to_have_text(f"{total - 1} of {total} complete")
            return {"browser": browser.version, "items_checked": total, "anonymous": 401,
                    "missing_token": 403, "session_login": 204, "authorized": 200}
        finally:
            browser.close()


def load_build_html(conn, run_id, spec):
    expected_repo = os.getenv("EXPECTED_GITHUB_REPO", "").strip()
    if not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", expected_repo):
        raise ValueError("missing EXPECTED_GITHUB_REPO")
    # Commit the request so the host-side model adapter can see it while we wait.
    conn.execute("""UPDATE example_model SET state='requested'
                              WHERE run_id=%s AND state='pending'""", (run_id,))
    conn.commit()
    deadline = time.monotonic() + 240
    while time.monotonic() < deadline:
        row = conn.execute("SELECT state,html,github_repo FROM example_model WHERE run_id=%s", (run_id,)).fetchone()
        conn.commit()
        if row is None:
            if os.getenv("EXAMPLE_FIXTURE") == "1":
                return render(spec), {"source": "fixture"}
            raise ValueError("missing model request for this run")
        state, page, github_repo = row
        if state == "ready":
            if not page or len(page.encode()) > 256 * 1024:
                raise ValueError("model returned empty or oversized HTML")
            if github_repo != expected_repo:
                raise ValueError("model broker missing required GitHub repository identity")
            return page, {"source": "model", "authenticated_repository": github_repo}
        if state != "requested":
            raise ValueError(f"model request in unexpected state {state!r}")
        time.sleep(1)
    raise TimeoutError("model request timed out")


def sandbox_evidence():
    status = dict(line.split(":", 1) for line in Path("/proc/self/status").read_text().splitlines()
                  if ":" in line)
    return {
        "uid": os.geteuid(),
        "root_read_only": bool(os.statvfs("/").f_flag & os.ST_RDONLY),
        "effective_capabilities": int(status["CapEff"].strip(), 16),
        "no_new_privileges": status["NoNewPrivs"].strip() == "1",
        "seccomp_mode": int(status["Seccomp"]),
        "service_account_token": Path("/var/run/secrets/kubernetes.io/serviceaccount/token").exists(),
        "broker_credentials_visible": sorted(
            name for name in ("GH_TOKEN", "GITHUB_TOKEN", "DEEPSEEK_API_KEY") if os.getenv(name)
        ),
    }


def connect_db(dsn):
    import psycopg

    deadline = time.monotonic() + 20
    while True:
        try:
            return psycopg.connect(dsn, connect_timeout=10)
        except psycopg.OperationalError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.5)


def run(mode):
    sandbox = sandbox_evidence()
    if (sandbox["uid"] == 0 or not sandbox["root_read_only"] or sandbox["effective_capabilities"]
            or not sandbox["no_new_privileges"] or sandbox["seccomp_mode"] != 2
            or sandbox["service_account_token"] or sandbox["broker_credentials_visible"]):
        raise RuntimeError(f"worker sandbox admission failed: {sandbox}")
    run_id = os.environ["RUN_ID"]
    raw = Path(os.getenv("SPEC_PATH", "/app/SPEC.md")).read_bytes()
    if len(raw) > 64 * 1024:
        raise ValueError("document exceeds 64 KiB")
    digest = hashlib.sha256(raw).hexdigest()
    spec = read_spec(raw.decode())
    with connect_db(os.environ["DATABASE_URL"]) as conn:
        exposed = conn.execute(
            """SELECT name FROM unnest(ARRAY['public.tasks','public.jobs','public.projects']) AS t(name)
               WHERE has_table_privilege(current_user, name, 'SELECT')"""
        ).fetchall()
        sandbox["platform_tables_readable"] = [r[0] for r in exposed]
        if exposed:
            raise RuntimeError(f"worker role can read platform tables: {sandbox['platform_tables_readable']}")
        evidence = {}
        if mode == "build":
            markup, evidence = load_build_html(conn, run_id, spec)
            conn.execute("""INSERT INTO example_builds(run_id, spec_sha256, html) VALUES (%s,%s,%s)
                ON CONFLICT(run_id) DO NOTHING""", (run_id, digest, markup))
        row = conn.execute("SELECT spec_sha256, html FROM example_builds WHERE run_id=%s",
                           (run_id,)).fetchone()
        if row is None or row[0] != digest:
            raise ValueError("missing artifact or run ID already assigned to a different document")
        visible = conn.execute(
            "SELECT (SELECT count(*) FROM example_builds), (SELECT count(*) FROM example_model)"
        ).fetchone()
        sandbox["visible_build_rows"], sandbox["visible_model_rows"] = visible
        if tuple(visible) != (1, 1):
            raise RuntimeError(f"row-level security exposed unexpected rows: {visible}")
        if mode == "browser":
            evidence = verify_browser(spec, row[1], os.environ["BROWSER_TOKEN"])
            conn.execute("UPDATE example_builds SET browser_verified=true WHERE run_id=%s", (run_id,))
    return {"run_id": run_id, "stage": mode, "spec_sha256": digest,
            "artifact_sha256": hashlib.sha256(row[1].encode()).hexdigest(), "sandbox": sandbox, **evidence}


if __name__ == "__main__":
    if len(sys.argv) != 2 or sys.argv[1] not in ("build", "browser"):
        sys.exit("Usage: worker.py build|browser")
    print(json.dumps(run(sys.argv[1])))

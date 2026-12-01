"""Tiny HTTP client for end-to-end tests: logs in to Authentik like a browser would.

Only the Python standard library is used. Every *.lab.localhost name is
resolved to 127.0.0.1 and the self-signed lab certificate is accepted.
"""
import http.cookiejar
import json
import os
import socket
import ssl
import urllib.error
import urllib.parse
import urllib.request

DOMAIN = "lab.localhost"
AUTH = f"https://auth.{DOMAIN}"

_orig_getaddrinfo = socket.getaddrinfo


def _getaddrinfo(host, *args, **kwargs):
    if isinstance(host, str) and host.endswith("." + DOMAIN):
        host = "127.0.0.1"
    return _orig_getaddrinfo(host, *args, **kwargs)


socket.getaddrinfo = _getaddrinfo


def load_env(path=os.path.join(os.path.dirname(__file__), "..", "deploy", ".env")):
    env = {}
    with open(path) as f:
        for line in f:
            if "=" in line and not line.startswith("#"):
                k, v = line.strip().split("=", 1)
                env[k] = v
    return env


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Response:
    def __init__(self, status, headers, body, url):
        self.status, self.headers, self.body, self.url = status, headers, body, url

    def json(self):
        return json.loads(self.body)


class Browser:
    """Keeps cookies between requests, like one browser profile."""

    def __init__(self):
        ctx = ssl.create_default_context()
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPSHandler(context=ctx),
            urllib.request.HTTPCookieProcessor(self.jar),
            _NoRedirect,
        )
        self.trace = []

    def request(self, url, method="GET", data=None, headers=None, form=None):
        """One request, redirects are NOT followed."""
        body = None
        # Page loads ask for HTML, like a browser; Authentik's API is asked for JSON.
        hdrs = {"Accept": "application/json" if "/api/v3/" in url else "text/html"}
        hdrs.update(headers or {})
        if data is not None:
            body = json.dumps(data).encode()
            hdrs["Content-Type"] = "application/json"
        if form is not None:
            body = urllib.parse.urlencode(form).encode()
            hdrs["Content-Type"] = "application/x-www-form-urlencoded"
            method = "POST"
        req = urllib.request.Request(url, data=body, method=method, headers=hdrs)
        try:
            r = self.opener.open(req, timeout=30)
            status, rh, rb = r.status, r.headers, r.read()
        except urllib.error.HTTPError as e:
            status, rh, rb = e.code, e.headers, e.read()
        self.trace.append((method, url.split("?")[0], status))
        return Response(status, rh, rb.decode(errors="replace"), url)

    def follow(self, url, headers=None, limit=15):
        """GET and follow redirects by hand, so every hop is recorded."""
        r = self.request(url, headers=headers)
        while r.status in (301, 302, 303, 307, 308) and limit:
            url = urllib.parse.urljoin(url, r.headers["Location"])
            r = self.request(url, headers=headers)
            limit -= 1
        return r

    def _run_flow(self, flow_page_url, answers):
        """Drive an Authentik flow through its executor API (what the web UI does)."""
        parts = urllib.parse.urlsplit(flow_page_url)
        slug = parts.path.rstrip("/").split("/")[-1]
        api = f"{AUTH}/api/v3/flows/executor/{slug}/?query={urllib.parse.quote(parts.query)}"
        r = self.follow(api)
        for _ in range(10):
            ch = r.json()
            comp = ch.get("component")
            if comp == "xak-flow-redirect":
                return urllib.parse.urljoin(AUTH, ch["to"])
            if comp not in answers:
                raise RuntimeError(f"unexpected flow stage {comp}: {r.body[:300]}")
            r = self.request(api, method="POST", data=answers[comp])
            if r.status in (301, 302):
                r = self.follow(api)
        raise RuntimeError("flow did not finish")

    def post_form(self, url, form, headers=None):
        """Submit a form and follow the redirect that answers it."""
        r = self.request(url, form=form, headers=headers)
        if r.status in (301, 302, 303, 307, 308):
            return self.follow(urllib.parse.urljoin(url, r.headers["Location"]))
        return r

    def open_as(self, url, username, password):
        """Open url; if Authentik asks for a login, perform it. Returns final response."""
        r = self.follow(url)
        for _ in range(4):
            if "/if/flow/" not in r.url:
                return r
            nxt = self._run_flow(r.url, {
                "ak-stage-identification": {"uid_field": username, "password": password},
                "ak-stage-password": {"password": password},
            })
            r = self.follow(nxt)
        return r

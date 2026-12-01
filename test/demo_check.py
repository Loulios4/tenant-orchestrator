"""End-to-end check of the orchestrator through real Traefik and Authentik.

Runs the main user scenarios and prints what happened.
Start the platform first (make up, make blueprint). Run: make test-e2e
Only the Python standard library is used.
"""
import re
import subprocess
import sys
import threading
import time

from client import DOMAIN, Browser, load_env

ENV = load_env()
PORTAL = f"https://apps.{DOMAIN}/"
COMPOSE = ["docker", "compose", "-f", "../deploy/docker-compose.yml"]
failures = []


def check(ok, text):
    print(("  ok    " if ok else "  FAIL  ") + text)
    if not ok:
        failures.append(text)


def login(user):
    b = Browser()
    r = b.open_as(PORTAL, user, ENV["DEMO_USER_PASSWORD"])
    # Right after a restart Traefik may not reach the orchestrator yet.
    start = time.monotonic()
    while r.status != 200 and time.monotonic() - start < 30:
        time.sleep(1)
        r = b.request(PORTAL)
    assert r.status == 200, f"{user} cannot open the portal: {r.status}"
    return b, r.body


def owner_fields(page, app, kind):
    """Hidden form fields of the "Open" button for app and owner kind."""
    for form in re.findall(r'<form method="post" action="/open">(.*?)</form>', page, re.S):
        fields = dict(re.findall(r'name="(\w+)" value="([^"]*)"', form))
        if fields.get("app") == app and fields.get("kind") == kind:
            return fields
    raise AssertionError(f"no Open button for {app}/{kind}")


def sql(query):
    out = subprocess.run(COMPOSE + ["exec", "-T", "orchestrator-db", "psql", "-U", "orchestrator",
                                    "-d", "orchestrator", "-tAc", query], capture_output=True, text=True)
    return out.stdout.strip()


def status(name):
    return sql(f"SELECT status FROM instances WHERE name = '{name}'")


def docker_names(*args):
    return subprocess.run(["docker", *args], capture_output=True, text=True).stdout.split()


def wait(what, probe, timeout=120):
    start = time.monotonic()  # WSL clocks jump after sleep; monotonic does not
    while time.monotonic() - start < timeout:
        if probe():
            return time.monotonic() - start
        time.sleep(0.5)
    raise AssertionError(f"timed out waiting for {what}")


def clean():
    # Marked for deletion, the instances are removed by Resume on restart.
    sql("UPDATE instances SET status = 'deleting'")
    subprocess.run(COMPOSE + ["restart", "orchestrator"], capture_output=True)
    wait("old instances removed", lambda: sql("SELECT count(*) FROM instances") == "0", 90)


print("Preparing: removing instances left from earlier runs")
clean()
alice, alice_page = login("alice")
bob, _ = login("bob")
carol, carol_page = login("carol")

print("1. alice opens Whoami: instance created on demand, waiting page, then the app")
r = alice.post_form(PORTAL + "open", owner_fields(alice_page, "whoami", "user"))
check(r.status == 503 and ("Starting" in r.body or "Preparing" in r.body),
      f"first answer after Open is a waiting page (HTTP {r.status})")
url = f"https://whoami-alice.{DOMAIN}/"
took = wait("whoami-alice answers", lambda: alice.request(url).status == 200)
check(True, f"whoami-alice answered 200 after {took:.1f} s")
body = alice.request(url).body
check("X-Authentik-Username: alice" in body, "the application receives the identity headers set by Traefik")

print("2. bob opens alice's address directly")
r = bob.request(url)
check(r.status == 403 and "someone else" in r.body, f"bob gets 403 from the gate (HTTP {r.status})")
r = bob.request(url, headers={"X-Authentik-Uid": "uid-of-alice", "X-Authentik-Username": "alice"})
check(r.status == 403, "headers forged by bob are overwritten by Traefik: still 403")

print("3. five concurrent Open clicks for the family group yield one instance")
fields = owner_fields(alice_page, "whoami", "group")
threads = [threading.Thread(target=lambda: alice.post_form(PORTAL + "open", fields)) for _ in range(5)]
[t.start() for t in threads]
[t.join() for t in threads]
check(sql("SELECT count(*) FROM instances WHERE app = 'whoami' AND owner_kind = 'group'") == "1",
      "exactly one group instance exists (UNIQUE + ON CONFLICT DO NOTHING)")
wait("whoami-g-family runs", lambda: status("whoami-g-family") == "running")
family_url = f"https://whoami-g-family.{DOMAIN}/"
check(carol.request(family_url).status == 200, "carol, also in family, opens the group instance")
check(bob.request(family_url).status == 403, "bob, not in family, gets 403")

print("4. each instance has its own network; only Traefik is attached besides the application")
members = docker_names("network", "inspect", "orch-whoami-alice", "--format", "{{range .Containers}}{{.Name}} {{end}}")
check(sorted(members) == ["orch-whoami-alice-app", "tenant-traefik"], f"network members: {members}")

print("5. a broken application ends as failed, with the reason, and reloads start nothing")
carol.post_form(PORTAL + "open", owner_fields(carol_page, "broken", "user"))
wait("broken-carol failed", lambda: status("broken-carol") == "failed", 90)
detail = sql("SELECT detail FROM instances WHERE name = 'broken-carol'")
check("cannot read configuration" in detail, "the failure reason contains the container's log")
r = carol.request(f"https://broken-carol.{DOMAIN}/")
time.sleep(2)
check(r.status == 503 and status("broken-carol") == "failed", "reloading shows the reason and starts nothing")

print("6. orchestrator restart: running instances are not touched, stopped ones wait for Open")
alice_id = docker_names("ps", "-q", "--filter", "name=orch-whoami-alice-app")
subprocess.run(["docker", "stop", "orch-whoami-g-family-app"], capture_output=True)
subprocess.run(["docker", "network", "disconnect", "orch-whoami-g-family", "tenant-traefik"], capture_output=True)
check(carol.request(family_url).status == 502, "a stopped group instance gives 502 before the restart")
subprocess.run(COMPOSE + ["restart", "orchestrator"], capture_output=True)
wait("whoami-alice reachable again", lambda: alice.request(url).status == 200, 60)
check(status("whoami-alice") == "running", "whoami-alice is still running after the restart")
check(docker_names("ps", "-q", "--filter", "name=orch-whoami-alice-app") == alice_id,
      "its container was not recreated")
check(status("whoami-g-family") == "stopped", "the stopped group instance is marked stopped")
check(not docker_names("ps", "-aq", "--filter", "name=orch-whoami-g-family-"), "its container is removed")
r = carol.request(family_url)
check(r.status == 503 and "stopped" in r.body, f"its address says it is stopped (HTTP {r.status})")
carol.post_form(PORTAL + "open", owner_fields(carol_page, "whoami", "group"))
took = wait("whoami-g-family reachable again", lambda: carol.request(family_url).status == 200, 90)
check(True, f"after Open in the portal it answers 200 again after {took:.1f} s")

print("7. alice deletes her instance: container, network and record are gone")
page = alice.request(PORTAL).body
delete = re.search(r'action="(/instances/[0-9a-f-]+/delete)"', page)
check(delete is not None and page.count("/delete") == 1, "the portal offers Delete for the personal instance only")
alice.post_form(PORTAL + delete.group(1)[1:], {})
wait("whoami-alice deleted", lambda: status("whoami-alice") == "", 60)
check(not docker_names("ps", "-aq", "--filter", "name=orch-whoami-alice-"), "its container is gone")
check("orch-whoami-alice" not in docker_names("network", "ls", "--format", "{{.Name}}"), "its network is gone")
r = alice.request(url)
check(r.status == 404, f"its address answers 404 (HTTP {r.status})")

print("8. alice signs out: the portal asks for sign-in again, then carol lands in the portal")
sign_out = f"https://auth.{DOMAIN}/outpost.goauthentik.io/sign_out"
check(f'href="{sign_out}"' in alice.request(PORTAL).body, "the portal shows a Sign out link")
r = alice.follow(sign_out)
back = alice._run_flow(r.url, {}) if "/if/flow/" in r.url else r.url  # what the browser does
check(back == PORTAL, f"the sign-out flow leads back to the portal ({back})")
r = alice.follow(PORTAL)
check("/if/flow/default-authentication-flow/" in r.url, "after signing out the portal shows the sign-in form")
r = alice.open_as(PORTAL, "carol", ENV["DEMO_USER_PASSWORD"])
check(r.url == PORTAL and "Signed in as carol" in r.body, f"carol signs in and lands in the portal ({r.url})")

print()
print("FAILED: " + "; ".join(failures) if failures else "All checks passed.")
sys.exit(1 if failures else 0)

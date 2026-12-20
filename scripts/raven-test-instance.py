"""Provision only the loopback, synthetic Raven evaluation instance.

The key stays in .local/runtime/identity.json. No mail or calendar provider is
configured. This is not a production provisioning command.
"""
import json
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen

BASE = "http://127.0.0.1:14961"
state = Path(__file__).resolve().parents[1] / ".local/runtime/identity.json"
state.parent.mkdir(parents=True, exist_ok=True, mode=0o700)


def call(path, value=None, key=None, method=None):
    headers = {"Content-Type": "application/json"}
    if key:
        headers["Authorization"] = "Bearer " + key
    request = Request(BASE + path, data=json.dumps(value).encode() if value is not None else None,
                      headers=headers, method=method)
    with urlopen(request, timeout=10) as response:
        return json.load(response)


if state.exists():
    identity = json.loads(state.read_text())
else:
    identity = call("/v1/setup", {"name": "Raven QA shared host", "email": "host@raven-calnode.invalid",
                                  "timezone": "Asia/Kolkata"})
    state.write_text(json.dumps(identity))
    state.chmod(0o600)

key = identity["api_key"]
me = call("/v1/users/me", key=key)
assert me["id"] == identity["user_id"] and me["email"].endswith("@raven-calnode.invalid")
existing = call("/v1/availability-rules", key=key)["items"]
for day in range(7):
    if not any(row["day_of_week"] == day and row["event_type_id"] is None for row in existing):
        call("/v1/availability-rules", {"day_of_week": day, "start_time": "08:00", "end_time": "20:00"}, key)

types = call("/v1/event-types", key=key)["items"]
identity["calendars"] = []
for client, minutes in [("a", 30), ("b", 60)]:
    slug = "raven-qa-client-" + client
    event = next((row for row in types if row["slug"] == slug), None)
    if event is None:
        event = call("/v1/event-types", {"slug": slug, "name": "Raven QA client " + client.upper(),
                     "duration_minutes": minutes, "slot_interval_minutes": 15,
                     "location_type": "in_person", "location_value": "Isolated QA room",
                     "max_future_days": 365, "max_active_bookings": 0, "invite_delivery": "none"}, key)
    identity["calendars"].append({"client": client, "slug": slug, "event_type_id": event["id"],
                                   "duration_minutes": minutes})
state.write_text(json.dumps(identity))
state.chmod(0o600)
print(json.dumps({"version": call("/version"), "host": me["name"],
                  "calendars": identity["calendars"], "delivery": "No mail or provider configured"}))

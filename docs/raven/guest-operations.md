# Client booking sites

One self-hosted Calnode instance can serve several public sites while sharing the same host's availability. A site controls which links, names, language, accent, legal URLs and embedding websites a guest can see. It does not create an independent admin workspace. Use separate instances when administrators must be isolated.

## Prepare a binding

1. Set the private identity origin in `BASE_URL`. Keep OAuth callbacks and administrator traffic there. `PUBLIC_BASE_URL` supplies the default origin for events outside a client site.
2. Create the host, availability, team membership and event in the existing editor. Choose an active, free event for Raven with a fixed host, a round-robin rotation or a collective team. Set notice, horizon, duration, start interval and both buffers. Confirm the owner and every assigned host belong to the selected team. Smaller display order values appear first.
3. Obtain the actual IDs from the authenticated event, user and team APIs. Each public name is paired with an ID. A handle or slug reused by another record does not inherit the original site's permission.
4. Configure `CALNODE_GUEST_SITES` as a JSON array. This example uses synthetic origins and IDs. Keep credential material out of this setting.

```json
[
  {
    "origin": "https://book.studio.example",
    "name": "North Studio",
    "locale": "en",
    "accent": "#176B63",
    "privacy_url": "https://studio.example/privacy",
    "terms_url": "https://studio.example/terms",
    "events": { "consultation": "event-id" },
    "people": { "jordan": "host-id" },
    "teams": { "design": "team-id" },
    "embed_origins": ["https://studio.example"],
    "count_conversions": true
  }
]
```

5. Pass the original Host through a trusted TLS proxy. Reject unknown hosts there as well as in Calnode, which answers only `/healthz` and `/readyz` for them. Redact management paths, request bodies and sensitive headers from logs. Expose only the guest origins publicly. The default origin and identity host have their own access requirements.
6. Confirm the booking, person and team pages work in an anonymous browser. Try a second client's slug and an admin route on that guest domain. Both must fail. Confirm the logo text, legal links, language, day and time. Test from a separate website before publishing an embed.

Each guest origin must be a canonical HTTPS origin without a trailing slash. Omit the default port. Events belong to one guest site each. A person may appear on several sites. The dashboard and editor use server-provided booking URLs. An invalidated event mapping suppresses the preview and embed. Keep existing mappings for receipts, including after stopping new bookings.

## Invitations and intake

Set up the sender first. Extra guests require a free event with `invite_delivery` set to `calnode`. Set `max_guests` to an integer from 0 to 10. Zero disables the feature. Each extra guest receives an individual invitation and updates. Only the original booker gets a management link. If a video link is still missing ten minutes after booking, guests get the invitation without it and one follow-up when it arrives. A second guest does not become a CRM contact.

Test confirmation, reschedule and cancellation with a local SMTP capture. Check the recipient, invitation UID and increasing sequence, plus the absence of other guests' addresses. Verify that obsolete reminders and jobs do not send. With calendar delivery the calendar provider owns the primary invitation. With delivery disabled, the integration owns guest communications.

Custom forms should fetch the current question list and echo each item's opaque `revision` alongside `question_id` and `value` in the booking answers. An affirmative checkbox requires the displayed revision. If the form has changed, fetch the new questions and ask the guest to confirm the new wording. Never replay a previous affirmative answer against a new revision. Store management access privately. The move picker posts its token to `/manage/slots` in the body and rechecks the original hosts.

## Website embeds and consent

Add the exact HTTPS website origin to both the site's `embed_origins` and the global comma-separated `EMBED_ALLOWED_ORIGINS`. Copy the inline or popup snippet from the event editor. The script must come from the event's guest origin. The public domain blocks administrator credentials and has no access to the private API.

Optional conversion counting uses an unchecked choice on free guest forms. Enable it per site with `count_conversions`. The booking transaction increments one daily UTC total for an opted-in success. An idempotent replay contributes no extra count. A cancellation does not subtract a completed submission. The event owner or an administrator can read the last 30 UTC days at `GET /v1/event-types/{slug}/conversions`. The counter stores an event ID, date and total. The report window is independent of database retention. Client sites omit shared tracking scripts. A count never grants permission to contact the guest.

## Publication and recovery

Raven's restricted service credential reads the private ordered booking feed. Host credentials remain separate for staff bookings. Sending an explicit publication request verifies the origin, guest limit, host, timing, event identity and consent policy. An ordinary feed read cannot claim an event. Published fixed events reject changes that would silently move a client's reservations to a different host or event. Stop offering the event before changing a binding.

A team event also records who may take its bookings. Raven names everyone when it shares the page, and the page is confirmed only when the event has exactly those people. The list then limits both the event's hosts and any reassignment, so Raven can always place a booking. To add someone, share the calendar from Raven with the new person first, then add them to the event and share again. People who leave stay on the list so their remaining bookings still sync. Archived members receive no new bookings. Someone restored later receives none either until Raven shares the page with them.

To let the owner of a team event leave, transfer the event to a teammate, then remove the owner from its hosts. Colleagues can keep their upcoming bookings during the transfer.

Unpublishing stops new bookings only. Guests can still move and cancel, and those changes still need to reach Raven.

Keep the original provider account and destination calendar selected during recovery. If a calendar create response was lost, verify the recorded account, booking reference, host, event and original time before adopting an existing event. Never create a replacement while handling a cancellation. A changed destination or unverified legacy event requires review. When a host is replaced, their old event is deleted before they can return to that booking. If their account has been disconnected, Calnode cannot delete it. The event stays on that calendar and no longer blocks a return or removing the member.

For an uncertain Zoom create, reconnect the original Zoom account. The application needs read access to the current user, the scheduled meeting list and meeting details in addition to its normal write access. As the original host, issue an empty `POST /v1/zoom/bookings/{id}/recover` on the private identity origin. No meeting ID or URL is accepted. Recovery requires one matching meeting with the original booking reference. A conflict calls for manual review. Preserve the reference in the Zoom agenda. A legacy row without proof cannot be adopted automatically.

Back up the SQLite database and its encryption keys before upgrading. Keep the matching Raven Postgres backup and the operator's prior origin map. Verify both restores in isolation with delivery disabled. Do not copy production data into a demo.

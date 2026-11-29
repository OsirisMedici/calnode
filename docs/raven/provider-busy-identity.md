# Preserve external busy events during Raven rescheduling

This follow-up belongs to the existing Raven calendar work. The user's instruction was to connect Google/Outlook and email, automatically create CRM contacts from public bookings, test the result end to end and coordinate deployment with the launch chat. Finish Raven release and client launch is the sole production deployment owner. This patch does not authorize a competing promotion, secret transfer or external provider write.

The old handler subtracted the recorded time range of Raven's own provider event from aggregated free/busy intervals. A separate external event entirely inside that range disappeared as well. An overlapping reschedule could therefore be accepted despite that external event.

Raven now excludes individual provider events by provider, calendar ID, event ID and exact recorded start/end. The event's complete recorded occupancy must still be protected by the shared capacity ledger. The native ledger continues to enforce replacement, class seats, resources and cross-client host conflicts. A manually moved provider event is not excluded. No aggregate interval subtraction remains.

Google reads expanded individual events, including all pages, only on selected calendars containing relevant exclusions. Other selected calendars retain the existing free/busy API. Transparent, cancelled and self-declined events do not block. All-day events retain the provider calendar timezone. Incomplete pages and invalid event times fail closed. Microsoft filters identified calendar-view events before unioning busy intervals; malformed busy times now fail closed. CalDAV uses the exact resource URL and recorded time. Providers without individual-event exclusion support retain every busy interval.

Legacy `primary` identities with more than one connected account are intentionally conservative, including when another account has conflict checking disabled. Their ambiguous events stay busy. Select actual provider calendar IDs for new connections and review ambiguous legacy event bindings rather than guessing which account owns them. No tokens, identities or scheduling records are migrated by this source change.

Focused regressions and all tests in `internal/gcal`, `internal/calendar/...`, `internal/caldav` and `internal/handler` passed during development. Final exact-source results and source identity are recorded in the handoff. Logs are kept under `.local/raven-busy-identity-*` in the working checkout. These tests use local provider HTTP doubles; they are not Google/Microsoft account authorization or live-provider acceptance.

There is no database migration, provider scope change, dependency change or frontend change. The launch owner must build and verify the exact engine source with the existing Dockerfile, preserve the private SQLite ledger, service keys, encryption key and network, and take the normal fresh paired backup before its coordinated engine restart. Keep the current public BASE_URL and required Google configuration. Raven application PR95 is a separate additive contact/Gmail change and must also pass its own exact release checks.

The inherited contributor CLA has not been accepted or signed, and its failing check must not be described as green or bypassed by merging. This patch is published in the user's existing Apache-licensed fork for review and self-hosted testing. Any upstream contribution or merge blocked by a CLA remains a separate human legal decision.

Live Google event, busy-time, reschedule/cancel and Gmail inbox acceptance remain pending the launch-owner configuration/release and actual account consent. No Microsoft account was provided, so Microsoft remains unconfigured despite connector test coverage.

Primary API references used for the implementation:

- Google event listing and pagination: https://developers.google.com/workspace/calendar/api/v3/reference/events/list
- Microsoft calendar view and pagination: https://learn.microsoft.com/en-us/graph/api/calendar-list-calendarview?view=graph-rest-1.0

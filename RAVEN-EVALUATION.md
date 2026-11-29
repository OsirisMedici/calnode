# Raven integration evaluation fork

This branch keeps Calnode as a separate scheduling service. A CRM adapter maps one global person to one engine host across client calendars. It does not embed Calnode's source in the CRM or create an independent host per client.

## Fork changes

- Public booking and slot endpoints retain their original anonymous limits. Requests carrying an API credential use a separate bounded lane, and must pass `RequireAuth`. Invalid credentials never fall back to anonymous access. Cookie-only requests keep the public limit. This prevents a server integration's reconciliation reads from exhausting the public booking quota.
- Frontend dependency installation, builds and relevant CI steps use Bun 1.4.4. `frontend/bun.lock` was migrated from the upstream pnpm lock; all 25 direct resolved dependency versions were compared and unchanged. The inherited pnpm lock is retained as upstream reference, not the fork's active installation path.
- `scripts/raven-test-instance.py` provisions two disposable event types owned by one synthetic host on loopback port 14961. No calendar, SMTP, payment or video provider is configured. Its identity and key are stored only under ignored `.local/runtime/`.

The API lane is bounded by server-observed IP and shared across the wrapped endpoints. It is not a per-tenant quota or a production capacity guarantee. Retain trusted-proxy settings appropriate to the deployment.

## Validation

The focused Go tests covered the middleware lanes, simultaneous booking, idempotent create, reschedule and cancellation. The CRM's actual API integration tests exercised two clients sharing one person; overlapping requests with different durations yielded one success and one conflict. A lost response after the engine committed was reconciled without creating another booking.

Frontend `bun --bun run check` and `bun --bun run build` passed. A Linux ARM64 binary was cross-compiled and run in an isolated Alpine container. The complete Dockerfile build and full upstream test suite were not run.

For normal frontend work:

```sh
cd frontend
bun ci --ignore-scripts
bun --bun run check
bun --bun run build
```

Keep `.local/`, API credentials, databases, session material and deployment-specific integration notes out of Git. This branch is an evaluation; provider-backed production acceptance is still required.

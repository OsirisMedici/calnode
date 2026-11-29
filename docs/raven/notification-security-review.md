# Private notification RPC security review

The Go CodeQL email-content query reports every HTTP-derived value reaching an email body or subject. Its configuration has no sanitizer or authorization barrier. This endpoint deliberately accepts authorized scheduling notification content. The finding remains even when HTML escaping is applied.

The endpoint is behind `RequireAuth`, checks the caller is an administrator, and the Raven integration uses a separate non-login, Raven-only service key. It is on a private container network without a published port. No customer or anonymous booking request reaches this endpoint with arbitrary RPC authority. Raven separately checks current workspace and Foundation admission when dispatching a durable notification.

Recipient addresses must parse exactly and cannot contain CR/LF. Subject rejects CR/LF and the SMTP builder Q-encodes it. The plain text is a text/plain MIME part. The HTML alternative escapes both subject and body with html.EscapeString. ICS is a fixed-name base64 MIME attachment. The transport uses SMTP's DATA writer with dot escaping. Caller content cannot create another recipient/header or executable HTML. Private administrators can intentionally customize notification copy and links; that capability is required.

Reviewed alert: OsirisMedici/calnode code-scanning alert 1, `go/email-injection`, SMTP DATA write. Classify this specific flow as a false positive after the authentication, input-validation and MIME/HTML tests pass. Do not disable the query or add a broad taint-flow exemption. Any unauthenticated path, HTML bypass or caller-controlled recipient header requires a new review.

# Native Raccoon OAuth and request compatibility

Source: Raccoon desktop 1.2.9 / box-agent 1.0.6. See [integration guide](../../../../docs/raccoon-integration.md). This package backs the native `raccoon` platform, not an arbitrary API-key URL.

- `authorization.go`: native login link, strict explicitly submitted callback, code exchange. No invented PKCE, captcha proof or refresh token.
- `lifecycle.go`: credential import, 300-second legacy refresh window, IAM expiry/confirmation, safe rotation and helper session. Non-nil rotation with an error must be retained as pending validation; never replay a consumed grant. Production uses OAuthRefreshAPI plus DB CAS, not the in-memory helper.
- `request.go`, `attachments.go`: existing converters, field preservation, supported inline attachments; no arbitrary URL download/local path resolution.
- `identity.go`: native-format profile helpers for compatibility tests. These are not authorization proofs and are not rotated to evade limits.

Tests use synthetic credentials and a 14-case native expiry oracle. Tokens are excluded from JSON/string formatting and upstream error bodies. Actual service entitlement and limits still require upstream verification. Historical calls only establish results for their exact runs.

The user replaced the HAR on December 8, 2026: 127 entries, SHA256 `b40d013dc1f1e162f3c3ec160b397a79788b50683307129f9774f30167f03cde`. Do not attribute older captures to this file. Neither HAR nor real credentials belong in the repository.

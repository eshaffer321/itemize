# Security Policy

## Supported Versions

Security fixes are released on `main` and shipped in the latest `v0.x` release. Please upgrade to the latest version before reporting an issue.

| Version | Supported |
| :--- | :--- |
| Latest `v0.x` release | Yes |
| Older `v0.x` releases | No |

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public GitHub issues, discussions, or pull requests.**

Report vulnerabilities privately using GitHub Private Vulnerability Reporting:

- https://github.com/eshaffer321/itemize/security/advisories/new

When submitting a report, please include:

- The affected `itemize` version or commit SHA
- Clear steps to reproduce the issue (or a proof of concept)
- Potential impact (for example: credential exposure, unintended writes, or local server access)

We aim to acknowledge reports within 72 hours and coordinate a fix and release advisory before public disclosure.

## Security Architecture & Release Verification

- **Local-only storage and credentials:** `MONARCH_COOKIE`, LLM API keys, retailer session files, and `monarch_sync.db` stay on your local machine.
- **Loopback API server:** `itemize serve` binds `127.0.0.1` by default.
- **Telemetry privacy:** Release builds send anonymous usage analytics to PostHog (using a random local UUID in `~/.itemize/telemetry_id`, with raw IPs discarded) and unexpected redacted errors to Sentry (opt out via `ITEMIZE_NO_TELEMETRY=1` or `DO_NOT_TRACK=1`; local `dev` builds are disabled by default). Credentials, hostnames, local file paths, account/owner/item names, order/transaction IDs, GraphQL variables, and dollar amounts are never sent.
- **Release verification:** All official GitHub Releases ship with SHA-256 checksums, keyless Sigstore Cosign signatures, SLSA build provenance attestations, and SPDX SBOMs, and macOS binaries are signed with an Apple Developer ID Application certificate and notarized by Apple. See [Verifying releases](README.md#verifying-releases).

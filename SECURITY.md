# Security Policy

## Supported versions

Security fixes land on the `main` branch and ship in the next release. CLI
binary publication is manual and explicitly confirmed from `main` using an
existing stable `vX.Y.Z` tag contained in `main`; pushing a tag never
publishes automatically. Install a published release (the installers verify
the archive's SHA256 against `checksums.txt` — see
[docs/distribution.md](docs/distribution.md)) or build from source (see
[CONTRIBUTING.md](CONTRIBUTING.md)).

## Reporting a vulnerability

Report security issues privately through **GitHub Private Vulnerability
Reporting**:

<https://github.com/mistral-review/cli/security/advisories/new>

This opens a private advisory visible only to you and the maintainers.
**Do not** report vulnerabilities in public issues, discussions, or pull
requests.

Note: a repository administrator must enable Private Vulnerability
Reporting in the repository settings for this channel to accept reports.

## What to include

- A description of the issue and its potential impact.
- Steps to reproduce or a proof of concept.
- The affected component (provisioning, local web assistant, credential
  handling, release verification) and the version or commit SHA you tested.

## What not to include

- **Never paste real credentials, API keys, tokens, or private keys.** Use
  placeholder values and reproduce with test accounts you own. In
  particular, never share the contents of your credential store — whether
  that is the OS keychain/Credential Manager/Secret Service entry, the
  `vault-credentials.json` file (explicit file backend), or a legacy
  `~/.mistral-review/credentials.json`.
- Do not include other users' data or code from private repositories.

## Response

This project is maintained on a best-effort basis: there is no guaranteed
response time and no service-level agreement. The maintainers investigate
valid reports and coordinate the fix and its disclosure with you through
the private advisory.

## Security model

The security model of the local web assistant (loopback-only listener,
CSRF token, credential storage) is documented in
[docs/security.md](docs/security.md).

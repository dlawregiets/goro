# Security policy

## The short version

Goro holds your upstream provider API keys. It has **not** had a security
audit, and much of it was written by AI agents under human direction — read the
code before you trust it with real credentials, and do not expose it to the
internet without a TLS-terminating proxy and your own review. See
[README.md](README.md#read-this-first).

## Supported versions

Only the latest [release](https://github.com/dlawregiets/goro/releases) gets
fixes. There are no backports and no LTS branches.

## Reporting a vulnerability

**Please do not open a public issue for a security problem.**

Use GitHub's private reporting:
<https://github.com/dlawregiets/goro/security/advisories/new> — or email
steigerwald.doug@gmail.com if that is unavailable.

Include what you can: affected version or commit, how you run Goro, the steps
to reproduce, and what an attacker gains. Redact real API keys and
`GORO_MASTER_KEY` values from anything you paste.

This is a single-maintainer hobby project. Expect a best-effort reply, not an
SLA. You will be credited in the advisory unless you ask otherwise.

## What is in scope

- Authentication, session handling, CSRF, and the password-change flow
- The proxy path: anything that leaks an upstream key, an upstream response, or
  another user's usage to someone who should not see it
- `GORO_MASTER_KEY` handling: keys are sealed with AES-256-GCM, and the master
  key is read only from the environment
- Server-side request forgery through a provider base URL
- Injection into SQLite, templates, or the audit log

## What is not in scope

- The self-signed certificate Goro generates on first run. Browsers warn about it
  by design; set `GORO_TLS_CERT` / `GORO_TLS_KEY` or put a real proxy in front.
- Running with `GORO_INSECURE_HTTP=1` on a network you did not already trust.
  That flag sends prompts and keys in plaintext, and it says so in the README.
- Anyone with the `GORO_DB` file plus the `GORO_MASTER_KEY` reading your keys.
  That is the design: the database alone is not enough, and neither is the key.
- Denial of service from an upstream provider, or from a user you deliberately
  gave an API key to.

## If a key leaks

Rotate the upstream key with the provider, then re-enter it in the admin UI.
Rotating `GORO_MASTER_KEY` makes every stored key unreadable — re-enter them
all, or restore the old master key from wherever you keep it.

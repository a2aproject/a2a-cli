# Privacy Policy

*Last updated: November 30, 2026*

`a2a-cli` (the `a2a` command-line tool and companion agent plugin) is an open-source client maintained by The A2A Authors. It runs locally on your machine to communicate with [A2A (Agent2Agent)](https://a2a-protocol.org) agents.

The `a2a-cli` project operates no backend servers, collects no telemetry or usage analytics, and receives no user data.

## Data accessed

When you explicitly sign in with OAuth (`a2a auth login` or `--oauth auto`), `a2a-cli` completes an OAuth 2.0 / OpenID Connect authorization flow directly between your machine and the authorization server required by the agent you are calling (such as Google):

- **OAuth tokens:** Access tokens, refresh tokens, and token metadata (issuer, client ID, granted scopes, and expiration time) issued by the authorization server.
- **Scopes you approve:** Only the scopes requested for the agent and approved by you on the authorization server's consent screen.

## Data usage

`a2a-cli` uses OAuth tokens solely to:

- Authenticate requests you send to the A2A agent endpoints you target.
- Refresh expired access tokens with the issuing authorization server.

## Data storage

All configuration, contacts, and OAuth grants stay on your device:

- With the default store (`--oauth-store file`), grants and tokens are written to `~/.config/a2a-cli/oauth/grants.json` (file mode `0600` inside a `0700` directory).
- With `--oauth-store keychain`, access and refresh tokens are stored in your operating system keychain and only non-secret grant metadata is kept in `~/.config/a2a-cli/oauth/`.

See [Security](advanced/security.md) for local trust boundaries and files written by the CLI.

## Data sharing

`a2a-cli` transmits access tokens directly to the A2A agents you invoke, and token exchange, refresh, and revocation requests directly to the issuing authorization server. No tokens, credentials, messages, or files are sent to The A2A Authors or any third party.

## Data retention and deletion

OAuth grants remain on your machine until you delete them. You can remove stored grants and revoke access at any time:

- Run `a2a auth logout <agent-url>` to revoke and delete grants for one agent, or `a2a auth logout --all` to remove all stored grants (see [`a2a auth`](reference/commands/auth.md)).
- Delete `~/.config/a2a-cli/oauth/` (and remove `a2a-cli` entries from your OS keychain if you used `--oauth-store keychain`).
- Revoke access directly at your identity provider. For Google accounts, manage third-party app access at [Google Account permissions](https://myaccount.google.com/permissions).

## Google API Services User Data Policy

`a2a-cli`'s use of information received from Google APIs adheres to the [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy), including the Limited Use requirements.

## Documentation website

The documentation site (`a2aproject.github.io/a2a-cli`) is a static site hosted on GitHub Pages. The project sets no tracking cookies and runs no analytics on it. GitHub's hosting is subject to the [GitHub Privacy Statement](https://docs.github.com/en/site-policy/privacy-policies/github-privacy-statement), and pages load web fonts from Google Fonts.

## Changes and contact

Updates to this policy are published in the [a2aproject/a2a-cli](https://github.com/a2aproject/a2a-cli) repository.

For questions about this policy, open an issue on [GitHub](https://github.com/a2aproject/a2a-cli/issues) or reach out on the [A2A Discord server](https://discord.com/invite/9UpukKSpRN). To report a security issue, see our [Security Policy](../SECURITY.md).

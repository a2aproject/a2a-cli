# Credentials

Agents that need credentials read them from request headers. `a2a` sends them from a flag, asks a credential helper for them per agent, or signs in with [OAuth](#oauth).

| Option | Sends |
|---|---|
| `--auth "<value>"` | `Authorization: <value>` on every request. |
| `--svc-param key=value` | Any header, repeatable. `key:value` works too. |
| `--credential-helper [scope=]path` | The headers a helper program returns for the agent's URL. |
| `a2a auth get <url>` | Prints which helper answers for a URL, the header names it returns, and the OAuth grants stored for it. |

```bash
a2a send -a https://agent.example.com --auth "Bearer $TOKEN" "hello"
a2a send -a https://agent.example.com --svc-param "X-API-Key=$KEY" "hello"
```

The same headers go with the card request, so a gateway that protects the card accepts them too. On gRPC they travel as metadata.

## Credential helpers

A credential helper is a program that prints the headers for a URL. `a2a` uses the [Bazel credential helper protocol](https://github.com/EngFlow/credential-helper-spec), so helpers written for Bazel work. List them in `~/.config/a2a-cli/config.yaml`:

```yaml
credential-helper:
  - command: [a2a-serve, credential]          # every host
  - scope: "*.corp.example.com"
    command: [/usr/local/bin/corp-token, --audience, a2a]
```

The helper with the most specific matching scope runs. Its headers are cached until they expire, and `--auth` or `--svc-param` win over a header it returns. [a2a-serve](https://github.com/a2aproject/a2a-serve) ships one: `a2a-serve doctor --fix` adds it, and it returns the tokens a2a-serve keeps for agents you started or joined.

```bash
a2a auth get https://agent.example.com            # header names, values redacted
a2a auth get https://agent.example.com --reveal   # header values
```

```text
helper: a2a-serve credential
HEADER         VALUE
Authorization  <redacted>
```

[A credential helper](../../examples/credential-helper/README.md) shows how to write one, and [Credential helpers](../advanced/credential-helpers.md) how they're chosen.

## OAuth

When an agent's card names an `oauth2` or `openIdConnect` security scheme, or the agent answers `401` with a Bearer challenge, `a2a` can sign you in and store the grant. OAuth is off by default.

| Command or setting | What it does |
|---|---|
| `a2a auth login <ref>` | Signs in through the browser, with a loopback redirect to `http://127.0.0.1:<port>/oauth/callback`, and stores the grant. `--device` prints a URL and a code instead. |
| `--oauth cached` | Sends stored grants and refreshes them, but never starts a sign-in. Suits scripts and coding agents. |
| `--oauth auto` | Also signs in when an agent requires it and a terminal is attached. |
| `oauth-clients` | The client ID to use with an authorization server, and the scopes to ask for when the agent names none. |

OAuth doesn't run when `--auth`, `--svc-param` or a credential helper already supplies `Authorization`, so a leftover `A2ACLI_AUTH` in a `.env` is sent instead of the stored grant.

`a2a auth list` shows the stored grants and `a2a auth logout` removes them. [auth login](../reference/commands/auth.md#a2a-auth-login) covers every option, and [Configuration](../reference/configuration.md) lists the fields of an `oauth-clients` entry.

### Microsoft Entra ID

Agents behind Microsoft Entra ID, such as [Microsoft Copilot Studio agents published on the A2A channel](https://learn.microsoft.com/microsoft-copilot-studio/agents-experience/publication-channels-mcp-agent-to-agent), need a client registered in their tenant. Entra doesn't support Client ID Metadata Documents, so without one `a2a` stops with `no client in oauth-clients matches the authorization server`. Register an app with:

- the delegated permission the agent's card asks for, with consent granted;
- the redirect URI `http://127.0.0.1/oauth/callback` on the mobile and desktop platform (Entra ignores the port of a loopback redirect);
- public client flows allowed, if you sign in with `--device`.

Then add it to `~/.config/a2a-cli/config.yaml`:

```yaml
oauth: cached
oauth-clients:
  - authority: https://login.microsoftonline.com/<tenant-id>/v2.0
    client_id: <application-id>
    omit_resource: true
```

`omit_resource: true` is required: Entra rejects a `resource` parameter sent with scopes (`AADSTS9010010`). Entra also issues a refresh token only for `offline_access`, which cards don't name, so ask for it with the card's scope when you sign in. For a Copilot Studio agent, pass the Agent Card URL from the channel dialog; its agent URL serves no card.

```bash
CARD=https://api.powerplatform.com/copilotstudio-a2a/tenants/<tenant-id>/environments/<environment-id>/agents/<agent>/.well-known/agent-card.json
a2a auth login "$CARD" --scope https://api.powerplatform.com/copilotstudio-a2a/MCS.InvokeAsA2A --scope offline_access
a2a send -a "$CARD" "What can you do?"
```

## Storing secrets

`config show` redacts `--auth` and `Authorization` parameters, but a `.env` file stores them in plain text. Keep tokens in the environment, a private `~/.config/a2a-cli` file, or a helper. `--credential-helper` is ignored when it comes from a project `.env`, so a cloned repository can't make `a2a` run a helper of its choice. [Security](../advanced/security.md) lists what a project `.env` can set.

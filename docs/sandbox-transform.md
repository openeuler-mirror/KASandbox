# Sandbox transform authentication

`POST /sandboxes/transform` takes a `templateName` (template ID or alias) and
returns the orchestrator create parameters. It does not create a sandbox.
Template access, cluster selection, limits, and defaults belong to the
authenticated team.

## Admin token

Supply both the admin credential and the target team's UUID. `X-Team-ID` uses
the existing admin team authenticator; the endpoint does not infer a default team.

```bash
curl --fail-with-body -X POST "${API_URL}/sandboxes/transform" \
  -H "X-Admin-Token: ${API_ADMIN_TOKEN}" \
  -H "X-Team-ID: ${TEAM_ID}" \
  -H 'Content-Type: application/json' \
  -d '{"templateName":"ubuntu-22-04-1"}'
```

`API_URL` is the API base URL (for example `http://127.0.0.1:3000`),
`API_ADMIN_TOKEN` is the configured admin token, and `TEAM_ID` is an existing
team UUID. The template must be accessible to that team and have a ready build.
An admin service JWT uses `Authorization: Bearer <jwt>` instead of
`X-Admin-Token` and also requires `X-Team-ID`.

## Team API key

A team API key already identifies the team, so it needs no `X-Team-ID` header:

```bash
curl --fail-with-body -X POST "${API_URL}/sandboxes/transform" \
  -H "X-API-Key: ${E2B_API_KEY}" \
  -H 'Content-Type: application/json' \
  -d '{"templateName":"ubuntu-22-04-1"}'
```

## Errors

| Request | Response |
| --- | --- |
| Valid credentials, team, and accessible ready template | 200 with create parameters |
| Missing or invalid credentials | 401 |
| Admin credentials without `X-Team-ID` | 401 from authentication middleware |
| Admin credentials with a malformed team UUID | 400, `Invalid team ID` |
| Admin credentials with an unknown team UUID | 404, `Team not found` |
| Handler reached without team context | 400, `Team context is required; admin requests must include X-Team-ID` |

The last case is a defensive check for absent or invalid authentication context;
it no longer produces a panic or an empty 500 response.

Fixes [KASandbox issue #76](https://gitcode.com/src-openeuler/KASandbox/issues/76).

## Regression tests

Run from `packages/api`:

```bash
GIN_MODE=test go test -mod=readonly -race ./internal/handlers \
  -run '^TestPostSandboxesTransform' -count=1
```

The success-path integration test uses temporary PostgreSQL and Redis containers
and requires Docker. Tests run with `-short` skip that integration test.

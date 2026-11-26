# API-Inspector

API-Inspector is a monorepo MVP for proxying API traffic through a Go service, storing request and response history in SQLite, and inspecting the captured exchange in a static Next.js dashboard.

## Stack

- Backend: Go, Gin, SQLite via `modernc.org/sqlite`, SSE, Zap
- Frontend: Next.js 16, React 19, TypeScript, Tailwind CSS 4
- Dev loop: `air` for Go hot reload, `bun dev` for the frontend

## Repo Layout

- `backend/`: Go API, proxy engine, SQLite storage, SSE, embedded frontend serving
- `frontend/`: Static-exported dashboard UI

## Local Development

### 1. Start the backend

From [backend](/E:/github/thorved/API-Inspector/backend):

```powershell
go install github.com/air-verse/air@latest
air -c .air.toml
```

On first start, API-Inspector creates `data/settings.conf` with default values and
listens on `http://localhost:8080`.

### 2. Start the frontend

From [frontend](/E:/github/thorved/API-Inspector/frontend):

```powershell
bun dev
```

Open `http://localhost:3000`.

This is the intended hot-reload workflow for development:

- backend: `air -c .air.toml`
- frontend: `bun dev`

The frontend talks to the Go API directly. In local `bun dev`, it targets
`http://localhost:8080`; in the bundled app it uses same-origin requests.

### Runtime settings

API-Inspector stores runtime configuration in [data/settings.conf](/E:/github/thorved/API-Inspector/backend/data/settings.conf)
when running from the backend workspace, or in `data/settings.conf` relative to
the current process working directory in packaged environments.

Default settings:

```json
{
  "port": 8080,
  "databasePath": "data/api-inspector.db",
  "bodyPreviewLimit": 0,
  "logPageSize": 50,
  "upstreamTimeoutSeconds": 600
}
```

You can edit the file manually or use the new Settings page in the app. Saved
changes require an app restart before they take effect.

## Inspect captured traffic in Codex

When API-Inspector runs directly on Windows, it automatically serves a local
Streamable HTTP MCP endpoint on the web port. Any process on the same PC can
connect directly without a token. The default URL is `http://127.0.0.1:8080/mcp`.
To change the port, update **Web and MCP port** in Settings, restart API-Inspector,
and update the URL in Codex. Use the Go backend port during frontend development.

Register the endpoint once from PowerShell:

```powershell
codex mcp add api-inspector --url http://127.0.0.1:8080/mcp
```

In the Codex desktop app, you can also open **Settings → MCP servers**, choose
**Add server**, and enter `api-inspector` and the URL using **Streamable HTTP**.
Save and restart the app, then use `/mcp` to check the connection.

| Tool | What it returns |
| --- | --- |
| `list_projects` | Project names, slugs, and active status. |
| `list_logs` | Capture metadata filtered by project, method, status, path text, and optional RFC 3339 `from` and `to` bounds. |
| `get_log` | One capture's metadata, including body sizes and media types. |
| `get_stats` | Counts, average latency, and the latest capture time for a project or all traffic. |
| `get_log_body` | Stored text and capture status for a selected request or response. Follow `nextCursor` for 8 KiB UTF-8 chunks. |
| `get_log_json_value` | One JSON value at a JSON Pointer. Use an empty pointer for the root. Values over 8 KiB are available through `get_log_body`. |
| `get_log_headers` | Stored headers and their values from one side. Pass `names` to limit the result to specific headers case-insensitively. Results can contain credentials. |
| `get_log_query_params` | Exact decoded values for captured query parameters, including repeated and empty values. Pass case-sensitive `names` to select parameters and see which requested names were absent. |
| `get_log_exchange` | The stored HTTP exchange, including the URL, query values, headers, upload metadata, response status, and both bodies. Follow `nextCursor` and append each chunk to its request or response body in offset order. |
| `compare_logs` | Status, duration, query name changes, and JSON field paths for a baseline and candidate. The default body side is `response`. Results mark incomplete bodies and omitted changes. |
| `wait_for_capture` | First matching capture saved after `afterId`, or after the wait begins if no ID is supplied. A timeout returns `outcome: timeout`. The default is 10 seconds and the maximum is 30. |
| `analyze_traffic` | Counts, error rates, median and p95 latency, and up to three recent failure IDs per method and path for one or two windows. |
| `validate_log_contract` | Validation of one captured JSON body using an inline OpenAPI 3.0.x or 3.1.x JSON or YAML definition and an operation's method and path template. References resolve within the supplied document. |

Time windows use inclusive `from` and exclusive `to` with up to nanosecond
precision. Traffic analysis returns up to 50 routes, ordered by descending
request count in the main window, then the comparison window, then by method
and path. An unsampled window has a zero request count and null rates and
latencies. Error rates are fractions from zero to one, and p95 uses nearest rank.

JSON lookup, comparison, and contract validation analyze captures up to 8 MiB
per body. Contract validation selects the exact response status, then a status
range, then the default response, and uses the captured JSON media type to
select the schema. Supply a self-contained definition within the MCP transport's
4 MiB request limit. Truncated, binary, and unavailable captures are reported
separately from comparison matches and validation successes.

Use the query and exchange tools when you explicitly want the stored values,
which can include tokens and credentials. Each exchange page returns up to
8 KiB of text per body. The query values come from the captured inbound
request, and the stored URL is the upstream URL assembled by the proxy. Binary
bodies are described by their capture metadata. For a truncated text body,
the tools return the stored UTF-8 text and identify any incomplete trailing
character. Uploads are represented by their metadata.

Try these prompts in Codex:

- “Show the captured query parameters for capture `<id>`, including their exact values.”
- “Show the full captured exchange for `<id>`, including the request URL, query parameters, request and response headers, HTTP status, and both bodies. Follow all continuation cursors.”

After sending requests through the proxy, try this workflow in Codex:

1. “Find the latest failed `POST` in `billing` and the latest successful call to
   the same path. Use the successful capture as the baseline and compare the
   response status, duration, and JSON field changes.”
2. “Show me the failed capture's response body.” Codex can use
   `get_log_body` or fetch a specific field with `get_log_json_value`.
3. “I’m retrying through the proxy. Use the failed capture ID as `afterId`,
   wait for the next matching request, and tell me whether the fix worked.”

## Release Build

### Windows executable

From the repo root:

```powershell
.\build-release.ps1
```

That will:

- build the static frontend
- copy it into [backend/web/dist](/E:/github/thorved/API-Inspector/backend/web/dist)
- compile `dist/api-inspector.exe`

### Docker

```powershell
docker compose build
docker compose up
```

This builds the frontend and backend together in the container image and persists SQLite data in a Docker volume.
The container writes `data/settings.conf` into that volume on first start.

## Main Routes

- `ANY /proxy/:slug/*path`: forwards traffic to the project base URL
- `GET /api/projects`
- `POST /api/projects`
- `GET /api/projects/:slug`
- `GET /api/logs`
- `GET /api/logs/:id`
- `GET /api/stats`
- `GET /api/events/traffic`

## Notes

- All captured headers are stored and returned exactly as received, including `Authorization`, `Cookie`, `Set-Cookie`, API keys, and token/password-style names.
- Text payloads are stored in full by default. Set `bodyPreviewLimit` in `data/settings.conf` to a positive byte limit if you want truncation instead.
- Proxied upstream requests default to a 10 minute timeout. Set `upstreamTimeoutSeconds` in `data/settings.conf` to override it.
- Binary payloads are detected and omitted from inline previews.
- The MVP currently has no user auth, retries, workspaces, or replay support.
- During development, the Go app serves APIs while Next serves the UI separately for fast hot reload.
- During release builds, the frontend is copied into the backend embed directory so the Go binary or Docker image serves everything from one process.

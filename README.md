# RANK-proxy-webapp

RANcher Kagent webapp.
Chat portal for kagent across Rancher-managed clusters. See [docs/design.md](docs/design.md).

## Build locally

```sh
go test -race ./...
node --test internal/web/jstest/*.test.js   # Markdown renderer tests (needs Node)
go build ./cmd/portal
docker build -t portal:local --build-arg VERSION=dev .
```

## Config file

The portal reads one YAML file: `-config <path>`, else `$PORTAL_CONFIG`, else `/etc/portal/config.yaml`. See [config.example.yaml](config.example.yaml) for every key. Sites are tried in the order listed; the first site is "site 1" in the login flow.

## Run locally with the fake Rancher

The login flow, cluster list and kagent access check can be clicked through without a real Rancher:

```sh
go run ./cmd/fakerancher                      # 3 fake sites on 127.0.0.1:9441-9443 (40 clusters each), writes dev/config.yaml
go run ./cmd/portal -config dev/config.yaml   # then open http://127.0.0.1:8080
```

Test users: `admin1`/`pass1` (all sites ok), `drift`/`pass1` (site-2 rejects the login; `/home` says "site-2 didn't accept your sign-in"), `nopr`/`pass1` (logs in normally; the portal logs a `no_principal` warning), `limited`/`pass1` (logs in everywhere, but `no-access` on every `prod` cluster). A wrong password should show only site-1 hit in the fakerancher log.

Pages:

- `/home`: the cluster list across sites (about 120 rows; each site's `local` cluster is hidden unless `clusters.include_local: true`). Filter with `?q=prod`; the Refresh button reloads the list from Rancher (the list is otherwise cached for `clusters.cache_ttl`). Disconnected clusters are greyed out.
- `/clusters/{site}/{id}`: runs the kagent check for one cluster. A `ready` cluster shows the chat; any other outcome (`no-access`, `not-installed`, `not-running`, `unreachable`, ...) shows the "kagent isn't available" card with a `Reference: <outcome> · <cluster name>` line. In the fake, each site has one cluster whose agent card returns 404 (`not-installed`), one 503 (`not-running`) and one that hangs (`unreachable` after the 5s API timeout).
- Conversations sidebar (on a `ready` cluster page): lists past conversations read from kagent (through Rancher, newest first, up to 50). `?c=<uuid>` opens one and resumes it; the transcript is also served as JSON at `GET /clusters/{site}/{id}/conversations/{cid}`. History is shared per cluster: the portal sends no user id to kagent, so everyone with access to the cluster sees the same list. A conversation still running shows as "working". Session expiry ends the whole portal session. In the fake, each site's first ready cluster (`c-<site>-prod-01`) is seeded with two conversations (one completed, one still "working").
- Agent picker (on a `ready` cluster page): a small "Agent" control in the chat header, closed by default, lists the kagent agents on that cluster. The configured `kagent.agent_name` is the default; picking another opens `?agent=<namespace>/<name>` and starts a new conversation with it. The sidebar, chat, transcripts and tool approvals all follow the chosen agent, and a conversation opens only under the agent it belongs to. Nothing is remembered: the choice lives in the URL of that cluster's page, so it never carries over to another cluster. The list comes from kagent's `GET /api/agents` (through Rancher, as the user; kagent doesn't filter it per user), showing only agents kagent reports as ready. If that call fails (e.g. 403), the picker offers `kagent.agents` from the config instead; each load logs one `"event":"agent_list"` line with `source` (`live`, `fallback` or `none`). An agent kagent doesn't serve shows "The agent ... isn't available on this cluster" (`agent-not-found`) with a link back to the default. In the fake, ready clusters list `test-agent`, `helm-agent`, `team-data/db-agent`, `team-net/db-agent` (and a not-ready `staging-agent`, which is hidden); `<site>-stg-02` refuses the list so the config fallback shows; `?agent=team-x/gone` shows `agent-not-found`.
- `/feedback`: the feedback form (1–5 "Rate your experience" plus an optional comment). Linked from the footer of every signed-in page and from the user menu; both open in a new tab When `ui.feedback_url` is set, it redirects to that URL instead (see [Feedback](#feedback)).
- Chat panel (on a `ready` cluster page): sends your message to the kagent agent through Rancher and streams the reply (`POST /clusters/{site}/{id}/chat`). One reply at a time per conversation, and at most 5 running per login; a second send in the same conversation gets "A reply is already running in this conversation". In the fake, ready clusters stream a scripted reply at 300ms per event (follow-ups say `turn 2`). Per site, these clusters misbehave in chat: `<site>-stg-20` is silent for 20s before answering (heartbeat pings keep the browser connection alive), `<site>-prod-22` returns a JSON-RPC error, `<site>-stg-23` ends with `state: failed`, `<site>-prod-25` never answers (stops after the 30s `chat.idle_timeout` set in the fake config), `<site>-stg-26` is cut off after `working`. Chat settings are in the `chat:` block of the config; set `chat.log_events: true` to log the shape of each upstream event (never message or agent text).

Tool approval: when a kagent agent pauses to ask for approval of a tool call (`requireApproval` on the tool in the Agent CRD, including calls made inside a subagent), the chat shows an approval card with the tool name and arguments. The user approves or rejects each call (a rejection can carry a reason), and the portal resumes the same task. A step can also pause on `ask_user` questions, and both can wait in one step. Anyone with kagent access on the cluster can approve or reject any paused step, because history is shared per cluster. Before resuming, the portal re-reads the task from kagent; a decision that is stale or doesn't match the paused step gets `409`, and only one decision can be in flight per task. Every accepted decision writes one JSON log line with `"event":"hitl_decision"` and these fields: `site`, `cluster`, `agent`, `principal`, `context_id`, `task_id`, `items` (an array of `{key, name, subagent, decision, reason}`; `name` and `subagent` come from kagent, `decision` is `approve` or `reject`, `reason` is capped at 500 runes) and `answered` (how many `ask_user` answers came with the decision). Tool arguments and answers are never logged. In the fake, four more chat triggers pause the agent: `approve me` (two tool approvals), `approve subagent` (one approval inside a subagent), `ask and approve` (an `ask_user` plus one approval) and `approve nested` (a nested subagent, shown as the read-only unsupported card), next to the existing `ask me` (`ask_user` only).

Some paused steps can't be answered from the portal, so the card is read-only and says "This request can't be answered from the portal. Open it in kagent's UI.". These are: empty IDs, a subagent without `hitl_parts`, nested subagents, more than one question set in a step, credential requests, malformed or duplicate-key confirmations, item keys the portal can't accept, and steps with more than 50 items.

Sidebar status: each conversation row in the chat sidebar shows a marker (working, needs you, done, failed) and a notice lists conversations waiting for you. The browser polls `GET /clusters/{site}/{id}/status?ids=<uuid>,<uuid>` (up to 10 comma-separated conversation IDs, optional `agent`) and gets `{id: state}` with `working`, `input-required`, `completed`, `failed` or `unknown`; a malformed, empty or duplicate ID list gets `400`. An unknown state shows the row's time, not a marker. Each call writes one log line with `event=conversation_status`, `result` (`ok`, `expired`, `forbidden` or `error`), the counts per state, `sessions` and `errors`.

Known limitations:

- On kagent's Go runtime, rejecting in a step that involves a subagent doesn't reach the subagent: `go/adk/pkg/a2a/hitl.go` sets `confirmed=false`, and ADK's `functiontool` returns `ErrConfirmationRejected` before `remote_a2a_tool.go` `handleResume` runs. The portal targets the Python runtime.

An ingress in front of the portal must disable response buffering (SSE; for ingress-nginx, `proxy-buffering: "off"`) and set a read timeout above `chat.heartbeat` (default 15s): once the reply stream is open the portal sends a ping every heartbeat. To be safe, set it above `chat.idle_timeout` (default 10m), because no pings flow while the portal waits for Rancher's response headers. On the Rancher leg, the Rancher ingress read timeout (`nginx.ingress.kubernetes.io/proxy-read-timeout`) should be at least `chat.idle_timeout`; otherwise a silent tool call ends as a `cut-off` instead of an `idle-timeout`. `chat.max_duration` (default 30m) caps the whole reply.

The `ui:` block customises what users see: `banner` (with `banner_level` `info`|`warning`) and `login_help` appear on the login page only; `support_email` is the address behind the "Send us an email!" link on the login page and in the user menu, and similar links on the unavailable screen and in chat errors (the address itself is not shown as text); `username_placeholder` (default `adminxyz`, `""` for none) is the placeholder in the login form's username field; `login_title` (max 120 characters) and `login_intro` (max 600) replace the login page heading and intro; `feedback_url` switches feedback to an external form (see [Feedback](#feedback)); `favicon_file` is a PNG (max 128 KiB) for the browser tab icon; `logo_file` is a PNG on the portal's disk (max 512 KiB) shown in place of the built-in mark in the top bar and on the login page, served at `/brand/logo.png`; the `ui:` settings and the files they name are re-read about every 10 seconds, so they change without a restart (see [config.example.yaml](config.example.yaml)). In Kubernetes, an edit to a mounted ConfigMap takes about a minute to reach the pod, and the config and branding volumes must not be mounted with `subPath` (a `subPath` mount never sees ConfigMap updates, so `ui:` changes would need a restart). The former `/diagnostics` data is now in the logs: `cluster_check` (`ssar_reason`, `ssar_http_code`, `error`, `card_*`), `clusters_list` (`not_connected`) and a `no_principal` warning.

kagent must run in its default `unsecure` auth mode (the portal sends no user id). Adding or removing a site needs a config edit, a NetworkPolicy egress entry and a restart.

With Docker, mount the config and CA files:

```sh
docker run --rm -p 8080:8080 -v $PWD/my-config:/etc/portal:ro portal:local
```

For the on-site live test (the `kagent`, `clusters` and `api` blocks in the ConfigMap are the ones to adjust), see [docs/plans/PLAN1-live-test.md](docs/plans/PLAN1-live-test.md), [docs/plans/PLAN2-live-test.md](docs/plans/PLAN2-live-test.md), [docs/plans/PLAN5-live-test.md](docs/plans/PLAN5-live-test.md), [docs/plans/PLAN6-live-test.md](docs/plans/PLAN6-live-test.md) (tool approval) and [deploy/portal.yaml](deploy/portal.yaml).

## Feedback

Feedback works in one of two modes, chosen by `ui.feedback_url`:

- **Built-in (default, `feedback_url` empty):** described below.
- **External (`feedback_url` set to an absolute `https://` URL, e.g. a Confluence form):** the footer and user-menu "Give feedback" links open that URL in a new tab, `GET /feedback` redirects to it (so old bookmarks keep working), `POST /feedback` returns 404, and the chat's "How was this session?" strip is not shown. The portal logs nothing and the external form receives no context (no page, cluster, conversation or version), and because of `Referrer-Policy: no-referrer` it can't tell which portal page the user came from. Switching modes needs a config change and a restart; feedback sent before the switch stays in the logs.

Signed-in users can leave feedback from the "Give feedback" link in the page footer, the same link in the user menu, or the "How was this session?" strip that appears under the chat after a reply finishes (once per conversation, never after an error or while the agent is asking a question). A rating (1–5), a comment (up to 2000 characters), or both are accepted; each user may send up to 10 submissions, and the count resets after an hour with no submissions (the same limiter as `login:`).

The portal stores nothing. Each submission is one JSON log line with `"event":"feedback"` and these fields: `feedback_id` (random UUID, for de-duplication), `username`, `principal`, `rating` (0 when not given), `comment`, `source` (`footer`, `menu` or `chat`), `page` (the portal page it was sent from), `site`, `cluster`, `conversation`, `version`.

`comment` is free text typed by the user, the only user-written text the portal logs. Apply your log retention and access rules accordingly. To collect feedback into a store outside the portal, see [docs/feedback-collection-options.md](docs/feedback-collection-options.md).

## Security

- **Login limits** (`login:` block): `max_attempts_per_user: 3`, `max_attempts_per_ip: 20`, `attempt_window: 15m`. Each counted attempt restarts that key's window, so set `attempt_window` at least as long as AD's lockout observation window. A blocked login never reaches Rancher, and the login page says how long to wait before trying again. Keep `max_attempts_per_user` below the AD lockout threshold minus attempts made in the Rancher UI directly.
- **`login.trusted_proxies`**: CIDRs of the ingress controller's pods. Behind an ingress, `RemoteAddr` is the ingress pod, so without this every user shares one IP bucket. A peer in these CIDRs has its `X-Forwarded-For` trusted for the real client IP; from any other peer it is ignored.
- **`session.max_per_user: 5`**: a 6th login ends the user's oldest session and revokes its Rancher tokens.
- **Token revocation**: Rancher tokens are revoked when a session expires (swept every minute), is evicted, on re-login, and on pod shutdown (a 10s pass after the HTTP server stops; the Deployment sets `terminationGracePeriodSeconds: 30`).
- **Browser protections**: cookie is `HttpOnly`, `SameSite=Lax` (so links from chat, mail or wikis open logged in; cross-site POSTs are still refused by the browser, the per-form CSRF tokens and `http.CrossOriginProtection`), and `Secure` when `cookie_secure` is true; non-safe requests pass through `http.CrossOriginProtection`; HSTS is sent when `cookie_secure` is true.
- **NetworkPolicy** in [deploy/portal.yaml](deploy/portal.yaml): ingress only on TCP 8080 from `<ingress-controller-namespace>`; egress only TCP 443 to `<rancher-site-1-cidr>`, `<rancher-site-2-cidr>`, `<rancher-site-3-cidr>`, and DNS (UDP/TCP 53) to `kube-system` pods labelled `k8s-app: kube-dns`. Replace the placeholders. `kubectl port-forward` bypasses NetworkPolicy.
- **TLS**: the ingress must terminate TLS. HSTS and `Secure` cookies assume HTTPS.
- **Supply chain**: CI runs `govulncheck` and a Trivy scan; the Dockerfile pins the distroless base by digest.

## Image pipeline

`.github/workflows/image.yml` runs `go vet`, `go test` and `govulncheck`, builds a `linux/amd64` image, scans it with Trivy (fails on fixable HIGH/CRITICAL), then pushes.

| Trigger | Pushed tags |
| --- | --- |
| Pull request | nothing (build + scan only) |
| Push to `main` | `main`, `sha-<short>` |
| Tag `vX.Y.Z` | `X.Y.Z`, `X.Y`, `latest`, `sha-<short>` |

Images go to `ghcr.io/jhyoong/rank-proxy-webapp` using the built-in `GITHUB_TOKEN`; no secrets needed.

To also push to Docker Hub, set in the repo settings: variables `DOCKERHUB_USERNAME` and `DOCKERHUB_IMAGE` (e.g. `youruser/rank-proxy-webapp`), and secret `DOCKERHUB_TOKEN` (a Docker Hub access token).

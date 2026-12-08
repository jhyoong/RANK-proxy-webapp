# Agent picker: choose any kagent agent on a cluster

## Intent

Today the portal talks to one kagent agent per cluster, the one named by
`kagent.agent_namespace` / `kagent.agent_name` in the config. A few specialist
teams have deployed their own kagent agents and want to use them through this
portal. The configured agent stays the default; users can switch to any other
agent kagent reports on that cluster.

## Goals

- On a cluster page, list the agents kagent reports on that cluster and let the
  user switch between them.
- The configured agent is the default whenever no agent is chosen.
- Chat, tool approvals and conversation history all follow the chosen agent.
- The picker is small and collapsed by default; it must not crowd the chat.

## Non-goals

- Per-team visibility. Every user with kagent access on a cluster sees every
  agent kagent lists there (same as kagent's own UI).
- Remembering a chosen agent across visits (no cookie, no server-side
  preference). The choice lives in the URL only.
- Showing agents on the home page cluster list. "Ask kagent" still opens the
  default agent.
- New config keys beyond the optional fallback list below.

## Anti-goals

- **Bleed across clusters.** An agent chosen on one cluster must never carry
  over to another cluster. The agent list, the choice and the history are all
  per cluster.
- A picker that takes noticeable room in the chat header when closed.
- Any new privilege: the portal must reach agents only through the access the
  user already has (create on `services/proxy` for the kagent controller).

## Constraints

- All kagent calls go through Rancher's service proxy as the logged-in user
  (`/k8s/clusters/<id>/api/v1/namespaces/<ns>/services/<svc>/proxy/...`).
- Agent namespace and name become URL path segments; they must be valid
  Kubernetes names (DNS-1123 label, 1-63 chars `[a-z0-9-]`, start and end
  alphanumeric) before use.
- kagent stores sessions per agent (`agent_id = <ns>__NS__<name>`), so history
  is naturally per agent.

## Approaches considered

- **A. kagent's agent list (`GET /api/agents`) through the existing proxy.**
  Chosen. Shows every agent on the cluster with no new permissions and no
  config churn. Trade-off: no per-team scoping.
- **B. List `kagent.dev` Agent resources through the Kubernetes API.**
  Scopes by Kubernetes RBAC, but most users lack `list` on that resource, so
  they would only ever see the default.
- **C. Static list in the portal config.** Full control, but every new team
  agent needs a config change and redeploy.

## Design

### Agent reference and URL

- An agent is `AgentRef{Namespace, Name}`, written `ns/name` in URLs.
- The cluster page takes `?agent=ns/name`. Absent → the configured default.
  Combined with `?c=<conversation>` for an open conversation.
- The chat POST and transcript GET carry the same `?agent=ns/name`
  (the page puts it into `data-chat-url` / `data-transcript-url`).
- Invalid `agent` values (bad format) → 400 on the chat/transcript endpoints;
  on the page, redirect to the page without `agent` (the default).
- Because the agent sits in a per-cluster URL, nothing carries over between
  clusters.

### Listing agents

- New `rancher.Client.ListAgents(ctx, bearer, clusterID, namespace, service)`
  calling `GET .../proxy/api/agents`. Parse kagent's wrapped response
  (`{"data": [...]}`) into `[]AgentInfo{Namespace, Name, Description, Ready}`.
  Verified against kagent source (v0.9.6+, `go/core/internal/httpserver/handlers/agents.go`):
  `{"error":false,"message":"...","data":[{"id":"ns__NS__name","agent":{"metadata":{"namespace","name"},"spec":{"description"}},"deploymentReady":bool,"accepted":bool,...}]}`.
  The list comes from Agent CRs in the controller's watched namespaces, with no
  per-user authorization (stock `NoopAuthorizer`), so any user who passes the
  portal's proxy check gets the full list.
- "Ready" means `deploymentReady && accepted`.
- Fetched on each cluster page load, after the access check passes, in parallel
  with history. Not cached.
- Only ready agents are offered (the default is always offered). Sorted with the default first, then by
  `namespace/name`.
- **Fallback list in config.** New optional key `kagent.agents`, a list of
  `{namespace, name}` (namespace defaults to `agent_namespace`), validated at
  load like the other kagent path segments. It is used only when the live list
  call fails (any error, including 401/403/404 or a bad response); the picker
  then offers the default plus these entries. It is not merged with a
  successful live list. Fallback entries are not checked for readiness; the
  chosen agent's card check covers a missing one.
- If the live list fails and no fallback is configured, the page works as today
  with just the current agent. Every failure is logged
  (`event=agent_list`, with `source=live|fallback|none`). Listing failure never
  blocks chat.

### Access check

- The cluster check fetches the card of the **chosen** agent (not always the
  default). Existing outcomes are kept. A card 404 is split by its body:
  kagent's own plain-text `Agent <ns>/<name> not found` answer (A2A mux) for a
  non-default agent becomes a new outcome, `agent-not-found`, showing "This
  agent isn't available on this cluster" with a link back to the default
  agent. Any other 404 (Rancher: service missing) stays `not-installed`.
  *(Builder's call, settled in review: avoids sending users from a cluster
  without kagent to a default agent that also fails.)*

### Chat and history

- `a2a.Path` and history's session list take an `AgentRef` instead of reading
  the config directly.
- The chat handler resolves the agent from the query (default if absent) and
  validates its format. It does not re-fetch the agent list: kagent answers 404
  for unknown agents, and the user's access is identical for every agent, so
  there is nothing to enforce beyond format.
- **A conversation belongs to the agent it was started with.** The existing
  gate in `history.fetchTasks` (a session may be read only if it is in the
  agent's session list) is kept and checked against the *chosen* agent. This
  covers the transcript endpoint and the tool-approval read-back (`Paused`).
  - Cluster page: a `?c=` not in the chosen agent's list (already fetched for
    the sidebar) is dropped, starting a new conversation with that agent.
  - Chat POST: no extra check for plain messages. The page always sends a
    fresh UUID for a new conversation and only continues a `?c=` that passed
    the page gate above, so a normal page never crosses agents. kagent's
    agents load a session by id alone (`kagent-adk` `_session_service.py`
    `get_session` ignores `app_name`), so only a hand-built request could make
    agent B continue agent A's session; that user has the same access to both
    agents and their (shared) history, so nothing is exposed. A membership
    check can't tell a new id from a foreign one without a per-user session
    lookup, so it would add a kagent call per turn and buy nothing.
    Decisions (tool approvals) are still gated: `Paused` checks the session is
    in the chosen agent's list. *(Builder's call, revised after reading
    kagent's source.)*
- Every page link keeps `?agent=` so the sidebar shows the right agent's
  history.
- Log events (`cluster_check`, chat, history) include `agent=ns/name`.

### UI

- In the chat header, a native `<details>` disclosure, closed by default:

  ```
  ☰  prod-cluster-1  on site-1      Agent: k8s-agent ▾     [Open in Rancher]
  ```

  Opening it shows a short list of links, one per agent: display name in bold
  and the description on one truncated line. The current agent is marked
  `aria-current`. Each link goes to `?agent=ns/name` (starts a new
  conversation with that agent).
- Display name: the agent name; show `namespace/name` only when two agents
  share a name.
- When only one agent is available, show the agent name as plain text (no
  dropdown).
- On narrow screens it collapses to just the agent name and caret.
- "New conversation" keeps the current agent.
- Composer placeholder: "Ask <agent name> about <cluster>".

### Testing

- Unit tests: config parsing/validation of `kagent.agents`; fallback used only
  on live-list failure; `ListAgents` parsing (wrapped shape, not-ready filtered, errors),
  `AgentRef` parsing/validation, `a2a.Path` with a non-default agent, history
  list path, handler resolution (absent → default, bad → 400/redirect).
- Fake Rancher (`ranchertest`, `cmd/fakerancher`): serve `/api/agents` with the
  default plus at least one team agent; sessions recorded per agent already.
- Document `kagent.agents` in `config.example.yaml` and the README.
- Live test notes in a new `docs/plans/PLAN7-live-test.md`: confirm the
  `/api/agents` shape and that a non-admin user can call it.

## Left to the builder

- Exact Go type names and file placement.
- CSS for the disclosure, matching the existing header buttons.
- Whether the picker hides entirely or shows plain text when the list fails.

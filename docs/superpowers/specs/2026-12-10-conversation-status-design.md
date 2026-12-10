# Conversation status in the sidebar

Status: approved · 2026-12-10
Mockup: `docs/mockups/e-session-status.html`, section 1 ("Full page, quiet markers")

## Why

On one cluster a user can have several conversations with kagent going at once. Today the sidebar
gives no sign of which ones are still working, which have finished, and which are waiting for the
user to answer a question or approve a tool call. The user has to open each one to find out. They
want to glance at the sidebar and know.

Separately, conversation titles in the sidebar are cut off at about 20 characters, which makes it
hard to tell conversations apart. The sidebar should be wider.

## Goals

1. Each conversation row in the sidebar shows one of these states:
   - **Working**: kagent is still replying. The app's existing `.spinner`, at 14px.
   - **Needs you**: the last turn is waiting for an answer or tool approval (A2A `input-required`).
     An amber dot, and the whole row is tinted with `--caution-tint` / `--caution-ink`. When it's the
     open conversation, the left bar is `--caution` instead of `--lagoon`.
   - **Finished, not yet opened**: a green tick (`--ok`), with the title in bold.
   - **Failed, not yet opened**: a red "!" (`--danger`), with the title in bold.
   - **Settled** (none of the above): the relative time, as today.
   The marker takes the place of the time (`span.when`), in a fixed 18px slot, so titles don't shift.
   Each marker has a visually hidden text label for screen readers (see the mockup).
2. When a conversation other than the open one needs the user, a one-line amber notice at the top of
   the chat log names it and links to it: "<b>Title</b> is waiting for your answer. Open". If more
   than one needs the user, show the first plus "and N more". See "The waiting for you notice" below.
3. Several conversations can stream replies at the same time from the same login, for example in two
   browser tabs. The per-login reply lock becomes a per-conversation lock.
4. The sidebar is wider: 340px instead of 272px, with conversation titles at `.9rem`, so that about
   35 characters fit.

## Non-goals

- Ownership. Conversation history is shared by everyone who can use kagent on the cluster, and
  markers are shown for every row, whoever started it. The user said this is fine.
- Making new conversations started elsewhere (other users, other tabs) appear in the sidebar without
  a reload. The sidebar stays server-rendered; only the status of rows already in it is refreshed.
- The extras in section 3 of the mockup: the count badge on the mobile menu button, and changing the
  browser tab title or favicon. They may come later.
- Browser notifications or sounds.
- A2A push notifications or `tasks/resubscribe`. kagent v0.9.6's Python runtime doesn't support push,
  and resubscribe isn't reliable (`docs/kagent-chat-via-rancher.md:222`).

## Anti-goals

- Polling must not get much heavier with list size. A sidebar of 50 conversations must not cause 50
  task fetches through Rancher every few seconds.
- No marker should claim something it can't know. A turn whose state is unknown (fetch failed) keeps
  showing the time, not a spinner.
- The change must not make the open conversation's own live stream behave any differently.

## Constraints and facts

- kagent v0.9.6, Python runtime, A2A 0.3 (`docs/design.md:43`).
- Status per conversation comes from `GET .../api/sessions/{id}/tasks` (the same call the transcript
  uses). kagent's session list has no status field, so status costs one tasks fetch per conversation,
  up to `maxTasksBody` (16 MiB) each.
- `history.Normalise` already works out `Running` (last task submitted/working and recent, within
  `maxDuration`) and `Pending` (last task input-required with a pause the app can show). The
  remaining states come from the last task's `status.state`: `completed`, `failed`, `rejected`,
  `canceled`.
- A reply keeps running in kagent after the browser disconnects. Today, navigating away cancels the
  request context, which releases the per-login lock (`internal/web/chat.go:246-250`). So switching
  conversations mid-reply already works; only simultaneous streams (two tabs) are blocked.
- The open conversation already gets `state`, `pause` and `done` events over its stream, and
  `chat.js` already polls its transcript every 5s (`POLL_MS`) while it runs after a reload.
- The chat page's CSP and the no-build static JS (`internal/web/static/chat.js`) stay as they are.

## Approaches

The user approved the approach in conversation:

- **Chosen: a batched status endpoint, polled by the sidebar.** One request from the page asks for
  the status of a few conversations; the server fetches each one's tasks from kagent through Rancher
  and returns a small state per ID. The open conversation keeps using its live stream.
- Rejected: **keeping a stream open per conversation.** There's only ever one stream, for the open
  conversation; replies started in other tabs or before a reload have no stream to reattach to, since
  resubscribe isn't reliable.
- Rejected: **A2A push notifications.** Not supported by kagent v0.9.6, and the cluster would need a
  callback URL it can reach.

Sidebar sizing: the user picked "wider, same layout" (340px, one-line titles at `.9rem`) over
two-line rows and over a drag-to-resize sidebar.

## Design

### Server: per-conversation lock

- `claim`/`unclaim` take a key of `session ID + "/" + context ID` instead of the session ID, so a login
  can stream into several conversations at once, but never twice into the same one. The 429 message
  stays "a reply is already running", now meaning this conversation.
- Cap concurrent replies per login at 5 (builder's call on the exact number; make it a constant). The
  sixth gets 429 with a message saying too many replies are running. This keeps one login from opening
  unbounded upstream streams.
- The `claimTask` lock for tool decisions is unchanged.

### Server: status endpoint

- `GET /clusters/{site}/{id}/status?ids=<uuid>,<uuid>,...` plus the same `agent` query parameter as the
  other cluster routes.
- At most 10 IDs per request; non-UUIDs, or more than 10, get 400.
- Same session, site-token and cluster checks as the transcript route, with the same error mapping
  (401 expired, 403 forbidden, 404 cluster).
- For each ID, the server fetches the tasks, in parallel with a small limit (for example 4 at a time),
  and returns:
  ```json
  {"<id>": "working|input-required|completed|failed|unknown"}
  ```
  `working` follows the `Running` rule. `input-required` follows the `Pending` rule; an
  input-required turn the app can't show still counts as `input-required` here, because the user
  still has to look. `failed` covers failed, rejected and canceled. `completed` is completed. Any
  other case is `unknown`: no tasks, a 404, an upstream error, or an unfinished turn that is too old
  to count as running.
- Put the classification in the `history` package (for example `history.Status`), sharing
  `Normalise`'s rules so the two can't drift. Decoding the whole tasks array is fine; there's no
  lighter kagent call.
- One `event=conversation_status` log line per request (cluster, agent, ID count, counts per state,
  error count). No titles or IDs beyond what the transcript route already logs.

### Browser: which rows to ask about, and when

This is the main efficiency decision. Row age can't be used to pick rows: kagent v0.9.6 sets a
session's `updated_at` only when the session is created or renamed (`UpsertSession` in
`go/core/internal/database/queries/sessions.sql`; adding events doesn't call `StoreSession`), so
`data-updated` doesn't move when a new turn starts. Instead the tab keeps a **watch list** in
`sessionStorage`, per cluster and agent: conversation ID to last known state. Every page load reads it,
so it survives the full-page navigation between conversations.

1. **Sweep:** ask about the 10 newest rows in the sidebar (any age). Do this on the first page load
   for this cluster and agent in the tab, and again whenever the last sweep is more than 5 minutes old
   (keep its time in the same `sessionStorage` entry). Switching conversations within 5 minutes
   doesn't sweep again, so navigation doesn't cost 10 fetches each time.
2. **Every page load:** ask about every ID in the watch list that is `working` or `input-required`.
3. **Polling:** every 5s, ask about the `working` IDs. Every 30s, ask about the `input-required`
   IDs as well, so that a question answered elsewhere clears. Stop when neither set has entries. Pause
   while `document.hidden`, and do one check when the page becomes visible again.
4. **The open conversation** takes its state from its own stream and transcript polling: `state`
   events (currently ignored in `onEvent`), `pause`, `done`, and the transcript's `running`/`pending`.
   It isn't included in status requests. Its state is written into the watch list too, so a reply that
   is running when the user navigates away is already being watched on the next page.
5. **`unknown`:** the row shows its time, but the ID stays in the watch list with its previous state
   and is asked about again. If an ID has answered `unknown` for longer than `maxDuration` (30 minutes
   by default, `data-max-duration-ms`), drop it from the watch list. One flaky fetch therefore doesn't
   lose a "finished" marker, and polling still ends.
6. **Back off:** after 3 failed status requests in a row (the whole request, not single IDs), stop
   polling until the page becomes visible again or the user sends a message. A 401 follows the
   existing expired-session handling.
7. The status request batches at most 10 IDs. If there are more, send the oldest-checked first.

### Browser: "not yet opened" for finished and failed

- A conversation is marked "finished" or "failed" only when the watch list moves from `working` or
  `input-required` to `completed` or `failed`. A conversation seen as `completed` the first time
  it's checked gets no tick, so a sweep doesn't put a tick on every recent conversation.
- The watch list keeps these as `done` and `failed` until the conversation is opened.
- Opening a conversation clears its marker. If its reply is still running or waiting on the user, it
  stays in the watch list with that state.
- A `needs you` row found by a sweep is shown even if this tab never saw it working: the user still has
  to act on it.

### Browser: the "waiting for you" notice

- Recompute the notice after every status response and every state change in the open conversation.
  It lists the conversations other than the open one that are `input-required`: the first one by
  sidebar order, plus "and N more" when there are several. Remove it when there are none.
- It shows on every cluster page with a chat, including a new, empty conversation.
- It sits above the log content and doesn't scroll away; the builder picks the exact placement.

### Browser: markup and styles

- `groupConvs` already builds `span.title` and `span.when`. Add a status slot and a `data-state`
  attribute on the `<a>` (`working`, `needs`, `done`, `failed`), and let CSS choose between the marker
  and the time. Classes and rules follow the mockup: `.st`, `.st-needs`, `.st-done`, `.st-failed`,
  `a.needs`, `a.unseen`.
- Keep `title` attributes or hidden text for accessibility: "kagent is working", "Needs your answer",
  "Finished, not read yet", "Failed, not read yet". Don't make the sidebar a live region; the notice in
  the chat (goal 2) is enough.
- The spinner keeps the existing reduced-motion rule (slower, still turning).
- Sizing: `.chat-layout` first column `340px`; `#convs li a` titles at `.9rem`; the drawer under
  900px becomes `min(340px, 85vw)`. Check that the chat column still looks right at 1024px and 1280px
  widths.
- Update the class index comment at the top of `style.css`.

## Left to the builder

- Exact cap numbers (concurrent replies per login, IDs per status request, fetch parallelism), within
  the spirit above.
- Route and function names, and the JSON field names.
- Whether status classification reuses `Normalise` directly or shares helper functions with it.
- Test layout: Go tests for the lock change, the status classification and the endpoint (including the
  10-ID cap and error mapping); JS tests in `internal/web/jstest/` for whatever helpers can be pulled
  out (row selection, the "not yet opened" bookkeeping).
- Updating `docs/mockups/index.html` and README/docs where the per-login lock is described.

# Tool approval (kagent HITL)

Date: 2026-12-01. Builds on v0.6.0 (+ #11). Target kagent: v0.9.6, Python agent runtime.

## 1. Intent

When a kagent agent calls a tool marked `requireApproval`, kagent pauses the task and waits for a human to approve or reject the call. Today the portal ends the reply with "The agent is asking for approval, which the portal doesn't support yet" and the conversation is stuck. Portal users must be able to approve or reject those calls from the chat, as they can in kagent's own UI, and every decision must be recorded in the log with who made it.

This also closes a safety gap in the existing `ask_user` support: when one paused step holds both questions and a tool approval, kagent treats answering the questions as approving every waiting tool. Today the portal shows only the questions, so answering them could run a tool the user never saw.

## 2. Goals

- One card per paused step, showing everything kagent is waiting on: each tool's name and **full arguments** (for every user, no role-based hiding, per user decision), any `ask_user` questions, and which subagent asked, if any.
- Per-tool Approve / Reject, with an optional rejection reason per rejected tool. The reason reaches the model.
- Subagent approvals (one level deep): show the subagent's inner tools, not the outer "call subagent" tool.
- Before resuming, the server re-reads the paused task from kagent and refuses stale, forged or mismatched decisions (Approach B, below).
- Every decision is written as one structured log line with the user's identity. The line is required, not best effort: it is written for every decision the server accepts, before the decision is sent to kagent (user decision).
- Anyone with kagent access on the cluster may decide any paused step, matching how conversation history is already shared per cluster (user decision; see `README.md:34`).
- Reopening a conversation: a step that is still waiting shows the card ready to decide; past decisions show as approved / rejected tools, with the reason.

## 3. Non-goals

- The Go agent runtime. Our agents run on the Python runtime (user decision). In kagent v0.9.6's Go runtime, rejecting anything in a step that involves a subagent never reaches the subagent (`go/adk/pkg/a2a/hitl.go` sets `confirmed=false`, and the ADK `functiontool` returns `ErrConfirmationRejected` before `remote_a2a_tool.go` `handleResume` runs). Documented as a known limitation in the README; not worked around.
- Subagents nested two or more levels deep, more than one set of `ask_user` questions in one step, and other shapes listed in §6.6. These get a read-only card, not a decision.
- `adk_request_credential` (OAuth credential requests). Still unsupported, as today.
- Answering questions while rejecting a tool in the same step (kagent can't express it; see §6.4).
- New config keys. Limits are constants.
- Limiting decisions to the person who started the reply. kagent receives no user identity from the portal, so this would need a separate design.

## 4. Anti-goals

- A tool running without the user having seen it on a card. This includes the case where the user answers questions and kagent silently approves a tool the portal didn't show.
- The portal sending kagent a decision that doesn't name every waiting tool. kagent approves any waiting call that a batch decision leaves out, and ignores IDs it doesn't know (`_agent_executor.py:478`).
- A stale tab's decision reaching kagent. If the task is no longer waiting, kagent passes the message to the model as a new user turn instead of failing.
- Trusting the browser for what goes in the audit log.
- Tool arguments in the log. They can be large or sensitive, and the card already shows them (my call).
- Loosening the CSP or putting agent or tool text into the DOM as HTML.

## 5. Approaches considered

- **A. Pass the browser's decision through.** The browser sends the task ID and a decision per call ID. The server checks the request is well formed and forwards it. Smallest change, mirrors how `ask_user` answers work today. But the audit log's tool names would come from the browser, a stale tab gets no clear error, and a decision missing an ID silently approves that tool.
- **B. The server checks with kagent first (chosen, user decision).** Before resuming, the server reads the paused task through the history endpoint it already uses (`api/sessions/{context_id}/tasks`, as the user, through Rancher). It confirms the task is still waiting and that the decided IDs match exactly. The tool names and subagent for the log come from kagent. It costs one extra call through Rancher per decision.
- Rejected: remembering paused tasks in the portal's memory from the stream. It is lost on restart or reload, and B already covers the need.

A subagent checked B against kagent v0.9.6's code. kagent saves the paused task before the stream reports it (verified in the Go runtime; inferred for Python's a2a-sdk), so the read-back is reliable. Its findings drove §6.3 (lock), §6.4 (mixed steps) and §6.6 (refused shapes).

## 6. Design

### 6.1 kagent wire format (reference)

From `docs/architecture/human-in-the-loop.md` at kagent v0.9.6, confirmed against the code.

**Request.** The final `status-update` has `state: "input-required"`. Its `status.message.parts` hold one data part per waiting item. A part is a waiting item when:
- metadata `kagent_type` (or `adk_type`) is `"function_call"`;
- `kagent_is_long_running` (or `adk_is_long_running`) is `true`;
- `data.name` is `"adk_request_confirmation"`.

All items from one model step arrive together in that one final message. Python also sends the same parts earlier in a `working` event, so dedupe by confirmation ID.

Each item is one of:
- **Direct tool:** `data.args.originalFunctionCall` is `{name, args, id}`. Its decision key is `originalFunctionCall.id`.
- **Direct question:** as above, with `name == "ask_user"` and `args.questions`.
- **Subagent:** `data.args.toolConfirmation.payload` has `task_id`, `context_id`, `subagent_name` and `hitl_parts[]`. Each `hitl_parts` entry has its own `originalFunctionCall`, which is an inner tool or an inner `ask_user`. The decision keys are the **inner** `originalFunctionCall.id`s.

**Decision.** A `message/stream` with the same `contextId` and the paused `taskId`, role `user`. It has two parts: a data part with empty metadata (no `kagent_type`) carrying the decision, then a display text part.
- **Tools only:** `{"decision_type":"batch","decisions":{"<id>":"approve"|"reject",...},"rejection_reasons":{"<id>":"..."}}`. Every waiting key is listed. `rejection_reasons` only holds rejected IDs that have a non-empty reason.
- **With answers:** `{"decision_type":"approve","ask_user_answers":[{"answer":[...]},...]}`. kagent confirms **every** waiting item, tools included, and sends the answers to every question item.

The portal always uses `batch` for decisions without answers, even when all are approve or all are reject. One code path, and per-tool reasons always work.

### 6.2 Parsing

Generalise `a2a.ParseAsk` into a parser for a whole paused step. It returns a list of decidable items, each with:
- the decision key (the ID the browser uses and kagent's batch expects);
- the kind: tool or questions;
- the tool name, and its args as raw JSON, formatted for display like tool calls today but **not truncated**. The user asked for all details on the card, and approving a tool whose args were cut would break the first anti-goal. The 8 KiB `FormatArgs` cap stays for ordinary tool cards; approval items use an uncapped variant. Size is still bounded by the 1 MiB upstream event limit (`maxEventBytes`) (my call);
- or, for questions, the questions;
- the subagent name, if any;
- the confirmation ID, for dedupe.

It also returns an "unsupported" reason when the step can't be decided safely (§6.6). The same parser is used by the stream (`events.go`), the history rebuild (`normalise.go`) and the server-side check (§6.3).

`chat.event()` emits one browser event per paused step, replacing today's `ask` event. It carries the task ID, the items, and the unsupported reason, if any. Event and field names are the builder's call. Today's ask-only path becomes the special case "step with only a question item". The reply ends with result `input-required` whenever the final event is `input-required` and the step has items, including unsupported ones, so the old "doesn't support yet" error goes away.

### 6.3 Deciding (server)

The browser sends one request to the existing chat endpoint:
- `context_id`, `task_id`;
- `decisions`: decision key → `"approve"` | `"reject"`, for **every** waiting item, question items included. For a question item, `approve` means "answered" and requires `answers`; `reject` means "skipped";
- `reasons`: decision key → text, optional, rejected tool keys only;
- `answers`: as today, one list per question, in order; present only when the question item is `approve`.

The old `skip: true` field is removed. Skipping is expressed through `decisions`, and the browser and server ship together (my call).

In the handler, before any SSE headers (keeping the "plain status code before Send" rule):
1. Validate the shape (sizes, ID charset, at most 50 items, reason at most 1,000 bytes each, total within `MaxMessageBytes`) → 400 / 413.
2. **Per-task lock.** In-memory, keyed by site + cluster + task ID (the portal runs one pod; `deploy/portal.yaml:102`). If it is already held → 409 "This request is already being decided". It is held until the resumed reply ends. Needed because kagent keeps showing the task as `input-required` for a moment after a decision. It sits alongside the existing per-session `claim`.
3. **Read back the paused task** through the history service, as the user. Map errors as `transcript` does (expired, forbidden, not found). Add a history-service method that returns the parsed paused step of a given task, rather than reusing `Transcript`. The check needs raw items. It keeps `Transcript`'s check that the conversation is in this agent's list. There is no per-user ownership check: history is shared per cluster, and **anyone with kagent access on the cluster may decide any paused step** (user decision). The `event=hitl_decision` log line is what records who decided.
4. **Check.** The task must exist, be in `input-required`, and be the conversation's latest task. Its step must not be unsupported. The submitted decision keys must be **exactly** the set of waiting keys, no more and no fewer, with each value `approve` or `reject`. The combination rules in §6.4 must hold. Otherwise → 409, "This request has already been decided or has changed. Reopen the conversation to see where it is."
5. **Build the kagent message from kagent's data, not the browser's** (§6.1, §6.4), and call `chat.Send` as today's resume does.
6. **Audit log** (§6.5), written once the request passes the checks, before sending.

### 6.4 Steps with both questions and tools

kagent can't take answers and a rejection in the same message. In such a step:
- **All tools approved and questions answered** → send `approve` + `ask_user_answers`. kagent approves every tool, which matches what the user chose.
- **Any tool rejected** → the questions can't be answered. Send `batch` with every question item's key explicitly set to `reject` (Python's `ask_user` returns `{"status":"cancelled"}`), plus the tools' own decisions. Never leave a question key out: it would be approved with empty answers.
- **Skip the questions but approve the tools** → also `batch`, with the question keys set to `reject`.

The card makes this visible. When any tool is set to Reject, the question inputs disable, with a note: "Rejecting a tool skips these questions." The server enforces the same rules: `answers` together with any `reject` → 400.

### 6.5 Audit log

One line per accepted decision, `event=hitl_decision`, alongside the existing `event=chat` line. Fields:
- `site`, `cluster`, `principal`, `context_id`, `task_id`;
- `items`: for each waiting item, its key, tool name (from kagent), subagent name, and decision;
- `reasons`: rejection reasons, each capped at 500 runes;
- `answered`: the number of questions answered.

Answers and tool args are not logged (my call). Exact field encoding is the builder's call, but it must be parseable by the log stack, as the existing `event=feedback` line is.

### 6.6 Shapes the portal refuses

The card shows what it can, read-only, with: "This request can't be answered from the portal. Open it in kagent's UI." The composer stays locked as it is today. The portal refuses a step when:
- any item's decision key is empty (Go marks IDs `omitempty`; Python allows `None`);
- a subagent item has `task_id` in its payload but no `hitl_parts`;
- an inner `hitl_parts` entry is itself a call to another agent (nested subagents: the inner payload is dropped, so kagent can't route the decision and would approve everything). How to recognise an agent tool's name is for the builder to confirm in kagent's code;
- the step holds more than one question item, direct or inner (kagent would send the same answers to each);
- the step holds an `adk_request_credential`.

### 6.7 Browser (`chat.js`)

One card per paused step, built only with `textContent` / `el()` like the rest of the renderer.

- **Each tool row:**
  - name, a "via <subagent>" label if any, and full formatted args (collapsible like tool cards, open by default);
  - an Approve / Reject toggle;
  - on Reject, an optional reason field.
- **Question items:** rendered as today.
- **Actions:**
  - **Submit** is enabled once every tool has a decision, and every question is answered unless any tool is rejected.
  - **Reject all** is kept as a shortcut.
  - **Skip** skips the questions only. In a step with tools, it is enabled once every tool has a decision, and the tools are sent as the user set them (§6.4, "skip the questions but approve the tools"). In a step with only questions, it behaves as today.
- **Locking:** while a reply is streaming, the card's controls stay disabled, as today's ask card does. The composer stays locked until the step is decided.
- **After submitting:** the card becomes read-only, with Approved / Rejected badges and any reason, as answered questions do today.
- **On 409:** an inline notice explaining what happened, and the conversation is re-fetched.

### 6.8 History (`normalise.go`)

- **A waiting step:** `Pending` generalises from one question set to the whole paused step (task ID, items, unsupported reason), with the same "only for the last task" rule. An earlier task left waiting keeps the existing unanswered notice.
- **A decided step:** `decisionAfter` / `ParseDecision` learn `batch` (`decisions`, `rejection_reasons`). Each tool item shows its outcome: approved, rejected (with reason), or approved by answers. The tool's actual result follows as today.
- **Hidden stubs:** keep hiding the `confirmation_requested` / `pending` stub results.
- **Dedupe:** dedupe by confirmation ID; Python records the parts twice.
- `noticeApproval` is only used for refused shapes, with the §6.6 wording.

## 7. Testing

- **Unit tests** for every shape in §6.1 and §6.6, using fixtures in Python-runtime form (`kagent_` metadata prefix), plus an `adk_` variant:
  - direct, subagent, mixed;
  - empty IDs, nested agents, duplicate working + final parts.
- **Request building:** batch includes every key; questions are set to reject when any tool is rejected; answers with a reject → 400.
- **Handler tests for the check:**
  - stale state → 409;
  - extra key → 409, missing key → 409;
  - lock held → 409;
  - expired, forbidden, not found from the read-back;
  - every accepted decision writes exactly one `event=hitl_decision` line with the principal and kagent's tool names. A refused decision writes none.
- **Fakes:** extend `internal/rancher/ranchertest` and `cmd/fakerancher` with an approval-pausing agent, so the flow runs end to end locally.
- **Live test:** add a live-test doc in the style of `docs/plans/PLAN*-live-test.md`, against a kagent v0.9.6 Python agent with:
  - a `requireApproval` tool;
  - a subagent with one;
  - a prompt that triggers questions and an approval in the same step.

## 8. Left to the builder

- Event, field and type names; how `Ask` / `Pending` are generalised.
- Card layout and styling within the existing CSS.
- Release version (v0.7.0 suggested) and README / CHANGELOG notes, including the Go-runtime limitation.
- How the per-task lock is released if the handler panics (it must be released).

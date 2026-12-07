# Tool Approval (kagent HITL) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let portal users approve or reject kagent tool calls (`requireApproval`), including subagent tools and steps that also hold `ask_user` questions. The server checks every decision against kagent before resuming, and logs who decided.

**Architecture:**
- **Parsing:** a new `a2a.Pause` describes everything one paused step waits on. It is parsed the same way from the live stream, from stored history and from the server-side read-back.
- **Deciding:** the browser sends a decision per waiting item. The web handler locks the task, re-reads it from kagent (`history.Service.Paused`), validates the decision against it (`a2a.Validate`), writes an `event=hitl_decision` log line, and resumes the task through `chat.Send` with a request built by `a2a.DecideRequest` from kagent's data.

**Tech Stack:** Go 1.x standard library (`net/http`, `log/slog` JSON handler, `encoding/json`), vanilla JS (`internal/web/static/chat.js`), Node's `node:test` (only for existing Markdown tests).

**Spec:** `docs/superpowers/specs/2026-12-01-tool-approval-design.md`. Read it before starting any task; section numbers below (§) refer to it.

## Global Constraints

- **Work on branch `feat/tool-approval`** (user's request). Each task ends by committing its own files there with `git add <files>` (never `git add -A` or `.`; the repo has untracked notes in `docs/` that must stay out). Message: `tool-approval: <task summary>`, ending with a blank line then `Generated with AI`. Never push, never commit `.env` or secrets.
- Target kagent v0.9.6, **Python runtime**. Reference code: `git -C /home/userjh/projects/kagent show v0.9.6:<path>`. Never read the kagent working tree.
- Read metadata through `metaValue` / `metaType` so both `kagent_` and `adk_` prefixes work.
- Decision keys:
  - direct item: `originalFunctionCall.id`;
  - subagent item: inner `hitl_parts[].originalFunctionCall.id`.
- Wire decisions:
  - without answers: always `{"decision_type":"batch","decisions":{...every key...}}`, plus `"rejection_reasons"` only for rejected keys with a non-empty reason;
  - with answers: `{"decision_type":"approve","ask_user_answers":[{"answer":[...]},...]}`.
  - Data part metadata is `{}`, followed by a display text part.
- Display texts:
  - answers: `"Answered questions"` (existing `resumeText`);
  - batch: `"Decided tool approvals"`.
- Limits:
  - at most 50 items per step (`maxQuestions` / new `maxItems` = 50);
  - each rejection reason at most 1,000 bytes;
  - total request body within `cfg.Chat.MaxMessageBytes + 16 KiB` (existing);
  - log reasons capped at 500 runes.
- Approval items carry tool args **uncapped** (§6.2). `FormatArgs`' 8 KiB cap stays for ordinary tool cards.
- Agent and tool text reaches the DOM only via `textContent` / `el()` (`TestChatJS_NoInnerHTML` must keep passing). No CSP changes.
- No new config keys.
- Copy (exact strings):
  - unsupported card: `This request can't be answered from the portal. Open it in kagent's UI.`
  - 409 stale: `This request has already been decided or has changed. Reopen the conversation to see where it is.`
  - 409 lock: `This request is already being decided`
  - mixed-step note: `Rejecting a tool skips these questions.`
  - earlier undecided step (history): `This request wasn't answered.`
  - input-required with nothing parseable (history and stream): `The agent is waiting on something the portal can't show. Open it in kagent's UI.`

## Review Focus

1. **Stale decision.** Another user (or tab) decided first, then this user presses Submit. Expect 409 with the stale copy, no `hitl_decision` log line, nothing sent to kagent, and the browser re-fetching the conversation. Pinned in Task 6 (`TestChat_Decide_Stale`) and Task 7 (manual check 6).
2. **Double submit.** Two requests for the same task arrive while the first reply is still streaming. Expect the second to get 409 with the lock copy, and the lock to be freed when the first reply ends (including on panic). Pinned in Task 6 (`TestChat_Decide_LockHeld`, `TestChat_Decide_LockReleasedAfterReply`).
3. **Huge tool args.** A tool call carries a large manifest (e.g. 200 KiB of YAML). Expect it shown in full on the card, live and after reopening, with no `… (truncated)`. Pinned in Task 1 (`TestPause_ArgsNotTruncated`) and Task 3 (`TestNormalise_PendingLargeArgs`).
4. **Session expiry before deciding.** The user's Rancher token expires between the card appearing and Submit. Expect the read-back's 401 to end the portal session exactly as an expired chat does, and the decision not to be sent. Pinned in Task 6 (`TestChat_Decide_ReadBackExpired`).
5. **Reopening an unsupported step.** A conversation is paused on a shape the portal refuses (nested subagent). Expect a read-only card with the unsupported copy, the composer locked, and any decision POSTed for it to get 409. Pinned in Task 3 (`TestNormalise_PendingUnsupported`) and Task 6 (`TestChat_Decide_Unsupported`).

---

### Task 1: Parse a paused step (`a2a.Pause`)

**Files:**
- Create: `internal/a2a/pause.go`
- Test: `internal/a2a/pause_test.go`

**Interfaces:**
- Produces:
  ```go
  const (
      ItemTool      = "tool"
      ItemQuestions = "questions"

      UnsupportedEmptyID       = "empty-id"
      UnsupportedNoParts       = "subagent-without-parts"
      UnsupportedNested        = "nested-subagent"
      UnsupportedManyQuestions = "multiple-questions"
      UnsupportedCredential    = "credential"
  )
  type PauseItem struct {
      Key       string     `json:"key"`     // decision key
      ConfID    string     `json:"conf_id"` // adk_request_confirmation call id (outer)
      Kind      string     `json:"kind"`    // ItemTool | ItemQuestions
      Name      string     `json:"name,omitempty"`
      Args      string     `json:"args,omitempty"` // indented JSON, NOT truncated
      Questions []Question `json:"questions,omitempty"`
      Subagent  string     `json:"subagent,omitempty"`
  }
  type Pause struct {
      Items       []PauseItem `json:"items"`
      Unsupported string      `json:"unsupported,omitempty"`
  }
  func (p *Pause) AddPart(meta map[string]json.RawMessage, data json.RawMessage) bool
  func (p *Pause) Empty() bool          // no items and Unsupported == ""
  func (p *Pause) Keys() []string       // item keys in item order
  func (p *Pause) Item(key string) (PauseItem, bool)
  func FormatArgsFull(raw json.RawMessage) string // indent, no cap; "" for empty/null
  ```

`AddPart` behaviour:
- It recognises a part only when `metaType == "function_call"` and `is_long_running` is true.
- `data.name == "adk_request_confirmation"`:
  - It adds items. Parts whose `ConfID` was already added are ignored (dedupe) but still return true.
  - **Direct:** a direct item is a tool item, or a questions item when the name is `ask_user`.
  - **Subagent:** when `toolConfirmation.payload.hitl_parts` is non-empty, each entry becomes an item with `Subagent = payload.subagent_name`.
- `data.name == "adk_request_credential"`: sets `UnsupportedCredential` and adds no item.
- **Unsupported, in this order of precedence after every add** (first match wins):
  - credential;
  - any item with an empty `Key`;
  - a payload with `task_id` set but empty `hitl_parts`;
  - an inner entry whose name contains `__NS__` (kagent's agent-tool separator, `ui/src/lib/utils.ts:169`);
  - more than one questions item.

- [ ] **Step 1: Write the failing tests** in `pause_test.go`. Reuse `askPart` and the `meta` helper from `ask_test.go`, and add these fixtures:
  - `approvalPart`: direct `delete_pod`, id `call_del`, args `{"name":"web-1","namespace":"prod"}`, conf id `conf-del`;
  - `subagentPart`: outer `ops__NS__k8s_agent`, conf id `conf-sub`, payload `{task_id:"st1",context_id:"sc1",subagent_name:"k8s_agent",hitl_parts:[{originalFunctionCall:{name:"scale",id:"in_1",args:{"replicas":0}}}]}`.

  Tests:
  - `TestPause_DirectTool`: one item `{Key:"call_del", ConfID:"conf-del", Kind:"tool", Name:"delete_pod"}`; `Args` contains `"namespace": "prod"`; `Unsupported == ""`.
  - `TestPause_Questions`: `askPart` → one item, Kind `questions`, Key `call_abc`, 2 questions.
  - `TestPause_Subagent`: Key `in_1`, Name `scale`, Subagent `k8s_agent`, ConfID `conf-sub`.
  - `TestPause_Mixed`: `askPart` + `approvalPart` → `Keys() == ["call_abc","call_del"]`, supported.
  - `TestPause_Dedupe`: the same part added twice → 1 item, second `AddPart` returns true.
  - `TestPause_ADKPrefix`: `adk_` metadata works.
  - `TestPause_NotConfirmation`: a plain function_call part, or one without `is_long_running` → returns false, `Empty()`.
  - `TestPause_Unsupported`, table-driven: empty `originalFunctionCall.id` → `empty-id`; payload with `task_id` and no `hitl_parts` → `subagent-without-parts`; inner name `a__NS__b` → `nested-subagent`; two ask parts with different conf ids → `multiple-questions`; credential part → `credential` and `Empty() == false`.
  - `TestPause_ArgsNotTruncated`: args holding a 200 KiB string → `len(item.Args) > 200<<10`, and it does not contain `truncatedMarker`.
- [ ] **Step 2: Run** `go test ./internal/a2a/ -run TestPause`. Expect FAIL (undefined: Pause).
- [ ] **Step 3: Implement** `pause.go` with the interfaces above. Reuse `origCall`/`Question` from `ask.go`; extend the anonymous struct pattern in `ParseAsk` to also decode `id`, `args` (raw) and `payload.task_id`.
- [ ] **Step 4: Run** `go test ./internal/a2a/`. Expect PASS, existing tests included.
- [ ] **Step 5: Checkpoint.** `go vet ./... && go test ./...` passes. Commit the task's files (see Global Constraints).

### Task 2: Validate and build decisions

**Files:**
- Create: `internal/a2a/decide.go`
- Modify: `internal/a2a/ask.go` (extend `Decision` and `ParseDecision`)
- Test: `internal/a2a/decide_test.go`, `internal/a2a/ask_test.go`

**Interfaces:**
- Consumes: `Pause`, `PauseItem`, `ItemQuestions` (Task 1).
- Produces:
  ```go
  type Choice struct {
      Approve bool
      Reason  string // only when !Approve
  }
  var (
      ErrUnsupported      = errors.New("a2a: step can't be decided from the portal")
      ErrKeysMismatch     = errors.New("a2a: decided items don't match the waiting items")
      ErrAnswersMismatch  = errors.New("a2a: answers don't match the questions")
      ErrAnswersAndReject = errors.New("a2a: answers sent while rejecting a tool")
  )
  func Validate(p *Pause, choices map[string]Choice, answers [][]string) error
  func DecideRequest(contextID, taskID string, p *Pause, choices map[string]Choice, answers [][]string) any // call only after Validate
  // Decision gains:
  //   Decisions map[string]string // batch: key -> "approve"|"reject"
  //   Reasons   map[string]string // batch rejection_reasons
  //   Reason    string            // uniform rejection_reason
  func (d *Decision) Outcome(key string) (approved bool, reason string)
  ```

`Validate` rules (spec §6.3 step 4, §6.4):
- `p.Unsupported != ""` → `ErrUnsupported`.
- The set of choice keys must equal `p.Keys()` exactly → otherwise `ErrKeysMismatch`.
- If the questions item is approved: `answers` must be non-nil with `len(answers) == len(item.Questions)` (else `ErrAnswersMismatch`), and every tool choice must be approve (else `ErrAnswersAndReject`).
- If the questions item is rejected, or there is none: `answers` must be nil (else `ErrAnswersMismatch`).

`DecideRequest`:
- with answers → the existing `approve` + `ask_user_answers` shape;
- otherwise → `batch` listing every key, with `rejection_reasons` for rejected keys with a non-empty reason.

Reuse `decisionRequest`.

`Outcome` mirrors kagent (`_agent_executor.py:434-510`):
- `approve` → (true, "");
- `reject` → (false, `Reason`);
- `batch` → `Decisions[key]`, where a missing key counts as approve, with `Reasons[key]`.

- [ ] **Step 1: Write the failing tests.**
  - `TestValidate`, table-driven, built with Task 1's fixtures:
    - all tools approve, no questions → nil;
    - missing key → `ErrKeysMismatch`;
    - extra key → `ErrKeysMismatch`;
    - mixed step: questions approved + answers + tool approved → nil;
    - mixed step: questions approved + tool rejected → `ErrAnswersAndReject`;
    - mixed step: questions rejected + tool approved, no answers → nil;
    - questions rejected but answers present → `ErrAnswersMismatch`;
    - wrong answer count → `ErrAnswersMismatch`;
    - unsupported pause → `ErrUnsupported`.
  - `TestDecideRequest_Batch`: tools `call_del` reject (reason `"prod"`) and `call_x` approve. The data part equals `{"decision_type":"batch","decisions":{"call_del":"reject","call_x":"approve"},"rejection_reasons":{"call_del":"prod"}}`; metadata `{}`; `taskId`/`contextId` set; text part `"Decided tool approvals"`.
  - `TestDecideRequest_BatchNoReasons`: no reasons → no `rejection_reasons` key at all.
  - `TestDecideRequest_SkipQuestionsApproveTool`: the question key is `"reject"` in `decisions` and the tool is `"approve"`.
  - `TestDecideRequest_Answers`: `{"decision_type":"approve","ask_user_answers":[{"answer":["dev"]},{"answer":["x"]}]}`, text `"Answered questions"`.
  - `TestParseDecision_Batch` (in `ask_test.go`): parses `decisions` and `rejection_reasons`. `Outcome("missing")` returns approved=true. A uniform reject with `rejection_reason` gives `Outcome(any) == (false, reason)`.
- [ ] **Step 2: Run** `go test ./internal/a2a/ -run 'TestValidate|TestDecideRequest|TestParseDecision'`. Expect FAIL.
- [ ] **Step 3: Implement** `decide.go` and the `Decision` additions.
- [ ] **Step 4: Run** `go test ./internal/a2a/`. Expect PASS.
- [ ] **Step 5: Checkpoint.** `go vet ./... && go test ./...` passes. Commit the task's files (see Global Constraints).

### Task 3: History (paused step, past decisions, server read-back)

**Files:**
- Modify: `internal/history/normalise.go`, `internal/history/history.go`
- Test: `internal/history/normalise_test.go`, `internal/history/history_test.go`

**Interfaces:**
- Consumes: `a2a.Pause`, `PauseItem`, `Decision.Outcome`, `ParseDecision` (Tasks 1–2).
- Produces:
  ```go
  // normalise.go
  type Pending struct {
      TaskID string `json:"task_id"`
      a2a.Pause
  }
  // Item gains, for Kind "approval":
  //   Approved bool   `json:"approved,omitempty"`
  //   Reason   string `json:"reason,omitempty"`
  // (Name, Args, Subagent are reused; Args is uncapped for approval items.)
  func pausedStep(t task) *a2a.Pause // from t.Status.Message parts; nil if Empty()

  // history.go
  var ErrNotPaused = errors.New("history: task is not waiting for a decision")
  func (s *Service) Paused(ctx context.Context, sites []auth.SiteResult, row clusters.Row, contextID, taskID string) (*a2a.Pause, error)
  ```

Behaviour:
- **`Normalise`, last task `input-required`:**
  - `pausedStep` non-nil → `Pending{TaskID, *pause}`, including when `Unsupported` is set;
  - nil → a notice with the "can't show" copy.
- **`Normalise`, earlier `input-required` task:** a notice `This request wasn't answered.` This replaces `noticeUnanswered` and `noticeApproval`, and the two constants are deleted.
- **`normaliseTask`, for each confirmation part in history:**
  - parse it with a fresh `a2a.Pause` and skip ConfIDs already seen;
  - if `decisionAfter` finds a decision:
    - questions items → the existing `ask` item (answers, or `Skipped` when `Outcome` is not approved);
    - tool items → `Item{Kind:"approval", Name, Args, Subagent, Approved, Reason}`.
- **`Paused`:**
  - same list-membership check as `Transcript` (no per-user ownership check, spec §6.3 step 3);
  - fetch `/tasks`; find `taskID`;
  - it must be the **last** task and `input-required` → otherwise `ErrNotPaused`;
  - return `pausedStep`, or `ErrNotPaused` if nil;
  - errors map as in `Transcript` (`ErrExpired`, `ErrForbidden`, `ErrNotFound`).

- [ ] **Step 1: Write the failing tests.**
  - `TestNormalise_PendingApproval`: the last task is input-required with `approvalPart` in `status.message`. `tr.Pending.TaskID == "t1"`, `tr.Pending.Items[0].Key == "call_del"`. Replaces `TestNormalise_InputRequired`'s notice expectation.
  - `TestNormalise_PendingMixed`: both items present in order.
  - `TestNormalise_PendingUnsupported`: nested subagent → `Pending.Unsupported == "nested-subagent"`.
  - `TestNormalise_PendingLargeArgs`: a 200 KiB arg is preserved, not truncated.
  - `TestNormalise_DecidedApproval`: history holds the confirmation (twice, as Python records it), then a user batch decision rejecting `call_del` with reason `"prod"`. Exactly one `approval` item, with `Approved == false` and `Reason == "prod"`.
  - `TestNormalise_ApprovedByAnswers`: mixed step answered → an `ask` item with answers plus an `approval` item with `Approved == true`.
  - `TestNormalise_UnansweredEarlierStep`: the notice text is `This request wasn't answered.` Update the existing `TestNormalise_UnansweredEarlierAsk`.
  - `TestPaused_OK`, `TestPaused_NotLast`, `TestPaused_NotInputRequired` (both stale cases give `ErrNotPaused`), `TestPaused_UnknownTask` (`ErrNotPaused`), `TestPaused_Errors` (401 → `ErrExpired`, 403 → `ErrForbidden`, conversation not in list → `ErrNotFound`). Use the existing `history_test.go` fake setup.
  - Keep the existing `TestNormalise_PendingAsk`, `AnsweredAsk` and `SkippedAsk` passing (adjust field access to `Pending.Items[0].Questions`).
- [ ] **Step 2: Run** `go test ./internal/history/`. Expect FAIL.
- [ ] **Step 3: Implement.** Remove `pendingAsk`; history no longer calls `a2a.ParseAsk`.
- [ ] **Step 4: Run** `go test ./internal/history/`. Expect PASS.
- [ ] **Step 5: Checkpoint.** `go vet ./... && go test ./...` passes. Commit the task's files (see Global Constraints).

### Task 4: Fake kagent pauses on approvals

**Files:**
- Modify: `internal/rancher/ranchertest/a2a.go`, `cmd/fakerancher/main.go` (startup log line)
- Test: `internal/rancher/ranchertest/a2a_test.go`

**Interfaces:**
- Consumes: none (wire JSON only).
- Produces:
  ```go
  const (
      ApprovalTrigger = "approve me"        // pauses on two direct tool approvals
      SubagentTrigger = "approve subagent"  // pauses on one subagent approval
      MixedTrigger    = "ask and approve"   // pauses on ask_user + one tool approval
  )
  var ApprovalConfirmations, SubagentConfirmation, MixedConfirmations string // status-message parts JSON
  func PauseChat(parts string) []Step // generalises AskChat: submitted, working, final input-required with parts
  ```

Behaviour:
- The `AskTrigger` and `AskChat` behaviour is unchanged. `AskChat` may call `PauseChat`.
- Check triggers longest first, so `MixedTrigger` wins over `AskTrigger`.
- `recordAsk` generalises to `recordPause(cl, agent, ctxID, taskID, text, parts string)`.
- `parseChat` accepts the decision shapes from `a2a.DecideRequest`:
  - `approve` with `ask_user_answers`;
  - `batch` with a `decisions` object;
  - `reject` (legacy).

  It returns the raw decision data map instead of `answers`.
- `resumeSession` stores that decision map verbatim as the user message's data part, marks the task completed, and `ResumeChat` text quotes it.
- The tool approval fixtures:
  - two direct tools: `delete_pod` `{"name":"web-1","namespace":"prod"}` (id `call_del`, conf `conf-del`) and `scale_deployment` `{"name":"api","replicas":0}` (id `call_scale`, conf `conf-scale`);
  - subagent: payload as in Task 1's `subagentPart`, `subagent_name` `k8s_agent`.

- [ ] **Step 1: Write the failing tests** `TestFake_ApprovalPause` (a message with `approve me` streams a final input-required event containing `conf-del` and `conf-scale`, and the stored task is input-required), `TestFake_BatchResume` (a batch decision resumes the task and the stored history holds the batch data part verbatim) and `TestFake_MixedTriggerPrecedence`.
- [ ] **Step 2: Run** `go test ./internal/rancher/ranchertest/`. Expect FAIL.
- [ ] **Step 3: Implement.** Add one line to `cmd/fakerancher/main.go` next to the existing `AskTrigger` log, naming the three new triggers.
- [ ] **Step 4: Run** `go test ./internal/rancher/ranchertest/ ./internal/chat/`. Expect PASS (chat's existing resume tests still pass).
- [ ] **Step 5: Checkpoint.** `go vet ./... && go test ./...` passes. Commit the task's files (see Global Constraints).

### Task 5: Stream the paused step to the browser

**Files:**
- Modify: `internal/a2a/events.go`, `internal/chat/chat.go`
- Test: `internal/a2a/ask_test.go` (`TestParseEvent_InputRequiredAsk` → pause), `internal/chat/chat_test.go`

**Interfaces:**
- Consumes: `a2a.Pause` (Task 1); `ranchertest.PauseChat` and the fixtures (Task 4).
- Produces:
  ```go
  // a2a.Event: field `Asks []Ask` is replaced by
  Pause *Pause // nil when the event holds no confirmation parts
  // chat: Out type "ask" is replaced by "pause"
  type Pause struct {
      TaskID string `json:"task_id"`
      a2a.Pause
  }
  ```

Behaviour:
- `parseEvent` feeds every data part to one `Pause` per event; `Event.Pause` is set if non-empty.
- In `chat.event`:
  - keep `r.pause`, the last non-nil `ev.Pause` seen;
  - on `ev.Final && ev.State == "input-required"`:
    - with `r.pause` → emit one `pause` (TaskID = `r.taskID`) after texts and tools, and set result `input-required` with no error;
    - without → `r.fail("input-required", <can't-show copy>)`.
- Remove `reply.asked`. Remove the `Ask` struct in chat. Leave `a2a.Ask` and `ParseAsk` for Task 6 to delete.

- [ ] **Step 1: Write the failing tests.**
  - `TestSend_InputRequiredApproval` (`ApprovalConfirmations` script): exactly one `pause` Out, with keys `["call_del","call_scale"]` and `TaskID` set. No `error` Out. `done.State == "input-required"`.
  - `TestSend_PauseOnceForWorkingAndFinal`: the same parts in a working event and the final one → one `pause`. Replaces `TestSend_AskDeduplicated`.
  - `TestSend_InputRequiredNothingParsed`: an input-required final with no parts → an `error` Out with the can't-show copy. Replaces `TestSend_InputRequired`.
  - `TestSend_InputRequiredUnsupported`: nested subagent → a `pause` with `Unsupported == "nested-subagent"` and no error.
  - Update `TestSend_InputRequiredAsk` to expect `pause` with one questions item.
- [ ] **Step 2: Run** `go test ./internal/chat/ ./internal/a2a/`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/chat/ ./internal/a2a/`. Expect PASS.
- [ ] **Step 5: Checkpoint.** `go vet ./... && go test ./...` passes. `internal/web` still compiles, because `chat.Resume` is unchanged in this task. Commit the task's files (see Global Constraints). Expected and temporary: until Task 7, the browser ignores the new `pause` event, so questions don't render in a live reply. Don't fix this in `chat.js` here.

### Task 6: Decision endpoint (check, lock, audit, resume)

**Files:**
- Modify: `internal/web/chat.go`, `internal/web/server.go`, `internal/chat/chat.go`, `internal/a2a/ask.go` (delete dead code)
- Test: `internal/web/server_test.go`, `internal/chat/chat_test.go`, `internal/a2a/a2a_test.go`, `internal/a2a/ask_test.go`

**Interfaces:**
- Consumes:
  - `history.Service.Paused` and `ErrNotPaused` (Task 3);
  - `a2a.Validate`, `DecideRequest`, `Choice` and the errors (Task 2);
  - `chat.Pause` (Task 5).
- Produces:
  ```go
  // chat
  type Resume struct {
      TaskID  string
      Pause   *a2a.Pause            // as read back from kagent
      Choices map[string]a2a.Choice
      Answers [][]string
  }
  // web: History interface gains
  Paused(ctx context.Context, sites []auth.SiteResult, row clusters.Row, contextID, taskID string) (*a2a.Pause, error)
  // web: request body
  type chatRequest struct {
      Text      string            `json:"text"`
      ContextID string            `json:"context_id"`
      TaskID    string            `json:"task_id"`
      Decisions map[string]string `json:"decisions"` // key -> "approve"|"reject"
      Reasons   map[string]string `json:"reasons"`
      Answers   [][]string        `json:"answers"`
  }
  // web: server gains
  deciding map[string]bool // site+"/"+cluster+"/"+taskID, guarded by mu
  func (s *server) claimTask(key string) bool
  func (s *server) unclaimTask(key string)
  ```

Handler flow for a decision (`TaskID != ""`), in the order of spec §6.3. Everything before step 5 answers with a plain status code:
1. **Shape** → 400:
   - `ValidTaskID` must hold, `decisions` must be non-empty with at most 50 entries, and each value is `approve` or `reject`;
   - each key must pass `ValidTaskID`'s charset;
   - reasons must only name rejected keys;
   - each reason at most 1,000 bytes (else 413);
   - answer validation as today (`maxQuestions`, size `limit`).
2. **Lock.** Find the row (404/409 as today), then `claim(sess.ID)` (429 as today), then `claimTask` → 409 `This request is already being decided`. Release both with `defer`, so a panic in `Send` also releases them.
3. **Read back.** `s.hist.Paused(...)`:
   - `ErrExpired` → `s.expire(sess)` + 401, like `transcript`;
   - `ErrForbidden` → 403;
   - `ErrNotFound` / `ErrNotPaused` → 409 with the stale copy;
   - other errors → 502, logged as `history_failed`.
4. **Validate.** `a2a.Validate(pause, choices, answers)`:
   - `ErrKeysMismatch` / `ErrUnsupported` → 409 with the stale copy;
   - `ErrAnswersMismatch` / `ErrAnswersAndReject` → 400.
5. **Audit.** `s.log.Info("hitl decision", "event", "hitl_decision", "site", row.Site, "cluster", row.ID, "principal", sess.Principal, "context_id", ..., "task_id", ..., "items", []auditItem, "answered", n)`, where `auditItem` is `{Key, Name, Subagent, Decision, Reason}` with JSON tags `key,name,subagent,decision,reason`. `Name` and `Subagent` come from the read-back pause, never from the request. The reason is capped at 500 runes.
6. **Resume.** SSE headers, then `s.ch.Send(..., &chat.Resume{TaskID, Pause, Choices, Answers}, ...)`. `chat.Send` builds the request with `a2a.DecideRequest`.

Delete `a2a.ResumeRequest`, `SkipRequest`, `skipText`, `skipReason`, `ParseAsk`, `Ask`, and their tests. Re-home `askPart` and `meta` into `pause_test.go` if Task 1 still references them.

- [ ] **Step 1: Write the failing tests.**
  - Extend `stubHistory` with `Paused` (fields `paused *a2a.Pause`, `pausedErr error`, recording `"paused:<task>"` in `calls`). Then write these web tests:
  - `TestChat_Decide_OK`: approve both keys. `stubChat` receives a `Resume` whose `Pause` is the stub's and whose `Choices` match. Exactly one log record with `event=hitl_decision`, `principal`, and `items[*].name` from the stub pause, even when the request body includes a bogus `name` field.
  - `TestChat_Decide_Stale`: `pausedErr = history.ErrNotPaused` → 409 with the stale copy, `stubChat` not called, no `hitl_decision` line.
  - `TestChat_Decide_KeysMismatch`: a missing key, and separately an extra key → 409, no log line.
  - `TestChat_Decide_Unsupported`: the stub pause has `Unsupported` set → 409.
  - `TestChat_Decide_LockHeld`: `stubChat` blocks on a channel. A second session deciding the same task gets 409 with the lock copy. A different task on the same cluster is not blocked.
  - `TestChat_Decide_LockReleasedAfterReply`: after the first reply ends, the same task can be decided again (stub returns a pause again) → 200.
  - `TestChat_Decide_ReadBackExpired`: `pausedErr = history.ErrExpired` → 401, the session is ended (the next request redirects to login), `stubChat` not called.
  - `TestChat_Decide_BadShape`, table-driven: a decision value of `"maybe"`, a reason on an approved key, a reason over 1,000 bytes (413), 51 decisions, an empty `decisions` with a `task_id` → 400.
  - `TestChat_Decide_AnswersWithReject` → 400.
  - `TestChat_Decide_ReasonCappedInLog`: a 900-rune multibyte reason is logged as 500 runes.
  - Replace `TestChat_Resume` and `TestChat_Skip` with the above; drop `TestChat_ResumeRejects` cases covered by `BadShape`.
  - In `chat_test.go`, replace `TestSend_Resume` and `TestSend_Skip` with `TestSend_DecideBatch`: the fake records a `batch` body listing both keys. Also add `TestSend_DecideAnswers`.
- [ ] **Step 2: Run** `go test ./internal/web/ ./internal/chat/`. Expect FAIL.
- [ ] **Step 3: Implement.** Wire `history.Service` already satisfies the new interface method (Task 3); check that `cmd/portal/main.go` compiles unchanged.
- [ ] **Step 4: Run** `go test ./...`. Expect PASS.
- [ ] **Step 5: Checkpoint.** `go vet ./... && go test ./... && node --test internal/web/jstest/*.test.js` passes. Commit the task's files (see Global Constraints).

### Task 7: Browser card (`chat.js`, CSS)

**Files:**
- Modify: `internal/web/static/chat.js`, `internal/web/static/style.css`
- Test: `internal/web/server_test.go` (`TestChatJS_NoInnerHTML` stays green), plus the manual checks below.

**Interfaces:**
- Consumes:
  - SSE event `pause` with `{task_id, items[], unsupported}` (Task 5);
  - transcript `pending` with the same shape, and items of kind `approval` with `approved` / `reason` (Task 3);
  - POST body `{context_id, task_id, decisions, reasons, answers}` (Task 6), with responses 409 and 400/413.
- Produces: no new interfaces.

Behaviour (spec §6.7):
- `addAsk` / `answer` become `addPause(p)` / `decide(p, decisions, reasons, answers)`, and `asking` becomes `pausing`. Every place that tested `asking` keeps the same meaning.
- **Each tool item row:**
  - name, a `via <subagent>` label, and args in a `<pre>` (collapsible, open by default);
  - Approve / Reject toggle buttons (`aria-pressed`);
  - on Reject, a reason `<input maxlength=1000>`.
- **Questions:** rendered as today. When any tool is set to Reject, disable them and show `Rejecting a tool skips these questions.`
- **Buttons:**
  - **Submit** is enabled when every tool has a decision and, unless any tool is rejected or questions are skipped, every question is answered.
  - **Reject all** sets every key to reject (questions included) and submits.
  - **Skip** appears only when the step has questions. It is enabled when every tool has a decision; it sets the question key to reject and submits.
- **Unsupported pause:** a read-only card with the item details and the unsupported copy, no buttons; the composer stays locked.
- **After submit:**
  - the card becomes read-only with an `Approved` / `Rejected` badge per tool, the reason, and answered/skipped questions (reuse `addAnswered`);
  - on 409, show the server's text as a notice and reload the transcript (reuse the existing transcript-follow path);
  - on 400/413, show the error and restore the card.
- **Replay:** an item `approval` renders the read-only tool row with its badge.

- [ ] **Step 1: Run** `go test ./internal/web/ -run TestChatJS_NoInnerHTML`. Expect PASS before and after.
- [ ] **Step 2: Implement** the card and the CSS (reuse the `.ask*` classes; add `.approval`, `.approval-badge`, `.approve`, `.reject`).
- [ ] **Step 3: Manual checks against the fake.** Start it per README's dev section (`go run ./cmd/fakerancher` and the portal with `dev/config.yaml`), then:
  1. `approve me` → card with `delete_pod` and `scale_deployment` and full args. Reject `delete_pod` with reason "prod", approve the other, Submit → read-only badges; the reply completes.
  2. `approve subagent` → shows `scale` via `k8s_agent`, not `ops__NS__k8s_agent`.
  3. `ask and approve` → rejecting the tool disables the questions with the note. Skip with the tool approved works.
  4. Reload mid-pause → the card comes back actionable; after deciding, reload → read-only badges.
  5. Reject all → every tool is shown rejected.
  6. Open the same paused conversation in two browsers (two users), decide in one, then Submit in the other → the 409 notice, and the transcript reloads showing the first user's decision.
  7. `ask me` (questions only) still works, including Skip.
- [ ] **Step 4: Checkpoint.** `go test ./...` passes, all 7 manual checks pass, and the server log shows one `event=hitl_decision` line per decision. Commit the task's files (see Global Constraints).

### Task 8: Docs

**Files:**
- Modify: `README.md`
- Create: `docs/plans/PLAN6-live-test.md`

- [ ] **Step 1: README.** Replace the "approval isn't supported" wording with a short description of tool approval: anyone with kagent access on the cluster can decide, and every decision is logged as `event=hitl_decision` with the listed fields. Add the three fake triggers next to `AskTrigger`'s mention. Add a "Known limitations" bullet: on kagent's Go runtime, rejecting in a step involving a subagent doesn't reach the subagent (`go/adk/pkg/a2a/hitl.go`; ADK `functiontool` returns `ErrConfirmationRejected` before `remote_a2a_tool.go` `handleResume`). Also list the refused shapes from spec §6.6.
- [ ] **Step 2: Live-test doc.** Follow the style of `docs/plans/PLAN5-live-test.md`, against kagent v0.9.6 (Python runtime). Include:
  - an Agent with `requireApproval: [<a harmless tool>]`;
  - a parent agent with that agent as a subagent;
  - a prompt that triggers `ask_user` and an approval together;
  - checks mirroring Task 7's manual list, plus the `hitl_decision` log line fields.
- [ ] **Step 3: Checkpoint.** `go test ./...` passes. Commit, then tell the user the branch is ready for review.

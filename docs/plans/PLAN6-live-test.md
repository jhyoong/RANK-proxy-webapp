# Plan 6 Live Test: Tool Approval

Run this inside the target network with the tool-approval image, then type up the short [report](#report-format). It checks approve, reject and mixed question-plus-approval steps against real kagent v0.9.6 (Python runtime), and the `hitl_decision` audit log. Nothing here changes Rancher settings or RBAC. It adds two test Agents to `<ready-cluster>`.

## Before you start

- [ ] **Image.** Deploy the tool-approval image by digest. Record the digest.
- [ ] **kagent.** v0.9.6, default `unsecure` auth mode, Python runtime (the default). On the Go runtime a rejection inside a subagent step doesn't reach the subagent; see the README's Known limitations.
- [ ] **Clusters.** `<ready-cluster>` (kagent running).
- [ ] **Test agents.** Apply on `<ready-cluster>`. Use any harmless MCP tool server in place of `<tool-server>` and any harmless tool in place of `<harmless-tool>` (every `requireApproval` entry must also be in `toolNames`):
  ```yaml
  apiVersion: kagent.dev/v1alpha2
  kind: Agent
  metadata:
    name: approval-test
    namespace: kagent
  spec:
    type: Declarative
    declarative:
      description: Calls a tool that needs approval
      systemMessage: When asked, call <harmless-tool> once. You may also use ask_user to ask a question first.
      modelConfig: <model-config>
      tools:
        - type: McpServer
          mcpServer:
            name: <tool-server>
            kind: Service
            toolNames:
              - <harmless-tool>
            requireApproval:
              - <harmless-tool>
  ---
  apiVersion: kagent.dev/v1alpha2
  kind: Agent
  metadata:
    name: approval-parent
    namespace: kagent
  spec:
    type: Declarative
    declarative:
      description: Delegates to approval-test
      systemMessage: Delegate every request to the approval-test agent. Use ask_user if you need a choice from the user.
      modelConfig: <model-config>
      tools:
        - type: Agent
          agent:
            name: approval-test
  ```
- [ ] **Chat target.** Set `kagent.agent_name` in the ConfigMap to `approval-test` for A1-A5, then at `approval-parent` for A6-A8, then `kubectl -n kagent-portal rollout restart deploy/portal` each time.
- [ ] **Logs**: `kubectl -n kagent-portal logs -f deploy/portal`.
- [ ] Browser DevTools open on the Console and Network tabs.

## Tests

| ID | Do this | Expected | Record |
| --- | --- | --- | --- |
| A1 | With `approval-test`, ask it to call `<harmless-tool>` | The reply stops and an approval card shows the tool name and its arguments, with Approve and Reject. The conversation shows as waiting, not failed | Pass/fail |
| A2 | Click Approve | The card locks, the same task resumes, the tool runs and the agent finishes. One `event=hitl_decision` line whose `items` entry has `decision` `approve` | Pass/fail |
| A3 | Repeat A1, then Reject with the reason `not now` | The agent finishes without running the tool and says it was rejected. In the `hitl_decision` line, the `items` entry has `decision` `reject` and `reason` `not now` | Pass/fail |
| A4 | Repeat A1, then reload the page and open `?c=<uuid>` before deciding | The card is rebuilt from history and can still be answered. Deciding works as in A2 | Pass/fail |
| A5 | Repeat A1 and open the same conversation in a second tab as a second user. Approve in tab 1, then try to approve in tab 2 | Tab 1 succeeds. Tab 2 gets HTTP 409 (Network) and shows the notice "This request has already been decided or has changed. Reopen the conversation to see where it is." (or "This request is already being decided" if the two clicks overlap), then reloads the conversation. No second `hitl_decision` line is written | Pass/fail |
| A6 | Switch to `approval-parent` and ask for the tool call | The card names the tool and the subagent (`approval-test`). Approve: the subagent runs the tool and the parent finishes. The log item has `subagent` set | Pass/fail |
| A7 | Repeat A6, then Reject with a reason | On the Python runtime the rejection reaches the subagent and the parent finishes. Record what happens | Pass/fail, behaviour |
| A8 | Ask `approval-parent` to call `ask_user` and the tool in one step (for example: "In a single step, call ask_user to ask which namespace to use and call `<harmless-tool>` at the same time") | One card holds the question (choices or free text) and the approval together. Submit stays disabled until the question is answered and the approval is decided. The log line has `answered` of 1 or more and one item per approval. If the question and the approval arrive on separate cards, the model split the step: retry, and record `no` if it never produces one card. A pass needs `yes` | Pass/fail, arrived on one card: yes/no |
| A9 | Check one `hitl_decision` line from the log | Fields: `site`, `cluster`, `principal`, `context_id`, `task_id`, `items` (each with `key`, `name`, `subagent`, `decision`, `reason`), `answered`. Tool arguments and answer text are absent. A reason over 500 characters is cut to 500 | Pass/fail, line (redact if needed) |
| A10 | Open a conversation paused in a shape the portal refuses (for example a subagent that itself delegates to another subagent, if you can arrange one) | The card is read-only: "This request can't be answered from the portal. Open it in kagent's UI." No decision can be sent | Pass/fail, or skipped |
| A11 | Browse the chat, a card and a transcript with the Console open | No CSP violations or other console errors | Pass/fail, messages |
| A12 | Repeat Plan 5 U1 and U3 quickly | Same results as before | Pass/fail each |

## Report format

Type the report by hand. Values below are an example only.

```
Plan 6 report  2026-12-01
A1 pass
A2 pass
A3 pass
A4 pass
A5 pass
A6 pass
A7 pass  behaviour=parent finished after rejection
A8 pass  one-card=yes  answered=1
A9 pass
A10 skipped
A11 pass
A12 U1 pass  U3 pass
warn/error: none
other: none
```

Record results inline in the Record column or this block.

// Chat panel: one renderer for live replies (server-sent events) and replayed
// transcripts. Agent and tool text reaches the DOM only through textContent,
// createTextNode or Markdown.render, which builds nodes the same way.
(function () {
  'use strict';
  var panel = document.getElementById('chat');
  if (!panel) return;
  var ds = panel.dataset;
  var chatUrl = ds.chatUrl, csrf = ds.csrf, contextId = ds.contextId;
  // agentQuery selects the agent the page is open on ("" for the default,
  // else "agent=ns/name"); every URL the panel builds carries it.
  var agentQuery = ds.agentQuery || '';
  var transcriptUrl = ds.transcriptUrl || '', supportEmail = ds.supportEmail || '';
  var clusterName = ds.clusterName || 'this cluster';
  var log = document.getElementById('log'), msg = document.getElementById('msg');
  var sendBtn = document.getElementById('send'), stopBtn = document.getElementById('stop');
  var count = document.getElementById('count'), convs = document.getElementById('convs');
  var empty = panel.querySelector('.empty');
  var max = parseInt(msg.getAttribute('maxlength'), 10) || 0;

  var SVG = 'http://www.w3.org/2000/svg';
  var CHEVRON = 'm6 8 4 4 4-4';
  var STOPPED = 'Stopped watching. kagent may still finish this reply; reopen the conversation to see it.';
  var POLL_MS = 5000;
  var POLL_TRIES = 3;       // failed polls in a row before giving up

  var tools = Object.create(null);  // tool id -> {el (its Technical details), li, out, group}
  var steps = null;         // the step group tools are being added to
  var groups = [];          // every step group in the log
  var ctrl = null;          // AbortController of the running reply
  var locked = false;       // composer stays disabled (session expired, conversation not found)
  var open = null, openText = '';  // agent bubble still receiving partial chunks
  var last = null, lastText = '';  // most recent progress bubble and its text
  var errored = false, gotDone = false;
  var pending = '';         // text of the message being sent
  var started = false;      // kagent has sent the first event of this reply
  var mayRun = false;       // the reply's error says kagent may still be running it
  var polling = false;      // following a running turn through its transcript
  var unconfirmed = false;  // following a new conversation kagent may never have created
  var pollFails = 0, lastBody = null;
  var pausing = null;       // {card, taskId, update}: the paused step awaiting a decision
  var conflict = '';        // why the last decision was refused (409), shown until the next one
  var placeholder = msg.getAttribute('placeholder') || '';
  var strip = document.getElementById('feedback-strip');
  var feedbackUrl = ds.feedbackUrl || '', page = ds.page || '';
  // fbLive announces the feedback strip politely (its appearance, thanks,
  // errors) without making the whole strip a live region. It is in the page
  // from the start so screen readers pick up its first change.
  var fbLive = null;
  if (strip) {
    fbLive = el('p', 'sr-only');
    fbLive.setAttribute('role', 'status');
    strip.parentNode.insertBefore(fbLive, strip.nextSibling);
  }

  // ---------- Renderer ----------

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text) e.textContent = text;
    return e;
  }

  function link(href, text) {
    var a = el('a', '', text);
    a.href = href;
    return a;
  }

  function append(node) {
    if (empty) {
      empty.remove();
      empty = null;
    }
    // The waiting indicator stays last while a reply runs.
    if (thinking && thinking.parentNode === log) log.insertBefore(node, thinking);
    else log.appendChild(node);
    log.scrollTop = log.scrollHeight;
    return node;
  }

  // ---------- Waiting indicator ----------

  // While a reply runs, the log ends with a spinner row: "Waiting for
  // kagent..." until kagent's first event, then "kagent is working...".
  // Tool calls can be silent for minutes, so it shows the time waited.
  var thinking = null, thinkLabel = null, thinkTime = null, thinkTimer = 0, thinkStart = 0;

  function showThinking() {
    if (!thinking) {
      thinking = el('div', 'thinking');
      var spin = el('span', 'spinner');
      spin.setAttribute('aria-hidden', 'true');
      thinkLabel = el('span', 'thinking-label');
      thinkTime = el('span', 'thinking-time');
      thinkTime.setAttribute('aria-hidden', 'true'); // not read out every second
      thinking.appendChild(spin);
      thinking.appendChild(thinkLabel);
      thinking.appendChild(thinkTime);
    }
    thinkLabel.textContent = 'Waiting for kagent\u2026';
    thinkTime.textContent = '';
    thinkStart = Date.now();
    clearInterval(thinkTimer);
    thinkTimer = setInterval(tickThinking, 1000);
    append(thinking);
  }

  function tickThinking() {
    var s = Math.floor((Date.now() - thinkStart) / 1000);
    thinkTime.textContent = s < 5 ? '' : s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + (s % 60) + 's';
  }

  function workingThinking() {
    if (thinking) thinkLabel.textContent = 'kagent is working\u2026';
  }

  function hideThinking() {
    clearInterval(thinkTimer);
    if (thinking) thinking.remove();
  }

  function addUser(text) { return append(el('div', 'msg-user', text)); }

  function agentBubble() { return append(el('div', 'msg-agent md')); }

  function setAgentText(b, text) {
    var M = window.Markdown;
    b.replaceChildren(M ? M.render(text) : document.createTextNode(text));
    log.scrollTop = log.scrollHeight;
  }

  function icon(d) {
    var svg = document.createElementNS(SVG, 'svg');
    svg.setAttribute('class', 'icon');
    svg.setAttribute('viewBox', '0 0 20 20');
    svg.setAttribute('aria-hidden', 'true');
    var p = document.createElementNS(SVG, 'path');
    p.setAttribute('d', d);
    svg.appendChild(p);
    return svg;
  }

  // ---------- Plain-language tool names ----------

  // STEP_NAMES names kagent's common tools for people who don't know
  // Kubernetes. Other tools get a tidied version of their own name.
  var STEP_NAMES = {
    k8s_get_resources: 'Looked up resources',
    k8s_get_resource_yaml: 'Read a resource definition',
    k8s_describe_resource: 'Looked at a resource in detail',
    k8s_get_pod_logs: 'Read app logs',
    k8s_get_events: 'Checked recent cluster events',
    k8s_get_available_api_resources: 'Listed what the cluster supports',
    k8s_get_cluster_configuration: 'Read the cluster configuration',
    k8s_check_service_connectivity: 'Tested a network connection',
    k8s_execute_command: 'Ran a command inside an app',
    k8s_apply_manifest: 'Applied a configuration',
    k8s_create_resource: 'Created a resource',
    k8s_delete_resource: 'Deleted a resource',
    k8s_patch_resource: 'Changed a resource',
    k8s_label_resource: 'Labelled a resource',
    k8s_annotate_resource: 'Annotated a resource',
    k8s_scale: 'Changed how many copies run',
    k8s_rollout: 'Restarted or rolled back an app',
    helm_list_releases: 'Listed installed Helm charts',
    helm_get_release: 'Looked at a Helm chart',
    helm_upgrade: 'Installed or upgraded a Helm chart',
    helm_uninstall: 'Removed a Helm chart'
  };

  // CHANGES explains what a tool that changes the cluster will do, matched
  // on the words in its name, for the approval card.
  var CHANGES = [
    [/uninstall/, 'Removes this Helm chart and everything it installed.'],
    [/delete|remove/, 'Removes this from the cluster. Some things, like pods, are recreated automatically; others are gone for good.'],
    [/scale/, 'Changes how many copies of the app run. Setting it to 0 stops the app completely.'],
    [/rollout|restart/, 'Restarts the app, or moves it back to an earlier version.'],
    [/exec|command/, 'Runs a command inside a running app.'],
    [/upgrade|install/, 'Installs or upgrades software on the cluster.'],
    [/apply|create/, 'Creates or updates things on the cluster from a configuration.'],
    [/patch|update|edit|set|label|annotate/, 'Changes the settings of something that already exists.']
  ];

  // FACT_NAMES are friendlier labels for common argument names.
  var FACT_NAMES = { replicas: 'Copies', resource_type: 'Kind', resource_name: 'Name', namespace: 'Namespace', name: 'Name' };

  // stepName turns a tool name into words: "k8s_get_resources" is "Looked up
  // resources"; an unknown "helm_rollback" is "Rollback"; a subagent call
  // ("k8s_agent__NS__helm_agent") is "Asked helm agent".
  function stepName(name) {
    name = name || '';
    if (STEP_NAMES[name]) return STEP_NAMES[name];
    var ns = name.split('__NS__');
    if (ns.length > 1) return 'Asked ' + words(ns[ns.length - 1]);
    var w = words(name.replace(/^(k8s|helm|istio|argo|cilium|kgateway|prometheus|grafana)_/, ''));
    return w ? w.charAt(0).toUpperCase() + w.slice(1) : 'Tool';
  }

  function words(s) { return s.replace(/[_-]+/g, ' ').trim(); }

  function changeText(name) {
    var n = (name || '').toLowerCase();
    for (var i = 0; i < CHANGES.length; i++) if (CHANGES[i][0].test(n)) return CHANGES[i][1];
    return '';
  }

  // facts reads simple arguments (a JSON object of at most 8 strings,
  // numbers or booleans) as label/value pairs, or returns null.
  function facts(args) {
    var o;
    try { o = JSON.parse(args); } catch (e) { return null; }
    if (!o || typeof o !== 'object' || Array.isArray(o)) return null;
    var keys = Object.keys(o);
    if (!keys.length || keys.length > 8) return null;
    var out = [];
    for (var i = 0; i < keys.length; i++) {
      var v = o[keys[i]], t = typeof v;
      if (t !== 'string' && t !== 'number' && t !== 'boolean') return null;
      var label = FACT_NAMES[keys[i]] || words(keys[i]);
      out.push([label.charAt(0).toUpperCase() + label.slice(1), String(v)]);
    }
    return out;
  }

  function factList(parent, pairs) {
    var dl = parent.appendChild(el('dl', 'facts'));
    pairs.forEach(function (f) {
      dl.appendChild(el('dt', '', f[0]));
      dl.appendChild(el('dd', '', f[1]));
    });
    return dl;
  }

  // techDetails is the closed "Technical details" disclosure: the tool's own
  // name, its arguments and (for steps) its output.
  function techDetails(parent, name, args, withOutput) {
    var d = parent.appendChild(el('details', 'tech'));
    d.appendChild(el('summary', '', 'Technical details'));
    d.appendChild(el('p', 'tool-label', 'Tool'));
    d.appendChild(el('pre', '', name || 'tool'));
    if (args) {
      d.appendChild(el('p', 'tool-label', 'Arguments'));
      d.appendChild(el('pre', '', args));
    }
    var out = null;
    if (withOutput) {
      d.appendChild(el('p', 'tool-label', 'Output'));
      out = d.appendChild(el('pre'));
    }
    return { el: d, out: out };
  }

  // ---------- Steps (tool calls) ----------

  // stepGroup is the "kagent took N steps" list that tool calls go into:
  // the last thing in the log, or a new one.
  function stepGroup() {
    if (steps && steps.el === log.lastElementChild) return steps;
    var d = el('details', 'steps');
    var s = d.appendChild(el('summary'));
    s.appendChild(el('span', 'steps-dot'));
    var label = s.appendChild(el('span', 'steps-label'));
    s.appendChild(icon(CHEVRON)).classList.add('chev');
    var list = d.appendChild(el('ol', 'steps-list'));
    steps = { el: append(d), label: label, list: list, items: [] };
    groups.push(steps);
    return steps;
  }

  // labelSteps names the group: what is running, else how many steps and
  // how many failed.
  function labelSteps(g) {
    var running = null, failed = 0;
    g.items.forEach(function (r) {
      if (r.li.classList.contains('running')) running = r;
      if (r.li.classList.contains('failed')) failed++;
    });
    g.el.classList.toggle('running', !!running);
    g.el.classList.toggle('failed', failed > 0);
    var n = g.items.length;
    var text = running ? 'Working: ' + running.name
      : 'kagent took ' + n + (n === 1 ? ' step' : ' steps') + (failed ? ', ' + failed + ' failed' : '');
    g.label.textContent = text;
  }

  function addTool(t) {
    var g = stepGroup();
    var li = g.list.appendChild(el('li', 'step running'));
    var body = li.appendChild(el('div', 'step-body'));
    var name = stepName(t.name);
    body.appendChild(el('p', 'step-name', name));
    if (t.summary) body.appendChild(el('p', 'step-sum', t.summary));
    var td = techDetails(body, t.name, t.args || '', true);
    var rec = { el: td.el, li: li, out: td.out, group: g, name: name };
    g.items.push(rec);
    labelSteps(g);
    log.scrollTop = log.scrollHeight;
    if (t.id) tools[t.id] = rec;
    return rec;
  }

  function fillTool(rec, r) {
    rec.out.textContent = r.result || '';
    rec.li.classList.remove('running');
    if (r.is_error) {
      rec.li.classList.add('failed');
      rec.out.classList.add('error');
    }
    labelSteps(rec.group);
  }

  // settleSteps ends steps whose result never came (the reply is over):
  // they stop showing as running.
  function settleSteps() {
    groups.forEach(function (g) {
      var changed = false;
      g.items.forEach(function (r) {
        if (r.li.classList.contains('running')) {
          r.li.classList.remove('running');
          changed = true;
        }
      });
      if (changed) labelSteps(g);
    });
  }

  function setToolResult(r) {
    fillTool((r.id && tools[r.id]) || addTool({ id: r.id, name: r.name }), r);
  }

  function addNotice(text, cls) { return append(el('div', cls ? 'notice ' + cls : 'notice', text)); }

  // addError draws an error notice. One that says "contact" gets a mailto link
  // to the support address, when one is configured.
  function addError(text) {
    var n = addNotice(text, 'error');
    if (/contact/i.test(text) && supportEmail) {
      var end = /[.!?]$/.test(text) ? text.slice(-1) : '';
      n.textContent = end ? text.slice(0, -1) : text;
      n.appendChild(document.createTextNode(' ('));
      n.appendChild(link('mailto:' + supportEmail, 'send us an email'));
      n.appendChild(document.createTextNode(')' + end));
    }
    return n;
  }

  function clearLog() {
    log.replaceChildren();
    tools = Object.create(null);
    steps = null;
    groups = [];
    open = last = null;
    pausing = null;
  }

  // ---------- Paused steps (tool approvals and kagent's ask_user tool) ----------

  var UNSUPPORTED = "This request can't be answered from the portal. Open it in kagent's UI.";
  var MIXED_NOTE = 'Rejecting a tool skips these questions.';
  var MAX_REASON = 1000;  // bytes, as the server counts them

  function byteLen(s) { return new TextEncoder().encode(s).length; }

  function askCard(q) {
    var card = el('section', 'ask');
    card.setAttribute('aria-label', 'Questions from the agent');
    var head = card.appendChild(el('p', 'ask-title', 'Questions for you'));
    if (q.subagent) head.appendChild(el('span', 'muted', ' · via ' + q.subagent));
    return card;
  }

  // addAnswered draws an answered (or skipped) question set, read-only.
  function addAnswered(q) {
    var card = askCard(q);
    card.classList.add('answered');
    if (q.skipped) card.classList.add('skipped');
    card.firstChild.appendChild(el('span', 'ask-badge', q.skipped ? 'Skipped' : 'Answered'));
    (q.questions || []).forEach(function (qu, i) {
      var b = card.appendChild(el('div', 'ask-q'));
      b.appendChild(el('p', 'ask-question', qu.question || 'Question ' + (i + 1)));
      if (q.skipped) return;
      var ans = (q.answers && q.answers[i]) || [];
      b.appendChild(el('p', 'ask-answer', ans.length ? ans.join(', ') : '(no answer)'));
    });
    return append(card);
  }

  // toolHead draws a tool item in plain words: its name, what it will do,
  // its simple arguments, and the raw call under Technical details.
  function toolHead(parent, it) {
    var head = parent.appendChild(el('p', 'approval-name'));
    head.appendChild(el('span', '', stepName(it.name).replace(/^(Looked|Changed|Deleted|Created|Applied|Ran|Restarted|Labelled|Annotated|Installed|Removed|Read|Listed|Tested|Asked|Checked)\b/, function (v) {
      return PRESENT[v] || v;
    })));
    if (it.subagent) head.appendChild(el('span', 'muted', ' via ' + it.subagent));
    var what = changeText(it.name);
    if (what) parent.appendChild(el('p', 'approval-what', what));
    var f = it.args ? facts(it.args) : null;
    if (f) factList(parent, f);
    techDetails(parent, it.name, it.args || '', false);
    return head;
  }

  // PRESENT turns a step's past-tense verb into the request's: "Deleted a
  // resource" is asked for as "Delete a resource".
  var PRESENT = { Looked: 'Look', Changed: 'Change', Deleted: 'Delete', Created: 'Create', Applied: 'Apply', Ran: 'Run',
    Restarted: 'Restart', Labelled: 'Label', Annotated: 'Annotate', Installed: 'Install', Removed: 'Remove', Read: 'Read',
    Listed: 'List', Tested: 'Test', Asked: 'Ask', Checked: 'Check' };

  // addApproval draws a decided tool item, read-only: {name, args, subagent,
  // approved, reason}.
  function addApproval(it) {
    var card = el('section', 'ask answered approval');
    card.setAttribute('aria-label', 'Tool approval');
    var row = card.appendChild(el('div', 'approval-item'));
    var head = toolHead(row, it);
    head.appendChild(el('span', 'ask-badge approval-badge ' + (it.approved ? 'approve' : 'reject'),
      it.approved ? 'Approved' : 'Rejected'));
    if (!it.approved && it.reason) {
      var p = row.appendChild(el('p', 'approval-reason-text'));
      p.appendChild(el('span', 'muted', 'Reason: '));
      p.appendChild(document.createTextNode(it.reason));
    }
    return append(card);
  }

  // questionFields draws a question set the user can answer: choice buttons
  // (one or many, per question) plus free text. onEnter runs on Enter in a
  // text field.
  function questionFields(card, qs, onChange, onEnter) {
    var picks = qs.map(function () { return []; });
    var texts = [], sets = [];
    qs.forEach(function (qu, i) {
      var fs = card.appendChild(el('fieldset', 'ask-q'));
      sets.push(fs);
      fs.appendChild(el('legend', 'ask-question', qu.question || 'Question ' + (i + 1)));
      var choices = qu.choices || [];
      if (choices.length) {
        var row = fs.appendChild(el('div', 'ask-choices'));
        if (qu.multiple) fs.appendChild(el('p', 'muted ask-hint', 'Choose any that apply'));
        var btns = choices.map(function (c) {
          var b = row.appendChild(el('button', 'ask-choice', c));
          b.type = 'button';
          b.setAttribute('aria-pressed', 'false');
          b.addEventListener('click', function () {
            var at = picks[i].indexOf(c);
            if (at >= 0) picks[i].splice(at, 1);
            else if (qu.multiple) picks[i].push(c);
            else picks[i] = [c];
            btns.forEach(function (o, j) { o.setAttribute('aria-pressed', picks[i].indexOf(choices[j]) >= 0 ? 'true' : 'false'); });
            onChange();
          });
          return b;
        });
      }
      var t = fs.appendChild(el('input', 'ask-text'));
      t.type = 'text';
      t.placeholder = choices.length ? 'Or type your own answer' : 'Your answer';
      t.setAttribute('aria-label', (qu.question || 'Question ' + (i + 1)) + ': your answer');
      t.addEventListener('input', onChange);
      t.addEventListener('keydown', function (e) {
        if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) {
          e.preventDefault();
          onEnter();
        }
      });
      texts.push(t);
    });
    return {
      answers: function () {
        return qs.map(function (qu, i) {
          var a = picks[i].slice();
          var t = texts[i].value.trim();
          if (t) a.push(t);
          return a;
        });
      },
      disable: function (off) { sets.forEach(function (fs) { fs.disabled = off; }); }
    };
  }

  function button(text, cls) {
    var b = el('button', cls, text);
    b.type = 'button';
    return b;
  }

  // addPause draws a paused step: {task_id, items, unsupported}. Each tool
  // item gets an Approve / Reject toggle (and a reason on Reject); the
  // questions item, if any, its answer fields. Every item key is sent:
  // a question key is "approve" only when its answers go with it.
  function addPause(p) {
    var items = p.items || [];
    var tls = items.filter(function (it) { return it.kind === 'tool'; });
    var qi = null;
    items.forEach(function (it) { if (it.kind === 'questions' && !qi) qi = it; });
    var card;
    if (!tls.length && qi) {
      card = askCard(qi);
    } else {
      card = el('section', 'ask approval');
      card.setAttribute('aria-label', tls.length ? 'Approval request from the agent' : 'Request from the agent');
      // No tool rows (e.g. a credential request): don't ask to approve one.
      var head = card.appendChild(el('div', 'approval-head'));
      head.appendChild(icon('M10 2.5 17.5 16h-15zM10 8v3.5M10 13.8v.01'));
      var headText = head.appendChild(el('div'));
      headText.appendChild(el('p', 'ask-title', !tls.length ? 'kagent is waiting for you'
        : tls.length > 1 ? 'kagent wants to make ' + tls.length + ' changes on ' + clusterName
          : 'kagent wants to make a change on ' + clusterName));
      if (tls.length) headText.appendChild(el('p', 'approval-sub', "Nothing changes until you decide. Approve only what you're comfortable with."));
    }

    if (p.unsupported) {
      tls.forEach(function (it) { toolHead(card.appendChild(el('div', 'approval-item')), it); });
      if (qi) {
        if (tls.length) card.appendChild(el('p', 'ask-title', 'Questions for you'));
        (qi.questions || []).forEach(function (qu, i) {
          card.appendChild(el('div', 'ask-q')).appendChild(el('p', 'ask-question', qu.question || 'Question ' + (i + 1)));
        });
      }
      card.appendChild(el('p', 'notice warning', UNSUPPORTED));
      pausing = { card: append(card), taskId: p.task_id, update: function () {} };
      return pausing;
    }

    var submit = button(tls.length ? (tls.length > 1 ? 'Send decisions' : 'Send decision') : 'Send answers', 'btn btn-primary');
    var skip = button('Skip', 'btn');
    skip.title = tls.length ? 'Skip the questions; the tools are sent as set' : 'Let the agent continue without answers';
    var rejectAll = button('Reject all', 'btn');
    var rows = tls.map(function (it) {
      var r = { it: it, dec: '' };
      var row = card.appendChild(el('div', 'approval-item'));
      toolHead(row, it);
      var group = row.appendChild(el('div', 'ask-choices approval-toggle'));
      group.setAttribute('role', 'group');
      group.setAttribute('aria-label', 'Decision for ' + (it.name || 'tool'));
      r.approve = group.appendChild(button('Approve', 'ask-choice approve'));
      r.reject = group.appendChild(button('Reject', 'ask-choice reject'));
      var lab = row.appendChild(el('label', 'approval-reason'));
      lab.hidden = true;
      lab.appendChild(el('span', 'tool-label', 'Reason (optional)'));
      r.reason = lab.appendChild(el('input', 'ask-text'));
      r.reason.type = 'text';
      r.reason.maxLength = MAX_REASON;
      r.reason.placeholder = 'Tell the agent why';
      r.reason.setAttribute('aria-label', 'Reason for rejecting ' + (it.name || 'tool') + ' (optional)');
      r.tooLong = row.appendChild(el('p', 'error approval-hint', 'Keep the reason under 1,000 bytes.'));
      r.tooLong.hidden = true;
      r.lab = lab;
      function set(d) {
        r.dec = d;
        r.approve.setAttribute('aria-pressed', d === 'approve' ? 'true' : 'false');
        r.reject.setAttribute('aria-pressed', d === 'reject' ? 'true' : 'false');
        lab.hidden = d !== 'reject';
        // Leaving Reject drops the reason: a hidden one must not grey out
        // Reject all, nor be sent later.
        if (d !== 'reject') {
          r.reason.value = '';
          r.tooLong.hidden = true;
        }
        update();
      }
      r.set = set;
      r.approve.setAttribute('aria-pressed', 'false');
      r.reject.setAttribute('aria-pressed', 'false');
      r.approve.addEventListener('click', function () { set('approve'); });
      r.reject.addEventListener('click', function () { set('reject'); });
      r.reason.addEventListener('input', update);
      r.reason.addEventListener('keydown', function (e) {
        if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) {
          e.preventDefault();
          if (!submit.disabled) submit.click();
        }
      });
      return r;
    });

    var qf = null, note = null;
    if (qi) {
      if (tls.length) {
        var qh = card.appendChild(el('p', 'ask-title', 'Questions for you'));
        if (qi.subagent) qh.appendChild(el('span', 'muted', ' · via ' + qi.subagent));
        note = card.appendChild(el('p', 'muted ask-hint', MIXED_NOTE));
        note.hidden = true;
      }
      qf = questionFields(card, qi.questions || [], update, function () { if (!submit.disabled) submit.click(); });
    }

    function reasonOk(r) { return byteLen(r.reason.value.trim()) <= MAX_REASON; }
    function update() {
      var busy = !!ctrl || polling || locked;
      var anyReject = rows.some(function (r) { return r.dec === 'reject'; });
      var decided = rows.every(function (r) { return r.dec !== ''; });
      var reasonsOk = true;
      rows.forEach(function (r) {
        var ok = r.dec !== 'reject' || reasonOk(r);
        r.tooLong.hidden = ok;
        reasonsOk = reasonsOk && ok;
        r.approve.disabled = r.reject.disabled = r.reason.disabled = busy;
      });
      if (qf) qf.disable(busy || anyReject);
      if (note) note.hidden = !anyReject;
      rejectAll.disabled = busy || !rows.every(reasonOk);
      skip.disabled = busy || !decided || !reasonsOk;
      // A questions item with no questions has nothing to submit (the
      // server refuses empty answers): only Skip, or a Reject, sends it.
      submit.disabled = skip.disabled ||
        (qf && !anyReject && (!(qi.questions || []).length ||
          !qf.answers().every(function (a) { return a.length > 0; })));
    }
    // collect builds the decision: every key, reasons for rejected tools
    // that have one, and the answers when the questions are answered.
    function collect(skipQs) {
      var decisions = {}, reasons = {}, answers = null, anyReject = false;
      rows.forEach(function (r) {
        decisions[r.it.key] = r.dec;
        if (r.dec !== 'reject') return;
        anyReject = true;
        var why = r.reason.value.trim();
        if (why) reasons[r.it.key] = why;
      });
      if (qi) {
        if (skipQs || anyReject) {
          decisions[qi.key] = 'reject';
        } else {
          decisions[qi.key] = 'approve';
          answers = qf.answers();
        }
      }
      decide(p, decisions, reasons, answers);
    }

    var actions = card.appendChild(el('div', 'ask-actions'));
    if (tls.length) actions.appendChild(rejectAll);
    if (qi) actions.appendChild(skip);
    actions.appendChild(submit);
    submit.addEventListener('click', function () {
      update();
      if (!submit.disabled) collect(false);
    });
    skip.addEventListener('click', function () {
      update();
      if (!skip.disabled) collect(true);
    });
    rejectAll.addEventListener('click', function () {
      update();
      if (rejectAll.disabled) return;
      rows.forEach(function (r) { r.set('reject'); });
      collect(true);
    });
    update();
    pausing = { card: append(card), taskId: p.task_id, update: update };
    return pausing;
  }

  // addDecided draws a decided step read-only, as history shows it, and
  // returns its nodes.
  function addDecided(p, decisions, reasons, answers) {
    var nodes = [];
    (p.items || []).forEach(function (it) {
      if (it.kind === 'tool') {
        nodes.push(addApproval({ name: it.name, args: it.args, subagent: it.subagent,
          approved: decisions[it.key] === 'approve', reason: reasons[it.key] || '' }));
      } else if (it.kind === 'questions') {
        nodes.push(addAnswered({ questions: it.questions, answers: answers,
          skipped: decisions[it.key] !== 'approve', subagent: it.subagent }));
      }
    });
    return nodes;
  }

  // ---------- Composer ----------

  // state is 'idle', 'streaming' or 'disabled'.
  function composer(state) {
    msg.disabled = sendBtn.disabled = state !== 'idle';
    sendBtn.hidden = state === 'streaming';
    stopBtn.hidden = state !== 'streaming';
    msg.placeholder = pausing ? 'Answer the request above to continue' : placeholder;
    panel.classList.toggle('paused', !!pausing);
    if (pausing) pausing.update();
  }

  // ready gives the composer back, unless the agent is waiting on a paused
  // step: then only its card takes input, as in kagent's own UI. focus
  // moves the focus there, after a live reply.
  function ready(focus) {
    composer(pausing ? 'disabled' : 'idle');
    if (!focus) return;
    var f = pausing ? pausing.card.querySelector('button.ask-choice:enabled, input:enabled') : msg;
    if (f) f.focus();
  }

  function updateCount() {
    var n = msg.value.length;
    count.textContent = max && n > 0.8 * max ? n + ' / ' + max : '';
  }

  function lock() {
    locked = true;
    composer('disabled');
  }

  // expired shows the expired-session notice once, whichever request saw
  // the 401 first, and ends status polling.
  function expired() {
    if (sessionGone) return;
    sessionGone = true;
    clearTimeout(statusTimer);
    statusTimer = 0;
    var n = addNotice('Your session has expired. ', 'error');
    // Back to this conversation after signing in (the server checks next=).
    n.appendChild(link('/?next=' + encodeURIComponent(location.pathname + location.search), 'Sign in again'));
    lock();
  }

  // ---------- Live reply ----------

  // UPSTREAM are the events that show kagent accepted the message.
  var UPSTREAM = { state: 1, progress: 1, tool: 1, tool_result: 1, answer: 1, pause: 1 };

  function onEvent(type, d) {
    if (!started && UPSTREAM[type] === 1) {
      started = true;
      workingThinking();
      if (!transcriptUrl) adopt(pending);
    }
    switch (type) {
      case 'progress':
        if (d.partial) {
          if (!open) {
            open = agentBubble();
            openText = '';
          }
          openText += d.text;
          setAgentText(open, openText);
          last = open;
          lastText = openText;
        } else {
          // A complete step repeats its partial chunks: replace, don't add.
          last = open || agentBubble();
          lastText = d.text;
          setAgentText(last, d.text);
          open = null;
        }
        break;
      case 'tool':
        open = null;
        addTool(d);
        break;
      case 'tool_result':
        open = null;
        setToolResult(d);
        break;
      case 'answer':
        // The artifact usually repeats the last step: show it once, as the answer.
        if (last && lastText === d.text) last.remove();
        open = last = null;
        setAgentText(agentBubble(), d.text);
        break;
      case 'state':
        noteOpen(wireState(d.state));
        break;
      case 'pause':
        open = last = null;
        addPause(d);
        noteOpen('input-required');
        break;
      case 'error':
        errored = true;
        mayRun = d.running === true;
        open = null;
        if (d.code === 'expired') expired();
        else addError(d.message);
        break;
      case 'done':
        gotDone = true;
        noteOpen(wireState(d.state));
        break;
    }
  }

  // SSE parser that tolerates chunks split mid-line.
  function parser() {
    var buf = '', type = '', data = [];
    return function (chunk) {
      buf += chunk;
      var i;
      while ((i = buf.indexOf('\n')) >= 0) {
        var ln = buf.slice(0, i);
        buf = buf.slice(i + 1);
        if (ln.slice(-1) === '\r') ln = ln.slice(0, -1);
        if (ln === '') {
          if (type && data.length) {
            try { onEvent(type, JSON.parse(data.join('\n'))); } catch (e) { /* ignore a bad event */ }
          }
          type = '';
          data = [];
        } else if (ln[0] === ':') {
          // comment (heartbeat)
        } else if (ln.indexOf('event:') === 0) {
          type = ln.slice(6).trim();
        } else if (ln.indexOf('data:') === 0) {
          data.push(ln.slice(5).replace(/^ /, ''));
        }
      }
    };
  }

  function httpError(code) {
    if (code === 401) return expired();
    if (code === 404 || code === 409) {
      var n = addNotice('This cluster is no longer available. ', 'error');
      n.appendChild(link('/home', 'Go back to the cluster list'));
      n.appendChild(document.createTextNode('.'));
      return;
    }
    addError({
      403: 'Page expired: reload the page and try again.',
      413: 'Message too long',
      429: 'A reply is already running in this conversation'
    }[code] || 'Something went wrong sending your message. Try again, or contact your platform team.');
  }

  function withAgent(url) {
    return agentQuery ? url + '?' + agentQuery : url;
  }

  function conversationUrl() {
    return withAgent(chatUrl.replace(/\/chat$/, '/conversations/' + contextId));
  }

  // pageQuery is the cluster page's query for conversation c.
  function pageQuery(c) {
    return '?' + (agentQuery ? agentQuery + '&' : '') + 'c=' + c;
  }

  // adopt makes a new conversation resumable: the URL gains ?c= and the
  // sidebar gains an entry titled the way kagent titles it. It runs once
  // kagent has the conversation: on the reply's first event, or when its
  // transcript first loads.
  function adopt(text) {
    history.replaceState(null, '', pageQuery(contextId));
    syncFeedbackLinks();
    transcriptUrl = conversationUrl();
    if (!convs) return;
    var chars = Array.from(text);
    var a = link(pageQuery(contextId), '');
    a.setAttribute('aria-current', 'page');
    a.setAttribute('data-id', contextId);
    a.appendChild(el('span', 'title', chars.length > 20 ? chars.slice(0, 20).join('') + '...' : text));
    a.appendChild(el('span', 'when', 'now'));
    var cur = convs.querySelectorAll('a[aria-current]');
    for (var i = 0; i < cur.length; i++) cur[i].removeAttribute('aria-current');
    var li = el('li');
    li.appendChild(a);
    var first = convs.firstElementChild;
    if (first && first.classList.contains('group') && first.textContent === 'Today') {
      convs.insertBefore(li, first.nextSibling);
    } else {
      convs.insertBefore(li, first);
      convs.insertBefore(el('li', 'group', 'Today'), li);
    }
    paintRows();
  }

  // syncFeedbackLinks points the footer and user-menu feedback links, and
  // the strip's page, at the current URL (which adopt has just given ?c=).
  function syncFeedbackLinks() {
    page = location.pathname + location.search;
    var links = document.querySelectorAll('a[data-feedback-link]');
    for (var i = 0; i < links.length; i++) {
      var u = new URL(links[i].href);
      u.searchParams.set('from', page);
      links[i].href = u.pathname + u.search;
    }
  }

  async function send() {
    var text = msg.value.trim();
    if (!text || ctrl || locked || polling || pausing) return;
    hideFeedback();
    conflict = '';
    addUser(text);
    msg.value = '';
    updateCount();
    pending = text;
    await run({ text: text, context_id: contextId }, function () {
      msg.value = text;
      updateCount();
    });
  }

  // decide sends the decision on the paused step p, which then shows
  // read-only. If the portal refuses the request, the card comes back as the
  // user left it; if the step was decided or changed meanwhile (409), the
  // conversation is reloaded.
  async function decide(p, decisions, reasons, answers) {
    if (ctrl || locked || polling || !pausing) return;
    var live = pausing;
    live.card.hidden = true;
    pausing = null;
    conflict = '';
    var shown = addDecided(p, decisions, reasons, answers);
    var body = { context_id: contextId, task_id: p.task_id, decisions: decisions };
    if (Object.keys(reasons).length) body.reasons = reasons;
    if (answers) body.answers = answers;
    var back = false;
    await run(body, function () {
      back = true;
      shown.forEach(function (n) { n.remove(); });
      live.card.hidden = false;
      pausing = live;
    });
    if (back) return;
    live.card.remove();
    // Refused as stale: the reloading transcript shows what kagent has.
    if (conflict) shown.forEach(function (n) { n.remove(); });
  }

  // run posts body to the portal and renders the streamed reply. restore runs
  // if the portal refuses the request.
  async function run(body, restore) {
    open = last = null;
    errored = gotDone = started = mayRun = false;
    // Sending a message lifts the status poll's back-off.
    if (statusFails >= STATUS_TRIES) {
      statusFails = 0;
      checkStatus(false);
    }
    ctrl = new AbortController();
    var signal = ctrl.signal;
    var follow = false;  // kagent may still be running the turn
    var reload = false;  // the conversation changed under a decision
    var streamed = false; // the portal accepted the request (200)
    composer('streaming');
    showThinking();
    try {
      var resp = await fetch(withAgent(chatUrl), {
        method: 'POST', credentials: 'same-origin', signal: signal,
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf },
        body: JSON.stringify(body)
      });
      if (resp.status !== 200) {
        // A decision that no longer fits the step: the server says why.
        var why = '';
        if (body.decisions && (resp.status === 409 || resp.status === 403)) why = (await resp.text()).trim();
        if (resp.status === 409 && why && why !== 'cluster disconnected') {
          conflict = why;
          addNotice(why, 'warning');
          reload = true;
          return;
        }
        restore();
        // A 403 on a decision that isn't the CSRF check is kagent refusing
        // access: show the server's message, not "Page expired".
        if (resp.status === 403 && why && why !== 'invalid CSRF token') addError(why);
        else httpError(resp.status);
        return;
      }
      streamed = true;
      var reader = resp.body.getReader(), dec = new TextDecoder(), feed = parser();
      for (;;) {
        var r = await reader.read();
        if (r.done) break;
        feed(dec.decode(r.value, { stream: true }));
      }
      feed(dec.decode());
      if (!gotDone) {
        addError('The connection to the portal was cut before the reply finished.');
        follow = true;
      } else {
        follow = errored && mayRun;
      }
      // A decision whose reply failed may not have reached kagent: reload so
      // a still-pending card comes back instead of the decided badges.
      if (body.decisions && (errored || !gotDone)) reload = true;
    } catch (e) {
      if (signal.aborted) addNotice(STOPPED);
      else addError("Couldn't reach the portal. Check your connection and try again.");
      follow = true;
      if (body.decisions && streamed && !signal.aborted) reload = true;
    } finally {
      ctrl = null;
      hideThinking();
      settleSteps();
      if (locked) {
        // session expired: stay disabled
      } else if (reload) {
        reloadTranscript();
      } else if (follow) {
        followTurn();
      } else {
        ready(true);
        maybeFeedback();
      }
    }
  }

  // ---------- Feedback strip ----------

  // maybeFeedback shows "How was this session?" after a live reply that
  // finished cleanly, once per conversation (remembered in sessionStorage).
  function maybeFeedback() {
    if (!strip || !feedbackUrl || !gotDone || errored || pausing) return;
    var key = 'fb:' + contextId;
    try {
      if (sessionStorage.getItem(key)) return;
      sessionStorage.setItem(key, '1');
    } catch (e) { /* storage unavailable: show it anyway */ }
    showFeedback();
    announce('How was this session? Rate it from 1 to 5 above the message box.');
  }

  function announce(text) {
    if (fbLive) fbLive.textContent = text;
  }

  // hideFeedback clears the strip (unanswered or showing its thanks).
  function hideFeedback() {
    if (!strip || strip.hidden) return;
    strip.hidden = true;
    strip.textContent = '';
    announce('');
  }

  function showFeedback() {
    var rating = 0;
    strip.textContent = '';
    var row = el('div', 'feedback-row');
    row.appendChild(el('span', 'feedback-label', 'How was this session?'));
    var scale = el('div', 'rating-scale');
    scale.setAttribute('role', 'group');
    scale.setAttribute('aria-label', 'Rating from 1 (poor) to 5 (excellent)');
    var btns = [1, 2, 3, 4, 5].map(function (n) {
      var b = el('button', '', n === 1 ? '1 Poor' : n === 5 ? '5 Excellent' : String(n));
      b.type = 'button';
      b.setAttribute('aria-pressed', 'false');
      b.addEventListener('click', function () {
        rating = n;
        btns.forEach(function (o, i) { o.setAttribute('aria-pressed', i + 1 === n ? 'true' : 'false'); });
        extra.hidden = false;
      });
      scale.appendChild(b);
      return b;
    });
    row.appendChild(scale);
    var close = el('button', 'feedback-close', '\u00d7');
    close.type = 'button';
    close.setAttribute('aria-label', 'Dismiss');
    close.addEventListener('click', hideFeedback);
    row.appendChild(close);
    strip.appendChild(row);

    var extra = el('div', 'feedback-extra');
    extra.hidden = true;
    var comment = el('textarea');
    comment.rows = 2;
    comment.maxLength = 2000;
    comment.placeholder = 'Anything to add? (optional)';
    comment.setAttribute('aria-label', 'Comment (optional)');
    var actions = el('div', 'feedback-actions');
    var status = el('span', 'feedback-status');
    var skipBtn = el('button', 'btn', 'Skip');
    var sendFb = el('button', 'btn btn-primary', 'Send');
    skipBtn.type = sendFb.type = 'button';
    actions.appendChild(status);
    actions.appendChild(skipBtn);
    actions.appendChild(sendFb);
    extra.appendChild(comment);
    extra.appendChild(actions);
    strip.appendChild(extra);

    async function submit(withComment) {
      var all = btns.concat([skipBtn, sendFb, close]);
      all.forEach(function (b) { b.disabled = true; });
      status.textContent = '';
      announce('');
      var failed = "Couldn't send feedback";
      var body = new URLSearchParams();
      body.set('rating', String(rating));
      if (withComment) body.set('comment', comment.value);
      body.set('source', 'chat');
      body.set('from', page);
      body.set('conversation', contextId);
      try {
        var resp = await fetch(feedbackUrl, {
          method: 'POST', credentials: 'same-origin',
          headers: { 'X-CSRF-Token': csrf },
          body: body
        });
        if (resp.status === 204) {
          // The focused button is about to go: give the focus to the
          // composer rather than let it fall to <body>.
          var act = document.activeElement;
          var refocus = !act || act === document.body || strip.contains(act);
          strip.textContent = '';
          strip.appendChild(el('p', 'feedback-thanks', 'Thanks for your feedback'));
          announce('Thanks for your feedback');
          if (refocus && !msg.disabled) msg.focus();
          return;
        }
        // The rate limit's message (http.Error's plain-text body) says to wait.
        if (resp.status === 429) failed = (await resp.text()).trim() || failed;
      } catch (e) { /* fall through */ }
      status.textContent = failed;
      announce(failed);
      all.forEach(function (b) { b.disabled = false; });
    }
    skipBtn.addEventListener('click', function () { submit(false); });
    sendFb.addEventListener('click', function () { submit(true); });

    strip.hidden = false;
  }

  // followTurn keeps the composer disabled and follows the turn through its
  // transcript until kagent is done with it, so a second message can't start
  // a concurrent turn on the same conversation. A new conversation that
  // kagent never sent an event for may not exist: if its transcript is
  // missing, the composer just comes back.
  function followTurn() {
    composer('disabled');
    if (!transcriptUrl) {
      unconfirmed = true;
      transcriptUrl = conversationUrl();
    }
    polling = true;
    pollFails = 0;
    lastBody = null;
    setTimeout(loadTranscript, POLL_MS);
  }

  // reloadTranscript re-fetches the conversation now, then follows it like
  // followTurn while its last turn is running.
  function reloadTranscript() {
    composer('disabled');
    if (!transcriptUrl) transcriptUrl = conversationUrl();
    polling = true;
    pollFails = 0;
    lastBody = null;
    loadTranscript();
  }

  // stopFollowing gives the composer back without showing anything.
  function stopFollowing() {
    polling = unconfirmed = false;
    transcriptUrl = '';
    ready();
  }

  // ---------- Replay ----------

  // renderTranscript redraws the log. It keeps open tool panels open and
  // the scroll position, unless the reader was already at the bottom.
  function renderTranscript(tr) {
    var atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 48;
    var top = log.scrollTop;
    var opened = Object.create(null), openGroups = Object.create(null);
    for (var id in tools) {
      if (tools[id].el.open) opened[id] = true;
      if (tools[id].group.el.open) openGroups[id] = true;
    }
    log.setAttribute('aria-busy', 'true');
    clearLog();
    (tr.turns || []).forEach(function (t) {
      if (t.user) addUser(t.user);
      (t.items || []).forEach(function (it) {
        if (it.kind === 'text') {
          setAgentText(agentBubble(), it.text || '');
        } else if (it.kind === 'tool') {
          var rec = addTool(it);
          fillTool(rec, it);
          if (it.id && opened[it.id]) rec.el.open = true;
          if (it.id && openGroups[it.id]) rec.group.el.open = true;
        } else if (it.kind === 'notice') {
          addNotice(it.text);
        } else if (it.kind === 'ask') {
          addAnswered(it);
        } else if (it.kind === 'approval') {
          addApproval(it);
        }
      });
    });
    if (conflict) addNotice(conflict, 'warning');
    if (tr.pending) addPause(tr.pending);
    if (tr.running) addNotice('kagent is still working on this reply…', 'working');
    log.scrollTop = atBottom ? log.scrollHeight : top;
    setTimeout(function () { log.removeAttribute('aria-busy'); }, 0);
  }

  function historyFailed() {
    var stale = log.querySelectorAll('.notice.working');
    for (var i = 0; i < stale.length; i++) stale[i].remove();
    var n = addNotice("Couldn't load conversation history. ");
    n.appendChild(link(location.href, 'Retry'));
    ready();
  }

  // pollFailed retries a failed poll of a running turn a few times before
  // giving up; a first load fails at once.
  function pollFailed() {
    if (polling && ++pollFails < POLL_TRIES) {
      setTimeout(loadTranscript, POLL_MS);
      return;
    }
    if (unconfirmed) return stopFollowing();
    polling = false;
    historyFailed();
  }

  // loadTranscript renders the conversation and, while its last turn is
  // still running, re-fetches it every few seconds. The server ends running
  // once chat.max_duration has passed.
  async function loadTranscript() {
    var resp, body, tr;
    try {
      resp = await fetch(transcriptUrl, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
      if (resp.status === 200) {
        body = await resp.text();
        tr = JSON.parse(body);
      }
    } catch (e) {
      return pollFailed();
    }
    if (resp.status === 401) {
      polling = false;
      return expired();
    }
    if (resp.status === 404) {
      if (unconfirmed) return stopFollowing();
      polling = false;
      clearLog();
      var n = addNotice('Conversation not found. ');
      n.appendChild(link(withAgent(location.pathname), 'Start a new conversation'));
      return lock();
    }
    if (!tr) return pollFailed();
    pollFails = 0;
    if (unconfirmed) {
      unconfirmed = false;
      adopt(pending);
    }
    noteOpen(tr.running ? 'working' : tr.pending ? 'input-required' : 'completed');
    // An unchanged poll is not redrawn: no re-announcement, no scroll jump.
    if (body !== lastBody) {
      lastBody = body;
      renderTranscript(tr);
    }
    polling = !!tr.running;
    if (polling) {
      composer('disabled');
      setTimeout(loadTranscript, POLL_MS);
    } else {
      ready();
    }
  }

  // ---------- Sidebar dates ----------

  function relTime(t, now) {
    var m = Math.floor((now - t) / 60000);
    if (m < 1) return 'now';
    if (m < 60) return m + 'm';
    if (m < 1440) return Math.floor(m / 60) + 'h';
    if (m < 7 * 1440) return Math.floor(m / 1440) + 'd';
    var opts = { day: 'numeric', month: 'short' };
    if (t.getFullYear() !== now.getFullYear()) opts.year = 'numeric';
    return t.toLocaleDateString(undefined, opts);
  }

  // groupConvs sorts the server-rendered list into date groups, in local
  // time, keeping each group's order, and adds a relative time to each entry.
  function groupConvs() {
    if (!convs) return;
    var now = new Date();
    var day = function (n) { return new Date(now.getFullYear(), now.getMonth(), now.getDate() - n); };
    var bounds = [day(0), day(1), day(7)];
    var names = ['Today', 'Yesterday', 'Last 7 days', 'Older'];
    var groups = [[], [], [], []];
    var items = convs.querySelectorAll('li > a[data-updated]');
    if (!items.length) return paintRows();
    for (var i = 0; i < items.length; i++) {
      var a = items[i], t = new Date(a.dataset.updated), g = 3;
      if (a.dataset.updated && !isNaN(t)) {
        g = 0;
        while (g < 3 && t < bounds[g]) g++;
        a.appendChild(el('span', 'when', relTime(t, now)));
      }
      var title = el('span', 'title');
      while (a.firstChild && a.firstChild.nodeType === 3) title.appendChild(a.firstChild);
      a.insertBefore(title, a.firstChild);
      groups[g].push(a.parentNode);
    }
    convs.replaceChildren();
    groups.forEach(function (lis, g) {
      if (!lis.length) return;
      convs.appendChild(el('li', 'group', names[g]));
      lis.forEach(function (li) { convs.appendChild(li); });
    });
    paintRows();
  }

  // ---------- Conversation status ----------

  // The sidebar marks conversations that are running, waiting on the user,
  // or finished or failed since they were last opened. ConvStatus
  // (convstatus.js) holds the rules; this section feeds it and draws the
  // result. The watch list lives in sessionStorage, per cluster and agent, so
  // it survives navigating between conversations.
  var CS = window.ConvStatus || null;
  var SLOW_MS = 30000;      // how often input-required conversations are re-checked
  var STATUS_TRIES = 3;     // failed status requests in a row before backing off
  var statusKey = 'cs:' + chatUrl + '?' + (ds.agentQuery || '');
  var maxDurationMs = parseInt(ds.maxDurationMs, 10) || 1800000;
  var statusStore = null;
  try { statusStore = window.sessionStorage; } catch (e) { /* storage disabled */ }
  if (!statusStore) statusStore = { getItem: function () { return null; }, setItem: function () {} };
  var watch = CS ? CS.load(statusStore, statusKey) : { sweptAt: 0, ids: {} };
  var statusTimer = 0, statusBusy = false, statusFails = 0, slowAt = 0;
  var sessionGone = false;  // a 401 was seen: no more status requests
  var waitBox = document.getElementById('waiting'), waitKey = '';
  if (CS && contextId && transcriptUrl) {
    watch = CS.opened(watch, contextId);
    CS.save(statusStore, statusKey, watch);
  }

  var MARKER_TEXT = {
    working: 'kagent is working',
    needs: 'Needs your answer',
    done: 'Finished, not read yet',
    failed: 'Failed, not read yet'
  };
  var TICK = 'm4.5 10.5 3.5 3.5 7.5-8', BANG = 'M10 5v6M10 14.5v.01';

  // wireState maps an A2A task state to the status endpoint's words, or ''.
  function wireState(s) {
    if (s === 'submitted' || s === 'working') return 'working';
    if (s === 'input-required') return 'input-required';
    if (s === 'completed') return 'completed';
    if (s === 'failed' || s === 'rejected' || s === 'canceled') return 'failed';
    return '';
  }

  // noteOpen records the open conversation's own state (from its stream or
  // transcript), so a reply still running when the user leaves stays watched.
  // The open conversation never keeps a "finished" or "failed" marker.
  function noteOpen(wire) {
    if (!CS || !wire || !contextId) return;
    var res = {};
    res[contextId] = wire;
    watch = CS.opened(CS.apply(watch, res, Date.now(), maxDurationMs), contextId);
    CS.save(statusStore, statusKey, watch);
    paintRows();
  }

  function rowLinks() { return convs ? convs.querySelectorAll('a[data-id]') : []; }

  function rowIds() {
    var as = rowLinks(), ids = [];
    for (var i = 0; i < as.length; i++) ids.push(as[i].getAttribute('data-id'));
    return ids;
  }

  function markerNode(m) {
    if (m === 'working') return el('span', 'spinner');
    if (m === 'needs') return el('span', 'st-needs');
    return icon(m === 'done' ? TICK : BANG);
  }

  // paintRows sets each sidebar row's marker from the watch list. A row
  // whose marker hasn't changed is left alone, so spinners keep turning.
  function paintRows() {
    var as = rowLinks();
    for (var i = 0; i < as.length; i++) {
      var a = as[i], m = CS ? CS.marker(watch, a.getAttribute('data-id')) : '';
      if ((a.getAttribute('data-state') || '') === m) continue;
      var st = a.querySelector('.st'), sr = a.querySelector('.sr-only');
      if (!m) {
        a.removeAttribute('data-state');
        if (st) st.remove();
        if (sr) sr.remove();
        continue;
      }
      if (!st) {
        st = el('span', 'st');
        st.setAttribute('aria-hidden', 'true');
        a.appendChild(st);
      }
      if (!sr) sr = a.appendChild(el('span', 'sr-only'));
      st.replaceChildren(markerNode(m));
      // The leading space keeps the hidden text apart from the title in
      // the link's accessible name.
      sr.textContent = ' ' + MARKER_TEXT[m];
      a.setAttribute('data-state', m);
    }
    paintWaiting();
  }

  // paintWaiting shows which other conversation is waiting for the user's
  // answer: the first by sidebar order, and how many more. It is rebuilt
  // only when that changes, so the status region isn't re-announced.
  function paintWaiting() {
    if (!waitBox) return;
    var ids = CS ? CS.waiting(watch, rowIds(), contextId) : [];
    var first = null, as = rowLinks();
    for (var i = 0; ids.length && i < as.length; i++) {
      if (as[i].getAttribute('data-id') === ids[0]) first = as[i];
    }
    var title = '';
    if (first) title = (first.querySelector('.title') || first).textContent;
    var key = ids.length ? ids.length + '\n' + ids[0] + '\n' + title : '';
    if (key === waitKey) return;
    waitKey = key;
    waitBox.replaceChildren();
    if (!ids.length) {
      waitBox.hidden = true;
      return;
    }
    var dot = el('span', 'dot');
    dot.setAttribute('aria-hidden', 'true');
    var text = el('span');
    text.appendChild(el('b', '', title));
    text.appendChild(document.createTextNode(ids.length > 1
      ? ' and ' + (ids.length - 1) + ' more are waiting for your answer.'
      : ' is waiting for your answer.'));
    waitBox.appendChild(dot);
    waitBox.appendChild(text);
    waitBox.appendChild(link(pageQuery(ids[0]), 'Open'));
    waitBox.hidden = false;
  }

  // checkStatus asks the server about the conversations ConvStatus picks
  // (initial: the first check on page load), then schedules the next check.
  async function checkStatus(initial) {
    if (!CS || sessionGone || statusBusy) return;
    clearTimeout(statusTimer);
    statusTimer = 0;
    var now = Date.now();
    var slowDue = now - slowAt >= SLOW_MS;
    var ask = CS.toAsk(watch, rowIds(), contextId, now, { initial: !!initial, slowDue: slowDue });
    if (!ask.ids.length) return scheduleStatus();
    if (initial || slowDue) slowAt = now;
    var url = withAgent(chatUrl.replace(/\/chat$/, '/status')) + (agentQuery ? '&' : '?') + 'ids=' + ask.ids.join(',');
    var resp = null, res = null;
    statusBusy = true;
    try {
      resp = await fetch(url, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
      if (resp.status === 200) res = await resp.json();
    } catch (e) { /* counted below */ }
    statusBusy = false;
    if (sessionGone) return;
    if (resp && resp.status === 401) return expired();
    if (!res || typeof res !== 'object' || Array.isArray(res)) {
      statusFails++;
      return scheduleStatus();
    }
    statusFails = 0;
    var t = Date.now();
    watch = CS.apply(watch, res, t, maxDurationMs);
    if (ask.sweep) watch.sweptAt = t;
    CS.save(statusStore, statusKey, watch);
    paintRows();
    scheduleStatus();
  }

  // scheduleStatus sets the one status timer: every POLL_MS while another
  // conversation is working, every SLOW_MS while one only waits on the
  // user, none otherwise, while hidden, or after STATUS_TRIES failures.
  function scheduleStatus() {
    clearTimeout(statusTimer);
    statusTimer = 0;
    if (!CS || sessionGone || statusFails >= STATUS_TRIES || document.hidden) return;
    var working = false, needs = false;
    Object.keys(watch.ids).forEach(function (id) {
      if (id === contextId) return;  // the open one follows its own stream
      var s = watch.ids[id].state;
      if (s === 'working') working = true;
      else if (s === 'input-required') needs = true;
    });
    var delay;
    if (working) delay = POLL_MS;
    else if (needs) delay = Math.max(POLL_MS, slowAt + SLOW_MS - Date.now());
    else return;
    statusTimer = setTimeout(function () {
      statusTimer = 0;
      checkStatus(false);
    }, delay);
  }

  document.addEventListener('visibilitychange', function () {
    if (document.hidden) {
      clearTimeout(statusTimer);
      statusTimer = 0;
      return;
    }
    statusFails = 0;
    checkStatus(false);
  });

  // ---------- Wiring ----------

  sendBtn.addEventListener('click', send);
  // Starter questions on a new conversation send their full question.
  var starters = log.querySelectorAll('button.starter[data-prompt]');
  for (var si = 0; si < starters.length; si++) {
    starters[si].addEventListener('click', function (e) {
      msg.value = e.currentTarget.dataset.prompt;
      send();
    });
  }
  stopBtn.addEventListener('click', function () { if (ctrl) ctrl.abort(); });
  msg.addEventListener('input', updateCount);
  msg.addEventListener('keydown', function (e) {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
      e.preventDefault();
      send();
    }
  });

  groupConvs();
  checkStatus(true);
  updateCount();
  if (transcriptUrl) {
    composer('disabled');
    loadTranscript();
  } else {
    composer('idle');
  }
})();

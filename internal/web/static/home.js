// Cluster list: filter as the user types. After a short pause, fetch the same
// page with the new ?q= and swap in its results, count and site chips, so the
// server's Filter stays the single source of truth. Without JS, pressing Enter
// submits the form as before.
(function () {
  'use strict';
  var form = document.querySelector('form.search');
  var input = form && form.querySelector('input[name="q"]');
  if (!input || !window.fetch || !window.DOMParser) return;
  var DELAY_MS = 200;
  var timer = 0, inflight = null, last = input.value.trim();

  function swap(doc, sel) {
    var cur = document.querySelector(sel), next = doc.querySelector(sel);
    if (cur && next) cur.replaceWith(next);
  }

  function run() {
    var q = input.value.trim();
    if (q === last) return;
    last = q;
    var url = new URL(form.action, location.href);
    url.search = new URLSearchParams(new FormData(form)).toString();
    if (inflight) inflight.abort();
    inflight = new AbortController();
    fetch(url, { signal: inflight.signal, credentials: 'same-origin' })
      .then(function (res) {
        // A redirect means the session ended: follow it like a normal submit.
        if (res.redirected || !res.ok) { location.href = res.url || url; return; }
        return res.text().then(function (html) {
          var doc = new DOMParser().parseFromString(html, 'text/html');
          swap(doc, '#results');
          // Update the count in place: replacing a live region can silence it.
          var count = document.querySelector('.page-sub .count'), nc = doc.querySelector('.page-sub .count');
          if (count && nc) count.textContent = nc.textContent;
          swap(doc, 'form.search nav.chips');
          history.replaceState(null, '', url.pathname + url.search);
        });
      })
      .catch(function (err) { if (err.name !== 'AbortError') form.submit(); });
  }

  input.addEventListener('input', function () {
    clearTimeout(timer);
    timer = setTimeout(run, DELAY_MS);
  });
  form.addEventListener('submit', function (e) {
    e.preventDefault();
    clearTimeout(timer);
    run();
  });
})();

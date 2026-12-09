// Login page: cycle the "For example" question/answer pairs. One slide is
// visible at a time (the rest carry aria-hidden, which the CSS hides). The
// rotation pauses while the pointer is over them or the tab is in the background.
(function () {
  'use strict';
  var fig = document.querySelector('.example[data-interval-ms]');
  if (!fig) return;
  var slides = fig.querySelectorAll('.example-slide');
  var ms = parseInt(fig.dataset.intervalMs, 10);
  if (slides.length < 2 || !(ms > 0)) return;
  var current = 0, paused = false;
  setInterval(function () {
    if (paused || document.hidden) return;
    slides[current].setAttribute('aria-hidden', 'true');
    current = (current + 1) % slides.length;
    slides[current].removeAttribute('aria-hidden');
  }, ms);
  fig.addEventListener('mouseenter', function () { paused = true; });
  fig.addEventListener('mouseleave', function () { paused = false; });
})();

(function () {
  "use strict";

  var link = document.getElementById("wl-favicon");
  if (!link) return;

  var onHref = link.getAttribute("href");
  var offHref = link.getAttribute("data-off-href");
  if (!onHref || !offHref) return;

  var media = window.matchMedia ? window.matchMedia("(prefers-reduced-motion: reduce)") : null;
  if (media && media.matches) return;

  var showOn = true;
  var timer = null;

  function setIcon(on) {
    link.setAttribute("href", on ? onHref : offHref);
  }

  function tick() {
    showOn = !showOn;
    setIcon(showOn);
  }

  function start() {
    if (timer || document.visibilityState !== "visible") return;
    timer = window.setInterval(tick, 1500);
  }

  function stop() {
    if (timer) {
      window.clearInterval(timer);
      timer = null;
    }
    showOn = true;
    setIcon(true);
  }

  document.addEventListener("visibilitychange", function () {
    if (document.visibilityState === "visible") {
      start();
      return;
    }
    stop();
  });

  if (media && typeof media.addEventListener === "function") {
    media.addEventListener("change", function (event) {
      if (event.matches) {
        stop();
        return;
      }
      start();
    });
  }

  start();
})();

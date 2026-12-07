// "/weekly" and "/monthly": place each product's blocks (84 on /weekly, 84-93 on
// /monthly) on whole device pixels (bars.js), the same way as the overview bars,
// so the gaps are even at any scaling or zoom. Without this script the CSS grid
// in style.css lays the row out.
(function () {
  const fb = window.flashBars;
  const host = document.querySelector(".wk");
  if (!host) return;
  if (!fb) { console.error("bars.js is not loaded: the weekly bars keep the CSS grid"); return; }
  function layout() {
    const dpr = fb.pixelRatio();
    host.querySelectorAll(".wk-bars").forEach((el) => {
      const w = el.clientWidth || 0;
      const N = el.children.length; // blocks in this row
      if (!w || !N) return;
      const wDev = Math.floor(w * dpr);
      const key = [wDev, N, dpr].join(":");
      if (el.dataset.lay === key) return; // already placed
      const lay = fb.barLayout(wDev, N);
      fb.placeBars(el, N, lay, wDev, dpr);
      el.dataset.lay = key;
      if (lay.scroll) el.scrollLeft = el.scrollWidth; // newest block in view
    });
  }
  fb.watchLayout(host, layout);
  layout();
})();

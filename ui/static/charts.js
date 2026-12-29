// LiteMLflow UI — interactive line charts (no dependencies).
//
// LMFCharts.line(el, opts) draws into `el` and returns { update(opts) }.
//   opts.series  [{ name, points: [{ step, timestamp, value }], href? }]
//   opts.xMode   "step" | "time" | "relative"
//   opts.logY    draw a log10 y axis (non-positive values are left out)
//   opts.smooth  0..0.99, exponential moving average weight
//
// Colours come from the --series-N custom properties, in fixed order, so a
// series keeps its colour in both themes and when others are missing.
(function () {
  "use strict";

  const NS = "http://www.w3.org/2000/svg";
  const SERIES_COLORS = 6;
  const color = i => `var(--series-${(i % SERIES_COLORS) + 1})`;

  function svg(tag, attrs, parent) {
    const el = document.createElementNS(NS, tag);
    for (const k in attrs) el.setAttribute(k, attrs[k]);
    if (parent) parent.appendChild(el);
    return el;
  }
  function html(tag, cls, parent, text) {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (text != null) el.textContent = text;
    if (parent) parent.appendChild(el);
    return el;
  }

  function num(v) {
    if (v == null) return "—";
    if (!Number.isFinite(v)) return String(v);
    if (v === 0) return "0";
    const a = Math.abs(v);
    if (Number.isInteger(v) && a < 1e9) return String(v);
    if (a >= 1e6 || a < 1e-4) return v.toExponential(3).replace(/\.?0+e/, "e");
    return String(parseFloat(v.toPrecision(5)));
  }

  const pad2 = n => String(n).padStart(2, "0");
  function clock(ms, spanMs) {
    const d = new Date(ms);
    const day = `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;
    const hm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
    if (spanMs > 3 * 864e5) return day;
    if (spanMs > 864e5) return `${day} ${hm}`;
    return spanMs < 5 * 6e4 ? `${hm}:${pad2(d.getSeconds())}` : hm;
  }
  function elapsed(ms) {
    const s = ms / 1000;
    if (s < 1) return Math.round(ms) + "ms";
    if (s < 120) return parseFloat(s.toFixed(1)) + "s";
    if (s < 7200) return parseFloat((s / 60).toFixed(1)) + "m";
    if (s < 172800) return parseFloat((s / 3600).toFixed(1)) + "h";
    return parseFloat((s / 86400).toFixed(1)) + "d";
  }

  // Round tick positions covering [lo, hi]; integer=true never goes below 1.
  function ticks(lo, hi, count, integer) {
    if (!(hi > lo)) return [lo];
    const raw = (hi - lo) / count;
    const mag = Math.pow(10, Math.floor(Math.log10(raw)));
    let step = [1, 2, 2.5, 5, 10].map(m => m * mag).find(s => s >= raw) || raw;
    if (integer) step = Math.max(1, Math.round(step));
    const out = [];
    for (let i = Math.ceil(lo / step - 1e-9); i * step <= hi + step * 1e-9; i++) {
      out.push(parseFloat((i * step).toPrecision(12)));
    }
    return out;
  }
  // Round clock steps for elapsed time, in ms.
  function elapsedTicks(hi, count) {
    const nice = [1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 14400, 21600, 43200, 86400];
    const step = nice.find(s => s * 1000 >= hi / count);
    if (!step || hi < 2000) return ticks(0, hi, count);
    const out = [];
    for (let t = 0; t <= hi; t += step * 1000) out.push(t);
    return out;
  }
  function logTicks(lo, hi) {
    const out = [];
    // Under two decades powers of ten are too sparse: use 1-2-5 steps.
    if (hi - lo < 2) {
      for (let e = Math.floor(lo); e <= hi; e++) {
        [1, 2, 5].forEach(m => { const t = e + Math.log10(m); if (t >= lo && t <= hi) out.push(t); });
      }
      return out.length >= 2 ? out
        : ticks(Math.pow(10, lo), Math.pow(10, hi), 4).filter(v => v > 0).map(Math.log10);
    }
    for (let e = Math.floor(lo); e <= Math.ceil(hi); e++) if (e >= lo - 1e-9 && e <= hi + 1e-9) out.push(e);
    const every = Math.ceil(out.length / 6) || 1;
    return out.length >= 2 ? out.filter((_, i) => i % every === 0) : [lo, hi];
  }

  // Bias-corrected exponential moving average.
  function smoothed(values, w) {
    let last = 0, weight = 0;
    return values.map(v => {
      last = last * w + (1 - w) * v;
      weight = weight * w + (1 - w);
      return last / weight;
    });
  }

  function prepare(opts) {
    let hidden = 0;
    const series = opts.series.map((s, i) => {
      let pts = (s.points || []).filter(p => Number.isFinite(p.value));
      if (opts.logY) {
        const n = pts.length;
        pts = pts.filter(p => p.value > 0);
        hidden += n - pts.length;
      }
      const t0 = pts.reduce((m, p) => Math.min(m, p.timestamp), Infinity);
      const xOf = opts.xMode === "time" ? p => p.timestamp
        : opts.xMode === "relative" ? p => p.timestamp - t0
        : p => p.step || 0;
      pts = pts.map(p => ({ x: xOf(p), v: p.value, step: p.step || 0, ts: p.timestamp }))
        .sort((a, b) => a.x - b.x || a.ts - b.ts);
      const sm = opts.smooth > 0 && pts.length > 2 ? smoothed(pts.map(p => p.v), opts.smooth) : null;
      pts.forEach((p, k) => { p.y = sm ? sm[k] : p.v; });
      return { name: s.name, href: s.href, i, pts, smoothed: !!sm };
    });
    return { series, hidden };
  }

  function line(el, initial) {
    let opts = initial;
    el.classList.add("lmf-chart");
    el.textContent = "";
    const plot = html("div", "lmf-chart-plot", el);
    const tip = html("div", "lmf-chart-tip", plot);
    tip.hidden = true;
    const legend = html("div", "lmf-chart-legend", el);
    const note = html("div", "lmf-chart-note", el);
    let width = 0;
    let hover = null; // { move(px), key(delta), hide() } of the current drawing

    function draw() {
      const W = Math.max(220, Math.round(plot.clientWidth));
      width = plot.clientWidth;
      const H = opts.height || 200;
      const old = plot.querySelector("svg");
      if (old) old.remove();
      tip.hidden = true;
      hover = null;

      const { series, hidden } = prepare(opts);
      const live = series.filter(s => s.pts.length);
      const notes = [];
      if (opts.note) notes.push(opts.note);
      if (hidden) notes.push(`${hidden} non-positive value${hidden === 1 ? "" : "s"} not shown on a log axis`);
      note.textContent = notes.join(" · ");
      note.hidden = !notes.length;

      legend.textContent = "";
      legend.hidden = opts.series.length < 2;
      if (!legend.hidden) {
        series.forEach(s => {
          const item = html(s.href ? "a" : "span", "lmf-chart-key", legend);
          if (s.href) item.href = s.href;
          html("i", "", item).style.background = color(s.i);
          html("span", "", item, s.name + (s.pts.length ? "" : " (no data)"));
        });
      }

      const root = svg("svg", { width: W, height: H, viewBox: `0 0 ${W} ${H}`, role: "img", tabindex: 0,
        "aria-label": `${opts.title || "chart"}, ${live.length} series. Use the arrow keys to read values.` });
      plot.insertBefore(root, tip);
      if (!live.length) {
        svg("text", { x: W / 2, y: H / 2, "text-anchor": "middle", class: "lmf-axis-text" }, root)
          .textContent = opts.logY && hidden ? "No positive values" : "No data";
        return;
      }

      const ty = opts.logY ? v => Math.log10(v) : v => v;
      let x0 = Infinity, x1 = -Infinity, y0 = Infinity, y1 = -Infinity;
      live.forEach(s => s.pts.forEach(p => {
        x0 = Math.min(x0, p.x); x1 = Math.max(x1, p.x);
        // With smoothing the raw line is still drawn, so both must fit.
        y0 = Math.min(y0, ty(p.v), ty(p.y)); y1 = Math.max(y1, ty(p.v), ty(p.y));
      }));
      if (y0 === y1) { const d = Math.abs(y0) * 0.1 || 1; y0 -= d; y1 += d; }
      else { const d = (y1 - y0) * 0.05; y0 -= d; y1 += d; }
      const oneX = x0 === x1;

      const yt = opts.logY ? logTicks(y0, y1) : ticks(y0, y1, 4);
      const yLabel = t => num(opts.logY ? parseFloat(Math.pow(10, t).toPrecision(6)) : t);
      const L = Math.min(78, 14 + Math.max(...yt.map(t => yLabel(t).length)) * 6.6);
      const R = 14, T = 10, B = 24;
      const sx = x => oneX ? (L + W - R) / 2 : L + ((x - x0) / (x1 - x0)) * (W - L - R);
      const sy = v => H - B - ((ty(v) - y0) / (y1 - y0)) * (H - T - B);

      yt.forEach(t => {
        const y = H - B - ((t - y0) / (y1 - y0)) * (H - T - B);
        svg("line", { x1: L, x2: W - R, y1: y, y2: y, class: "lmf-grid" }, root);
        svg("text", { x: L - 6, y: y + 3.5, "text-anchor": "end", class: "lmf-axis-text" }, root).textContent = yLabel(t);
      });
      const xLabel = opts.xMode === "time" ? v => clock(v, x1 - x0)
        : opts.xMode === "relative" ? elapsed : num;
      const nx = Math.max(2, Math.floor((W - L - R) / 90));
      const xt = oneX ? [x0]
        : opts.xMode === "step" ? ticks(x0, x1, nx, true)
        : opts.xMode === "time" ? Array.from({ length: nx }, (_, i) => x0 + ((x1 - x0) * i) / (nx - 1))
        : elapsedTicks(x1, nx);
      xt.forEach(t => {
        const x = sx(t);
        svg("text", { x, y: H - 7, "text-anchor": x < L + 16 ? "start" : x > W - R - 16 ? "end" : "middle", class: "lmf-axis-text" }, root)
          .textContent = xLabel(t);
      });
      svg("line", { x1: L, x2: W - R, y1: H - B, y2: H - B, class: "lmf-axis" }, root);

      const path = (pts, k) => pts.map((p, i) => `${i ? "L" : "M"}${sx(p.x).toFixed(1)},${sy(p[k]).toFixed(1)}`).join("");
      live.forEach(s => {
        const stroke = `stroke:${color(s.i)}`;
        if (s.pts.length === 1) {
          svg("circle", { cx: sx(s.pts[0].x), cy: sy(s.pts[0].y), r: 4, style: `fill:${color(s.i)}` }, root);
          return;
        }
        if (s.smoothed) svg("path", { d: path(s.pts, "v"), class: "lmf-line lmf-line-raw", style: stroke }, root);
        svg("path", { d: path(s.pts, "y"), class: "lmf-line", style: stroke }, root);
        if (opts.markers) s.pts.forEach(p => svg("circle", { cx: sx(p.x), cy: sy(p.y), r: 3, style: `fill:${color(s.i)}`, class: "lmf-dot" }, root));
      });

      // ── Hover layer: crosshair snaps to the nearest x, one tooltip for all.
      const layer = svg("g", { visibility: "hidden", "pointer-events": "none" }, root);
      const cross = svg("line", { y1: T, y2: H - B, class: "lmf-cross" }, layer);
      const dots = live.map(s => svg("circle", { r: 4, class: "lmf-dot", style: `fill:${color(s.i)}` }, layer));
      const xs = [...new Set(live.flatMap(s => s.pts.map(p => p.x)))].sort((a, b) => a - b);
      const nearest = (arr, x, get) => {
        let lo = 0, hi = arr.length - 1;
        while (hi - lo > 1) { const m = (lo + hi) >> 1; if (get(arr[m]) <= x) lo = m; else hi = m; }
        return Math.abs(get(arr[lo]) - x) <= Math.abs(get(arr[hi]) - x) ? lo : hi;
      };
      let at = -1;
      const show = i => {
        at = Math.max(0, Math.min(xs.length - 1, i));
        const x = xs[at];
        const px = sx(x);
        cross.setAttribute("x1", px); cross.setAttribute("x2", px);
        layer.setAttribute("visibility", "visible");
        tip.textContent = "";
        let head = null;
        live.forEach((s, k) => {
          // Runs log at different x positions; a series joins the readout only
          // when it has a point close to the crosshair.
          const p = s.pts[nearest(s.pts, x, q => q.x)];
          const near = Math.abs(sx(p.x) - px) <= 12;
          dots[k].setAttribute("visibility", near ? "inherit" : "hidden");
          if (!near) return;
          dots[k].setAttribute("cx", sx(p.x)); dots[k].setAttribute("cy", sy(p.y));
          if (!head || p.x === x) head = p;
          const row = html("div", "lmf-tip-row", tip);
          html("i", "", row).style.background = color(s.i);
          html("b", "", row, num(p.v));
          if (s.smoothed) html("span", "", row, `(smoothed ${num(p.y)})`);
          if (opts.pointLabel) html("span", "", row, opts.pointLabel(p, s));
          else if (live.length > 1) html("span", "", row, s.name);
        });
        const d = new Date(head.ts);
        const when = `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}:${pad2(d.getSeconds())}`;
        const caption = opts.pointLabel ? when
          : opts.xMode === "relative" ? `${elapsed(x)} · step ${head.step}`
          : opts.xMode === "time" ? `${when} · step ${head.step}`
          : `step ${x}${live.length === 1 ? " · " + when : ""}`;
        tip.insertBefore(html("div", "lmf-tip-head", null, caption), tip.firstChild);
        tip.hidden = false;
        const tw = tip.offsetWidth;
        tip.style.left = Math.max(0, px + 12 + tw > W ? px - 12 - tw : px + 12) + "px";
        tip.style.top = T + "px";
      };
      hover = {
        move(px) {
          const x = oneX ? x0 : x0 + ((px - L) / (W - L - R)) * (x1 - x0);
          show(nearest(xs, x, v => v));
        },
        key(delta) { show(at < 0 ? (delta > 0 ? 0 : xs.length - 1) : at + delta); },
        hide() { at = -1; tip.hidden = true; layer.setAttribute("visibility", "hidden"); },
      };
    }

    plot.addEventListener("pointermove", e => {
      if (hover) hover.move(e.clientX - plot.getBoundingClientRect().left);
    });
    plot.addEventListener("pointerleave", () => { if (hover) hover.hide(); });
    plot.addEventListener("focusout", () => { if (hover) hover.hide(); });
    plot.addEventListener("keydown", e => {
      if (!hover || (e.key !== "ArrowLeft" && e.key !== "ArrowRight")) return;
      e.preventDefault();
      hover.key(e.key === "ArrowRight" ? 1 : -1);
    });

    draw();
    // Redraw at the real pixel width, so text and strokes never stretch.
    new ResizeObserver(() => { if (plot.clientWidth && plot.clientWidth !== width) draw(); }).observe(plot);
    return { update(next) { opts = Object.assign({}, opts, next); draw(); } };
  }

  window.LMFCharts = { line, num };
})();

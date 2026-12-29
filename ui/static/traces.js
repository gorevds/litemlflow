// LiteMLflow UI — trace inspector: span tree on a shared time axis plus a
// details pane (input, output, attributes, events, status, tokens).
//
// LMFTrace.render(el, spans) — spans as returned by /api/v1/traces/{id} and
// by /api/v1/runs/{id}/data.
(function () {
  "use strict";

  const INPUT_KEYS = ["mlflow.spanInputs", "input.value", "gen_ai.input.messages", "gen_ai.prompt", "llm.prompts",
    "llm.input_messages", "traceloop.entity.input", "inputs", "input", "prompt", "question", "query"];
  const OUTPUT_KEYS = ["mlflow.spanOutputs", "output.value", "gen_ai.output.messages", "gen_ai.completion", "llm.completions",
    "llm.output_messages", "traceloop.entity.output", "outputs", "output", "completion", "response", "answer"];
  const TOKENS_IN = ["gen_ai.usage.input_tokens", "gen_ai.usage.prompt_tokens", "llm.token_count.prompt", "llm.usage.prompt_tokens", "prompt_tokens", "input_tokens", "tokens.input", "tokens_in"];
  const TOKENS_OUT = ["gen_ai.usage.output_tokens", "gen_ai.usage.completion_tokens", "llm.token_count.completion", "llm.usage.completion_tokens", "completion_tokens", "output_tokens", "tokens.output", "tokens_out"];
  const MODEL_KEYS = ["gen_ai.response.model", "gen_ai.request.model", "llm.model_name", "model"];

  function html(tag, cls, parent, text) {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (text != null) el.textContent = text;
    if (parent) parent.appendChild(el);
    return el;
  }

  function duration(ns) {
    if (ns < 1e3) return Math.round(ns) + " ns";
    if (ns < 1e6) return (ns / 1e3).toFixed(1) + " µs";
    if (ns < 1e9) return (ns / 1e6).toFixed(1) + " ms";
    if (ns < 6e10) return (ns / 1e9).toFixed(2) + " s";
    return Math.floor(ns / 6e10) + "m " + Math.round((ns % 6e10) / 1e9) + "s";
  }

  // OTLP exporters write status 2 / "ERROR" / "STATUS_CODE_ERROR".
  const isError = s => /ERROR|^2$/i.test(s.status_code || "");
  const endOf = s => Math.max(s.end_time_ns || s.start_time_ns, s.start_time_ns);
  const pick = (attrs, keys) => keys.find(k => attrs[k] != null && attrs[k] !== "");

  // Strings holding JSON are shown indented; everything else as is.
  function pretty(v) {
    if (typeof v === "string") {
      const t = v.trim();
      if (/^[[{]/.test(t)) { try { return JSON.stringify(JSON.parse(t), null, 2); } catch { /* not JSON */ } }
      return v;
    }
    return typeof v === "object" ? JSON.stringify(v, null, 2) : String(v);
  }

  // Depth-first order. Spans whose parent is missing become roots, and a
  // parent cycle (broken exporter) still lists every span once.
  function tree(spans) {
    const ids = new Set(spans.map(s => s.id));
    const kids = new Map();
    const roots = [];
    const sorted = [...spans].sort((a, b) => a.start_time_ns - b.start_time_ns);
    sorted.forEach(s => {
      if (s.parent_id && s.parent_id !== s.id && ids.has(s.parent_id)) {
        if (!kids.has(s.parent_id)) kids.set(s.parent_id, []);
        kids.get(s.parent_id).push(s);
      } else roots.push(s);
    });
    const out = [];
    const seen = new Set();
    const walk = start => {
      const stack = [[start, 0, null]];
      while (stack.length) {
        const [s, depth, parent] = stack.pop();
        if (seen.has(s)) continue;
        seen.add(s);
        const children = (kids.get(s.id) || []).filter(c => !seen.has(c));
        const node = { span: s, depth, parent, hasKids: children.length > 0, open: true };
        out.push(node);
        for (let i = children.length - 1; i >= 0; i--) stack.push([children[i], depth + 1, node]);
      }
    };
    roots.forEach(walk);
    sorted.forEach(s => { if (!seen.has(s)) walk(s); });
    return out;
  }

  function render(el, spans) {
    el.textContent = "";
    if (!spans.length) {
      html("div", "empty card", el, "This trace has no spans.");
      return;
    }
    const nodes = tree(spans);
    const t0 = spans.reduce((m, s) => Math.min(m, s.start_time_ns), Infinity);
    const t1 = spans.reduce((m, s) => Math.max(m, endOf(s)), -Infinity);
    const total = Math.max(t1 - t0, 1);
    const errors = spans.filter(isError).length;
    const sum = keys => spans.reduce((n, s) => {
      const k = pick(s.attributes || {}, keys);
      return n + (k ? Number(s.attributes[k]) || 0 : 0);
    }, 0);
    const tokens = sum(TOKENS_IN) + sum(TOKENS_OUT);

    const facts = html("div", "trace-facts", el);
    const fact = (label, value, cls) => {
      const f = html("span", cls || "", facts);
      html("b", "", f, value);
      f.append(" " + label);
    };
    fact("total", duration(t1 - t0));
    fact(spans.length === 1 ? "span" : "spans", String(spans.length));
    if (errors) fact(errors === 1 ? "error" : "errors", String(errors), "trace-bad");
    if (tokens) fact("tokens in all spans", tokens.toLocaleString("en-US"));

    const box = html("div", "trace-box card", el);
    const list = html("div", "trace-list", box);
    list.setAttribute("role", "tree");
    list.setAttribute("aria-label", "Spans");
    const pane = html("div", "trace-pane", box);

    let current = null;
    const visible = n => { for (let p = n.parent; p; p = p.parent) if (!p.open) return false; return true; };
    const refresh = () => nodes.forEach(n => {
      n.row.hidden = !visible(n);
      if (n.hasKids) {
        n.toggle.textContent = n.open ? "▾" : "▸";
        n.row.setAttribute("aria-expanded", String(n.open));
      }
    });
    const select = (n, focus) => {
      if (current) { current.row.classList.remove("selected"); current.row.tabIndex = -1; current.row.setAttribute("aria-selected", "false"); }
      current = n;
      n.row.classList.add("selected");
      n.row.tabIndex = 0;
      n.row.setAttribute("aria-selected", "true");
      if (focus) n.row.focus();
      details(pane, n.span, t0);
    };

    nodes.forEach(n => {
      const s = n.span;
      const bad = isError(s);
      n.row = html("div", "trace-row" + (bad ? " trace-err" : ""), list);
      n.row.setAttribute("role", "treeitem");
      n.row.setAttribute("aria-level", String(n.depth + 1));
      n.row.setAttribute("aria-selected", "false");
      n.row.tabIndex = -1;
      const name = html("div", "trace-name", n.row);
      name.style.paddingLeft = Math.min(n.depth, 12) * 14 + "px";
      n.toggle = html("span", "trace-toggle", name, "");
      html("span", "trace-label", name, s.name || "(unnamed)").title = s.name || "";
      if (bad) html("span", "trace-bad", name, "✕ error");
      if (s.span_kind && !/^(internal|unspecified)$/i.test(s.span_kind)) html("span", "kind-pill", name, s.span_kind);
      const track = html("div", "trace-track", n.row);
      const bar = html("div", "trace-bar", track);
      const left = ((s.start_time_ns - t0) / total) * 100;
      const w = ((endOf(s) - s.start_time_ns) / total) * 100;
      bar.style.left = Math.min(left, 99.5) + "%";
      bar.style.width = Math.max(Math.min(w, 100 - left), 0.5) + "%";
      html("div", "trace-dur", n.row, s.end_time_ns ? duration(endOf(s) - s.start_time_ns) : "open");
      n.row.addEventListener("click", e => {
        if (e.target === n.toggle && n.hasKids) { n.open = !n.open; refresh(); }
        select(n, true);
      });
    });

    list.addEventListener("keydown", e => {
      const shown = nodes.filter(visible);
      const i = shown.indexOf(current);
      let next = null;
      if (e.key === "ArrowDown" || e.key === "j") next = shown[i + 1];
      else if (e.key === "ArrowUp" || e.key === "k") next = shown[i - 1];
      else if (e.key === "Home") next = shown[0];
      else if (e.key === "End") next = shown[shown.length - 1];
      else if (e.key === "ArrowLeft") {
        if (current.hasKids && current.open) { current.open = false; refresh(); } else next = current.parent;
      } else if (e.key === "ArrowRight") {
        if (current.hasKids && !current.open) { current.open = true; refresh(); } else if (current.hasKids) next = shown[i + 1];
      } else return;
      e.preventDefault();
      e.stopPropagation(); // j/k are global shortcuts too
      if (next) select(next, true);
    });

    refresh();
    // Open on the first failure when there is one: that is what people look for.
    select(nodes.find(n => isError(n.span)) || nodes[0], false);
  }

  function block(parent, title, value) {
    const text = pretty(value);
    const head = html("div", "trace-block-head", parent);
    html("h3", "", head, title);
    const btn = html("button", "btn-ghost btn-sm", head, "Copy");
    btn.addEventListener("click", () => {
      if (window.LMF && window.LMF.copy) window.LMF.copy(text, title + " copied");
    });
    html("pre", "trace-pre", parent, text);
  }

  function details(pane, s, t0) {
    pane.textContent = "";
    pane.scrollTop = 0;
    const attrs = s.attributes || {};
    html("h2", "", pane, s.name || "(unnamed)");

    const facts = html("div", "trace-facts", pane);
    const fact = (label, value) => {
      const f = html("span", "", facts);
      f.append(label + " ");
      html("b", "", f, value);
    };
    fact("Duration", s.end_time_ns ? duration(endOf(s) - s.start_time_ns) : "not finished");
    fact("Starts at", "+" + duration(s.start_time_ns - t0));
    const model = pick(attrs, MODEL_KEYS);
    if (model) fact("Model", String(attrs[model]));
    const ti = pick(attrs, TOKENS_IN), to = pick(attrs, TOKENS_OUT);
    if (ti || to) fact("Tokens", `${ti ? attrs[ti] : "?"} in / ${to ? attrs[to] : "?"} out`);

    if (isError(s)) {
      const e = html("div", "trace-error", pane);
      html("b", "", e, "✕ Error");
      if (s.status_message) html("div", "", e, s.status_message);
    }

    const inKey = pick(attrs, INPUT_KEYS), outKey = pick(attrs, OUTPUT_KEYS);
    if (inKey) block(pane, "Input", attrs[inKey]);
    if (outKey) block(pane, "Output", attrs[outKey]);

    const rest = Object.keys(attrs).filter(k => k !== inKey && k !== outKey).sort();
    if (rest.length) {
      html("h3", "", pane, "Attributes");
      const table = html("table", "kv-table", pane);
      rest.forEach(k => {
        const tr = html("tr", "", table);
        html("td", "", tr, k);
        html("td", "trace-val", tr, pretty(attrs[k]));
      });
    }

    const events = s.events || [];
    if (events.length) {
      html("h3", "", pane, "Events");
      events.forEach(ev => {
        const row = html("div", "trace-event", pane);
        html("b", "", row, ev.name || "event");
        const at = Number(ev.time_ns);
        if (at) html("span", "u-muted-xs", row, " +" + duration(Math.max(0, at - s.start_time_ns)));
        const ea = ev.attributes || {};
        if (Object.keys(ea).length) {
          html("pre", "trace-pre", row, Object.keys(ea).map(k => `${k}: ${pretty(ea[k])}`).join("\n"));
        }
      });
    }

    html("h3", "", pane, "Identifiers");
    const ids = html("table", "kv-table", pane);
    [["Span", s.id], ["Parent", s.parent_id], ["Trace", s.trace_id]].forEach(([k, v]) => {
      if (!v) return;
      const tr = html("tr", "", ids);
      html("td", "", tr, k);
      html("td", "trace-val", tr, v);
    });
  }

  window.LMFTrace = { render, duration };
})();

// LiteMLflow UI — vanilla JS SPA.
//
// Three principles:
// 1. Zero build step (the binary serves these files as-is via go:embed).
// 2. Server-side downsampling for big metric series; the UI just renders.
// 3. No external network calls — all data comes from the same origin.

(function () {
  "use strict";

  const $ = (sel, parent = document) => parent.querySelector(sel);
  const $$ = (sel, parent = document) => Array.from(parent.querySelectorAll(sel));

  // ─── Embed mode ─────────────────────────────────────────────────────────────
  if (new URLSearchParams(location.search).get("embed") === "1") {
    document.body.setAttribute("data-embed", "1");
  }

  // ─── Bulk-select state (survives re-renders) ─────────────────────────────────
  const BulkSelect = {
    _checked: new Set(), // run_id strings
    _expID: null,

    reset(expID) {
      if (this._expID !== expID) {
        this._checked.clear();
        this._expID = expID;
      }
    },

    toggle(id) {
      if (this._checked.has(id)) this._checked.delete(id);
      else this._checked.add(id);
    },

    has(id) { return this._checked.has(id); },
    list()  { return Array.from(this._checked); },
    size()  { return this._checked.size; },
    clear() { this._checked.clear(); },
  };

  // ─── Workspace ───────────────────────────────────────────────────────────────
  const Workspace = {
    _current: getCookie("lmf_workspace") || "default",

    get() { return this._current; },

    set(ws) {
      this._current = ws;
      setCookie("lmf_workspace", ws, 365);
    },

    header() {
      return this._current && this._current !== "default"
        ? { "X-Workspace": this._current }
        : {};
    },
  };

  // ─── Utilities ───────────────────────────────────────────────────────────────
  function getCookie(name) {
    const m = document.cookie.match(new RegExp("(?:^|; )" + name + "=([^;]*)"));
    return m ? decodeURIComponent(m[1]) : "";
  }

  function setCookie(name, value, days) {
    const d = new Date();
    d.setTime(d.getTime() + days * 864e5);
    document.cookie = `${name}=${encodeURIComponent(value)};expires=${d.toUTCString()};path=/;SameSite=Lax`;
  }

  // request is fetch() + workspace header + a readable error on non-2xx. The
  // server explains failures in {error_code, message}; show that, not just
  // "400 Bad Request".
  async function request(url, init) {
    init = Object.assign({}, init);
    init.headers = Object.assign(
      { "Content-Type": "application/json" },
      Workspace.header(),
      init.headers || {}
    );
    const r = await fetch(url, init);
    if (r.ok) return r;
    let msg = "";
    try {
      const body = await r.json();
      msg = body.message || body.error || "";
    } catch { /* no JSON body */ }
    if (r.status === 401 && msg.includes("/auth/oidc/start")) oidcLogin();
    const err = new Error(msg || `${r.status} ${r.statusText}`);
    err.status = r.status;
    throw err;
  }
  const fetchJSON = (url, init) => request(url, init).then(r => r.json());
  // For calls whose response may have no JSON body (DELETE → 204).
  const fetchOK = request;

  const postJSON = (url, body) => fetchJSON(url, { method: "POST", body: JSON.stringify(body || {}) });

  // An expired OIDC session: send the browser through login once and come back
  // to the same page. The timestamp stops a redirect loop if login does not help.
  function oidcLogin() {
    const last = Number(sessionStorage.getItem("litemlflow.oidcAt")) || 0;
    if (Date.now() - last < 60000) return;
    sessionStorage.setItem("litemlflow.oidcAt", String(Date.now()));
    location.href = "/api/v1/auth/oidc/start?return_to=" +
      encodeURIComponent(location.pathname + location.search + location.hash);
  }

  const errText = err => escapeHTML(err && err.message ? err.message : String(err));

  // Run fn over items a few at a time; one failure does not stop the rest.
  async function runAll(items, fn, onProgress) {
    const failed = [];
    let next = 0, done = 0;
    const worker = async () => {
      while (next < items.length) {
        const item = items[next++];
        try { await fn(item); } catch (err) { failed.push(err); }
        if (onProgress) onProgress(++done);
      }
    };
    await Promise.all(Array.from({ length: Math.min(6, items.length) }, worker));
    return failed;
  }

  // Follow next_page_token until the list ends (or `cap` items).
  async function fetchAllPages(load, cap) {
    const out = [];
    let token = "";
    do {
      const page = await load(token);
      out.push(...page.items);
      token = page.next || "";
    } while (token && out.length < cap);
    return { items: out, truncated: !!token };
  }

  const fetchExperiments = () => fetchAllPages(async token => {
    const d = await fetchJSON("/api/2.0/mlflow/experiments/search?max_results=1000" +
      (token ? "&page_token=" + encodeURIComponent(token) : ""));
    return { items: d.experiments || [], next: d.next_page_token };
  }, 20000).then(r => r.items.filter(e => e.lifecycle_stage === "active"));

  // navigator.clipboard exists only on https and localhost; self-hosted
  // servers are often reached over plain http.
  async function copyText(text, message) {
    let ok = false;
    try { await navigator.clipboard.writeText(text); ok = true; } catch {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.style.cssText = "position:fixed;opacity:0";
      ($(".modal-backdrop .modal") || document.body).appendChild(ta);
      ta.select();
      try { ok = document.execCommand("copy"); } catch { /* unsupported */ }
      ta.remove();
    }
    showToast(ok ? (message || "Copied") : "Could not copy — select the text and copy it by hand", !ok);
    return ok;
  }

  function download(name, type, content) {
    const a = document.createElement("a");
    a.href = URL.createObjectURL(new Blob([content], { type }));
    a.download = name;
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
  }

  // Path segments may hold "#", "?" or "%"; slashes stay separators.
  const encodePath = p => p.split("/").map(encodeURIComponent).join("/");

  const hashQuery = () => new URLSearchParams(location.hash.split("?")[1] || "");

  function escapeHTML(s) {
    return String(s).replace(/[&<>"']/g, ch => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
    })[ch]);
  }

  const pad2 = n => String(n).padStart(2, "0");

  // Local time, like the clock of whoever is reading.
  function formatTime(ms) {
    if (!ms) return "—";
    const d = new Date(ms);
    return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ` +
      `${pad2(d.getHours())}:${pad2(d.getMinutes())}:${pad2(d.getSeconds())}`;
  }
  // Value for <input type="datetime-local">, which also works in local time.
  const toLocalInput = ms => formatTime(ms).replace(" ", "T");

  const formatNum = v => window.LMFCharts.num(v);

  // clampInt parses `v` as an integer and clamps to [lo, hi]. Falls back
  // to `dflt` if parse fails. Used by the lineage page's depth/fanout knobs.
  function clampInt(v, lo, hi, dflt) {
    const n = parseInt(v, 10);
    if (Number.isNaN(n)) return dflt;
    return Math.min(hi, Math.max(lo, n));
  }

  function formatDuration(ms) {
    if (ms == null || Number.isNaN(ms)) return "—";
    if (ms < 1000) return Math.max(0, Math.round(ms)) + "ms";
    const s = ms / 1000;
    if (s < 60) return s.toFixed(1) + "s";
    const m = Math.floor(s / 60);
    if (m < 60) return m + "m " + Math.floor(s % 60) + "s";
    const h = Math.floor(m / 60);
    if (h < 48) return h + "h " + (m % 60) + "m";
    return Math.floor(h / 24) + "d " + (h % 24) + "h";
  }

  // ─── Tiny safe inline Markdown renderer ──────────────────────────────────────
  // Whitelist: bold (**text**), italic (*text*), inline code (`text`),
  // code blocks (```...```), links ([text](url)), unordered lists (- item),
  // and paragraphs. NO raw HTML pass-through.
  function renderMarkdown(md) {
    if (!md) return "";
    const lines = md.split("\n");
    const out = [];
    let inCode = false;
    let inList = false;

    for (let i = 0; i < lines.length; i++) {
      let line = lines[i];

      // Fenced code block toggle
      if (line.startsWith("```")) {
        if (inCode) {
          out.push("</code></pre>");
          inCode = false;
        } else {
          if (inList) { out.push("</ul>"); inList = false; }
          out.push('<pre class="md-code"><code>');
          inCode = true;
        }
        continue;
      }
      if (inCode) {
        out.push(escapeHTML(line) + "\n");
        continue;
      }

      // Unordered list items
      if (line.match(/^[-*+] /)) {
        if (!inList) { out.push("<ul>"); inList = true; }
        out.push("<li>" + inlineMarkdown(line.slice(2)) + "</li>");
        continue;
      }
      if (inList && line.trim() !== "") {
        // continuation indented items
        if (line.match(/^\s+[-*+] /)) {
          out.push("<li>" + inlineMarkdown(line.trimStart().slice(2)) + "</li>");
          continue;
        }
      }
      if (inList) { out.push("</ul>"); inList = false; }

      // Headings
      if (line.startsWith("# "))  { out.push("<h3>" + inlineMarkdown(line.slice(2)) + "</h3>"); continue; }
      if (line.startsWith("## ")) { out.push("<h4>" + inlineMarkdown(line.slice(3)) + "</h4>"); continue; }
      if (line.startsWith("### ")) { out.push("<h5>" + inlineMarkdown(line.slice(4)) + "</h5>"); continue; }

      // Blank line → paragraph break
      if (line.trim() === "") {
        out.push("<br/>");
        continue;
      }

      out.push("<p>" + inlineMarkdown(line) + "</p>");
    }
    if (inList) out.push("</ul>");
    if (inCode) out.push("</code></pre>");
    return out.join("");
  }

  function inlineMarkdown(text) {
    // Process inline code first to prevent double-escaping.
    // Split on backtick spans, escape & render.
    const parts = text.split(/(`[^`]+`)/g);
    return parts.map((part, i) => {
      if (i % 2 === 1) {
        // inline code
        return "<code>" + escapeHTML(part.slice(1, -1)) + "</code>";
      }
      let s = escapeHTML(part);
      // Bold
      s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
      // Italic (single star, not already consumed by bold)
      s = s.replace(/\*([^*]+)\*/g, "<em>$1</em>");
      // Links [text](url) — allow only http/https/mailto hrefs
      s = s.replace(/\[([^\]]+)\]\((https?:\/\/[^)]+|mailto:[^)]+)\)/g,
        '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
      return s;
    }).join("");
  }

  // ─── Toast notification ───────────────────────────────────────────────────────
  function showToast(msg, isError) {
    $$(".lmf-toast").forEach(t => t.remove());
    const el = document.createElement("div");
    el.className = "lmf-toast" + (isError ? " lmf-toast--error" : "");
    el.setAttribute("role", isError ? "alert" : "status");
    el.textContent = msg;
    document.body.appendChild(el);
    // Force reflow so the transition fires.
    el.getBoundingClientRect();
    el.classList.add("lmf-toast--show");
    setTimeout(() => {
      el.classList.remove("lmf-toast--show");
      setTimeout(() => el.remove(), 300);
    }, isError ? 6000 : 2200);
  }
  const showError = (what, err) => showToast(`${what}: ${err && err.message ? err.message : err}`, true);

  // ─── Column picker state ─────────────────────────────────────────────────────
  const ColumnPicker = {
    _builtin: [
      { id: "name", label: "Name", locked: true, order: "attributes.run_name" },
      { id: "status", label: "Status", order: "attributes.status" },
      { id: "started", label: "Started", order: "attributes.start_time" },
      { id: "duration", label: "Duration" },
      { id: "id", label: "Run ID" },
      { id: "end_time", label: "Ended", order: "attributes.end_time" },
    ],
    _key(expID) { return `litemlflow.columns.${expID}`; },
    _saved(expID) {
      const v = Prefs.getJSON(this._key(expID), null);
      return Array.isArray(v) ? v : null;
    },

    // extras: [{id: "metric.loss", label: "loss", kind: "metric", order}, ...]
    // autoIDs: extras to show until the user picks columns.
    load(expID, extras, autoIDs) {
      const on = this._saved(expID) || ["name", "status", "started", "duration", ...autoIDs];
      return [...this._builtin.map(c => ({ ...c, kind: "" })), ...extras]
        .map(c => ({ ...c, enabled: !!c.locked || on.includes(c.id) }));
    },

    save(expID, cols) {
      // Keep picks that are not on screen now (filtered-out runs, later pages).
      const shown = new Set(cols.map(c => c.id));
      const hidden = (this._saved(expID) || []).filter(id => !shown.has(id));
      Prefs.setJSON(this._key(expID), [...cols.filter(c => c.enabled).map(c => c.id), ...hidden]);
    },
  };

  // ─── Keyboard shortcuts ───────────────────────────────────────────────────────
  const Shortcuts = {
    _chordFirst: null,
    _chordTimer: null,

    _isTyping() {
      const el = document.activeElement;
      if (!el) return false;
      const tag = el.tagName.toLowerCase();
      return tag === "input" || tag === "textarea" || tag === "select" || el.isContentEditable;
    },

    init() {
      document.addEventListener("keydown", e => this._handle(e));
    },

    _handle(e) {
      // Ignore modifier-only or when typing (except ctrl/cmd+K which we handle)
      const mod = e.ctrlKey || e.metaKey;
      if (mod && e.key === "k") {
        e.preventDefault();
        CommandPalette.open();
        return;
      }
      if (mod || e.altKey || this._isTyping()) return;

      const key = e.key;
      // An open dialog owns the keyboard; Escape is handled in App.init.
      if ($(".modal-backdrop")) return;

      // Handle chord second
      if (this._chordFirst === "g") {
        clearTimeout(this._chordTimer);
        this._chordFirst = null;
        if (key === "e") { location.hash = "#/experiments"; return; }
        if (key === "t") { location.hash = "#/traces"; return; }
        if (key === "p") { location.hash = "#/prompts"; return; }
        if (key === "d") { location.hash = "#/datasets"; return; }
        if (key === "h") { location.hash = "#/about"; return; }
      }

      switch (key) {
        case "?":
          e.preventDefault();
          ShortcutHelp.toggle();
          break;
        case "g":
          this._chordFirst = "g";
          this._chordTimer = setTimeout(() => { this._chordFirst = null; }, 1000);
          break;
        case "Escape":
          ShortcutHelp.close();
          CommandPalette.close();
          this._clearSelection();
          break;
        case "j":
          e.preventDefault();
          this._moveSelection(1);
          break;
        case "k":
          e.preventDefault();
          this._moveSelection(-1);
          break;
        case "Enter":
          this._activateSelected();
          break;
        case "/":
          e.preventDefault();
          this._focusSearch();
          break;
      }
    },

    _getRows() {
      return $$("[data-row-index]", $("#app"));
    },

    // Position in document order: data-row-index repeats across grouped tables.
    _moveSelection(delta) {
      const rows = this._getRows().filter(r => r.offsetParent !== null);
      if (!rows.length) return;
      const cur = rows.findIndex(r => r.hasAttribute("data-selected"));
      const idx = Math.max(0, Math.min(rows.length - 1, cur + delta));
      rows.forEach(r => r.removeAttribute("data-selected"));
      rows[idx].setAttribute("data-selected", "");
      rows[idx].scrollIntoView({ block: "nearest" });
    },

    _activateSelected() {
      // Enter on a focused control belongs to that control.
      if (document.activeElement && document.activeElement.closest("a, button, summary, [tabindex]")) return;
      const sel = $("[data-selected]", $("#app"));
      if (sel) sel.click();
    },

    _clearSelection() {
      $$("[data-selected]", $("#app")).forEach(r => r.removeAttribute("data-selected"));
    },

    _focusSearch() {
      const inp = $("input[type=search], input[type=text]", $("#app"));
      if (inp) inp.focus();
    },
  };

  // ─── Shortcut help overlay ────────────────────────────────────────────────────
  const ShortcutHelp = {
    _el: null,

    _ensure() {
      if (this._el) return;
      const el = document.createElement("div");
      el.className = "shortcut-overlay";
      el.id = "shortcut-overlay";
      el.innerHTML = `
        <div class="shortcut-modal" role="dialog" aria-modal="true" aria-label="Keyboard shortcuts">
          <div class="shortcut-modal-header">
            <strong>Keyboard shortcuts</strong>
            <button class="modal-close" id="shortcut-close" aria-label="Close">✕</button>
          </div>
          <table class="shortcut-table">
            <tbody>
              <tr><td><kbd>?</kbd></td><td>Show this help</td></tr>
              <tr><td><kbd>g</kbd> <kbd>e</kbd></td><td>Go to Experiments</td></tr>
              <tr><td><kbd>g</kbd> <kbd>t</kbd></td><td>Go to Traces</td></tr>
              <tr><td><kbd>g</kbd> <kbd>p</kbd></td><td>Go to Prompts</td></tr>
              <tr><td><kbd>g</kbd> <kbd>d</kbd></td><td>Go to Datasets</td></tr>
              <tr><td><kbd>g</kbd> <kbd>h</kbd></td><td>Go to About</td></tr>
              <tr><td><kbd>j</kbd> / <kbd>k</kbd></td><td>Move selection down / up</td></tr>
              <tr><td><kbd>Enter</kbd></td><td>Open selected row</td></tr>
              <tr><td><kbd>Esc</kbd></td><td>Close modal / clear selection</td></tr>
              <tr><td><kbd>⌘K</kbd> / <kbd>Ctrl+K</kbd></td><td>Open command palette</td></tr>
              <tr><td><kbd>/</kbd></td><td>Focus search</td></tr>
            </tbody>
          </table>
        </div>`;
      document.body.appendChild(el);
      this._el = el;
      el.addEventListener("click", ev => {
        if (ev.target === el || ev.target.id === "shortcut-close") this.close();
      });
    },

    toggle() {
      this._ensure();
      this._el.classList.toggle("open");
    },

    close() {
      if (this._el) this._el.classList.remove("open");
    },
  };

  // ─── Command palette ──────────────────────────────────────────────────────────
  const CommandPalette = {
    _el: null,
    _items: [],
    _cursor: 0,
    _debTimer: null,

    _staticCmds: [
      { label: "Go to: experiments",   action: () => { location.hash = "#/experiments"; } },
      { label: "Go to: traces",        action: () => { location.hash = "#/traces"; } },
      { label: "Go to: prompts",       action: () => { location.hash = "#/prompts"; } },
      { label: "Go to: datasets",      action: () => { location.hash = "#/datasets"; } },
      { label: "Go to: dashboards",    action: () => { location.hash = "#/dashboards"; } },
      { label: "Go to: analytics",     action: () => { location.hash = "#/analytics"; } },
      { label: "Go to: webhooks",      action: () => { location.hash = "#/webhooks"; } },
      { label: "Go to: federation",    action: () => { location.hash = "#/federation"; } },
      { label: "Toggle theme",          action: () => { $("#theme-toggle").click(); } },
      { label: "Open API: /metrics",    action: () => { window.open("/metrics", "_blank"); } },
      { label: "Open API: /version",    action: () => { window.open("/version", "_blank"); } },
      { label: "Copy: tracking URI",    action: () => copyText(location.origin, "Tracking URI copied") },
    ],

    _ensure() {
      if (this._el) return;
      const el = document.createElement("div");
      el.className = "palette-overlay";
      el.id = "palette-overlay";
      el.innerHTML = `
        <div class="palette-modal" role="dialog" aria-modal="true" aria-label="Search">
          <input type="text" id="palette-input" placeholder="Search experiments, runs, prompts…" aria-label="Search" autocomplete="off" />
          <label class="palette-fed" title="Search across federated peers (slower)">
            <input type="checkbox" id="palette-federated" /> Federated
          </label>
          <ul class="palette-list" id="palette-list"></ul>
        </div>`;
      document.body.appendChild(el);
      this._el = el;

      el.addEventListener("click", ev => { if (ev.target === el) this.close(); });

      const input = $("#palette-input");
      input.addEventListener("keydown", e => {
        if (e.key === "Escape") { this.close(); return; }
        if (e.key === "ArrowDown") { e.preventDefault(); this._moveCursor(1); return; }
        if (e.key === "ArrowUp")   { e.preventDefault(); this._moveCursor(-1); return; }
        if (e.key === "Enter") {
          e.preventDefault();
          // Typed faster than the search: wait for the results of this text.
          clearTimeout(this._debTimer);
          const q = input.value.trim();
          if (q === this._shown) this._activate();
          else this._search(q).then(() => { if (q === this._shown && input.value.trim() === q) this._activate(); });
          return;
        }
      });
      input.addEventListener("input", () => {
        clearTimeout(this._debTimer);
        this._debTimer = setTimeout(() => this._search(input.value.trim()), 200);
      });
      const fed = $("#palette-federated");
      // Persist the preference so power users don't have to toggle every time.
      fed.checked = localStorage.getItem("litemlflow.federatedSearch") === "1";
      fed.addEventListener("change", () => {
        localStorage.setItem("litemlflow.federatedSearch", fed.checked ? "1" : "0");
        this._search(input.value.trim());
      });
    },

    open() {
      this._ensure();
      this._el.classList.add("open");
      const input = $("#palette-input");
      input.value = "";
      this._shown = null;
      this._search("");
      setTimeout(() => input.focus(), 30);
    },

    close() {
      if (this._el) this._el.classList.remove("open");
    },

    async _search(query) {
      const seq = this._seq = (this._seq || 0) + 1;
      // Static commands are filtered client-side; server hits are already
      // matched by the server (on fields the label may not show, e.g. ids).
      const ql = (query || "").toLowerCase();
      let items = query
        ? this._staticCmds.filter(i => i.label.toLowerCase().includes(ql))
        : [...this._staticCmds];

      if (query) {
        try {
          // Use the new /api/v1/search endpoint for cross-entity search
          const qs = new URLSearchParams({ q: query, kind: "all" });
          const fedBox = $("#palette-federated");
          if (fedBox && fedBox.checked) qs.set("federated", "1");
          const data = await fetchJSON(`/api/v1/search?${qs}`);
          const tag = inst => inst ? ` <span class="palette-origin">${escapeHTML(inst)}</span>` : "";
          const hits = (data.items || []).map(item => {
            if (item.kind === "experiment") {
              // Federated hits include `instance` so the user knows which
              // server owns the row. Local hits get tagged too when the
              // response is federated, otherwise the pill is suppressed.
              const remote = item.instance && data.federated;
              return {
                label: `Experiment: ${item.name}`,
                instance: item.instance,
                action: () => {
                  if (remote && item.url && item.url.startsWith("http")) { window.open(item.url, "_blank"); return; }
                  location.hash = item.url || `#/experiments/${item.id}`;
                },
                _badge: tag(remote ? item.instance : ""),
              };
            }
            if (item.kind === "run") {
              const remote = item.instance && data.federated;
              return {
                label: `Run: ${item.name || item.id.slice(0, 8)} (${item.subtitle || ""})`,
                action: () => {
                  if (remote && item.url && item.url.startsWith("http")) { window.open(item.url, "_blank"); return; }
                  location.hash = item.url;
                },
                _badge: tag(remote ? item.instance : ""),
              };
            }
            if (item.kind === "prompt") {
              return {
                label: `Prompt: ${item.name}`,
                action: () => { location.hash = item.url; },
                _badge: "",
              };
            }
            return null;
          }).filter(Boolean);
          items = [...hits, ...items];
          if (data.partial) {
            items.unshift({
              label: "⚠︎ Some peers failed to respond — results may be incomplete",
              action: () => { location.hash = "#/federation"; },
              _badge: "",
            });
          }
        } catch (err) {
          items.unshift({ label: `Search failed: ${err.message}`, action: () => {}, _badge: "" });
        }
        if (seq !== this._seq) return; // a newer query is already running
      }

      this._shown = query || "";
      this._items = items.slice(0, 12);
      this._cursor = 0;
      this._render();
    },

    _render() {
      const list = $("#palette-list");
      if (!list) return;
      list.innerHTML = this._items.map((item, i) =>
        `<li class="palette-item${i === this._cursor ? " palette-item--active" : ""}" data-idx="${i}">${escapeHTML(item.label)}${item._badge || ""}</li>`
      ).join("");
      $$(".palette-item", list).forEach(li => {
        li.addEventListener("mouseenter", () => {
          this._cursor = parseInt(li.dataset.idx, 10);
          $$(".palette-item", list).forEach(x => x.classList.toggle("palette-item--active", x === li));
        });
        li.addEventListener("click", () => {
          this._cursor = parseInt(li.dataset.idx, 10);
          this._activate();
        });
      });
    },

    _moveCursor(delta) {
      if (!this._items.length) return;
      this._cursor = (this._cursor + delta + this._items.length) % this._items.length;
      this._render();
    },

    _activate() {
      const item = this._items[this._cursor];
      if (item) { this.close(); item.action(); }
    },
  };

  // ─── Server features (T4.22 multi-tenant gate, future flags) ────────────
  // Read once from /version and cached on window for the lifetime of the
  // page. Front-end falls back to "all flags off" if /version hasn't
  // resolved yet — UI degrades gracefully instead of blocking on a fetch.
  const Features = {
    _cache: { multi_tenant: false, _version: "dev" },
    async init() {
      try {
        const data = await fetch("/version").then(r => r.json());
        if (data && typeof data.features === "object") {
          Object.assign(this._cache, data.features);
        }
        if (data && typeof data.version === "string") {
          this._cache._version = data.version;
        }
      } catch {}
    },
    multiTenant() { return !!this._cache.multi_tenant; },
  };

  // ─── Workspace selector ───────────────────────────────────────────────────────
  const WorkspaceSelector = {
    async init() {
      // T4.22: skip entirely if the server hasn't enabled the multi-tenant
      // UI surface. The engine still runs (RBAC + workspace middleware
      // are inert for solo MLE) — this just hides the selector + member
      // pages that would otherwise add visual noise for the hero user.
      if (!Features.multiTenant()) return;

      let workspaces = [];
      try {
        const data = await fetchJSON("/api/v1/workspaces");
        if (Array.isArray(data.workspaces)) workspaces = data.workspaces;
      } catch { /* endpoint may not exist yet; graceful fallback */ }

      // Single-tenant case: only the default workspace exists. Hide the
      // selector entirely — it adds no information and looks like noise.
      const cur = Workspace.get();
      const isSingleDefault = workspaces.length <= 1 &&
        (workspaces.length === 0 || workspaces[0].id === "default") &&
        cur === "default";
      if (isSingleDefault) return;

      // Make sure the current workspace is represented even if it isn't in
      // the list (e.g., user typed a stale ID into localStorage).
      if (!workspaces.find(ws => ws.id === cur)) {
        workspaces = [{ id: cur, name: cur }, ...workspaces];
      }

      const select = document.createElement("select");
      select.id = "workspace-select";
      select.className = "workspace-select";
      select.title = "Active workspace";
      select.innerHTML = workspaces.map(ws =>
        `<option value="${escapeHTML(ws.id)}"${ws.id === cur ? " selected" : ""}>${escapeHTML(ws.name || ws.id)}</option>`
      ).join("");

      select.addEventListener("change", () => {
        Workspace.set(select.value);
        App.route();
      });

      $(".actions").prepend(select);
    },
  };

  // ─── Modal a11y + Confirm/Prompt helpers (Tier 1 / B3) ──────────────────────
  //
  // Existing modals (`_showPromptCreateModal`, `_showNewProjectModal`,
  // `_showMoveProjectModal`, `_showDatasetUploadModal`, `_showAddWidgetModal`)
  // build their own bodies and attach a `.modal-backdrop` div to the DOM. They
  // were not focus-trapped, lacked role=dialog/aria-modal, and tabbing leaked
  // to the page beneath. Rather than rewrite all five callers, this helper
  // elevates EVERY `.modal-backdrop` once it lands in the DOM:
  //
  //   - sets role="dialog" + aria-modal="true" on the inner .modal element
  //   - links aria-labelledby to the first <h2> via auto-generated id
  //   - traps Tab/Shift+Tab inside the backdrop
  //   - moves focus to the first focusable element on open
  //   - restores focus to whatever was active before the modal opened
  //
  // Modal.confirm() and Modal.prompt() are async replacements for the native
  // confirm() / prompt() used in destructive flows (delete run, delete
  // webhook, soft-delete dataset, name a saved analytics query). They build
  // their own .modal-backdrop so the same machinery applies.
  const Modal = (() => {
    const FOCUSABLE = 'a[href], button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';
    let labelSeq = 0;
    const previousFocus = new WeakMap();

    // Apply a11y attributes + focus trap whenever a .modal-backdrop is added.
    const mo = new MutationObserver((muts) => {
      for (const m of muts) {
        for (const node of m.addedNodes) {
          if (node.nodeType !== 1) continue;
          if (node.classList && node.classList.contains("modal-backdrop")) {
            arm(node);
          }
        }
      }
    });

    const arm = (backdrop) => {
      const card = backdrop.querySelector(".modal");
      if (!card) return;
      card.setAttribute("role", "dialog");
      card.setAttribute("aria-modal", "true");
      // Label the dialog by the first heading inside it.
      const heading = card.querySelector("h2, h1, h3");
      if (heading) {
        const id = "lmf-modal-label-" + (++labelSeq);
        heading.id = heading.id || id;
        card.setAttribute("aria-labelledby", heading.id);
      }
      // Remember the trigger element so we can restore focus on close.
      previousFocus.set(backdrop, document.activeElement);
      // Move focus into the modal — first focusable element, falling back
      // to the modal card itself.
      const firstFocusable = card.querySelector(FOCUSABLE);
      setTimeout(() => {
        (firstFocusable || card).focus();
      }, 0);
      if (!firstFocusable) {
        card.tabIndex = -1; // allow programmatic focus
      }
      // Tab / Shift+Tab loop inside the backdrop. We attach to the
      // backdrop (capture phase) so it runs before any per-input handlers.
      backdrop.addEventListener("keydown", (e) => {
        if (e.key !== "Tab") return;
        const focusables = Array.from(card.querySelectorAll(FOCUSABLE)).filter(el => !el.disabled && el.offsetParent !== null);
        if (focusables.length === 0) {
          e.preventDefault();
          return;
        }
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        if (e.shiftKey && document.activeElement === first) {
          e.preventDefault();
          last.focus();
        } else if (!e.shiftKey && document.activeElement === last) {
          e.preventDefault();
          first.focus();
        }
      });
      // Restore focus when the backdrop is removed.
      const removalObserver = new MutationObserver((rmMuts) => {
        for (const rm of rmMuts) {
          for (const removed of rm.removedNodes) {
            if (removed === backdrop) {
              const prev = previousFocus.get(backdrop);
              if (prev && prev.isConnected && typeof prev.focus === "function") {
                try { prev.focus(); } catch {}
              }
              removalObserver.disconnect();
              return;
            }
          }
        }
      });
      removalObserver.observe(backdrop.parentNode || document.body, { childList: true });
    };

    const init = () => {
      mo.observe(document.body, { childList: true, subtree: false });
    };

    // ----- Confirm / Prompt -----
    //
    // Both return Promises — destructive flows can `await` them rather than
    // using the synchronous, blocking, ugly browser dialogs.

    const confirm = ({ title, message, primaryLabel, danger }) => {
      return new Promise((resolve) => {
        const wrap = document.createElement("div");
        wrap.className = "modal-backdrop";
        wrap.innerHTML = `
          <div class="card modal" style="max-width:440px">
            <h2 style="margin-top:0">${escapeHTML(title || "Confirm")}</h2>
            <p style="color:var(--fg-muted);margin:0 0 16px">${escapeHTML(message || "Are you sure?")}</p>
            <div style="display:flex;gap:8px;justify-content:flex-end">
              <button data-modal-cancel>Cancel</button>
              <button data-modal-ok class="${danger ? "btn-danger" : "btn-primary"}">${escapeHTML(primaryLabel || (danger ? "Delete" : "OK"))}</button>
            </div>
          </div>`;
        document.body.appendChild(wrap);

        const close = (result) => {
          wrap.remove();
          resolve(result);
        };
        wrap._dismiss = () => close(false);
        wrap.addEventListener("click", (e) => {
          if (e.target === wrap) close(false);
        });
        wrap.querySelector("[data-modal-cancel]").addEventListener("click", () => close(false));
        wrap.querySelector("[data-modal-ok]").addEventListener("click", () => close(true));
        // No Enter handler: the focused button takes it. The first button is
        // Cancel, so a stray Enter never confirms a deletion.
      });
    };

    const prompt = ({ title, label, placeholder, defaultValue }) => {
      return new Promise((resolve) => {
        const wrap = document.createElement("div");
        wrap.className = "modal-backdrop";
        wrap.innerHTML = `
          <div class="card modal" style="max-width:440px">
            <h2 style="margin-top:0">${escapeHTML(title || "Input")}</h2>
            <table class="form-table">
              <tr>
                <th><label for="lmf-prompt-input">${escapeHTML(label || "Value")}</label></th>
                <td><input type="text" id="lmf-prompt-input" placeholder="${escapeHTML(placeholder || "")}" value="${escapeHTML(defaultValue || "")}" style="width:100%"/></td>
              </tr>
            </table>
            <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:8px">
              <button data-modal-cancel>Cancel</button>
              <button data-modal-ok class="btn-primary">OK</button>
            </div>
          </div>`;
        document.body.appendChild(wrap);
        const input = wrap.querySelector("#lmf-prompt-input");
        const close = (result) => {
          wrap.remove();
          resolve(result);
        };
        wrap._dismiss = () => close(null);
        wrap.addEventListener("click", (e) => {
          if (e.target === wrap) close(null);
        });
        wrap.querySelector("[data-modal-cancel]").addEventListener("click", () => close(null));
        wrap.querySelector("[data-modal-ok]").addEventListener("click", () => close(input.value));
        input.addEventListener("keydown", (e) => {
          if (e.key === "Enter") { e.preventDefault(); close(input.value); }
        });
      });
    };

    // Shows a value the server reveals only once. No dismissal by a stray click.
    const secret = ({ title, message, secret: value }) => new Promise(resolve => {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      wrap.innerHTML = `
        <div class="card modal" style="max-width:520px">
          <h2 class="u-mt-0">${escapeHTML(title)}</h2>
          <p class="u-muted-sm">${escapeHTML(message)}</p>
          <pre class="secret-value">${escapeHTML(value)}</pre>
          <div class="u-row-end"><button data-copy class="btn-primary">Copy</button><button data-done>Done</button></div>
        </div>`;
      document.body.appendChild(wrap);
      const close = () => { wrap.remove(); resolve(); };
      wrap._dismiss = close;
      wrap.querySelector("[data-copy]").addEventListener("click", () => copyText(value, "Secret copied"));
      wrap.querySelector("[data-done]").addEventListener("click", close);
    });

    return { init, confirm, prompt, secret };
  })();

  // ─── Prefs namespace (Tier 1 / B3 follow-up) ────────────────────────────────
  // Centralises localStorage access. Keys follow `litemlflow.<scope>.<key>`.
  // Everywhere across app.js that touches localStorage directly is a candidate
  // for migration (~18 sites at last count) — done piecemeal during T2/T3.
  const Prefs = {
    getJSON(key, def) {
      try {
        const v = localStorage.getItem(key);
        if (v == null) return def;
        return JSON.parse(v);
      } catch { return def; }
    },
    setJSON(key, val) {
      try { localStorage.setItem(key, JSON.stringify(val)); } catch {}
    },
    getString(key, def) {
      const v = localStorage.getItem(key);
      return v == null ? (def || "") : v;
    },
    setString(key, val) {
      try { localStorage.setItem(key, val); } catch {}
    },
    remove(key) {
      try { localStorage.removeItem(key); } catch {}
    },
  };

  // ─── Main App ─────────────────────────────────────────────────────────────────
  const App = {
    _cleanup: [],

    // Register work to undo when the current page is left (timers, listeners).
    onLeave(fn) { this._cleanup.push(fn); },

    init() {
      // Modal a11y observer (focus trap + role=dialog + restore-focus).
      Modal.init();

      // Theme
      const stored = localStorage.getItem("litemlflow.theme");
      if (stored) document.documentElement.setAttribute("data-theme", stored);
      $("#theme-toggle").addEventListener("click", () => {
        const cur = document.documentElement.getAttribute("data-theme");
        const next = cur === "dark" ? "light" : "dark";
        document.documentElement.setAttribute("data-theme", next);
        localStorage.setItem("litemlflow.theme", next);
      });

      // Header search button — opens the command palette (also bound to ⌘K).
      const paletteTrigger = $("#palette-trigger");
      if (paletteTrigger) {
        paletteTrigger.addEventListener("click", () => CommandPalette.open());
      }
      // Footer "Shortcuts (?)" link — opens the keyboard help modal.
      const footerShortcuts = $("#footer-shortcuts");
      if (footerShortcuts) {
        footerShortcuts.addEventListener("click", (e) => {
          e.preventDefault();
          ShortcutHelp.toggle();
        });
      }

      // Global Escape: close any open modal-backdrop. Modal helpers use
      // the same .modal-backdrop class, so one listener serves all of them.
      document.addEventListener("keydown", (e) => {
        if (e.key !== "Escape") return;
        const backdrops = document.querySelectorAll(".modal-backdrop");
        if (backdrops.length) {
          // Close the topmost (last-added) so a nested confirm doesn't
          // wipe the parent.
          const top = backdrops[backdrops.length - 1];
          if (top._dismiss) top._dismiss(); else top.remove();
          e.stopImmediatePropagation();
        }
      });

      // T4.22 final-review fix: feature flags must resolve BEFORE the
      // workspace selector queries them — otherwise --enable-multi-tenant
      // never lights up on first paint. Single fetch, both consumers.
      Features.init().then(() => {
        $("#version").textContent = (Features._cache._version) || "dev";
        $("#nav-workspaces").hidden = !Features.multiTenant();
        // Without the selector nobody could leave a workspace remembered from
        // an earlier multi-tenant setup.
        if (!Features.multiTenant() && Workspace.get() !== "default") {
          Workspace.set("default");
          this.route();
        } else if (/^#\/(workspaces|about)/.test(location.hash)) {
          this.route(); // these pages show the flags just loaded
        }
        // Workspace selector is gated on multi_tenant; init AFTER the
        // flags have resolved so the gate sees the real value.
        WorkspaceSelector.init();
      });

      // Keyboard shortcuts
      Shortcuts.init();

      // "More" menu: close after a choice, on outside click and on Escape.
      document.addEventListener("click", e => {
        $$("details.menu[open]").forEach(d => {
          if (!d.contains(e.target) || e.target.closest("a")) d.open = false;
        });
      });
      document.addEventListener("keydown", e => {
        if (e.key === "Escape") $$("details.menu[open]").forEach(d => { d.open = false; $("summary", d).focus(); });
      });

      // Sticky table headers sit right under the app header, whatever its height.
      const header = $(".app-header");
      new ResizeObserver(() => {
        document.documentElement.style.setProperty("--header-h", header.offsetHeight + "px");
      }).observe(header);

      // Hash-based router
      window.addEventListener("hashchange", () => this.route());
      this.route();
    },

    title(t) { document.title = t ? `${t} · LiteMLflow` : "LiteMLflow"; },

    route() {
      const hash = (window.location.hash || "#/experiments").slice(1);
      // Views read their own ?query (as_of, direction, ids, ...) from
      // location.hash; route on the path only, or anchored patterns like the
      // run route never match once a query is present.
      const path = hash.split("?")[0];
      const dec = (s) => { try { return decodeURIComponent(s); } catch { return s; } };

      this._cleanup.splice(0).forEach(fn => fn());
      $$(".modal-backdrop").forEach(m => { if (m._dismiss) m._dismiss(); else m.remove(); });

      // Every page gets a fresh #app. A slow response for the page just left
      // then writes into a detached node; `main.isConnected` tells it to stop.
      const old = $("#app");
      const main = old.cloneNode(false);
      main.innerHTML = '<div class="loading">Loading…</div>';
      old.replaceWith(main);
      if (path !== this._path) window.scrollTo(0, 0);
      this._path = path;

      const section = path.split("/")[1] || "experiments";
      $$(".app-header nav a").forEach(a => {
        const on = a.getAttribute("href") === "#/" + section;
        a.classList.toggle("active", on);
        if (on) a.setAttribute("aria-current", "page"); else a.removeAttribute("aria-current");
      });
      const more = $("#nav-more");
      more.classList.toggle("active", !!$("a.active", more));
      this.title(section[0].toUpperCase() + section.slice(1));

      // Remove stale bulk bar
      const bar = $("#bulk-action-bar");
      if (bar) bar.remove();

      const expMatch      = path.match(/^\/experiments\/(\d+)$/);
      const runMatch      = path.match(/^\/experiments\/(\d+)\/runs\/([0-9a-f]+)$/);
      const lineageMatch  = path.match(/^\/experiments\/(\d+)\/runs\/([0-9a-f]+)\/lineage$/);
      const cmpMatch      = path.match(/^\/experiments\/(\d+)\/compare/);
      const promptMatch   = path.match(/^\/prompts\/(.+)$/);
      const wsMembersMatch = path.match(/^\/workspaces\/([^/]+)\/members$/);
      const dashMatch      = path.match(/^\/dashboards\/(.+)$/);

      if (lineageMatch)    return this.renderRunLineage(parseInt(lineageMatch[1], 10), lineageMatch[2]);
      if (runMatch)        return this.renderRun(parseInt(runMatch[1], 10), runMatch[2]);
      if (cmpMatch)        return this.renderCompare(parseInt(cmpMatch[1], 10));
      if (expMatch)        return this.renderExperiment(parseInt(expMatch[1], 10));
      const traceMatch = path.match(/^\/traces\/([^/]+)$/);
      if (traceMatch)      return this.renderTrace(dec(traceMatch[1]));
      if (path.startsWith("/traces")) return this.renderTraces();
      if (promptMatch)     return this.renderPromptDetail(dec(promptMatch[1]));
      if (wsMembersMatch)  return this.renderWorkspaceMembers(dec(wsMembersMatch[1]));
      if (dashMatch)       return this.renderDashboard(dec(dashMatch[1]));
      if (hash.startsWith("/workspaces")) return this.renderWorkspaces();
      if (hash.startsWith("/prompts")) return this.renderPrompts();
      if (hash.startsWith("/about"))   return this.renderAbout();
      if (hash.startsWith("/webhooks")) return this.renderWebhooks();
      if (hash.startsWith("/dashboards")) return this.renderDashboardsIndex();
      if (hash.startsWith("/analytics")) return this.renderAnalytics();
      if (hash.startsWith("/federation")) return this.renderFederation();
      // Lineage links deep-link as #/datasets/<name>/v<N>; the detail page
      // lists every version, so drop the version suffix (names are
      // percent-encoded, so a literal "/" can only be this separator).
      const dsDetail = path.match(/^\/datasets\/([^/]+)(?:\/v\d+)?$/);
      if (dsDetail) return this.renderDatasetDetail(dec(dsDetail[1]));
      if (hash.startsWith("/datasets")) return this.renderDatasetsIndex();
      return this.renderExperiments();
    },

    // ── Experiments list ─────────────────────────────────────────────────────
    async renderExperiments() {
      const main = $("#app");
      try {
        const [data, projectsRes] = await Promise.all([
          fetchExperiments(),
          // Projects endpoint is best-effort — older servers won't have it.
          fetchJSON("/api/v1/projects").catch(() => ({ projects: [] })),
        ]);
        if (!main.isConnected) return;
        const exps = data;
        if (exps.length === 0) {
          main.innerHTML = `
            <h1>Experiments</h1>
            <div class="empty card">No experiments yet. Log one from Python:<br/>
              <pre style="text-align:left">import mlflow
mlflow.set_tracking_uri("${location.origin}")
mlflow.set_experiment("first-experiment")
with mlflow.start_run():
    mlflow.log_metric("loss", 0.42)</pre>
            </div>`;
          return;
        }

        // Pull lmf.project tag out of each experiment for grouping.
        const PROJ_KEY = "lmf.project";
        const projectOf = e => ((e.tags || []).find(t => t.key === PROJ_KEY) || {}).value || "";
        const projects = projectsRes.projects || [];

        // View mode is preserved in localStorage so the user's last choice survives reload.
        const groupKey = "litemlflow.experiments.groupBy";
        let groupBy = localStorage.getItem(groupKey) || (projects.length > 0 ? "project" : "flat");

        // Active-project chip filter (separate from groupBy).
        const filterKey = "litemlflow.experiments.projectFilter";
        let projectFilter = localStorage.getItem(filterKey) || ""; // "" = no filter

        // Build the canonical list of project names from the live exps so it
        // matches the data on screen (the /projects endpoint is best-effort).
        const knownProjects = (() => {
          const set = new Set();
          exps.forEach(e => { const p = projectOf(e); if (p) set.add(p); });
          return Array.from(set).sort();
        })();

        // The remembered project may have been renamed or emptied since.
        if (projectFilter && projectFilter !== "__none__" && !knownProjects.includes(projectFilter)) {
          projectFilter = "";
          localStorage.removeItem(filterKey);
        }

        const rowHTML = (e, i) => {
          const proj = projectOf(e);
          const otherTags = (e.tags || []).filter(t => t.key !== PROJ_KEY);
          return `
            <tr data-row-index="${i}" data-exp-id="${e.experiment_id}">
              <td class="mono">${e.experiment_id}</td>
              <td>
                <a href="#/experiments/${e.experiment_id}">${escapeHTML(e.name)}</a>
                ${proj && !(groupBy === "project" && !projectFilter) ? ` <span class="proj-pill" title="Project">${escapeHTML(proj)}</span>` : ""}
                <button class="proj-move-btn" data-move-id="${e.experiment_id}" data-current-proj="${escapeHTML(proj)}" title="Assign or change project">${proj ? "Move…" : "+ Project"}</button>
              </td>
              <td>${formatTime(e.creation_time)}</td>
              <td>${formatTime(e.last_update_time)}</td>
              <td>${otherTags.map(t => `<span class="tag">${escapeHTML(t.key)}=${escapeHTML(t.value)}</span>`).join(" ")}</td>
            </tr>`;
        };

        // Group sections (one <table> per project) when groupBy === 'project'.
        // When a filter is active we always render flat (only one bucket would show).
        const renderGrouped = () => {
          const buckets = new Map();
          finalExps.forEach(e => {
            const p = projectOf(e);
            if (!buckets.has(p)) buckets.set(p, []);
            buckets.get(p).push(e);
          });
          const names = Array.from(buckets.keys()).sort((a, b) => {
            if (a === "" && b !== "") return 1;
            if (b === "" && a !== "") return -1;
            return a.localeCompare(b);
          });
          return names.map(name => {
            const list = buckets.get(name);
            const heading = name === "" ? "No project" : name;
            const rows = list.map(rowHTML).join("");
            return `
              <h2 class="proj-heading">${escapeHTML(heading)} <span class="proj-count">${list.length}</span></h2>
              <div class="card table-card" style="margin-bottom:18px">
                <table class="exp-table">
                  <thead><tr><th>ID</th><th>Name</th><th>Created</th><th>Updated</th><th>Tags</th></tr></thead>
                  <tbody>${rows}</tbody>
                </table>
              </div>`;
          }).join("");
        };

        // Project filter chips: All + each known project + "Unassigned".
        const chipsHTML = (() => {
          const chip = (label, value, count) => `
            <button class="proj-chip ${projectFilter === value ? "active" : ""}" data-proj-filter="${escapeHTML(value)}">
              ${escapeHTML(label)}<span class="proj-chip-count">${count}</span>
            </button>`;
          const all = chip("All", "", exps.length);
          const projChips = knownProjects.map(p =>
            chip(p, p, exps.filter(e => projectOf(e) === p).length)
          ).join("");
          const unassigned = exps.filter(e => projectOf(e) === "").length;
          const unassignedChip = unassigned > 0
            ? chip("Unassigned", "__none__", unassigned) : "";
          return all + projChips + unassignedChip;
        })();

        // Apply __none__ pseudo-filter
        const useFilter = projectFilter === "__none__"
          ? (e => projectOf(e) === "")
          : (projectFilter === "" ? () => true : (e => projectOf(e) === projectFilter));
        const finalExps = exps.filter(useFilter);

        const finalRows = finalExps.map(rowHTML).join("");

        main.innerHTML = `
          <div class="toolbar">
            <h1 style="margin:0">Experiments</h1>
            <input type="search" id="exp-search" placeholder="Filter by name…" aria-label="Filter experiments by name" />
            <span class="spacer"></span>
            <div class="proj-toggle" role="group" aria-label="Group by">
              <button data-mode="project" class="${groupBy === "project" ? "active" : ""}" title="Group by project">By project</button>
              <button data-mode="flat" class="${groupBy === "flat" ? "active" : ""}" title="Flat list">Flat</button>
            </div>
            <button id="new-project-btn" title="Group experiments under a project name (the lmf.project tag)">New project</button>
          </div>
          ${knownProjects.length ? `<div class="proj-chip-row">${chipsHTML}</div>` : ""}
          <div id="exp-list">
            ${(groupBy === "project" && projectFilter === "") ? renderGrouped() : `
              <div class="card table-card">
                <table class="exp-table">
                  <thead><tr><th>ID</th><th>Name</th><th>Created</th><th>Updated</th><th>Tags</th></tr></thead>
                  <tbody id="exp-tbody">${finalRows}</tbody>
                </table>
              </div>`}
          </div>`;

        // Group toggle
        $$(".proj-toggle button", main).forEach(btn => {
          btn.addEventListener("click", () => {
            const mode = btn.dataset.mode;
            if (mode === groupBy) return;
            localStorage.setItem(groupKey, mode);
            App.route();
          });
        });

        // Project chip click → set filter
        $$(".proj-chip", main).forEach(chip => {
          chip.addEventListener("click", () => {
            const v = chip.dataset.projFilter;
            if (v === projectFilter) return;
            localStorage.setItem(filterKey, v);
            App.route();
          });
        });

        // New-project button → create modal that lets user create + assign experiments
        $("#new-project-btn").addEventListener("click", () => this._showNewProjectModal(exps, knownProjects));

        // Per-row move-project button
        $$(".proj-move-btn", main).forEach(btn => {
          btn.addEventListener("click", (e) => {
            e.stopPropagation();
            this._showMoveProjectModal(
              btn.dataset.moveId,
              btn.dataset.currentProj || "",
              knownProjects,
            );
          });
        });

        // Row click navigates (but not if click hit a button inside)
        $$("tr[data-exp-id]", main).forEach(tr => {
          tr.style.cursor = "pointer";
          tr.addEventListener("click", e => {
            if (e.target.closest("button") || e.target.tagName === "A") return;
            location.hash = `#/experiments/${tr.dataset.expId}`;
          });
        });

        // Live filter
        $("#exp-search").addEventListener("input", function () {
          const q = this.value.toLowerCase();
          $$("tr[data-exp-id]", main).forEach(tr => {
            const name = tr.querySelector("td:nth-child(2)").textContent.toLowerCase();
            tr.style.display = (!q || name.includes(q)) ? "" : "none";
          });
          $$(".proj-heading", main).forEach(h => {
            const card = h.nextElementSibling;
            if (!card) return;
            const visible = $$("tr[data-exp-id]", card).some(tr => tr.style.display !== "none");
            h.style.display = visible ? "" : "none";
            card.style.display = visible ? "" : "none";
          });
        });
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load: ${errText(err)}</div>`;
      }
    },

    // ── Experiment detail: runs explorer ─────────────────────────────────────
    //
    // Filter, order and the deleted view live in the URL, so a link shows the
    // same rows to whoever opens it. Sorting and filtering happen on the
    // server and cover every run, not only the loaded page.
    async renderExperiment(expID) {
      const main = $("#app");
      BulkSelect.reset(expID);
      const PAGE = 100;
      const STARRED_TAG = "lmf.starred";
      const starredFirstKey = "litemlflow.runs.starredFirst";
      const viewModeKey = `litemlflow.exp.${expID}.viewMode`;
      const url = hashQuery();
      const state = {
        filter: url.get("filter") || "",
        order: url.get("order") || "",
        deleted: url.get("view") === "deleted",
        starredFirst: localStorage.getItem(starredFirstKey) !== "false",
        view: localStorage.getItem(viewModeKey) === "timeline" ? "timeline" : "list",
        runs: [], next: "", pages: 0,
      };
      const alive = () => main.isConnected;

      const quoteKey = k => (k.includes("`") ? `"${k}"` : `\`${k}\``);
      // Plain words search run names; anything with an operator is a filter.
      const toFilter = text => {
        const t = text.trim();
        if (!t) return "";
        if (/[=<>]|\s(i?like|between)\s|\sin\s*\(/i.test(t)) return t;
        return `attributes.run_name ILIKE '%${t.replace(/'/g, "''")}%'`;
      };
      const query = token => {
        const order = [];
        if (state.starredFirst && !state.deleted) order.push(`tags.\`${STARRED_TAG}\` DESC`);
        if (state.order) order.push(state.order);
        else if (order.length) order.push("attributes.start_time DESC");
        return {
          experiment_ids: [String(expID)], max_results: PAGE, filter: toFilter(state.filter), order_by: order,
          run_view_type: state.deleted ? "DELETED_ONLY" : "ACTIVE_ONLY",
          ...(token ? { page_token: token } : {}),
        };
      };
      const search = token => postJSON("/api/2.0/mlflow/runs/search", query(token));

      let e;
      try {
        e = (await fetchJSON(`/api/2.0/mlflow/experiments/get?experiment_id=${expID}`)).experiment;
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load: ${errText(err)}</div>`;
        return;
      }
      if (!alive()) return;
      this.title(e.name);

      main.innerHTML = `
        <div class="crumbs"><a href="#/experiments">Experiments</a> / ${escapeHTML(e.name)}</div>
        <div class="page-head">
          <h1>${escapeHTML(e.name)}</h1>
          <button id="share-exp-btn" class="btn-ghost" title="Copy a link to this view">Copy link</button>
          <button id="exp-clone-btn" title="Create a new experiment with the same tags">Clone</button>
        </div>
        <details class="exp-details">
          <summary>ID ${e.experiment_id} · created ${formatTime(e.creation_time)}</summary>
          <table class="kv-table">
            <tr><td>Artifact location</td><td>${escapeHTML(e.artifact_location)}</td></tr>
            <tr><td>Last update</td><td>${formatTime(e.last_update_time)}</td></tr>
            ${(e.tags || []).map(t => `<tr><td>${escapeHTML(t.key)}</td><td>${escapeHTML(t.value)}</td></tr>`).join("")}
          </table>
        </details>

        <form id="runs-filter-form" class="runs-filter" role="search">
          <input type="search" id="runs-filter" autocomplete="off" spellcheck="false" aria-label="Filter runs"
            placeholder="Run name, or a filter: metrics.loss < 0.1 and params.optimizer = 'adam'" value="${escapeHTML(state.filter)}" />
          <button type="submit" class="btn-primary">Filter</button>
          <details class="menu" id="filter-help">
            <summary class="btn">Examples</summary>
            <div class="menu-pop" id="filter-examples"></div>
          </details>
        </form>
        <div id="runs-error" class="inline-error" role="alert" hidden></div>

        <div class="runs-bar">
          <span id="runs-count" class="u-muted-sm" aria-live="polite"></span>
          <span class="spacer"></span>
          <div class="proj-toggle" role="group" aria-label="Which runs">
            <button data-which="active">Active</button>
            <button data-which="deleted">Deleted</button>
          </div>
          <div class="proj-toggle" role="group" aria-label="View mode">
            <button data-view="list">List</button>
            <button data-view="timeline">Timeline</button>
          </div>
          <label class="check" id="starred-first-label">
            <input type="checkbox" id="starred-first-cb" ${state.starredFirst ? "checked" : ""}/> Starred first
          </label>
          <details class="menu" id="cols-menu">
            <summary class="btn">Columns</summary>
            <div class="menu-pop menu-right" id="cols-dropdown"></div>
          </details>
          <button id="runs-csv" title="Download every run that matches the filter">Export CSV</button>
          <button id="runs-refresh" title="Load the latest state">Refresh</button>
        </div>

        <div id="runs-list-view" class="card table-scroll">
          <table>
            <thead><tr id="runs-head"></tr></thead>
            <tbody id="exp-tbody"></tbody>
          </table>
        </div>
        <div id="runs-timeline-view" hidden></div>
        <div class="load-more"><button id="runs-more" hidden>Load more</button></div>`;

      const el = id => $("#" + id, main);
      const tbody = el("exp-tbody");

      // ── Columns ────────────────────────────────────────────────────────────
      const valueMaps = new Map(); // run_id → {params, metrics}
      const values = r => {
        let m = valueMaps.get(r.info.run_id);
        if (!m) {
          m = {
            params: new Map((r.data.params || []).map(p => [p.key, p.value])),
            metrics: new Map((r.data.metrics || []).map(x => [x.key, x.value])),
          };
          valueMaps.set(r.info.run_id, m);
        }
        return m;
      };
      let auto = null; // params/metrics shown before the user picks columns
      const knownKeys = { params: new Set(), metrics: new Set() };
      let cols = [];
      const rebuildCols = () => {
        state.runs.forEach(r => {
          values(r).params.forEach((_, k) => knownKeys.params.add(k));
          values(r).metrics.forEach((_, k) => knownKeys.metrics.add(k));
        });
        const params = [...knownKeys.params].sort(), metrics = [...knownKeys.metrics].sort();
        if (!auto && state.runs.length) {
          const varies = k => new Set(state.runs.map(r => values(r).params.get(k))).size > 1;
          auto = [
            ...metrics.slice(0, 4).map(k => "metric." + k),
            ...params.filter(varies).slice(0, 4).map(k => "param." + k),
          ];
        }
        cols = ColumnPicker.load(expID, [
          ...metrics.map(k => ({ id: "metric." + k, label: k, kind: "metric", order: "metrics." + quoteKey(k) })),
          ...params.map(k => ({ id: "param." + k, label: k, kind: "param", order: "params." + quoteKey(k) })),
        ], auto || []);
      };

      const isStarred = r => (r.data.tags || []).some(t => t.key === STARRED_TAG && t.value === "true");
      const runLabel = r => r.info.run_name || r.info.run_id.slice(0, 8);
      const cell = (c, r) => {
        const info = r.info;
        switch (c.id) {
          case "name": return `<td class="run-name">${isStarred(r) ? '<span class="star-icon" title="Starred">&#9733;</span> ' : ""}<a href="#/experiments/${expID}/runs/${info.run_id}">${escapeHTML(runLabel(r))}</a></td>`;
          case "id": return `<td class="mono">${info.run_id.slice(0, 8)}</td>`;
          case "status": return `<td><span class="status-pill status-${escapeHTML(info.status)}">${escapeHTML(info.status)}</span></td>`;
          case "started": return `<td class="nowrap">${formatTime(info.start_time)}</td>`;
          case "end_time": return `<td class="nowrap">${formatTime(info.end_time)}</td>`;
          case "duration": return `<td class="nowrap">${info.end_time ? formatDuration(info.end_time - info.start_time) : "—"}</td>`;
        }
        if (c.kind === "metric") {
          const v = values(r).metrics.get(c.label);
          return `<td class="numeric" title="${v === undefined ? "" : escapeHTML(String(v))}">${v === undefined ? "—" : formatNum(v)}</td>`;
        }
        const v = values(r).params.get(c.label);
        return `<td class="mono param-cell" title="${escapeHTML(v ?? "")}">${escapeHTML(v ?? "—")}</td>`;
      };

      const orderNow = () => {
        const m = state.order.match(/^(.*) (ASC|DESC)$/);
        return m ? { key: m[1], desc: m[2] === "DESC" } : { key: "attributes.start_time", desc: true };
      };

      const renderTable = () => {
        const on = cols.filter(c => c.enabled);
        const cur = orderNow();
        const head = el("runs-head");
        const focused = head.contains(document.activeElement) && document.activeElement.dataset.order;
        head.innerHTML =
          `<th class="bulk-col"><input type="checkbox" id="bulk-all" aria-label="Select all loaded runs" /></th>` +
          on.map(c => {
            const num = c.kind === "metric" ? " numeric" : "";
            const kind = c.kind ? `<span class="th-kind">${c.kind}</span>` : "";
            if (!c.order) return `<th class="${num}">${kind}${escapeHTML(c.label)}</th>`;
            const mine = cur.key === c.order;
            const arrow = mine ? (cur.desc ? " ↓" : " ↑") : "";
            return `<th class="${num}" aria-sort="${mine ? (cur.desc ? "descending" : "ascending") : "none"}">${kind}<button class="th-sort${mine ? " active" : ""}" data-order="${escapeHTML(c.order)}">${escapeHTML(c.label)}<i>${arrow}</i></button></th>`;
          }).join("");
        if (focused) {
          const again = $$("[data-order]", head).find(b => b.dataset.order === focused);
          if (again) again.focus();
        }
        const empty = state.filter ? "No runs match this filter."
          : state.deleted ? "No deleted runs."
          : `No runs yet. Log one from Python:<pre>import mlflow
mlflow.set_tracking_uri("${escapeHTML(location.origin)}")
mlflow.set_experiment("${escapeHTML(e.name)}")
with mlflow.start_run():
    mlflow.log_metric("loss", 0.42)</pre>`;
        tbody.innerHTML = state.runs.map((r, i) => {
          const id = r.info.run_id;
          return `<tr data-row-index="${i}" data-run-id="${id}">
            <td class="bulk-col"><input type="checkbox" class="bulk-cb" data-run-id="${id}" aria-label="Select ${escapeHTML(runLabel(r))}" ${BulkSelect.has(id) ? "checked" : ""} /></td>
            ${on.map(c => cell(c, r)).join("")}
          </tr>`;
        }).join("") || `<tr><td colspan="${on.length + 1}" class="empty">${empty}</td></tr>`;
      };

      const renderColsMenu = () => {
        const box = el("cols-dropdown");
        const group = (title, list) => !list.length ? "" : `<div class="cols-group">${title}</div>` + list.map(c => `
          <label class="cols-item"><input type="checkbox" ${c.enabled ? "checked" : ""} ${c.locked ? "disabled" : ""} data-col-id="${escapeHTML(c.id)}"> ${escapeHTML(c.label)}</label>`).join("");
        box.innerHTML = `<input type="search" placeholder="Find a column…" aria-label="Find a column" />` +
          group("Run", cols.filter(c => !c.kind)) +
          group("Metrics", cols.filter(c => c.kind === "metric")) +
          group("Params", cols.filter(c => c.kind === "param"));
        $("input[type=search]", box).addEventListener("input", ev => {
          const q = ev.target.value.toLowerCase();
          $$(".cols-item", box).forEach(l => { l.hidden = !!q && !l.textContent.toLowerCase().includes(q); });
        });
      };

      const renderTimeline = () => {
        const wrap = el("runs-timeline-view");
        const now = Date.now();
        const runs = state.runs.filter(r => r.info.start_time > 0);
        if (!runs.length) {
          wrap.innerHTML = `<div class="empty card">Nothing to place on a timeline.</div>`;
          return;
        }
        // A finished run without end_time has no length; only a running one
        // extends to the present.
        const end = r => r.info.end_time || (r.info.status === "RUNNING" ? now : r.info.start_time);
        const minT = Math.min(...runs.map(r => r.info.start_time));
        const maxT = Math.max(...runs.map(end));
        const span = Math.max(1, maxT - minT);
        wrap.innerHTML = `
          <div class="timeline-wrap">
            <div class="timeline-axis"><div></div>
              <div class="timeline-axis-ticks">
                <span>${formatTime(minT)}</span><span>${formatTime((minT + maxT) / 2)}</span><span>${formatTime(maxT)}</span>
              </div>
            </div>
            ${runs.map(r => {
              const left = Math.min(99.6, ((r.info.start_time - minT) / span) * 100);
              const width = Math.max(0.4, Math.min(100 - left, ((end(r) - r.info.start_time) / span) * 100));
              const tip = `${runLabel(r)} · ${r.info.status} · ${formatDuration(end(r) - r.info.start_time)}`;
              return `
              <div class="timeline-row" title="${escapeHTML(tip)}">
                <div class="timeline-name"><a href="#/experiments/${expID}/runs/${r.info.run_id}">${escapeHTML(runLabel(r))}</a></div>
                <div class="timeline-track"><div class="timeline-bar status-${escapeHTML(r.info.status)}" style="left:${left}%;width:${width}%"></div></div>
              </div>`;
            }).join("")}
          </div>`;
      };

      const renderExamples = () => {
        const m = [...knownKeys.metrics][0], p = [...knownKeys.params][0];
        const sampleRun = p && state.runs.find(r => values(r).params.has(p));
        const examples = [
          ["Text in the run name", "baseline"],
          ["By metric", m ? `metrics.${quoteKey(m)} > 0.5` : "metrics.accuracy > 0.5"],
          ["By param", p ? `params.${quoteKey(p)} = '${(sampleRun ? values(sampleRun).params.get(p) : "").replace(/'/g, "''")}'` : "params.optimizer = 'adam'"],
          ["By status", "attributes.status = 'FAILED'"],
          ["By tag, combined", "tags.team ILIKE '%search%' and attributes.status != 'KILLED'"],
        ];
        el("filter-examples").innerHTML = examples.map(([label, f]) =>
          `<button type="button" class="menu-item" data-filter="${escapeHTML(f)}"><span>${label}</span><code>${escapeHTML(f)}</code></button>`).join("") +
          `<p class="u-muted-xs">Fields: <code>metrics.</code> <code>params.</code> <code>tags.</code> <code>attributes.</code> · operators: = != &lt; &gt; LIKE ILIKE IN BETWEEN · join with <code>and</code></p>`;
      };

      const renderAll = () => {
        rebuildCols();
        renderTable();
        renderExamples();
        const n = state.runs.length;
        el("runs-count").textContent = `${n}${state.next ? "+" : ""} ${state.deleted ? "deleted " : ""}run${n === 1 && !state.next ? "" : "s"}${state.filter ? " match" : ""}`;
        el("runs-more").hidden = !state.next;
        const list = state.view === "list";
        el("runs-list-view").hidden = !list;
        el("runs-timeline-view").hidden = list;
        el("cols-menu").hidden = !list;
        $$("[data-view]", main).forEach(b => { b.classList.toggle("active", b.dataset.view === state.view); b.setAttribute("aria-pressed", b.dataset.view === state.view); });
        $$("[data-which]", main).forEach(b => { const on = (b.dataset.which === "deleted") === state.deleted; b.classList.toggle("active", on); b.setAttribute("aria-pressed", on); });
        el("starred-first-label").hidden = state.deleted;
        if (!list) renderTimeline();
        this._updateBulkBar(expID, state.deleted);
      };

      const saveURL = () => {
        const p = new URLSearchParams();
        if (state.filter) p.set("filter", state.filter);
        if (state.order) p.set("order", state.order);
        if (state.deleted) p.set("view", "deleted");
        const q = p.toString();
        history.replaceState(null, "", `#/experiments/${expID}${q ? "?" + q : ""}`);
      };

      // ── Loading. `seq` drops answers that a newer request has overtaken.
      let seq = 0;
      const load = async (more, quiet) => {
        const mine = ++seq;
        const card = el("runs-list-view");
        if (!quiet) card.classList.add("busy");
        try {
          const res = await search(more ? state.next : "");
          if (!alive() || mine !== seq) return;
          const runs = res.runs || [];
          state.runs = more ? state.runs.concat(runs) : runs;
          state.pages = more ? state.pages + 1 : 1;
          state.next = res.next_page_token || "";
          valueMaps.clear();
          el("runs-error").hidden = true;
          renderAll();
        } catch (err) {
          if (!alive() || mine !== seq || quiet) return;
          el("runs-error").textContent = err.message;
          el("runs-error").hidden = false;
        } finally {
          if (mine === seq) card.classList.remove("busy");
        }
      };
      const reload = () => { saveURL(); return load(false); };

      // ── Events ─────────────────────────────────────────────────────────────
      el("runs-filter-form").addEventListener("submit", ev => {
        ev.preventDefault();
        state.filter = el("runs-filter").value.trim();
        reload();
      });
      // The native ✕ of a search field clears it without a submit.
      el("runs-filter").addEventListener("input", ev => {
        if (ev.target.value === "" && state.filter) { state.filter = ""; reload(); }
      });
      el("filter-examples").addEventListener("click", ev => {
        const b = ev.target.closest("[data-filter]");
        if (!b) return;
        el("filter-help").open = false;
        el("runs-filter").value = b.dataset.filter;
        el("runs-filter").focus();
      });
      el("runs-more").addEventListener("click", () => load(true));
      el("runs-refresh").addEventListener("click", () => load(false));
      $$("[data-view]", main).forEach(b => b.addEventListener("click", () => {
        state.view = b.dataset.view;
        localStorage.setItem(viewModeKey, state.view);
        renderAll();
      }));
      $$("[data-which]", main).forEach(b => b.addEventListener("click", () => {
        state.deleted = b.dataset.which === "deleted";
        BulkSelect.clear();
        reload();
      }));
      el("starred-first-cb").addEventListener("change", ev => {
        state.starredFirst = ev.target.checked;
        localStorage.setItem(starredFirstKey, String(state.starredFirst));
        load(false);
      });
      el("runs-head").addEventListener("click", ev => {
        const b = ev.target.closest("[data-order]");
        if (!b) return;
        const cur = orderNow();
        const key = b.dataset.order;
        // First click: largest/newest first; second click flips.
        state.order = `${key} ${cur.key === key && cur.desc ? "ASC" : "DESC"}`;
        reload();
      });
      el("runs-head").addEventListener("change", ev => {
        if (ev.target.id !== "bulk-all") return;
        $$(".bulk-cb", tbody).forEach(cb => {
          cb.checked = ev.target.checked;
          if (cb.checked) BulkSelect._checked.add(cb.dataset.runId);
          else BulkSelect._checked.delete(cb.dataset.runId);
        });
        this._updateBulkBar(expID, state.deleted);
      });
      tbody.addEventListener("change", ev => {
        const cb = ev.target.closest(".bulk-cb");
        if (!cb) return;
        BulkSelect.toggle(cb.dataset.runId);
        this._updateBulkBar(expID, state.deleted);
      });
      tbody.addEventListener("click", ev => {
        if (ev.target.closest("button, a, input, .bulk-col") || String(getSelection())) return;
        const row = ev.target.closest("tr[data-run-id]");
        if (row) location.hash = `#/experiments/${expID}/runs/${row.dataset.runId}`;
      });
      el("cols-menu").addEventListener("toggle", ev => { if (ev.target.open) renderColsMenu(); });
      el("cols-dropdown").addEventListener("change", ev => {
        const c = cols.find(x => x.id === ev.target.dataset.colId);
        if (!c) return;
        c.enabled = ev.target.checked;
        ColumnPicker.save(expID, cols);
        renderTable();
      });
      el("share-exp-btn").addEventListener("click", () => copyText(location.href, "Link copied"));

      el("runs-csv").addEventListener("click", async ev => {
        const btn = ev.target;
        btn.disabled = true;
        try {
          const { items, truncated } = await fetchAllPages(async token => {
            const d = await postJSON("/api/2.0/mlflow/runs/search", { ...query(token), max_results: 1000 });
            btn.textContent = "Exporting…";
            return { items: d.runs || [], next: d.next_page_token };
          }, 50000);
          download(`${e.name.replace(/[^\w.-]+/g, "_") || "runs"}.csv`, "text/csv", runsToCSV(items));
          showToast(truncated ? `Exported the first ${items.length} runs` : `Exported ${items.length} run${items.length === 1 ? "" : "s"}`);
        } catch (err) {
          showError("Export failed", err);
        }
        btn.disabled = false;
        btn.textContent = "Export CSV";
      });

      el("exp-clone-btn").addEventListener("click", async ev => {
        const btn = ev.target;
        btn.disabled = true;
        try {
          const res = await postJSON(`/api/v1/experiments/${expID}/clone`);
          const id = res.experiment_id || (res.experiment && res.experiment.experiment_id);
          showToast("Experiment cloned");
          if (id && alive()) location.hash = `#/experiments/${id}`;
        } catch (err) {
          showError("Clone failed", err);
        }
        btn.disabled = false;
      });

      // Runs in progress: keep the first page current while nobody is working
      // with it (no selection, no open menu, tab visible).
      const timer = setInterval(() => {
        if (document.hidden || state.pages !== 1 || BulkSelect.size() || $("details.menu[open], .busy, [data-selected]", main)) return;
        if (String(getSelection()) || tbody.contains(document.activeElement)) return;
        if (state.runs.some(r => r.info.status === "RUNNING")) load(false, true);
      }, 10000);
      this.onLeave(() => clearInterval(timer));

      await load(false);
    },

    _updateBulkBar(expID, deleted) {
      let bar = $("#bulk-action-bar");
      const n = BulkSelect.size();
      if (!n) {
        if (bar) bar.remove();
        return;
      }
      if (!bar) {
        bar = document.createElement("div");
        bar.id = "bulk-action-bar";
        bar.className = "bulk-action-bar";
        bar.setAttribute("role", "region");
        bar.setAttribute("aria-label", "Selected runs");
        document.body.appendChild(bar);
      }
      bar.innerHTML = `
        <span class="bulk-count">${n} selected</span>
        ${deleted ? `<button id="bulk-restore" class="btn-primary">Restore</button>` : `
        <button id="bulk-compare" class="btn-primary" ${n < 2 ? 'disabled title="Select at least two runs"' : ""}>Compare</button>
        <button id="bulk-tags">Tags…</button>
        <button id="bulk-delete" class="btn-danger">Delete</button>`}
        <button id="bulk-export">Export JSON</button>
        <button id="bulk-clear" class="btn-ghost">Clear</button>`;

      const on = (id, fn) => { const b = $("#" + id, bar); if (b) b.addEventListener("click", fn); };
      const change = async (verb, done) => {
        const ids = BulkSelect.list();
        const failed = await runAll(ids, id => postJSON(`/api/2.0/mlflow/runs/${verb}`, { run_id: id }));
        BulkSelect.clear();
        if (failed.length) showError(`${failed.length} of ${ids.length} failed`, failed[0]);
        else showToast(`${ids.length} run${ids.length === 1 ? "" : "s"} ${done}`);
        this.route();
      };

      on("bulk-compare", () => { location.hash = `#/experiments/${expID}/compare?runs=${BulkSelect.list().join(",")}`; });
      on("bulk-restore", () => change("restore", "restored"));
      on("bulk-delete", async () => {
        if (await Modal.confirm({
          title: `Delete ${n} run${n === 1 ? "" : "s"}?`,
          message: "They move to the Deleted view, where you can restore them.",
          danger: true, primaryLabel: "Delete",
        })) change("delete", "deleted");
      });
      on("bulk-export", async () => {
        const ids = BulkSelect.list();
        const out = [];
        const failed = await runAll(ids, async id => { out.push((await fetchJSON(`/api/2.0/mlflow/runs/get?run_id=${id}`)).run); });
        if (failed.length) { showError(`${failed.length} of ${ids.length} runs could not be read`, failed[0]); return; }
        download(`runs-export-${Date.now()}.json`, "application/json", JSON.stringify(out, null, 2));
      });
      on("bulk-tags", () => this._openBulkTagModal());
      on("bulk-clear", () => {
        BulkSelect.clear();
        $$(".bulk-cb, #bulk-all", $("#app")).forEach(cb => { cb.checked = false; });
        this._updateBulkBar(expID, deleted);
      });
    },

    _openBulkTagModal() {
      const ids = BulkSelect.list();
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      wrap.innerHTML = `
        <form class="card modal" style="max-width:440px">
          <h2 class="u-mt-0">Edit tags on ${ids.length} run${ids.length === 1 ? "" : "s"}</h2>
          <table class="form-table">
            <tr><th><label for="bulk-tag-action">Action</label></th>
              <td><select id="bulk-tag-action" class="u-w-full">
                <option value="add">Set a tag</option>
                <option value="remove">Remove a tag</option>
              </select></td></tr>
            <tr><th><label for="bulk-tag-key">Key</label></th>
              <td><input id="bulk-tag-key" type="text" class="u-w-full" autocomplete="off" /></td></tr>
            <tr id="bulk-tag-val-row"><th><label for="bulk-tag-val">Value</label></th>
              <td><input id="bulk-tag-val" type="text" class="u-w-full" autocomplete="off" /></td></tr>
          </table>
          <div id="bulk-tag-msg" class="form-msg" role="alert"></div>
          <div class="u-row-end">
            <button type="button" id="bulk-tag-cancel">Cancel</button>
            <button type="submit" id="bulk-tag-apply" class="btn-primary">Apply</button>
          </div>
        </form>`;
      document.body.appendChild(wrap);
      const q = id => $("#" + id, wrap);
      const msg = q("bulk-tag-msg");
      q("bulk-tag-action").addEventListener("change", ev => { q("bulk-tag-val-row").hidden = ev.target.value === "remove"; });
      q("bulk-tag-cancel").addEventListener("click", () => wrap.remove());
      $("form", wrap).addEventListener("submit", async ev => {
        ev.preventDefault();
        const key = q("bulk-tag-key").value.trim();
        if (!key) { msg.textContent = "Enter a tag key."; return; }
        const remove = q("bulk-tag-action").value === "remove";
        q("bulk-tag-apply").disabled = true;
        const failed = await runAll(ids, id => remove
          // Runs that never had the tag are already in the wanted state.
          ? postJSON("/api/2.0/mlflow/runs/delete-tag", { run_id: id, key }).catch(err => { if (err.status !== 404) throw err; })
          : postJSON("/api/2.0/mlflow/runs/set-tag", { run_id: id, key, value: q("bulk-tag-val").value }),
          done => { msg.textContent = `${done} of ${ids.length}…`; });
        if (failed.length) {
          msg.textContent = `${failed.length} of ${ids.length} failed: ${failed[0].message}`;
          q("bulk-tag-apply").disabled = false;
          return;
        }
        wrap.remove();
        BulkSelect.clear();
        showToast(remove ? "Tag removed" : "Tag set");
        this.route();
      });
    },

    // ── Compare view ─────────────────────────────────────────────────────────
    async renderCompare(expID) {
      const main = $("#app");
      const query = hashQuery();
      const allIds = [...new Set((query.get("runs") || "").split(",").filter(Boolean))];
      const MAX_COMPARE = 6; // as many series as the palette keeps apart
      const ids = allIds.slice(0, MAX_COMPARE);
      const mode = query.get("mode");
      let diffOnly = mode ? mode === "diff" : ids.length === 2;

      if (ids.length < 2) {
        main.innerHTML = `<div class="empty">Select at least 2 runs to compare.<br/><a href="#/experiments/${expID}">Back to the experiment</a></div>`;
        return;
      }
      let exp, loaded;
      try {
        [exp, loaded] = await Promise.all([
          fetchJSON(`/api/2.0/mlflow/experiments/get?experiment_id=${expID}`).then(d => d.experiment).catch(() => ({ name: "exp " + expID })),
          Promise.all(ids.map(id => fetchJSON(`/api/2.0/mlflow/runs/get?run_id=${encodeURIComponent(id)}`).then(d => d.run).catch(() => null))),
        ]);
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed: ${errText(err)}</div>`;
        return;
      }
      if (!main.isConnected) return;
      const runs = loaded.filter(Boolean);
      if (!runs.length) { main.innerHTML = `<div class="empty">Could not load these runs.</div>`; return; }
      this.title("Compare");

      const name = r => r.info.run_name || r.info.run_id.slice(0, 8);
      const href = r => `#/experiments/${r.info.experiment_id}/runs/${r.info.run_id}`;
      const heads = runs.map((r, i) => `<th class="cmp-run"><i class="key-dot" style="background:var(--series-${i + 1})"></i><a href="${href(r)}" title="${escapeHTML(name(r))}">${escapeHTML(name(r))}</a></th>`).join("");

      // rows: [label, [value per run]]; undefined = the run has no such key.
      const table = (title, rows, opts) => {
        if (!rows.length) return "";
        const differs = vals => new Set(vals.map(v => (v === undefined ? "\u0000" : String(v)))).size > 1;
        const changed = rows.filter(r => differs(r[1]));
        const shown = diffOnly && !opts.always ? changed : rows;
        const fmt = opts.format || (v => escapeHTML(v));
        return `
          <h2>${title} ${opts.always ? "" : `<small>${changed.length} of ${rows.length} differ</small>`}</h2>
          <div class="card table-scroll">
            <table class="cmp-table">
              <thead><tr><th>${opts.head}</th>${heads}</tr></thead>
              <tbody>${shown.map(([k, vals]) => `
                <tr class="${!opts.always && differs(vals) ? "diff-row" : ""}"><td class="mono">${escapeHTML(k)}</td>${vals.map(v =>
                  `<td class="mono">${v === undefined ? "—" : fmt(v)}</td>`).join("")}</tr>`).join("") ||
                `<tr><td colspan="${runs.length + 1}" class="empty">All ${rows.length} are identical.</td></tr>`}
              </tbody>
            </table>
          </div>`;
      };
      const rowsOf = (kind, skip) => {
        const maps = runs.map(r => new Map((r.data[kind] || []).map(x => [x.key, x.value])));
        return [...new Set(maps.flatMap(m => [...m.keys()]))].filter(k => !(skip && skip(k))).sort()
          .map(k => [k, maps.map(m => m.get(k))]);
      };
      const metricRows = rowsOf("metrics");
      const summary = [
        ["Status", runs.map(r => r.info.status)],
        ["Started", runs.map(r => formatTime(r.info.start_time))],
        ["Duration", runs.map(r => (r.info.end_time ? formatDuration(r.info.end_time - r.info.start_time) : "—"))],
        ["Run ID", runs.map(r => r.info.run_id)],
      ];

      main.innerHTML = `
        <div class="crumbs"><a href="#/experiments">Experiments</a> / <a href="#/experiments/${expID}">${escapeHTML(exp.name)}</a> / Compare</div>
        <div class="page-head">
          <h1>Comparing ${runs.length} runs</h1>
          <label class="check"><input type="checkbox" id="cmp-diff-only" ${diffOnly ? "checked" : ""}> Only differences</label>
          <button id="cmp-share" class="btn-ghost">Copy link</button>
        </div>
        ${allIds.length > MAX_COMPARE ? `<div class="notice">Showing the first ${MAX_COMPARE} of ${allIds.length} selected runs.</div>` : ""}
        ${runs.length < ids.length ? `<div class="notice">${ids.length - runs.length} selected run(s) could not be loaded.</div>` : ""}
        <div id="cmp-tables"></div>
        <div id="cmp-charts"></div>
        <div id="cmp-extra"></div>`;
      const paint = () => {
        $("#cmp-tables", main).innerHTML =
          table("Latest metrics", metricRows, { head: "Metric", format: v => `<span title="${escapeHTML(String(v))}">${formatNum(v)}</span>` }) +
          table("Parameters", rowsOf("params"), { head: "Param" });
        $("#cmp-extra", main).innerHTML =
          table("Tags", rowsOf("tags", k => k.startsWith("mlflow.") || k === "lmf.starred"), { head: "Tag" }) +
          table("Runs", summary, { head: "Field", always: true });
      };
      paint();
      this._metricCharts($("#cmp-charts", main),
        runs.map(r => ({ id: r.info.run_id, name: name(r), href: href(r) })), metricRows.map(r => r[0]), {});

      $("#cmp-share", main).addEventListener("click", () => copyText(location.href, "Link copied"));
      $("#cmp-diff-only", main).addEventListener("change", ev => {
        diffOnly = ev.target.checked;
        const p = new URLSearchParams({ runs: allIds.join(","), mode: diffOnly ? "diff" : "full" });
        history.replaceState(null, "", `#/experiments/${expID}/compare?${p}`);
        paint();
      });
    },

    // ── Metric charts, shared by the run page and the compare page ───────────
    //
    // Charts load when they come into view, a few requests at a time, and one
    // failing metric does not affect the others. Returns { refresh(keys) }.
    _metricCharts(host, runs, keys, { asOfMs }) {
      const PREF = "litemlflow.charts";
      const prefs = Object.assign({ xMode: "step", logY: false, smooth: 0 }, Prefs.getJSON(PREF, {}));
      host.innerHTML = `
        <h2>Metric history</h2>
        <div class="chart-bar">
          <div class="proj-toggle" role="group" aria-label="Horizontal axis">
            <button data-x="step">Step</button><button data-x="time">Time</button><button data-x="relative">Elapsed</button>
          </div>
          <label class="check"><input type="checkbox" data-log ${prefs.logY ? "checked" : ""}/> Log scale</label>
          <label class="check">Smoothing <input type="range" data-smooth min="0" max="0.95" step="0.05" value="${prefs.smooth}" /> <output>${prefs.smooth || "off"}</output></label>
          <input type="search" data-find placeholder="Find a metric…" aria-label="Find a metric" hidden />
        </div>
        <div class="chart-grid"></div>
        <div class="u-muted-sm" data-single hidden></div>`;
      const grid = $(".chart-grid", host);
      const charts = new Map(); // key → {card, chart, seen, series}
      const view = () => ({ xMode: prefs.xMode, logY: prefs.logY, smooth: prefs.smooth });

      // At most six requests at once; the browser would queue the rest anyway,
      // but behind them would wait whatever the user clicks next.
      const queue = [];
      let active = 0;
      const pump = () => {
        while (active < 6 && queue.length && host.isConnected) {
          active++;
          queue.shift()().finally(() => { active--; pump(); });
        }
      };
      const history = (run, key) => new Promise((resolve, reject) => {
        queue.push(() => fetchJSON(`/api/2.0/mlflow/metrics/get-history?run_id=${encodeURIComponent(run.id)}` +
          `&metric_key=${encodeURIComponent(key)}&downsample=${runs.length > 1 ? 500 : 1000}${asOfMs > 0 ? "&as_of=" + asOfMs : ""}`)
          .then(resolve, reject));
        pump();
      });

      const loadChart = async (key, c) => {
        const mine = c.seq = (c.seq || 0) + 1;
        try {
          const res = await Promise.all(runs.map(r => history(r, key)));
          if (!host.isConnected || mine !== c.seq) return;
          const full = Math.max(...res.map(d => d.downsampled_from || 0));
          const kept = Math.max(...res.map(d => (d.metrics || []).length));
          // One value per run is a number, not a history: the table shows it.
          c.single = kept <= 1;
          layout();
          if (c.single) return;
          c.series = res.map((d, i) => ({ name: runs[i].name, href: runs[i].href, points: d.metrics || [] }));
          const opts = { title: key, series: c.series, note: full > kept ? `${kept} of ${full} points shown` : "", ...view() };
          if (c.chart) c.chart.update(opts);
          else c.chart = window.LMFCharts.line(c.body, opts);
        } catch (err) {
          if (!c.chart) c.body.innerHTML = `<div class="empty">Could not load: ${errText(err)}</div>`;
        }
      };

      const io = new IntersectionObserver(entries => entries.forEach(en => {
        if (!en.isIntersecting) return;
        const c = charts.get(en.target.dataset.key);
        if (!c.seen) { c.seen = true; loadChart(en.target.dataset.key, c); }
      }), { rootMargin: "300px" });
      this.onLeave(() => io.disconnect());

      const find = $("[data-find]", host);
      const layout = () => {
        const q = find.value.trim().toLowerCase();
        charts.forEach((c, k) => { c.card.hidden = c.single || (!!q && !k.toLowerCase().includes(q)); });
        const single = [...charts.values()].filter(c => c.single).length;
        const note = $("[data-single]", host);
        note.hidden = !single;
        note.textContent = `${single} metric${single === 1 ? " has" : "s have"} a single value, shown in the table above.`;
        host.hidden = single === charts.size;
      };
      const add = list => {
        list.forEach(key => {
          if (charts.has(key)) return;
          const card = document.createElement("div");
          card.className = "card chart-card";
          card.dataset.key = key;
          card.innerHTML = `<div class="chart-title" title="${escapeHTML(key)}">${escapeHTML(key)}</div><div class="chart-body"></div>`;
          charts.set(key, { card, body: $(".chart-body", card), seen: false });
          grid.appendChild(card);
          io.observe(card);
        });
        find.hidden = charts.size < 7;
        layout();
      };

      const redraw = () => {
        Prefs.setJSON(PREF, prefs);
        $$("[data-x]", host).forEach(b => { const on = b.dataset.x === prefs.xMode; b.classList.toggle("active", on); b.setAttribute("aria-pressed", on); });
        charts.forEach(c => { if (c.chart) c.chart.update(view()); });
      };
      $$("[data-x]", host).forEach(b => b.addEventListener("click", () => { prefs.xMode = b.dataset.x; redraw(); }));
      $("[data-log]", host).addEventListener("change", ev => { prefs.logY = ev.target.checked; redraw(); });
      $("[data-smooth]", host).addEventListener("input", ev => {
        prefs.smooth = Number(ev.target.value);
        $("output", host).textContent = prefs.smooth || "off";
        redraw();
      });
      find.addEventListener("input", layout);

      add(keys);
      redraw();
      return {
        refresh(now) {
          add(now);
          charts.forEach((c, k) => { if (c.seen) loadChart(k, c); });
        },
      };
    },

    // ── Run detail ───────────────────────────────────────────────────────────
    async renderRun(expID, runID) {
      const main = $("#app");
      const STARRED_TAG = "lmf.starred";
      // ?as_of=<unix_ms> shows the run as it was at that moment (read-only).
      const asOfMs = parseInt(hashQuery().get("as_of"), 10) || 0;
      const dataURL = `/api/v1/runs/${runID}/data` + (asOfMs > 0 ? `?as_of=${asOfMs}` : "");

      let data, noteRes, lineageRes, exp;
      try {
        [data, noteRes, lineageRes, exp] = await Promise.all([
          fetchJSON(dataURL),
          fetchJSON(`/api/v1/runs/${runID}/note`).catch(() => null),
          fetchJSON(`/api/v1/runs/${runID}/lineage`).catch(() => null),
          fetchJSON(`/api/2.0/mlflow/experiments/get?experiment_id=${expID}`).then(d => d.experiment).catch(() => null),
        ]);
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load: ${errText(err)}</div>`;
        return;
      }
      if (!main.isConnected) return;

      // The native API has served both Key/Value and key/value.
      const kv = list => (list || []).map(x => ({ key: x.Key ?? x.key, value: x.Value ?? x.value }));
      const allTags = kv(data.tags);
      let starred = allTags.some(t => t.key === STARRED_TAG && t.value === "true");
      const tags = allTags.filter(t => t.key !== STARRED_TAG && !t.key.startsWith("mlflow."));
      const isTrace = data.kind === "trace" || (data.spans || []).length > 0;
      const shortID = runID.slice(0, 8);
      const deleted = data.lifecycle_stage === "deleted";
      let name = data.name || "";
      this.title(name || shortID);

      const kvRows = (list, cls, fmt) => list.map(x => `<tr><td>${escapeHTML(x.key)}</td><td class="${cls}">${fmt(x.value)}</td></tr>`).join("") ||
        `<tr><td class="u-muted-sm">None logged.</td></tr>`;
      const metricRows = list => kvRows(list, "numeric", v => `<span title="${escapeHTML(String(v))}">${formatNum(v)}</span>`);
      const pill = st => `<span class="status-pill status-${escapeHTML(st)}">${escapeHTML(st)}</span>`;
      const durationOf = d => (d.end_time ? formatDuration(d.end_time - d.start_time)
        : d.status === "RUNNING" && !asOfMs ? formatDuration(Date.now() - d.start_time) + " so far" : "—");

      main.innerHTML = `
        <div class="crumbs">
          <a href="#/experiments">Experiments</a> /
          <a href="#/experiments/${expID}">${escapeHTML(exp ? exp.name : "exp " + expID)}</a> / <span id="crumb-run">${escapeHTML(name || shortID)}</span>
        </div>
        <div class="page-head">
          <h1>
            ${asOfMs ? "" : `<button id="star-btn" class="btn-ghost star-btn"></button>`}
            <span id="run-name-slot"></span>
            ${data.kind && data.kind !== "classic" ? `<span class="kind-pill">${escapeHTML(data.kind)}</span>` : ""}
            <span id="run-status">${pill(data.status)}</span>
            ${data.status === "RUNNING" && !asOfMs ? `<span class="live" title="This page updates while the run is in progress">live</span>` : ""}
          </h1>
          <button id="share-btn" class="btn-ghost">Copy link</button>
          <details class="menu" id="tt-menu">
            <summary class="btn">History</summary>
            <form class="menu-pop menu-right" id="tt-form">
              <label for="tt-picker">Show params, tags and metrics as they were at</label>
              <input id="tt-picker" type="datetime-local" step="1" value="${toLocalInput(asOfMs || Date.now())}" max="${toLocalInput(Date.now())}" required />
              <button type="submit" class="btn-primary">Show</button>
            </form>
          </details>
          ${asOfMs ? "" : deleted ? `<button id="run-restore" class="btn-primary">Restore</button>` : `<button id="run-delete" class="btn-danger">Delete</button>`}
        </div>
        ${deleted ? `<div class="notice">This run is deleted.</div>` : ""}
        ${asOfMs ? `<div class="notice">Snapshot as of <strong>${formatTime(asOfMs)}</strong>, read-only. <a href="#/experiments/${expID}/runs/${runID}">Back to the current state</a></div>` : ""}

        <div class="run-facts">
          <span>Started <b>${formatTime(data.start_time)}</b></span>
          <span>Duration <b id="run-duration">${durationOf(data)}</b></span>
          <span>ID <button class="btn-link mono" id="copy-id" title="Copy the run ID">${escapeHTML(runID)}</button></span>
        </div>
        ${tags.length ? `<div class="tag-list">${tags.map(t => `<span class="tag">${escapeHTML(t.key)}=${escapeHTML(t.value)}</span>`).join("")}</div>` : ""}

        ${isTrace ? `<h2>Trace</h2><div id="run-trace"></div>` : ""}
        <div class="run-grid">
          <div class="card"><h2 class="u-mt-0">Latest metrics</h2><table class="kv-table" id="run-metrics">${metricRows(kv(data.metrics))}</table></div>
          <div class="card"><h2 class="u-mt-0">Params</h2><table class="kv-table" id="run-params">${kvRows(kv(data.params), "mono", v => escapeHTML(v))}</table></div>
        </div>
        <div id="run-charts"></div>
        ${this._renderLineage(expID, runID, lineageRes)}
        <div class="section" id="notes-section"><h2>Notes</h2>${this._renderNoteCard(noteRes, !!asOfMs)}</div>
        <div class="section">
          <h2>Artifacts</h2>
          <div class="card" id="artifacts-list"></div>
          <div class="u-muted-xs artifact-uri">${escapeHTML(data.artifact_uri || "")}</div>
        </div>`;

      const el = id => $("#" + id, main);
      if (isTrace) window.LMFTrace.render(el("run-trace"), data.spans || []);
      const charts = this._metricCharts(el("run-charts"), [{ id: runID, name: name || shortID }], kv(data.metrics).map(m => m.key), { asOfMs });
      this._loadArtifacts(el("artifacts-list"), runID);

      el("share-btn").addEventListener("click", () => copyText(location.href, "Link copied"));
      el("copy-id").addEventListener("click", () => copyText(runID, "Run ID copied"));
      el("tt-form").addEventListener("submit", ev => {
        ev.preventDefault();
        const ms = new Date(el("tt-picker").value).getTime();
        if (ms > 0) location.hash = `#/experiments/${expID}/runs/${runID}?as_of=${Math.min(ms, Date.now())}`;
      });

      this._runName(el("run-name-slot"), runID, name, !!asOfMs, next => {
        name = next;
        el("crumb-run").textContent = next;
        this.title(next);
      });
      if (asOfMs) return; // a snapshot has nothing to edit or refresh
      this._wireNoteCard(runID, noteRes);

      const starBtn = el("star-btn");
      const paintStar = () => {
        starBtn.textContent = starred ? "★" : "☆";
        starBtn.title = starred ? "Unstar this run" : "Star this run";
        starBtn.setAttribute("aria-label", starBtn.title);
        starBtn.setAttribute("aria-pressed", starred);
      };
      paintStar();
      starBtn.addEventListener("click", async () => {
        starBtn.disabled = true;
        try {
          if (starred) await postJSON("/api/2.0/mlflow/runs/delete-tag", { run_id: runID, key: STARRED_TAG });
          else await postJSON("/api/2.0/mlflow/runs/set-tag", { run_id: runID, key: STARRED_TAG, value: "true" });
          starred = !starred;
          paintStar();
        } catch (err) { showError("Could not update the star", err); }
        starBtn.disabled = false;
      });

      if (deleted) el("run-restore").addEventListener("click", async () => {
        try {
          await postJSON("/api/2.0/mlflow/runs/restore", { run_id: runID });
          showToast("Run restored");
          if (main.isConnected) this.route();
        } catch (err) { showError("Restore failed", err); }
      });
      else el("run-delete").addEventListener("click", async () => {
        if (!await Modal.confirm({
          title: "Delete this run?", danger: true, primaryLabel: "Delete",
          message: "It moves to the Deleted view of its experiment, where you can restore it.",
        })) return;
        try {
          await postJSON("/api/2.0/mlflow/runs/delete", { run_id: runID });
          showToast("Run deleted");
          location.hash = `#/experiments/${expID}`;
        } catch (err) { showError("Delete failed", err); }
      });

      // ── Live updates while the run is in progress ──────────────────────────
      if (data.status !== "RUNNING") return;
      let busy = false;
      const timer = setInterval(async () => {
        if (busy || document.hidden) return;
        busy = true;
        try {
          const now = await fetchJSON(dataURL);
          if (!main.isConnected) return;
          const metrics = kv(now.metrics);
          const before = el("run-metrics").innerHTML;
          if (String(getSelection())) return; // someone is copying a value
          el("run-metrics").innerHTML = metricRows(metrics);
          el("run-params").innerHTML = kvRows(kv(now.params), "mono", v => escapeHTML(v));
          el("run-duration").textContent = durationOf(now);
          el("run-status").innerHTML = pill(now.status);
          // Equal latest values can still mean new points, so also refresh once
          // the run ends; in between, only when something moved.
          if (before !== el("run-metrics").innerHTML || now.status !== "RUNNING") charts.refresh(metrics.map(m => m.key));
          if (now.status !== "RUNNING") {
            clearInterval(timer);
            const live = $(".live", main);
            if (live) live.remove();
          }
        } catch { /* server restart or network: try again next time */ }
        finally { busy = false; }
      }, 5000);
      this.onLeave(() => clearInterval(timer));
    },

    // Run name with in-place editing. Enter or leaving the field saves,
    // Escape restores; `done` makes sure only one of them counts.
    _runName(slot, runID, name, readOnly, onRenamed) {
      const show = () => {
        slot.innerHTML = `<span class="run-name-display">${escapeHTML(name || "(unnamed run)")}</span>` +
          (readOnly ? "" : ` <button class="btn-ghost btn-sm" title="Rename" aria-label="Rename run">✎</button>`);
        if (readOnly) return;
        $("button", slot).addEventListener("click", edit);
        $("span", slot).addEventListener("dblclick", edit);
      };
      const edit = () => {
        const inp = document.createElement("input");
        inp.type = "text";
        inp.value = name;
        inp.className = "run-rename-input";
        inp.setAttribute("aria-label", "Run name");
        slot.replaceChildren(inp);
        inp.focus();
        inp.select();
        let done = false;
        const finish = async save => {
          if (done) return;
          done = true;
          const next = inp.value.trim();
          if (save && next && next !== name) {
            try {
              await postJSON("/api/2.0/mlflow/runs/update", { run_id: runID, run_name: next });
              name = next;
              onRenamed(name);
            } catch (err) { showError("Rename failed", err); }
          }
          show();
        };
        inp.addEventListener("keydown", ev => {
          if (ev.key === "Enter") { ev.preventDefault(); finish(true); }
          if (ev.key === "Escape") { ev.stopPropagation(); finish(false); }
        });
        inp.addEventListener("blur", () => finish(true));
      };
      show();
    },

    _renderNoteCard(noteRes, readOnly) {
      const hasNote = noteRes && noteRes.content;
      const md = hasNote ? renderMarkdown(noteRes.content) : "";
      const meta = hasNote
        ? `<div class="note-meta">Last edited${noteRes.updated_by ? " by " + escapeHTML(noteRes.updated_by) : ""} ${formatTime(noteRes.updated_at)}</div>`
        : "";
      return `
        <div class="card note-card" id="note-card">
          <div id="note-view-mode" ${hasNote ? "" : 'style="display:none"'}>
            <div class="note-rendered" id="note-rendered">${md}</div>
            ${meta}
            ${readOnly ? "" : `<button class="btn-ghost btn-sm" id="note-edit-btn">Edit</button>`}
          </div>
          <div id="note-edit-mode" style="display:none">
            <textarea id="note-textarea" aria-label="Note (Markdown)" rows="6" style="width:100%;font-family:var(--mono);font-size:12px;background:var(--bg-card);color:var(--fg);border:1px solid var(--border);border-radius:6px;padding:8px;resize:vertical">${hasNote ? escapeHTML(noteRes.content) : ""}</textarea>
            <div style="display:flex;gap:8px;margin-top:8px">
              <button id="note-save-btn" class="btn-primary">Save</button>
              <button class="btn-ghost" id="note-cancel-btn">Cancel</button>
            </div>
          </div>
          ${hasNote ? "" : readOnly ? `<span class="u-muted-sm">No note.</span>` : `<button class="btn-ghost" id="note-add-btn">+ Add note</button>`}
        </div>`;
    },

    _wireNoteCard(runID, noteRes) {
      let currentContent = (noteRes && noteRes.content) || "";

      const viewMode = $("#note-view-mode");
      const editMode = $("#note-edit-mode");
      const rendered = $("#note-rendered");
      const textarea = $("#note-textarea");
      const editBtn = $("#note-edit-btn");
      const saveBtn = $("#note-save-btn");
      const cancelBtn = $("#note-cancel-btn");
      const addBtn = $("#note-add-btn");
      const noteCard = $("#note-card");

      const showEdit = () => {
        if (viewMode) viewMode.style.display = "none";
        editMode.style.display = "";
        if (addBtn) addBtn.style.display = "none";
        textarea.value = currentContent;
        textarea.focus();
      };

      const showView = (newContent) => {
        currentContent = newContent;
        editMode.style.display = "none";
        if (newContent) {
          viewMode.style.display = "";
          if (rendered) rendered.innerHTML = renderMarkdown(newContent);
          if (addBtn) addBtn.style.display = "none";
        } else {
          if (viewMode) viewMode.style.display = "none";
          if (addBtn) addBtn.style.display = "";
        }
      };

      if (editBtn) editBtn.addEventListener("click", showEdit);
      if (addBtn) addBtn.addEventListener("click", showEdit);
      if (cancelBtn) cancelBtn.addEventListener("click", () => showView(currentContent));

      if (saveBtn) {
        saveBtn.addEventListener("click", async () => {
          const newContent = textarea.value;
          const noteSection = noteCard.parentElement;
          try {
            const resp = await fetchJSON(`/api/v1/runs/${runID}/note`, {
              method: "PUT",
              body: JSON.stringify({ content: newContent }),
            });
            // Re-render note card with fresh data
            if (noteSection.isConnected) { // still on this run's page
              noteSection.innerHTML = "<h2>Notes</h2>" + this._renderNoteCard(newContent ? resp : null);
              this._wireNoteCard(runID, newContent ? resp : null);
            }
          } catch (err) {
            showError("Failed to save note", err);
          }
        });
      }
    },

    // Artifact tree. Directories load their children when opened, files load a
    // preview; both only once.
    async _loadArtifacts(box, runID, dir) {
      const PREVIEW = 64 * 1024;
      const url = path => `/api/2.0/mlflow-artifacts/artifacts/${encodeURIComponent(runID)}/${encodePath(path)}`;
      box.innerHTML = `<span class="u-muted-sm">Loading…</span>`;
      let files;
      try {
        const data = await fetchJSON(`/api/2.0/mlflow/artifacts/list?run_id=${runID}` + (dir ? `&path=${encodeURIComponent(dir)}` : ""));
        files = data.files || [];
      } catch (err) {
        box.innerHTML = `<span class="u-muted-sm">Could not list artifacts: ${errText(err)}</span>`;
        return;
      }
      if (!files.length) {
        box.innerHTML = `<span class="u-muted-sm">${dir ? "Empty folder." : "No artifacts."}</span>`;
        return;
      }
      files.sort((a, b) => (b.is_dir ? 1 : 0) - (a.is_dir ? 1 : 0) || a.path.localeCompare(b.path));
      box.innerHTML = "";

      const preview = async (slot, path) => {
        const ext = path.includes(".") ? path.split(".").pop().toLowerCase() : "";
        if (ext === "svg") {
          // Artifacts are served as octet-stream, which browsers do not render
          // as SVG. Inside <img> its scripts never run.
          try {
            const text = await (await request(url(path))).text();
            slot.innerHTML = `<img class="artifact-img" src="data:image/svg+xml,${encodeURIComponent(text).replace(/'/g, "%27")}" alt="${escapeHTML(path)}" />`;
          } catch (err) {
            slot.innerHTML = `<span class="u-muted-sm">Preview unavailable: ${errText(err)}</span>`;
          }
          return;
        }
        if (["png", "jpg", "jpeg", "gif", "webp"].includes(ext)) {
          slot.innerHTML = `<img class="artifact-img" src="${escapeHTML(url(path))}" alt="${escapeHTML(path)}" />`;
          return;
        }
        if (!["json", "txt", "md", "log", "yaml", "yml", "csv", "tsv", "py", "toml", "ini", "cfg", "sh", "sql", "xml", "html", "jsonl", "mlmodel", ""].includes(ext)) {
          slot.innerHTML = `<span class="u-muted-sm">No preview for this file type.</span>`;
          return;
        }
        try {
          const resp = await request(url(path), { headers: { Range: `bytes=0-${PREVIEW - 1}` } });
          const total = Number((resp.headers.get("Content-Range") || "").split("/")[1]) || 0;
          const text = (await resp.text()).slice(0, PREVIEW);
          const cutOff = total > PREVIEW;
          if (!text) {
            slot.innerHTML = `<span class="u-muted-sm">Empty file.</span>`;
          } else if (text.includes("\u0000")) {
            slot.innerHTML = `<span class="u-muted-sm">Binary file, no preview.</span>`;
          } else if (ext === "csv") {
            slot.innerHTML = renderCSVPreview(text, cutOff);
          } else {
            let shown = text;
            if (ext === "json" && !cutOff) { try { shown = JSON.stringify(JSON.parse(text), null, 2); } catch { /* show as is */ } }
            slot.innerHTML = `<pre class="artifact-pre">${escapeHTML(shown)}</pre>` +
              (cutOff ? `<div class="u-muted-xs">First ${formatBytes(PREVIEW)} of ${formatBytes(total)}.</div>` : "");
          }
        } catch (err) {
          // A range on an empty file is answered with 416.
          slot.innerHTML = `<span class="u-muted-sm">${err.status === 416 ? "Empty file." : "Preview unavailable: " + errText(err)}</span>`;
        }
      };

      files.forEach(f => {
        const base = f.path.split("/").pop();
        const det = document.createElement("details");
        det.className = "artifact-entry";
        det.innerHTML = `
          <summary>${f.is_dir ? "📁 " : ""}${escapeHTML(base)}${f.is_dir ? "/" : ` <span class="u-muted-xs">${formatBytes(f.file_size || 0)}</span>
            <a href="${escapeHTML(url(f.path))}" download="${escapeHTML(base)}">Download</a>`}</summary>
          <div class="artifact-slot"></div>`;
        const slot = $(".artifact-slot", det);
        det.addEventListener("toggle", ev => {
          if (ev.target !== det || !det.open || slot.dataset.loaded) return;
          slot.dataset.loaded = "1";
          if (f.is_dir) this._loadArtifacts(slot, runID, f.path);
          else preview(slot, f.path);
        });
        box.appendChild(det);
      });
    },

    _renderLineage(expID, runID, lineage) {
      if (!lineage) return "";
      const ancestors = lineage.ancestors || [];
      const descendants = lineage.descendants || [];
      const datasets = lineage.datasets || [];
      if (!ancestors.length && !descendants.length && !datasets.length) return "";

      const runLink = (r) => {
        const rExpID = r.experiment_id || expID;
        const label = escapeHTML(r.name || r.id.slice(0, 8));
        return `<a href="#/experiments/${rExpID}/runs/${r.id}" class="lineage-node">${label} <span class="mono" style="font-size:11px">${r.id.slice(0, 8)}</span></a>`;
      };
      const dsLink = (d) => {
        const label = escapeHTML(d.name) + (d.version ? ` <span class="mono" style="font-size:11px">v${d.version}</span>` : "");
        // Deep-link to the specific version when known, fall back to the
        // dataset detail page (which lands on latest), or the index for
        // legacy v0.3 inputs that have no datasets_v2 mirror.
        let href = "#/datasets";
        if (d.dataset_id && d.version) {
          href = `#/datasets/${encodeURIComponent(d.name)}/v${d.version}`;
        } else if (d.dataset_id) {
          href = `#/datasets/${encodeURIComponent(d.name)}`;
        }
        return `<a href="${href}" class="lineage-node lineage-dataset">${label}</a>`;
      };

      // The API lists the direct parent first; the chain reads top-down.
      const ancestorChain = ancestors.slice().reverse().map(r =>
        `<div class="lineage-item lineage-ancestor">${runLink(r)}</div><div class="lineage-arrow">↓</div>`
      ).join("");

      // Current run node
      const currentNode = `<div class="lineage-item lineage-current"><strong>${escapeHTML(runID.slice(0, 8))}</strong> <span style="color:var(--fg-muted)">(this run)</span></div>`;

      // Children (direct descendants shown as a list)
      const childrenHTML = descendants.length
        ? `<div class="lineage-arrow">↓</div><div class="lineage-children">${descendants.map(r =>
            `<div class="lineage-item lineage-child">${runLink(r)}</div>`
          ).join("")}</div>`
        : "";

      // Inputs strip — datasets the run consumed.
      const datasetsHTML = datasets.length
        ? `<div class="lineage-datasets-strip">
             <span class="u-muted-xs">Inputs:</span>
             ${datasets.map(dsLink).join("")}
           </div>`
        : "";

      return `
        <h2 style="display:flex;align-items:baseline;gap:12px">Lineage
          <a href="#/experiments/${expID}/runs/${runID}/lineage" class="u-muted-xs" style="font-weight:normal;text-decoration:underline">Open full DAG</a>
        </h2>
        <div class="card lineage-tree">
          ${ancestorChain}${currentNode}${childrenHTML}
          ${datasetsHTML}
        </div>`;
    },

    // ── Run lineage DAG (v1.4) ───────────────────────────────────────────────
    //
    // Layered top-down layout: ancestors at top → current → descendants below.
    // Datasets appear as a side strip linked to the current run. Each node
    // is a clickable rect; clicking a run navigates to that run, clicking
    // a dataset opens the dataset detail page.
    async renderRunLineage(expID, runID) {
      const main = $("#app");
      const params = new URLSearchParams(location.hash.split("?")[1] || "");
      const direction = params.get("direction") || "both";
      const depth = clampInt(params.get("depth"), 1, 8, 4);
      const fanout = clampInt(params.get("fanout"), 1, 200, 50);
      let lineage;
      try {
        lineage = await fetchJSON(
          `/api/v1/runs/${runID}/lineage?direction=${direction}&depth=${depth}&fanout=${fanout}`,
        );
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load lineage: ${errText(err)}</div>`;
        return;
      }

      if (!main.isConnected) return;
      const run = lineage.run || {};
      const ancestors = lineage.ancestors || [];
      const descendants = lineage.descendants || [];
      const datasets = lineage.datasets || [];

      // Build node levels: ancestors top→bottom (deepest ancestor at the
      // top), then current, then descendants grouped by their distance
      // from `run` (BFS order — siblings on the same row).
      // descendants come back flat; reconstruct levels by re-walking the
      // parent_run_id chain via a quick child-of-current map.
      const childrenOf = new Map(); // parentID → [run]
      for (const d of descendants) {
        const arr = childrenOf.get(d.parent_run_id) || [];
        arr.push(d);
        childrenOf.set(d.parent_run_id, arr);
      }
      const descendantLevels = [];
      let frontier = [run.id];
      while (frontier.length) {
        const next = [];
        const levelRuns = [];
        for (const pid of frontier) {
          const kids = childrenOf.get(pid) || [];
          for (const k of kids) {
            levelRuns.push(k);
            next.push(k.id);
          }
        }
        if (!levelRuns.length) break;
        descendantLevels.push(levelRuns);
        frontier = next;
      }

      const levels = [];
      // Ancestors: top is deepest ancestor, bottom-most is run's direct parent.
      const ancestorsTopFirst = ancestors.slice().reverse();
      for (const a of ancestorsTopFirst) levels.push([a]);
      levels.push([run]);
      for (const lvl of descendantLevels) levels.push(lvl);

      // SVG layout
      const nodeW = 180, nodeH = 44, gapX = 24, gapY = 60;
      const widest = Math.max(...levels.map(l => l.length));
      const svgW = Math.max(800, widest * (nodeW + gapX) + gapX);
      const svgH = levels.length * (nodeH + gapY) + 40 + (datasets.length ? 70 : 0);

      // Position lookup: id → {x,y,run}
      const pos = new Map();
      levels.forEach((lvl, i) => {
        const lvlW = lvl.length * nodeW + (lvl.length - 1) * gapX;
        const startX = (svgW - lvlW) / 2;
        const y = 20 + i * (nodeH + gapY);
        lvl.forEach((r, j) => {
          pos.set(r.id, { x: startX + j * (nodeW + gapX), y, run: r });
        });
      });

      // Edges: parent_run_id → child for everything that has both endpoints
      // on the canvas.
      const edges = [];
      for (const [, p] of pos) {
        const r = p.run;
        if (r.parent_run_id && pos.has(r.parent_run_id)) {
          const parent = pos.get(r.parent_run_id);
          edges.push({
            x1: parent.x + nodeW / 2, y1: parent.y + nodeH,
            x2: p.x + nodeW / 2,      y2: p.y,
          });
        }
      }
      // Edges from current run to datasets, drawn as a strip below.
      const dsY = 20 + levels.length * (nodeH + gapY);
      const dsW = 160, dsH = 32, dsGap = 12;
      const dsStripW = datasets.length * dsW + (datasets.length - 1) * dsGap;
      const dsStartX = (svgW - dsStripW) / 2;
      const currentPos = pos.get(run.id);

      // Use the project-wide escapeHTML for both element-content and
      // attribute contexts — it handles &, <, >, ", and ' uniformly.
      const escAttr = s => escapeHTML(s);
      const clip = (t, n) => (t.length > n ? t.slice(0, n - 1) + "…" : t);
      const renderRunNode = (r) => {
        const p = pos.get(r.id);
        const isCurrent = r.id === run.id;
        const label = (r.name || r.id.slice(0, 8));
        const sub = r.id.slice(0, 8);
        const cls = isCurrent ? "lin-node lin-node-current" : "lin-node";
        const targetExp = r.experiment_id || expID;
        return `
          <g class="${cls}" data-href="#/experiments/${targetExp}/runs/${r.id}" tabindex="0" role="link" aria-label="Open run ${escAttr(label)}">
            <rect x="${p.x}" y="${p.y}" width="${nodeW}" height="${nodeH}" rx="6"></rect>
            <text x="${p.x + 12}" y="${p.y + 18}" class="lin-node-label">${escapeHTML(clip(label, 22))}</text>
            <text x="${p.x + 12}" y="${p.y + 34}" class="lin-node-sub">${sub}${isCurrent ? " · this run" : ""}</text>
          </g>`;
      };
      const renderDataset = (d, i) => {
        const x = dsStartX + i * (dsW + dsGap);
        let href = "#/datasets";
        if (d.dataset_id && d.version) {
          href = `#/datasets/${encodeURIComponent(d.name)}/v${d.version}`;
        } else if (d.dataset_id) {
          href = `#/datasets/${encodeURIComponent(d.name)}`;
        }
        const label = d.name + (d.version ? ` v${d.version}` : "");
        return `
          <g class="lin-node lin-node-dataset" data-href="${href}" tabindex="0" role="link" aria-label="Open dataset ${escAttr(d.name)}">
            <rect x="${x}" y="${dsY}" width="${dsW}" height="${dsH}" rx="6"></rect>
            <text x="${x + 10}" y="${dsY + 20}" class="lin-node-label">${escapeHTML(clip(label, 20))}</text>
          </g>`;
      };
      const dsEdges = datasets.map((_, i) => {
        const x = dsStartX + i * (dsW + dsGap) + dsW / 2;
        return `<line class="lin-edge lin-edge-dataset" x1="${currentPos.x + nodeW / 2}" y1="${currentPos.y + nodeH}" x2="${x}" y2="${dsY}" />`;
      }).join("");

      main.innerHTML = `
        <div class="toolbar">
          <h1 class="u-toolbar-title">Lineage · <span class="mono">${runID.slice(0, 8)}</span></h1>
          <a href="#/experiments/${expID}/runs/${runID}" class="btn-ghost">Back to run</a>
        </div>
        <div class="card" style="padding:12px;display:flex;gap:14px;align-items:center;flex-wrap:wrap">
          <label class="u-muted-xs">Direction
            <select id="lin-direction">
              <option value="both"${direction === "both" ? " selected" : ""}>both</option>
              <option value="upstream"${direction === "upstream" ? " selected" : ""}>upstream</option>
              <option value="downstream"${direction === "downstream" ? " selected" : ""}>downstream</option>
            </select>
          </label>
          <label class="u-muted-xs">Depth
            <input id="lin-depth" type="number" min="1" max="8" value="${depth}" style="width:60px"/>
          </label>
          <label class="u-muted-xs" title="Per-level fan-out cap (1..200)">Fanout
            <input id="lin-fanout" type="number" min="1" max="200" value="${fanout}" style="width:70px"/>
          </label>
          ${lineage.truncated ? `<span class="status-pill status-FAILED" title="Increase depth or fanout to see more">truncated</span>` : ""}
          <span class="u-muted-xs" style="margin-left:auto">${ancestors.length} ancestor${ancestors.length === 1 ? "" : "s"} · ${descendants.length} descendant${descendants.length === 1 ? "" : "s"} · ${datasets.length} dataset${datasets.length === 1 ? "" : "s"}</span>
        </div>
        <div class="card" style="margin-top:12px;padding:0;overflow:auto">
          <svg class="lineage-svg" width="${svgW}" height="${svgH}" viewBox="0 0 ${svgW} ${svgH}">
            <defs>
              <marker id="lin-arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="6" markerHeight="6" orient="auto">
                <path d="M0,0 L8,4 L0,8 z" fill="currentColor"/>
              </marker>
            </defs>
            ${edges.map(e => `<line class="lin-edge" x1="${e.x1}" y1="${e.y1}" x2="${e.x2}" y2="${e.y2}" marker-end="url(#lin-arrow)"/>`).join("")}
            ${dsEdges}
            ${levels.flat().map(renderRunNode).join("")}
            ${datasets.map(renderDataset).join("")}
          </svg>
        </div>`;

      // Click + keyboard navigation on nodes.
      const navigate = el => {
        const href = el.dataset.href;
        if (href) location.hash = href;
      };
      $$(".lin-node", main).forEach(el => {
        el.addEventListener("click", () => navigate(el));
        el.addEventListener("keydown", e => {
          if (e.key === "Enter" || e.key === " ") { e.preventDefault(); navigate(el); }
        });
      });

      // Direction / depth / fanout controls re-route with new query params.
      const reroute = () => {
        const dir = $("#lin-direction").value;
        const dep = clampInt($("#lin-depth").value, 1, 8, 4);
        const fan = clampInt($("#lin-fanout").value, 1, 200, 50);
        location.hash = `#/experiments/${expID}/runs/${runID}/lineage?direction=${dir}&depth=${dep}&fanout=${fan}`;
      };
      $("#lin-direction").addEventListener("change", reroute);
      $("#lin-depth").addEventListener("change", reroute);
      $("#lin-fanout").addEventListener("change", reroute);
    },

    // ── Traces ───────────────────────────────────────────────────────────────
    async renderTraces() {
      const main = $("#app");
      const state = { q: hashQuery().get("q") || "", errors: hashQuery().get("errors") === "1", items: [], next: "" };
      main.innerHTML = `
        <div class="toolbar">
          <h1>Traces</h1>
          <form id="tr-form" role="search"><input type="search" id="tr-q" placeholder="Span name…" aria-label="Find traces by span name" value="${escapeHTML(state.q)}" /></form>
          <label class="check"><input type="checkbox" id="tr-errors" ${state.errors ? "checked" : ""}/> Only with errors</label>
          <span class="spacer"></span>
          <button id="tr-refresh">Refresh</button>
        </div>
        <div id="tr-error" class="inline-error" role="alert" hidden></div>
        <div id="tr-list"></div>
        <div class="load-more"><button id="tr-more" hidden>Load more</button></div>`;
      const el = id => $("#" + id, main);

      const paint = () => {
        const filtered = state.q || state.errors;
        el("tr-more").hidden = !state.next;
        el("tr-list").innerHTML = state.items.length ? `
          <div class="card table-card"><table>
            <thead><tr><th>Trace</th><th>Started</th><th class="numeric">Duration</th><th class="numeric">Spans</th><th>Status</th><th>Source</th></tr></thead>
            <tbody>${state.items.map((t, i) => `
              <tr data-row-index="${i}" data-trace="${escapeHTML(t.trace_id)}">
                <td><a href="#/traces/${encodeURIComponent(t.trace_id)}">${escapeHTML(t.name || "(unnamed)")}</a> <span class="u-muted-xs mono">${escapeHTML(t.trace_id.slice(0, 8))}</span></td>
                <td class="nowrap">${formatTime(t.start_time_ns / 1e6)}</td>
                <td class="numeric">${t.end_time_ns ? window.LMFTrace.duration(t.end_time_ns - t.start_time_ns) : "—"}</td>
                <td class="numeric">${t.span_count}</td>
                <td>${t.error_count ? `<span class="status-pill status-FAILED">✕ ${t.error_count} error${t.error_count === 1 ? "" : "s"}</span>` : `<span class="status-pill status-FINISHED">ok</span>`}</td>
                <td class="u-muted-sm">${t.run_id ? "run " + escapeHTML(t.run_id.slice(0, 8)) : "OpenTelemetry"}</td>
              </tr>`).join("")}</tbody>
          </table></div>` : filtered ? `<div class="empty card">No traces match.</div>` : `
          <div class="empty card">
            <p>No traces yet. Point any OpenTelemetry exporter at this server:</p>
            <pre>OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=${escapeHTML(location.origin)}/v1/traces
OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf</pre>
            <p>Spans may carry a <code>litemlflow.run_id</code> attribute to attach them to a run.</p>
          </div>`;
      };
      let seq = 0;
      const load = async more => {
        const mine = ++seq;
        const p = new URLSearchParams();
        if (state.q) p.set("q", state.q);
        if (state.errors) p.set("errors", "1");
        const q = p.toString();
        history.replaceState(null, "", "#/traces" + (q ? "?" + q : ""));
        p.set("max_results", "50");
        if (more) p.set("page_token", state.next);
        try {
          const d = await fetchJSON("/api/v1/traces?" + p);
          if (!main.isConnected || mine !== seq) return;
          state.items = more ? state.items.concat(d.traces || []) : d.traces || [];
          state.next = d.next_page_token || "";
          el("tr-error").hidden = true;
          paint();
        } catch (err) {
          if (!main.isConnected || mine !== seq) return;
          el("tr-error").textContent = err.message;
          el("tr-error").hidden = false;
        }
      };
      const search = () => { state.q = el("tr-q").value.trim(); load(false); };
      el("tr-form").addEventListener("submit", ev => { ev.preventDefault(); search(); });
      el("tr-q").addEventListener("input", ev => { if (!ev.target.value && state.q) search(); });
      el("tr-errors").addEventListener("change", ev => { state.errors = ev.target.checked; load(false); });
      el("tr-refresh").addEventListener("click", () => load(false));
      el("tr-more").addEventListener("click", () => load(true));
      el("tr-list").addEventListener("click", ev => {
        const row = ev.target.closest("tr[data-trace]");
        if (row && !ev.target.closest("a")) location.hash = `#/traces/${encodeURIComponent(row.dataset.trace)}`;
      });
      await load(false);
    },

    async renderTrace(traceID) {
      const main = $("#app");
      let spans;
      try {
        spans = (await fetchJSON(`/api/v1/traces/${encodeURIComponent(traceID)}`)).spans || [];
      } catch (err) {
        main.innerHTML = `<div class="crumbs"><a href="#/traces">Traces</a></div><div class="empty">Failed to load the trace: ${errText(err)}</div>`;
        return;
      }
      if (!main.isConnected) return;
      const root = spans.find(s => !s.parent_id) || spans[0] || {};
      this.title(root.name || "Trace");
      main.innerHTML = `
        <div class="crumbs"><a href="#/traces">Traces</a> / ${escapeHTML(traceID.slice(0, 16))}</div>
        <div class="page-head"><h1>${escapeHTML(root.name || "Trace")}</h1><span id="trace-run"></span>
          <button id="trace-share" class="btn-ghost">Copy link</button></div>
        <div id="trace-view"></div>`;
      window.LMFTrace.render($("#trace-view", main), spans);
      $("#trace-share", main).addEventListener("click", () => copyText(location.href, "Link copied"));
      const runID = (spans.find(s => s.run_id) || {}).run_id;
      if (!runID) return;
      try {
        const run = (await fetchJSON(`/api/2.0/mlflow/runs/get?run_id=${encodeURIComponent(runID)}`)).run;
        $("#trace-run", main).innerHTML = `<a href="#/experiments/${run.info.experiment_id}/runs/${runID}">Open run ${escapeHTML(run.info.run_name || runID.slice(0, 8))}</a>`;
      } catch { /* the trace is still useful without its run */ }
    },

    // ── Prompts list ─────────────────────────────────────────────────────────
    async renderPrompts() {
      const main = $("#app");
      let prompts = [];
      try {
        const data = await fetchJSON("/api/v1/prompts");
        prompts = data.prompts || [];
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load prompts: ${errText(err)}</div>`;
        return;
      }
      if (!main.isConnected) return;

      const rows = prompts.map((p, i) => `
        <tr data-row-index="${i}" data-prompt-name="${escapeHTML(p.name)}">
          <td><a href="#/prompts/${encodeURIComponent(p.name)}">${escapeHTML(p.name)}</a></td>
          <td class="mono">v${escapeHTML(String(p.version))}</td>
          <td>${escapeHTML(p.description || "—")}</td>
          <td>${formatTime(p.created_at)}</td>
        </tr>`).join("");

      main.innerHTML = `
        <div class="toolbar">
          <h1 style="margin:0">Prompts</h1>
          <button id="new-prompt-btn" class="btn-primary" title="Register a new prompt">+ New prompt</button>
        </div>
        <p style="color:var(--fg-muted);margin-top:0">
          Versioned, content-addressed text snippets. Aliases like <code>production</code> or <code>candidate</code>
          pin a stable version while you iterate.
          <a href="https://github.com/gorevds/litemlflow/blob/master/docs/cookbook.md" target="_blank" rel="noopener noreferrer">Cookbook</a>.
        </p>
        ${prompts.length ? `
        <div class="card table-card">
          <table>
            <thead><tr><th>Name</th><th>Latest</th><th>Description</th><th>Created</th></tr></thead>
            <tbody>${rows}</tbody>
          </table>
        </div>` : `
        <div class="empty card">
          <p>No prompts yet. Register one with the <strong>+ New prompt</strong> button, or programmatically:</p>
          <pre>from litemlflow import Client
c = Client("${location.origin}")
c.create_prompt("rag.system", "You are a helpful assistant.", description="seed v1")</pre>
        </div>`}`;

      $("#new-prompt-btn").addEventListener("click", () => this._showPromptCreateModal());
      $$("tr[data-prompt-name]", main).forEach(tr => {
        tr.style.cursor = "pointer";
        tr.addEventListener("click", e => {
          if (e.target.tagName === "A") return;
          location.hash = `#/prompts/${encodeURIComponent(tr.dataset.promptName)}`;
        });
      });
    },

    _showPromptCreateModal(prefillName, prefillContent) {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      wrap.innerHTML = `
        <div class="card modal" style="max-width:600px">
          <h2 style="margin-top:0">${prefillName ? "New version" : "New prompt"}</h2>
          <p style="color:var(--fg-muted);font-size:13px;margin-top:0">
            Identical text under the same name reuses the existing version.
          </p>
          <table class="form-table">
            <tr>
              <th><label for="np-name">Name</label></th>
              <td><input type="text" id="np-name" placeholder="e.g. rag.system" style="width:100%" value="${escapeHTML(prefillName || "")}"/></td>
            </tr>
            <tr>
              <th><label for="np-content">Content</label></th>
              <td><textarea id="np-content" rows="8" placeholder="You are a helpful assistant." style="width:100%;font-family:var(--mono);font-size:13px">${escapeHTML(prefillContent || "")}</textarea></td>
            </tr>
            <tr>
              <th><label for="np-desc">Description (optional)</label></th>
              <td><input type="text" id="np-desc" placeholder="What is this prompt for?" style="width:100%"/></td>
            </tr>
          </table>
          <div id="np-err" style="color:var(--error);min-height:18px;font-size:13px"></div>
          <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:8px">
            <button id="np-cancel">Cancel</button>
            <button id="np-save" class="btn-primary">Register</button>
          </div>
        </div>`;
      document.body.appendChild(wrap);
      $("#np-name").focus();

      const close = () => wrap.remove();
      wrap.addEventListener("click", e => { if (e.target === wrap) close(); });
      $("#np-cancel").addEventListener("click", close);
      const submit = async () => {
        const name = $("#np-name").value.trim();
        const content = $("#np-content").value;
        const description = $("#np-desc").value.trim();
        if (!name) { $("#np-err").textContent = "Name is required."; return; }
        if (!content) { $("#np-err").textContent = "Content is required."; return; }
        try {
          await fetchJSON("/api/v1/prompts", {
            method: "POST",
            body: JSON.stringify({ name, content, description }),
          });
          showToast(`Registered prompt ${name}`);
          close();
          const target = `#/prompts/${encodeURIComponent(name)}`;
          if (location.hash === target) App.route(); else location.hash = target;
        } catch (err) {
          $("#np-err").textContent = err.message;
        }
      };
      $("#np-save").addEventListener("click", submit);
      $("#np-name").addEventListener("keydown", e => { if (e.key === "Enter") $("#np-content").focus(); });
      $("#np-content").addEventListener("keydown", e => { if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) submit(); });
    },

    // ── Project management (lmf.project tag) ──────────────────────────────────
    _showNewProjectModal(exps, knownProjects) {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      const expOpts = (exps || []).map(e => `
        <label style="display:block;padding:2px 0">
          <input type="checkbox" data-exp-id="${e.experiment_id}" />
          <span class="mono" style="color:var(--fg-muted)">#${e.experiment_id}</span>
          ${escapeHTML(e.name)}
        </label>`).join("");
      wrap.innerHTML = `
        <div class="card modal" style="max-width:520px">
          <h2 style="margin-top:0">New project</h2>
          <p style="color:var(--fg-muted);font-size:13px;margin:0 0 12px">
            A project is just a label that groups experiments. Existing projects: ${
              knownProjects.length ? knownProjects.map(p => `<code>${escapeHTML(p)}</code>`).join(", ") : "<em>none yet</em>"
            }
          </p>
          <table class="form-table">
            <tr>
              <th><label for="np-proj-name">Name</label></th>
              <td><input type="text" id="np-proj-name" placeholder="e.g. Search Quality" style="width:100%"/></td>
            </tr>
            <tr>
              <th>Assign experiments</th>
              <td>
                <div style="max-height:200px;overflow-y:auto;border:1px solid var(--border);padding:8px;border-radius:6px">
                  ${expOpts || `<div class="empty">No experiments to assign yet.</div>`}
                </div>
                <div style="font-size:12px;color:var(--fg-muted);margin-top:4px">
                  You can assign more experiments later via the Move… button on each row.
                </div>
              </td>
            </tr>
          </table>
          <div id="np-proj-err" style="color:var(--error);min-height:18px;font-size:13px"></div>
          <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:8px">
            <button id="np-proj-cancel">Cancel</button>
            <button id="np-proj-save" class="btn-primary">Create project</button>
          </div>
        </div>`;
      document.body.appendChild(wrap);
      $("#np-proj-name").focus();

      const close = () => wrap.remove();
      wrap.addEventListener("click", e => { if (e.target === wrap) close(); });
      $("#np-proj-cancel").addEventListener("click", close);

      const submit = async () => {
        const name = $("#np-proj-name").value.trim();
        if (!name) { $("#np-proj-err").textContent = "Project name is required."; return; }
        const ids = $$("input[data-exp-id]:checked", wrap).map(cb => cb.dataset.expId);
        // A project is a tag on its experiments; without one nothing is stored.
        if (!ids.length) { $("#np-proj-err").textContent = "Select at least one experiment."; return; }
        try {
          // Set lmf.project tag on each selected experiment.
          for (const id of ids) {
            await this._setExperimentProject(id, name);
          }
          showToast(`Created project ${name} with ${ids.length} experiment${ids.length === 1 ? "" : "s"}`);
          close();
          App.route();
        } catch (err) {
          $("#np-proj-err").textContent = err.message;
        }
      };
      $("#np-proj-save").addEventListener("click", submit);
      $("#np-proj-name").addEventListener("keydown", e => { if (e.key === "Enter") submit(); });
    },

    _showMoveProjectModal(expID, currentProj, knownProjects) {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      const opts = ['<option value="">— No project —</option>']
        .concat(knownProjects.map(p =>
          `<option value="${escapeHTML(p)}" ${p === currentProj ? "selected" : ""}>${escapeHTML(p)}</option>`))
        .concat(['<option value="__new__">+ Create new project…</option>'])
        .join("");
      wrap.innerHTML = `
        <div class="card modal" style="max-width:420px">
          <h2 style="margin-top:0">Move experiment to project</h2>
          <table class="form-table">
            <tr>
              <th><label for="mv-proj">Project</label></th>
              <td><select id="mv-proj" style="width:100%">${opts}</select></td>
            </tr>
            <tr id="mv-newrow" style="display:none">
              <th><label for="mv-newname">New name</label></th>
              <td><input type="text" id="mv-newname" placeholder="e.g. Sales Forecast" style="width:100%"/></td>
            </tr>
          </table>
          <div id="mv-err" style="color:var(--error);min-height:18px;font-size:13px"></div>
          <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:8px">
            <button id="mv-cancel">Cancel</button>
            <button id="mv-save" class="btn-primary">Apply</button>
          </div>
        </div>`;
      document.body.appendChild(wrap);

      const close = () => wrap.remove();
      wrap.addEventListener("click", e => { if (e.target === wrap) close(); });
      $("#mv-cancel").addEventListener("click", close);
      $("#mv-proj").addEventListener("change", () => {
        const isNew = $("#mv-proj").value === "__new__";
        $("#mv-newrow").style.display = isNew ? "" : "none";
        if (isNew) $("#mv-newname").focus();
      });
      $("#mv-save").addEventListener("click", async () => {
        let target = $("#mv-proj").value;
        if (target === "__new__") {
          target = $("#mv-newname").value.trim();
          if (!target) { $("#mv-err").textContent = "Enter a name for the new project."; return; }
        }
        try {
          await this._setExperimentProject(expID, target);
          showToast(target ? `Moved to ${target}` : "Removed from project");
          close();
          App.route();
        } catch (err) {
          $("#mv-err").textContent = err.message;
        }
      });
    },

    async _setExperimentProject(experimentID, projectName) {
      // MLflow doesn't have a public delete-experiment-tag endpoint; setting
      // the value to "" is treated as unassigned by the rendering code
      // (projectOf falls back to "" when the value is empty).
      return fetchJSON("/api/2.0/mlflow/experiments/set-experiment-tag", {
        method: "POST",
        body: JSON.stringify({
          experiment_id: String(experimentID),
          key: "lmf.project",
          value: projectName || "",
        }),
      });
    },

    // ── Prompt detail ────────────────────────────────────────────────────────
    async renderPromptDetail(name) {
      const main = $("#app");
      const api = `/api/v1/prompts/${encodeURIComponent(name)}`;
      let versions, aliases;
      try {
        const [v, a] = await Promise.all([fetchJSON(`${api}/versions`), fetchJSON(`${api}/aliases`)]);
        versions = (v.versions || []).sort((x, y) => y.version - x.version);
        aliases = a.aliases || {};
      } catch (err) {
        main.innerHTML = `<div class="crumbs"><a href="#/prompts">Prompts</a></div><div class="empty">Failed to load prompt: ${errText(err)}</div>`;
        return;
      }
      if (!main.isConnected) return;
      this.title(name);
      if (!versions.length) {
        main.innerHTML = `<div class="crumbs"><a href="#/prompts">Prompts</a> / ${escapeHTML(name)}</div><div class="empty card">There is no prompt with this name.</div>`;
        return;
      }
      const byVersion = v => versions.find(x => String(x.version) === String(v));
      let cur = byVersion(hashQuery().get("v")) || versions[0];
      let base = null; // version to diff against

      const aliasTags = v => Object.keys(aliases).filter(a => aliases[a] === v).sort().map(a => `<span class="tag">${escapeHTML(a)}</span>`).join(" ");

      main.innerHTML = `
        <div class="crumbs"><a href="#/prompts">Prompts</a> / ${escapeHTML(name)}</div>
        <div class="page-head"><h1>${escapeHTML(name)}</h1><button id="pr-new" class="btn-primary">New version</button></div>
        <div class="prompt-grid">
          <div class="card table-card"><table>
            <thead><tr><th>Version</th><th>Created</th></tr></thead><tbody id="pr-versions"></tbody></table></div>
          <div class="card" id="pr-view"></div>
        </div>`;

      const paint = () => {
        $("#pr-versions", main).innerHTML = versions.map((v, i) => `
          <tr data-row-index="${i}" data-version="${v.version}" class="${v === cur ? "current" : ""}">
            <td><button class="btn-link" ${v === cur ? 'aria-current="true"' : ""}>v${v.version}</button> ${aliasTags(v.version)}</td>
            <td class="nowrap">${formatTime(v.created_at)}</td></tr>`).join("");
        const others = versions.filter(v => v !== cur);
        $("#pr-view", main).innerHTML = `
          <div class="toolbar">
            <h2 class="u-m-0">v${cur.version}</h2>${aliasTags(cur.version)}
            <span class="spacer"></span>
            ${others.length ? `<label class="check">Compare with <select id="pr-base"><option value="">—</option>${others.map(v =>
              `<option value="${v.version}" ${base === v ? "selected" : ""}>v${v.version}</option>`).join("")}</select></label>` : ""}
            <button id="pr-alias">Set alias…</button>
            <button id="pr-copy">Copy text</button>
          </div>
          ${cur.description || cur.created_by ? `<p class="u-muted-sm">${escapeHTML([cur.description, cur.created_by && "by " + cur.created_by].filter(Boolean).join(" · "))}</p>` : ""}
          ${base ? `<p class="u-muted-sm">Changes from v${base.version} to v${cur.version}</p><div class="diff-block">${renderLineDiff(base.content || "", cur.content || "")}</div>`
            : `<pre class="prompt-text">${escapeHTML(cur.content || "")}</pre>`}`;

        $("#pr-copy", main).addEventListener("click", () => copyText(cur.content || "", `v${cur.version} copied`));
        const sel = $("#pr-base", main);
        if (sel) sel.addEventListener("change", () => { base = byVersion(sel.value) || null; paint(); });
        $("#pr-alias", main).addEventListener("click", async () => {
          const alias = await Modal.prompt({ title: `Point an alias at v${cur.version}`, label: "Alias", placeholder: "production", defaultValue: "production" });
          if (!alias || !alias.trim()) return;
          try {
            await postJSON(`${api}/aliases`, { alias: alias.trim(), version: cur.version });
            aliases[alias.trim()] = cur.version;
            showToast(`${alias.trim()} → v${cur.version}`);
            if (main.isConnected) paint();
          } catch (err) { showError("Could not set the alias", err); }
        });
      };
      $("#pr-versions", main).addEventListener("click", ev => {
        const row = ev.target.closest("tr[data-version]");
        if (!row) return;
        cur = byVersion(row.dataset.version);
        if (base === cur) base = null;
        history.replaceState(null, "", `#/prompts/${encodeURIComponent(name)}?v=${cur.version}`);
        paint();
      });
      $("#pr-new", main).addEventListener("click", () => this._showPromptCreateModal(name, cur.content));
      paint();
    },

    // ── Workspaces list ──────────────────────────────────────────────────────
    async renderWorkspaces() {
      const main = $("#app");
      // T4.22: workspace UI is gated on the multi_tenant feature flag. Solo
      // MLE deploys (the hero use case) get this hidden by default; flip on
      // via --enable-multi-tenant when a real ≥2-workspace setup arrives.
      if (!Features.multiTenant()) {
        main.innerHTML = `
          <h1>Workspaces</h1>
          <div class="empty card">
            <p>The workspace UI is disabled on this deployment.</p>
            <p class="u-muted-sm">Re-run the server with <code>--enable-multi-tenant</code> (or
            <code>LITEMLFLOW_ENABLE_MULTI_TENANT=1</code>) to manage workspaces and members.</p>
          </div>`;
        return;
      }
      try {
        const data = await fetchJSON("/api/v1/workspaces");
        const workspaces = data.workspaces || [];

        const rows = workspaces.map((ws, i) => `
          <tr data-row-index="${i}">
            <td class="mono">${escapeHTML(ws.id)}</td>
            <td>${escapeHTML(ws.name || ws.id)}</td>
            <td>${escapeHTML(ws.description || "—")}</td>
            <td>${formatTime(ws.created_at || ws.creation_time)}</td>
            <td>
              <a href="#/workspaces/${encodeURIComponent(ws.id)}/members" class="btn-link">Manage members</a>
            </td>
          </tr>`).join("");

        main.innerHTML = `
          <div class="toolbar">
            <h1 style="margin:0">Workspaces</h1>
          </div>
          <div class="card table-card">
            <table>
              <thead>
                <tr><th>ID</th><th>Name</th><th>Description</th><th>Created</th><th>Actions</th></tr>
              </thead>
              <tbody>${rows || `<tr><td colspan="5" class="empty">No workspaces found.</td></tr>`}</tbody>
            </table>
          </div>`;
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load workspaces: ${errText(err)}</div>`;
      }
    },

    // ── Workspace members ────────────────────────────────────────────────────
    async renderWorkspaceMembers(wsID) {
      const main = $("#app");
      try {
        const [wsData, membersData] = await Promise.all([
          fetchJSON(`/api/v1/workspaces/${encodeURIComponent(wsID)}`),
          fetchJSON(`/api/v1/workspaces/${encodeURIComponent(wsID)}/members`),
        ]);
        const ws = wsData;
        const members = membersData.members || [];
        this._renderWorkspaceMembersPage(main, wsID, ws, members);
      } catch (err) {
        const status = err.message;
        if (err.status === 403) {
          main.innerHTML = `
            <div class="crumbs"><a href="#/workspaces">Workspaces</a> / ${escapeHTML(wsID)} / Members</div>
            <div class="empty card" style="margin-top:24px">
              You must be an <strong>admin</strong> of workspace
              <code>${escapeHTML(wsID)}</code> to manage its members.
            </div>`;
          return;
        }
        main.innerHTML = `<div class="empty">Failed to load: ${escapeHTML(status)}</div>`;
      }
    },

    _renderWorkspaceMembersPage(main, wsID, ws, members) {
      const roles = ["viewer", "editor", "admin"];

      const memberRows = members.map(m => `
        <tr data-member-id="${escapeHTML(m.user_id)}">
          <td class="mono">${escapeHTML(m.user_id)}</td>
          <td>
            <select class="member-role-select" data-user-id="${escapeHTML(m.user_id)}">
              ${roles.map(r => `<option value="${r}"${r === m.role ? " selected" : ""}>${r}</option>`).join("")}
            </select>
          </td>
          <td>
            <button class="member-remove-btn btn-danger" data-user-id="${escapeHTML(m.user_id)}">Remove</button>
          </td>
        </tr>`).join("");

      main.innerHTML = `
        <div class="crumbs"><a href="#/workspaces">Workspaces</a> / ${escapeHTML(wsID)} / Members</div>
        <h1>${escapeHTML(ws.name || wsID)} — Members</h1>
        ${ws.description ? `<p style="color:var(--fg-muted);margin:-8px 0 16px">${escapeHTML(ws.description)}</p>` : ""}

        <div class="card table-card" style="margin-bottom:20px">
          <table>
            <thead><tr><th>User ID</th><th>Role</th><th>Actions</th></tr></thead>
            <tbody id="members-tbody">
              ${memberRows || `<tr><td colspan="3" class="empty">No members yet.</td></tr>`}
            </tbody>
          </table>
        </div>

        <div class="card" style="margin-bottom:20px">
          <h2 style="margin-top:0">Add member</h2>
          <div class="toolbar" style="flex-wrap:wrap;gap:8px">
            <input type="text" id="new-user-id" placeholder="User ID…" style="flex:1;min-width:140px" />
            <select id="new-user-role" style="padding:6px 10px;border:1px solid var(--border);border-radius:6px;background:var(--bg-card);color:var(--fg);font:inherit">
              ${roles.map(r => `<option value="${r}">${r}</option>`).join("")}
            </select>
            <button id="add-member-btn">+ Add member</button>
          </div>
          <div id="member-msg" style="margin-top:8px;font-size:13px"></div>
        </div>`;

      // Wire role-change dropdowns
      $$(".member-role-select", main).forEach(sel => {
        sel.addEventListener("change", async () => {
          const userID = sel.dataset.userId;
          const role = sel.value;
          try {
            await fetchJSON(`/api/v1/workspaces/${encodeURIComponent(wsID)}/members/${encodeURIComponent(userID)}`, {
              method: "PUT",
              body: JSON.stringify({ role }),
            });
          } catch (err) {
            showError("Failed to update role", err);
            // Reload to restore correct state
            this.renderWorkspaceMembers(wsID);
          }
        });
      });

      // Wire remove buttons
      $$(".member-remove-btn", main).forEach(btn => {
        btn.addEventListener("click", async () => {
          const userID = btn.dataset.userId;
          if (!await Modal.confirm({
            title: "Remove member",
            message: `Remove ${userID} from workspace ${wsID}?`,
            danger: true, primaryLabel: "Remove",
          })) return;
          try {
            await fetchOK(
              `/api/v1/workspaces/${encodeURIComponent(wsID)}/members/${encodeURIComponent(userID)}`,
              { method: "DELETE" }
            );
            // Remove row optimistically
            const row = main.querySelector(`tr[data-member-id="${CSS.escape(userID)}"]`);
            if (row) row.remove();
            // If tbody is now empty, show placeholder
            const tbody = $("#members-tbody");
            if (tbody && !tbody.querySelector("tr[data-member-id]")) {
              tbody.innerHTML = `<tr><td colspan="3" class="empty">No members yet.</td></tr>`;
            }
          } catch (err) {
            showError("Failed to remove member", err);
          }
        });
      });

      // Wire add-member form
      const addBtn = $("#add-member-btn");
      const msg = $("#member-msg");

      const doAdd = async () => {
        const userInput = $("#new-user-id");
        const roleSelect = $("#new-user-role");
        const userID = userInput.value.trim();
        const role = roleSelect.value;
        msg.textContent = "";
        if (!userID) {
          msg.style.color = "var(--error)";
          msg.textContent = "User ID is required.";
          return;
        }
        try {
          await fetchJSON(`/api/v1/workspaces/${encodeURIComponent(wsID)}/members/${encodeURIComponent(userID)}`, {
            method: "PUT",
            body: JSON.stringify({ role }),
          });
          msg.style.color = "var(--success)";
          msg.textContent = `Added ${userID} as ${role}.`;
          userInput.value = "";
          // Reload page to show new member in table
          this.renderWorkspaceMembers(wsID);
        } catch (err) {
          msg.style.color = "var(--error)";
          if (err.status === 403) {
            msg.textContent = "You must be admin to add members.";
          } else {
            msg.textContent = `Failed: ${err.message}`;
          }
        }
      };

      addBtn.addEventListener("click", doAdd);
      $("#new-user-id").addEventListener("keydown", e => { if (e.key === "Enter") doAdd(); });
    },

    // ── Webhooks ─────────────────────────────────────────────────────────────
    async renderWebhooks() {
      const main = $("#app");
      const ALL_EVENTS = ["run_started", "run_finished", "run_failed", "run_killed"];

      const load = async () => {
        const data = await fetchJSON("/api/v1/webhooks");
        return data.webhooks || [];
      };
      const loadEchoLog = async () => {
        try {
          const data = await fetchJSON("/api/v1/webhooks/echo?max=20");
          return data.entries || [];
        } catch { return []; }
      };

      const renderPage = async () => {
        let webhooks, echoEntries;
        try {
          [webhooks, echoEntries] = await Promise.all([load(), loadEchoLog()]);
        } catch (err) {
          main.innerHTML = `<div class="empty">Failed to load webhooks: ${errText(err)}</div>`;
          return;
        }
        if (!main.isConnected) return;
        const hasEcho = webhooks.some(w => (w.url || "").startsWith("lmf://echo"));

        const rows = webhooks.map((wh, i) => {
          const evBadges = (wh.events || "").split(",").filter(Boolean)
            .map(e => `<span class="tag">${escapeHTML(e.trim())}</span>`).join(" ");
          const statusClass = wh.last_status >= 200 && wh.last_status < 300
            ? "status-FINISHED" : wh.last_status ? "status-FAILED" : "";
          const statusText = wh.last_status ? String(wh.last_status) : "—";
          return `
            <tr data-row-index="${i}" data-wh-id="${wh.id}">
              <td class="mono">${wh.id}</td>
              <td>${escapeHTML(wh.name)}</td>
              <td class="mono" style="max-width:220px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap" title="${escapeHTML(wh.url)}">${escapeHTML(wh.url)}</td>
              <td>${evBadges || "—"}</td>
              <td><span class="status-pill ${statusClass}">${statusText}</span></td>
              <td>
                <label class="toggle-label">
                  <input type="checkbox" class="wh-enabled" data-wh-id="${wh.id}" ${wh.enabled ? "checked" : ""} />
                  <span>${wh.enabled ? "on" : "off"}</span>
                </label>
              </td>
              <td class="wh-actions">
                <button class="wh-test-btn" data-wh-id="${wh.id}" title="Send test delivery">Test</button>
                <button class="wh-edit-btn" data-wh-id="${wh.id}" title="Edit webhook">Edit</button>
                <button class="wh-del-btn btn-danger" data-wh-id="${wh.id}" title="Delete webhook">Delete</button>
              </td>
            </tr>`;
        }).join("");

        const echoRows = echoEntries.map(e => {
          const t = formatTime(e.timestamp);
          let preview = "";
          try {
            const obj = JSON.parse(e.body);
            preview = obj.run ? `run ${obj.run.id} (${obj.run.status})` : "—";
          } catch { preview = (e.body || "").slice(0, 80); }
          return `
            <div class="wh-deliveries-row">
              <span class="mono">${t}</span>
              <span class="tag">${escapeHTML(e.event)}</span>
              <span class="mono">#${e.webhook_id}</span>
              <span style="color:var(--fg-muted)">${escapeHTML(preview)}</span>
            </div>`;
        }).join("");

        main.innerHTML = `
          <div class="toolbar">
            <h1 style="margin:0">Webhooks</h1>
            <button id="wh-add-btn" class="btn-primary">+ Add webhook</button>
            ${hasEcho ? "" : `<button id="wh-demo-btn" title="Create a built-in echo webhook so you can see deliveries fire end-to-end">+ Try the demo (echo)</button>`}
          </div>
          <p style="color:var(--fg-muted);margin-top:0;font-size:13px">
            Get notified when a run starts, finishes, fails, or is killed. Deliveries are HMAC-SHA256-signed
            (header <code>X-LiteMLflow-Signature</code>) and retried up to 3× with exponential backoff.
            Use <code>lmf://echo</code> as the URL to record deliveries in-process for testing.
          </p>

          <div class="card table-card" style="margin-bottom:20px">
            <table>
              <thead>
                <tr>
                  <th style="width:40px">ID</th>
                  <th>Name</th>
                  <th>URL</th>
                  <th>Events</th>
                  <th>Last status</th>
                  <th>Enabled</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>${rows || `<tr><td colspan="7" class="empty">No webhooks configured.</td></tr>`}</tbody>
            </table>
          </div>

          <div class="card" style="margin-bottom:20px">
            <h2 style="margin-top:0;font-size:14px">Recent deliveries to lmf://echo
              <span style="color:var(--fg-muted);font-size:12px;font-weight:normal">(in-process ring buffer; cleared on restart)</span>
              <button id="wh-echo-refresh" style="float:right;font-size:12px">↻ Refresh</button>
            </h2>
            <div id="wh-deliveries-list" class="wh-deliveries">
              ${echoRows || `<div class="empty" style="padding:8px 0">No echo deliveries yet. Click "+ Try the demo" or send a Test from a webhook with URL <code>lmf://echo</code>.</div>`}
            </div>
          </div>

          <div id="wh-form-panel" class="card" style="display:none">
            <h2 id="wh-form-title" style="margin-top:0">Add webhook</h2>
            <div class="kv-table" style="margin-bottom:12px">
              <table>
                <tr>
                  <td>Name</td>
                  <td><input type="text" id="wh-name" placeholder="My webhook" style="width:100%" /></td>
                </tr>
                <tr>
                  <td>URL</td>
                  <td><input type="url" id="wh-url" placeholder="https://hooks.example.com/…" style="width:100%" /></td>
                </tr>
                <tr>
                  <td>Events</td>
                  <td id="wh-events-cell">
                    ${ALL_EVENTS.map(ev =>
                      `<label style="margin-right:12px;display:inline-flex;align-items:center;gap:4px">
                        <input type="checkbox" class="wh-ev-cb" value="${ev}" checked /> ${escapeHTML(ev)}
                      </label>`
                    ).join("")}
                  </td>
                </tr>
                <tr>
                  <td>Secret <span style="color:var(--fg-muted);font-size:11px">(optional)</span></td>
                  <td><input type="password" id="wh-secret" placeholder="HMAC signing secret" style="width:100%" /></td>
                </tr>
                <tr>
                  <td>Enabled</td>
                  <td><input type="checkbox" id="wh-enabled-cb" checked /></td>
                </tr>
              </table>
            </div>
            <div id="wh-form-err" style="color:var(--error);font-size:13px;margin-bottom:8px"></div>
            <div style="display:flex;gap:8px">
              <button id="wh-save-btn">Save</button>
              <button id="wh-cancel-btn" class="btn-ghost">Cancel</button>
            </div>
          </div>`;

        // State for edit mode
        let editID = null;

        const showForm = (wh) => {
          editID = wh ? wh.id : null;
          $("#wh-form-title").textContent = wh ? "Edit webhook" : "Add webhook";
          $("#wh-name").value = wh ? wh.name : "";
          $("#wh-url").value = wh ? wh.url : "";
          $("#wh-secret").value = "";  // never pre-fill secret
          $("#wh-enabled-cb").checked = wh ? wh.enabled : true;
          // Set event checkboxes
          const selectedEvents = new Set((wh ? wh.events : ALL_EVENTS.join(",")).split(",").map(s => s.trim()));
          $$(".wh-ev-cb", main).forEach(cb => {
            cb.checked = selectedEvents.has(cb.value);
          });
          $("#wh-form-err").textContent = "";
          $("#wh-form-panel").style.display = "";
          $("#wh-form-panel").scrollIntoView({ block: "nearest" });
          $("#wh-name").focus();
        };

        const hideForm = () => {
          editID = null;
          $("#wh-form-panel").style.display = "none";
        };

        const saveWebhook = async () => {
          const name = $("#wh-name").value.trim();
          const url = $("#wh-url").value.trim();
          const events = $$(".wh-ev-cb", main).filter(cb => cb.checked).map(cb => cb.value).join(",");
          const secret = $("#wh-secret").value;
          const enabled = $("#wh-enabled-cb").checked;

          if (!name || !url) {
            $("#wh-form-err").textContent = "Name and URL are required.";
            return;
          }
          if (!events) {
            $("#wh-form-err").textContent = "Select at least one event.";
            return;
          }

          const body = { name, url, events, enabled };
          if (secret) body.secret = secret;

          try {
            if (editID != null) {
              await fetchJSON(`/api/v1/webhooks/${editID}`, {
                method: "PATCH",
                body: JSON.stringify(body),
              });
            } else {
              await fetchJSON("/api/v1/webhooks", {
                method: "POST",
                body: JSON.stringify(body),
              });
            }
            hideForm();
            renderPage();
          } catch (err) {
            $("#wh-form-err").textContent = err.message;
          }
        };

        // Wire buttons
        $("#wh-add-btn").addEventListener("click", () => showForm(null));
        $("#wh-save-btn").addEventListener("click", saveWebhook);
        $("#wh-cancel-btn").addEventListener("click", hideForm);
        $("#wh-echo-refresh")?.addEventListener("click", () => renderPage());

        // One-click demo webhook (lmf://echo target)
        const demoBtn = $("#wh-demo-btn");
        if (demoBtn) {
          demoBtn.addEventListener("click", async () => {
            demoBtn.disabled = true;
            demoBtn.textContent = "Creating…";
            try {
              const created = await fetchJSON("/api/v1/webhooks", {
                method: "POST",
                body: JSON.stringify({
                  name: "Demo (echo)",
                  url: "lmf://echo",
                  events: ALL_EVENTS.join(","),
                  enabled: true,
                }),
              });
              // Immediately fire a synthetic delivery so the user sees it.
              await fetchJSON(`/api/v1/webhooks/${created.id}/test`, { method: "POST", body: "{}" });
              showToast("Demo webhook created and a test event fired.");
              renderPage();
            } catch (err) {
              showError("Failed", err);
              demoBtn.disabled = false;
              demoBtn.textContent = "+ Try the demo (echo)";
            }
          });
        }

        // Enable/disable toggles
        $$(".wh-enabled", main).forEach(cb => {
          cb.addEventListener("change", async () => {
            const id = cb.dataset.whId;
            const label = cb.nextElementSibling;
            try {
              await fetchJSON(`/api/v1/webhooks/${id}`, {
                method: "PATCH",
                body: JSON.stringify({ enabled: cb.checked }),
              });
              if (label) label.textContent = cb.checked ? "on" : "off";
            } catch (err) {
              cb.checked = !cb.checked;  // revert
              showError("Failed to update", err);
            }
          });
        });

        // Test buttons
        $$(".wh-test-btn", main).forEach(btn => {
          btn.addEventListener("click", async () => {
            const id = btn.dataset.whId;
            btn.disabled = true;
            btn.textContent = "…";
            try {
              const res = await fetchJSON(`/api/v1/webhooks/${id}/test`, { method: "POST", body: "{}" });
              btn.textContent = res.status >= 200 && res.status < 300 ? "OK" : `${res.status}`;
              btn.style.color = res.status >= 200 && res.status < 300 ? "var(--success)" : "var(--error)";
            } catch {
              btn.textContent = "err";
              btn.style.color = "var(--error)";
            }
            setTimeout(() => {
              btn.disabled = false;
              btn.textContent = "Test";
              btn.style.color = "";
            }, 3000);
          });
        });

        // Edit buttons — fetch fresh data to populate form
        $$(".wh-edit-btn", main).forEach(btn => {
          btn.addEventListener("click", async () => {
            const id = btn.dataset.whId;
            try {
              const wh = await fetchJSON(`/api/v1/webhooks/${id}`);
              showForm(wh);
            } catch {
              showForm(webhooks.find(w => String(w.id) === String(id)));
            }
          });
        });

        // Delete buttons
        $$(".wh-del-btn", main).forEach(btn => {
          btn.addEventListener("click", async () => {
            const id = btn.dataset.whId;
            if (!await Modal.confirm({
              title: "Delete webhook",
              message: "Delete this webhook? Pending deliveries will be lost.",
              danger: true, primaryLabel: "Delete",
            })) return;
            try {
              await fetchOK(`/api/v1/webhooks/${id}`, { method: "DELETE" });
              renderPage();
            } catch (err) {
              showError("Failed", err);
            }
          });
        });
      };

      renderPage();
    },

    // ── Datasets (v1.2) ──────────────────────────────────────────────────────
    async renderDatasetsIndex() {
      const main = $("#app");
      main.innerHTML = `<div class="loading">Loading datasets…</div>`;
      try {
        const data = await fetchJSON("/api/v1/datasets");
        if (!main.isConnected) return;
        const items = data.datasets || [];
        const rows = items.map(d => `
          <tr data-row-index data-ds-name="${escapeHTML(d.name)}">
            <td><a href="#/datasets/${encodeURIComponent(d.name)}">${escapeHTML(d.name)}</a></td>
            <td class="mono">v${d.version}</td>
            <td class="numeric mono">${formatBytes(d.size_bytes)}</td>
            <td class="mono" style="font-size:11px;color:var(--fg-muted)">${escapeHTML(d.content_hash.slice(0, 12))}…</td>
            <td>${formatTime(d.created_at)}</td>
            <td>${escapeHTML(d.description || "—")}</td>
          </tr>`).join("");
        main.innerHTML = `
          <div class="toolbar">
            <h1 style="margin:0">Datasets</h1>
            <button id="ds-upload-btn" class="btn-primary">+ Upload dataset</button>
          </div>
          <p style="color:var(--fg-muted);margin-top:0;font-size:13px">
            Versioned, content-addressed. Re-uploading the same bytes under any name reuses the existing physical file. Each version has explicit lineage to its parents — useful for tracking joins, splits, and cleaning steps.
          </p>
          ${items.length ? `
          <div class="card table-card">
            <table>
              <thead><tr><th>Name</th><th>Latest</th><th>Size</th><th>Hash</th><th>Created</th><th>Description</th></tr></thead>
              <tbody>${rows}</tbody>
            </table>
          </div>` : `
          <div class="empty card">
            <p>No datasets yet. Click <strong>+ Upload dataset</strong>, or push from Python:</p>
            <pre>import requests
requests.post("${location.origin}/api/v1/datasets/my-dataset/versions",
              files={"file": open("data.csv", "rb")},
              data={"meta": '{"description": "first upload"}'})</pre>
          </div>`}`;

        $("#ds-upload-btn").addEventListener("click", () => this._showDatasetUploadModal());
        $$("tr[data-ds-name]", main).forEach(tr => {
          tr.style.cursor = "pointer";
          tr.addEventListener("click", e => {
            if (e.target.tagName === "A") return;
            location.hash = `#/datasets/${encodeURIComponent(tr.dataset.dsName)}`;
          });
        });
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load: ${errText(err)}</div>`;
      }
    },

    async renderDatasetDetail(name) {
      const main = $("#app");
      main.innerHTML = `<div class="loading">Loading ${escapeHTML(name)}…</div>`;
      try {
        const data = await fetchJSON(`/api/v1/datasets/${encodeURIComponent(name)}`);
        const versions = data.versions || [];
        if (versions.length === 0) {
          main.innerHTML = `
            <div class="crumbs"><a href="#/datasets">Datasets</a> / ${escapeHTML(name)}</div>
            <div class="empty card">No versions for this dataset (it may have been deleted).</div>`;
          return;
        }
        this.title(name);
        const latest = versions[0];

        // Lineage of the latest version (newer versions on top of the table).
        let lineage = null;
        try {
          lineage = await fetchJSON(`/api/v1/datasets/${encodeURIComponent(name)}/versions/${latest.version}/lineage`);
        } catch { /* tolerate */ }

        if (!main.isConnected) return;
        const rows = versions.map(v => `
          <tr>
            <td class="mono">v${v.version}</td>
            <td><span class="status-pill status-${v.lifecycle_stage === "active" ? "FINISHED" : "KILLED"}">${escapeHTML(v.lifecycle_stage)}</span></td>
            <td class="numeric mono">${formatBytes(v.size_bytes)}</td>
            <td class="mono" style="font-size:11px;color:var(--fg-muted)" title="${escapeHTML(v.content_hash)}">${escapeHTML(v.content_hash.slice(0, 16))}…</td>
            <td>${formatTime(v.created_at)}</td>
            <td>${escapeHTML(v.description || "—")}</td>
            <td>
              ${v.size_bytes > 0 ? `<a href="/api/v1/datasets/${encodeURIComponent(name)}/versions/${v.version}/content" download="${escapeHTML(name)}-v${v.version}">Download</a>` : `<span style="color:var(--fg-muted)">no bytes</span>`}
              ${v.lifecycle_stage === "active" ? ` · <button class="ds-del-btn btn-ghost" data-version="${v.version}" style="font-size:11px;padding:2px 8px">Delete</button>` : ""}
            </td>
          </tr>`).join("");

        const ancestors = (lineage && lineage.ancestors) || [];
        const descendants = (lineage && lineage.descendants) || [];
        const lineageHTML = (ancestors.length || descendants.length) ? `
          <h2>Lineage (latest version v${latest.version})</h2>
          <div class="card" style="padding:14px">
            ${ancestors.length ? `<div><strong>Ancestors (${ancestors.length})</strong>
              <ul style="margin:6px 0">
                ${ancestors.map(a => `<li><a href="#/datasets/${encodeURIComponent(a.name)}">${escapeHTML(a.name)} v${a.version}</a></li>`).join("")}
              </ul></div>` : ""}
            ${descendants.length ? `<div style="margin-top:10px"><strong>Descendants (${descendants.length})</strong>
              <ul style="margin:6px 0">
                ${descendants.map(d => `<li><a href="#/datasets/${encodeURIComponent(d.name)}">${escapeHTML(d.name)} v${d.version}</a></li>`).join("")}
              </ul></div>` : ""}
          </div>` : "";

        main.innerHTML = `
          <div class="crumbs"><a href="#/datasets">Datasets</a> / ${escapeHTML(name)}</div>
          <div class="toolbar">
            <h1 style="margin:0">${escapeHTML(name)}</h1>
            <span style="color:var(--fg-muted);font-size:13px">${versions.length} version${versions.length === 1 ? "" : "s"}</span>
            <button id="ds-upload-new-version" class="btn-primary">+ New version</button>
          </div>
          <div class="card table-card" style="margin-bottom:18px">
            <table>
              <thead><tr><th>Version</th><th>Status</th><th>Size</th><th>Hash</th><th>Created</th><th>Description</th><th>Actions</th></tr></thead>
              <tbody>${rows}</tbody>
            </table>
          </div>
          ${lineageHTML}`;

        $("#ds-upload-new-version").addEventListener("click", () => this._showDatasetUploadModal(name));
        $$(".ds-del-btn", main).forEach(b => b.addEventListener("click", async (e) => {
          e.stopPropagation();
          const v = b.dataset.version;
          if (!await Modal.confirm({
            title: "Delete dataset version",
            message: `Soft-delete ${name} v${v}? Content stays in CAS for offline garbage collection.`,
            danger: true, primaryLabel: "Soft-delete",
          })) return;
          try {
            await fetchOK(`/api/v1/datasets/${encodeURIComponent(name)}/versions/${v}`, { method: "DELETE" });
            showToast(`Deleted ${name} v${v}`);
            App.route();
          } catch (err) {
            showError("Delete failed", err);
          }
        }));
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load: ${errText(err)}</div>`;
      }
    },

    _showDatasetUploadModal(prefillName) {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      wrap.innerHTML = `
        <div class="card modal" style="max-width:520px">
          <h2 style="margin-top:0">Upload dataset version</h2>
          <p style="color:var(--fg-muted);font-size:13px;margin-top:0">
            The server hashes the file as it streams. Identical bytes → one physical file regardless of name.
          </p>
          <table class="form-table">
            <tr>
              <th><label for="du-name">Name</label></th>
              <td><input type="text" id="du-name" placeholder="e.g. wikipedia-2024-q1" value="${escapeHTML(prefillName || "")}" ${prefillName ? "readonly" : ""} style="width:100%"/></td>
            </tr>
            <tr>
              <th><label for="du-file">File</label></th>
              <td><input type="file" id="du-file" style="width:100%"/></td>
            </tr>
            <tr>
              <th><label for="du-desc">Description</label></th>
              <td><input type="text" id="du-desc" placeholder="optional" style="width:100%"/></td>
            </tr>
            <tr>
              <th><label for="du-schema">Schema</label></th>
              <td><textarea id="du-schema" rows="3" placeholder='optional JSON, e.g. {"cols":["a","b"]}' style="width:100%;font-family:var(--mono);font-size:12px"></textarea></td>
            </tr>
          </table>
          <div id="du-progress" style="font-size:12px;color:var(--fg-muted);min-height:18px"></div>
          <div id="du-err" style="color:var(--error);min-height:18px;font-size:13px"></div>
          <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:8px">
            <button id="du-cancel">Cancel</button>
            <button id="du-save" class="btn-primary">Upload</button>
          </div>
        </div>`;
      document.body.appendChild(wrap);
      $("#du-name").focus();
      const close = () => wrap.remove();
      const cancel = () => { if (wrap._dismiss) wrap._dismiss(); else close(); };
      wrap.addEventListener("click", e => { if (e.target === wrap) cancel(); });
      $("#du-cancel").addEventListener("click", cancel);

      $("#du-save").addEventListener("click", async () => {
        const name = $("#du-name").value.trim();
        const fileInput = $("#du-file");
        if (!name) { $("#du-err").textContent = "Name required."; return; }
        if (!fileInput.files[0]) { $("#du-err").textContent = "Pick a file."; return; }

        const meta = {};
        const desc = $("#du-desc").value.trim();
        const schema = $("#du-schema").value.trim();
        if (desc) meta.description = desc;
        if (schema) meta.schema_json = schema;

        const fd = new FormData();
        fd.append("file", fileInput.files[0]);
        fd.append("meta", JSON.stringify(meta));

        const xhr = new XMLHttpRequest();
        xhr.open("POST", `/api/v1/datasets/${encodeURIComponent(name)}/versions`, true);
        const fail = msg => {
          $("#du-err", wrap).textContent = msg;
          $("#du-progress", wrap).textContent = "";
          $("#du-save", wrap).disabled = false; // let the user correct and retry
        };
        xhr.upload.addEventListener("progress", (e) => {
          if (e.lengthComputable) {
            const pct = ((e.loaded / e.total) * 100).toFixed(1);
            $("#du-progress", wrap).textContent = `Uploading… ${pct}% (${formatBytes(e.loaded)} / ${formatBytes(e.total)})`;
          }
        });
        xhr.onload = () => {
          if (xhr.status >= 200 && xhr.status < 300) {
            try {
              const r = JSON.parse(xhr.responseText);
              showToast(`Uploaded ${name} v${r.version} (${formatBytes(r.size_bytes)})`);
              close();
              const target = `#/datasets/${encodeURIComponent(name)}`;
              if (location.hash === target) App.route(); else location.hash = target;
            } catch {
              showToast("Uploaded.");
              close();
              App.route();
            }
          } else {
            try {
              const err = JSON.parse(xhr.responseText);
              fail(err.message || `HTTP ${xhr.status}`);
            } catch {
              fail(`HTTP ${xhr.status}`);
            }
          }
        };
        xhr.onerror = () => fail("Network error.");
        // Closing the dialog cancels the upload.
        wrap._dismiss = () => { xhr.abort(); wrap.remove(); };
        $("#du-err").textContent = "";
        $("#du-save").disabled = true;
        xhr.send(fd);
      });
    },

    // ── Federation (v1.3) ────────────────────────────────────────────────────
    async renderFederation() {
      const main = $("#app");
      let data;
      try {
        data = await fetchJSON("/api/v1/federate/peers");
        if (!main.isConnected) return;
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load peers: ${errText(err)}</div>`;
        return;
      }
      const peers = data.peers || [];
      const rows = peers.map(p => `
        <tr data-peer-id="${p.id}">
          <td>${escapeHTML(p.name)}</td>
          <td class="mono" style="max-width:280px;overflow:hidden;text-overflow:ellipsis" title="${escapeHTML(p.url)}">${escapeHTML(p.url)}</td>
          <td><span class="status-pill status-${p.status === "connected" ? "FINISHED" : (p.status === "error" ? "FAILED" : "RUNNING")}">${escapeHTML(p.status)}</span></td>
          <td>${p.last_seen ? formatTime(p.last_seen) : "—"}</td>
          <td class="u-muted-xs">${escapeHTML(p.last_error || "")}</td>
          <td>
            <button class="fed-echo-btn" data-peer-id="${p.id}" title="Probe connectivity">Echo</button>
            <button class="fed-del-btn btn-danger" data-peer-id="${p.id}">Remove</button>
          </td>
        </tr>`).join("");

      main.innerHTML = `
        <div class="toolbar">
          <h1 class="u-toolbar-title">Federation</h1>
          <button id="fed-add-btn" class="btn-primary">+ Add peer</button>
        </div>
        <p class="u-muted-sm" style="margin-top:0">
          Each peer is another LiteMLflow instance this server can query. Auth is mutual HMAC: both
          servers must store the same 32-byte secret. Add a peer here, copy the secret, paste it
          into the same form on the remote.
        </p>
        ${peers.length ? `
        <div class="card table-card">
          <table>
            <thead><tr><th>Name</th><th>URL</th><th>Status</th><th>Last seen</th><th>Last error</th><th>Actions</th></tr></thead>
            <tbody>${rows}</tbody>
          </table>
        </div>` : `
        <div class="empty card">
          <p>No peers yet. Click <strong>+ Add peer</strong> to register a remote LiteMLflow instance.</p>
          <p class="u-muted-xs">After adding, copy the generated secret to the same form on the remote server. Probe with the <strong>Echo</strong> button — status should flip to <code>connected</code>.</p>
        </div>`}`;

      $("#fed-add-btn").addEventListener("click", () => this._showAddPeerModal());
      $$(".fed-echo-btn", main).forEach(b => b.addEventListener("click", async () => {
        const id = b.dataset.peerId;
        b.disabled = true;
        b.textContent = "…";
        try {
          const r = await fetchJSON(`/api/v1/federate/peers/${id}/echo`, { method: "POST", body: "{}" });
          showToast(r.status === "connected" ? `Connected: ${id}` : `Echo: ${r.error || r.status}`);
          App.route();
        } catch (err) {
          showError("Echo failed", err);
          b.disabled = false;
          b.textContent = "Echo";
        }
      }));
      $$(".fed-del-btn", main).forEach(b => b.addEventListener("click", async () => {
        const id = b.dataset.peerId;
        if (!await Modal.confirm({
          title: "Remove peer",
          message: "This deletes the local row only — the peer's row on its own server stays. Federation will fail for this peer until both sides are removed.",
          danger: true, primaryLabel: "Remove",
        })) return;
        try {
          await fetchOK(`/api/v1/federate/peers/${id}`, { method: "DELETE" });
          showToast("Peer removed.");
          App.route();
        } catch (err) {
          showError("Delete failed", err);
        }
      }));
    },

    _showAddPeerModal() {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      wrap.innerHTML = `
        <div class="card modal" style="max-width:520px">
          <h2 style="margin-top:0">Add federation peer</h2>
          <p class="u-muted-sm" style="margin:0 0 12px">
            Leave the secret blank to have the server generate a fresh one — it will be shown ONCE
            in the response and you'll need to paste it into the peer's form. Pre-fill the secret
            if the remote already shared one.
          </p>
          <table class="form-table">
            <tr>
              <th><label for="ap-name">Name</label></th>
              <td><input type="text" id="ap-name" placeholder="e.g. lmf-team-b" class="u-w-full"/></td>
            </tr>
            <tr>
              <th><label for="ap-url">URL</label></th>
              <td><input type="url" id="ap-url" placeholder="https://lmf.team-b.example" class="u-w-full"/></td>
            </tr>
            <tr>
              <th><label for="ap-secret">Secret (optional)</label></th>
              <td><input type="text" id="ap-secret" placeholder="64-hex-char shared HMAC key" class="u-w-full" maxlength="64"/></td>
            </tr>
          </table>
          <div id="ap-err" style="color:var(--error);min-height:18px;font-size:13px"></div>
          <div class="u-row-end">
            <button data-modal-cancel>Cancel</button>
            <button id="ap-save" class="btn-primary">Add peer</button>
          </div>
        </div>`;
      document.body.appendChild(wrap);
      $("#ap-name").focus();
      const close = () => wrap.remove();
      wrap.addEventListener("click", e => { if (e.target === wrap) close(); });
      wrap.querySelector("[data-modal-cancel]").addEventListener("click", close);
      $("#ap-save").addEventListener("click", async () => {
        const name = $("#ap-name").value.trim();
        const url = $("#ap-url").value.trim();
        const secret = $("#ap-secret").value.trim();
        if (!name || !url) {
          $("#ap-err").textContent = "Name and URL are required.";
          return;
        }
        try {
          const body = { name, url };
          if (secret) body.secret = secret;
          const resp = await fetchJSON("/api/v1/federate/peers", {
            method: "POST",
            body: JSON.stringify(body),
          });
          // Show the secret if the server generated one — copy-to-clipboard
          // affordance so the operator can paste it into the remote.
          close();
          if (!secret && resp.secret) {
            await Modal.secret({
              title: "Peer added — copy the secret now",
              message: `Paste it into the same form on ${resp.peer.name}. It is not shown again.`,
              secret: resp.secret,
            });
          } else {
            showToast(`Peer ${resp.peer.name} added.`);
          }
          App.route();
        } catch (err) {
          $("#ap-err").textContent = err.message;
        }
      });
    },

    // ── Dashboards ───────────────────────────────────────────────────────────
    async renderDashboardsIndex() {
      const main = $("#app");
      try {
        const projectsRes = await fetchJSON("/api/v1/projects");
        if (!main.isConnected) return;
        const projects = (projectsRes.projects || []).filter(p => p.name !== "");
        if (projects.length === 0) {
          main.innerHTML = `
            <h1>Dashboards</h1>
            <div class="empty card">
              <p>No projects yet. Create one from the <a href="#/experiments">Experiments</a> page
              with the <strong>New project</strong> button. Each project gets its own dashboard
              for trend charts, leaderboards, and widget pinning.</p>
            </div>`;
          return;
        }
        const cards = projects.map(p => `
          <a href="#/dashboards/${encodeURIComponent(p.name)}" class="card" style="text-decoration:none;color:inherit;display:block;padding:18px;cursor:pointer">
            <h3 style="margin:0 0 4px;color:var(--accent)">${escapeHTML(p.name)}</h3>
            <div style="color:var(--fg-muted);font-size:12px">${p.count} experiment${p.count === 1 ? "" : "s"}</div>
          </a>`).join("");
        main.innerHTML = `
          <h1>Dashboards</h1>
          <p style="color:var(--fg-muted)">Pick a project to open its dashboard. Each dashboard is a board of metric-trend, leaderboard, and stat widgets.</p>
          <div class="dashboard-grid">${cards}</div>`;
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load: ${errText(err)}</div>`;
      }
    },

    async renderDashboard(project) {
      const main = $("#app");
      // Fetch dashboard config + all runs in the project for client-side
      // widget rendering.
      let dashboard, runsByExp = {}, expList = [];
      try {
        dashboard = await fetchJSON(`/api/v1/dashboards/${encodeURIComponent(project)}`);
        // Find experiments with lmf.project == project.
        expList = (await fetchExperiments()).filter(e =>
          (e.tags || []).some(t => t.key === "lmf.project" && t.value === project)
        );
        // Pull recent runs for each.
        const runs = await Promise.all(expList.map(e =>
          fetchJSON("/api/2.0/mlflow/runs/search", {
            method: "POST",
            body: JSON.stringify({ experiment_ids: [String(e.experiment_id)], max_results: 100 }),
          }).then(r => r.runs || []).catch(() => [])
        ));
        expList.forEach((e, i) => { runsByExp[e.experiment_id] = runs[i]; });
      } catch (err) {
        main.innerHTML = `<div class="empty">Failed to load dashboard: ${errText(err)}</div>`;
        return;
      }
      if (!main.isConnected) return;
      this.title(project);

      const allRuns = Object.values(runsByExp).flat();
      let widgets;
      try { widgets = JSON.parse(dashboard.widgets || "[]"); } catch { widgets = []; }
      let editMode = false;

      const allMetricKeys = [...new Set(allRuns.flatMap(r => (r.data?.metrics || []).map(m => m.key)))].sort();
      const allParamKeys  = [...new Set(allRuns.flatMap(r => (r.data?.params  || []).map(p => p.key)))].sort();

      const trends = {}; // metric → points, drawn once the widgets are in the DOM

      const renderWidgetBody = (w) => {
        switch (w.type) {
          case "run_count": {
            const total = allRuns.length;
            const finished = allRuns.filter(r => r.info.status === "FINISHED").length;
            const running = allRuns.filter(r => r.info.status === "RUNNING").length;
            const failed = allRuns.filter(r => r.info.status === "FAILED").length;
            return `
              <div class="widget-big-num">${total}</div>
              <div class="widget-row"><span>Finished</span><span class="mono">${finished}</span></div>
              <div class="widget-row"><span>Running</span><span class="mono">${running}</span></div>
              <div class="widget-row"><span>Failed</span><span class="mono">${failed}</span></div>`;
          }
          case "latest_best": {
            const metric = (w.config && w.config.metric) || "";
            const dir = (w.config && w.config.direction) || "max";
            const candidates = allRuns
              .map(r => ({
                r,
                v: (r.data?.metrics || []).find(m => m.key === metric)?.value,
              }))
              .filter(x => x.v != null);
            if (candidates.length === 0) {
              return `<div class="widget-row" style="color:var(--fg-muted)">No runs with metric <code>${escapeHTML(metric)}</code>.</div>`;
            }
            candidates.sort((a, b) => dir === "min" ? a.v - b.v : b.v - a.v);
            const best = candidates[0];
            return `
              <div class="widget-big-num">${formatNum(best.v)}</div>
              <div class="widget-subtitle">${dir === "min" ? "lowest" : "highest"} <code>${escapeHTML(metric)}</code></div>
              <div class="widget-row">
                <a href="#/experiments/${best.r.info.experiment_id}/runs/${best.r.info.run_id}">${escapeHTML(best.r.info.run_name || best.r.info.run_id.slice(0,8))}</a>
                <span class="mono">${best.r.info.status}</span>
              </div>`;
          }
          case "param_leaderboard": {
            const sortMetric = (w.config && w.config.sort_metric) || "";
            const dir = (w.config && w.config.direction) || "max";
            const limit = (w.config && w.config.limit) || 5;
            const ranked = allRuns
              .map(r => ({
                r,
                v: (r.data?.metrics || []).find(m => m.key === sortMetric)?.value,
              }))
              .filter(x => x.v != null);
            ranked.sort((a, b) => dir === "min" ? a.v - b.v : b.v - a.v);
            const top = ranked.slice(0, limit);
            if (top.length === 0) {
              return `<div class="widget-row" style="color:var(--fg-muted)">No runs with metric <code>${escapeHTML(sortMetric)}</code>.</div>`;
            }
            return top.map(({ r, v }) => `
              <div class="widget-row">
                <a href="#/experiments/${r.info.experiment_id}/runs/${r.info.run_id}">${escapeHTML(r.info.run_name || r.info.run_id.slice(0,8))}</a>
                <span class="mono">${formatNum(v)}</span>
              </div>`).join("");
          }
          case "metric_trend": {
            const metric = (w.config && w.config.metric) || "";
            const points = allRuns
              .map(r => {
                const m = (r.data?.metrics || []).find(x => x.key === metric);
                return m ? { step: 0, timestamp: r.info.start_time, value: m.value, run: r.info.run_name || r.info.run_id.slice(0, 8) } : null;
              })
              .filter(Boolean);
            trends[metric] = points;
            if (points.length === 0) {
              return `<div class="widget-row" style="color:var(--fg-muted)">No runs with metric <code>${escapeHTML(metric)}</code>.</div>`;
            }
            return `<div class="widget-trend" data-metric="${escapeHTML(metric)}"></div>
              <div class="widget-subtitle">${points.length} run${points.length === 1 ? "" : "s"} by start time</div>`;
          }
          default:
            return `<div class="widget-row" style="color:var(--fg-muted)">Unknown widget type: ${escapeHTML(w.type)}</div>`;
        }
      };

      const renderBoard = () => {
        const cards = widgets.map((w, i) => `
          <div class="widget${editMode ? " widget-draggable" : ""}" data-widget-idx="${i}"${editMode ? ' draggable="true"' : ""}>
            ${editMode ? `<div class="widget-actions" style="display:flex">
              <span class="widget-handle" title="Drag to reorder" aria-hidden="true">⋮⋮</span>
              <button class="widget-up" data-idx="${i}" title="Move up">↑</button>
              <button class="widget-down" data-idx="${i}" title="Move down">↓</button>
              <button class="widget-rm btn-danger" data-idx="${i}" title="Remove">✕</button>
            </div>` : ""}
            <h3 class="widget-title">${escapeHTML(w.title || w.type)}</h3>
            ${renderWidgetBody(w)}
          </div>`).join("");

        main.innerHTML = `
          <div class="crumbs"><a href="#/dashboards">Dashboards</a> / ${escapeHTML(project)}</div>
          <div class="toolbar">
            <h1 style="margin:0">${escapeHTML(project)}</h1>
            <span style="color:var(--fg-muted);font-size:13px">
              ${expList.length} experiment${expList.length === 1 ? "" : "s"} · ${allRuns.length} run${allRuns.length === 1 ? "" : "s"}${Object.values(runsByExp).some(r => r.length >= 100) ? " (latest 100 per experiment)" : ""}
            </span>
            <button id="dash-edit-btn">${editMode ? "Done" : "Edit"}</button>
            ${editMode ? `<button id="dash-add-btn" class="btn-primary">+ Add widget</button>` : ""}
          </div>
          ${widgets.length === 0 ? `
            <div class="empty card">
              <p>This project has no widgets yet. Click <strong>Edit → + Add widget</strong> to pin a metric chart, leaderboard, or run-count tile.</p>
            </div>` : `<div class="dashboard-grid">${cards}</div>`}`;

        $$(".widget-trend", main).forEach(box => {
          const pts = trends[box.dataset.metric];
          const names = new Map(pts.map(p => [p.timestamp + "|" + p.value, p.run]));
          window.LMFCharts.line(box, {
            title: box.dataset.metric, xMode: "time", height: 140, markers: pts.length < 40,
            series: [{ name: box.dataset.metric, points: pts }],
            pointLabel: p => names.get(p.ts + "|" + p.v) || "",
          });
        });

        $("#dash-edit-btn").addEventListener("click", () => {
          if (editMode) {
            // Leave edit mode only once the layout is really stored.
            saveWidgets().then(ok => { if (ok && main.isConnected) { editMode = false; renderBoard(); } });
          } else {
            editMode = true;
            renderBoard();
          }
        });
        const addBtn = $("#dash-add-btn");
        if (addBtn) addBtn.addEventListener("click", () => this._showAddWidgetModal(allMetricKeys, allParamKeys, (cfg) => {
          widgets.push(cfg);
          renderBoard();
        }));

        if (editMode) {
          $$(".widget-rm", main).forEach(b => b.addEventListener("click", (e) => {
            e.stopPropagation();
            const idx = Number(b.dataset.idx);
            widgets.splice(idx, 1);
            renderBoard();
          }));
          $$(".widget-up", main).forEach(b => b.addEventListener("click", (e) => {
            e.stopPropagation();
            const i = Number(b.dataset.idx);
            if (i > 0) [widgets[i - 1], widgets[i]] = [widgets[i], widgets[i - 1]];
            renderBoard();
          }));
          $$(".widget-down", main).forEach(b => b.addEventListener("click", (e) => {
            e.stopPropagation();
            const i = Number(b.dataset.idx);
            if (i < widgets.length - 1) [widgets[i + 1], widgets[i]] = [widgets[i], widgets[i + 1]];
            renderBoard();
          }));

          // HTML5 drag-and-drop for visual reordering. Indices in the DOM
          // dataset are stable across the array swap because we re-render
          // after every drop.
          let dragSrc = -1;
          $$(".widget-draggable", main).forEach(el => {
            el.addEventListener("dragstart", (e) => {
              dragSrc = Number(el.dataset.widgetIdx);
              el.classList.add("widget-dragging");
              if (e.dataTransfer) {
                e.dataTransfer.effectAllowed = "move";
                e.dataTransfer.setData("text/plain", String(dragSrc));
              }
            });
            el.addEventListener("dragend", () => {
              el.classList.remove("widget-dragging");
              $$(".widget-drop-target", main).forEach(t => t.classList.remove("widget-drop-target"));
              dragSrc = -1;
            });
            el.addEventListener("dragover", (e) => {
              if (dragSrc < 0) return;
              e.preventDefault();
              if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
              el.classList.add("widget-drop-target");
            });
            el.addEventListener("dragleave", () => {
              el.classList.remove("widget-drop-target");
            });
            el.addEventListener("drop", (e) => {
              e.preventDefault();
              const dst = Number(el.dataset.widgetIdx);
              if (dragSrc < 0 || dragSrc === dst) return;
              const [moved] = widgets.splice(dragSrc, 1);
              widgets.splice(dst, 0, moved);
              renderBoard();
            });
          });
        }
      };

      const saveWidgets = async () => {
        try {
          await fetchJSON(`/api/v1/dashboards/${encodeURIComponent(project)}`, {
            method: "PUT",
            // The server stores `widgets` as a JSON array (text column), so we
            // pass the array directly and let the server preserve it verbatim.
            body: JSON.stringify({ widgets }),
          });
          showToast("Dashboard saved");
          return true;
        } catch (err) {
          showError("Failed to save", err);
        }
      };

      renderBoard();
    },

    _showAddWidgetModal(metricKeys, paramKeys, onAdd) {
      const wrap = document.createElement("div");
      wrap.className = "modal-backdrop";
      const metricOpts = metricKeys.map(k => `<option value="${escapeHTML(k)}">${escapeHTML(k)}</option>`).join("");
      wrap.innerHTML = `
        <div class="card modal" style="max-width:520px">
          <h2 style="margin-top:0">Add widget</h2>
          <table class="form-table">
            <tr>
              <th><label for="aw-type">Type</label></th>
              <td>
                <select id="aw-type" style="width:100%">
                  <option value="run_count">Run count tile</option>
                  <option value="latest_best">Latest best run</option>
                  <option value="param_leaderboard">Run leaderboard</option>
                  <option value="metric_trend">Metric trend chart</option>
                </select>
              </td>
            </tr>
            <tr>
              <th><label for="aw-title">Title</label></th>
              <td><input type="text" id="aw-title" placeholder="e.g. Best loss" style="width:100%"/></td>
            </tr>
            <tr id="aw-metric-row">
              <th><label for="aw-metric">Metric</label></th>
              <td>
                <select id="aw-metric" style="width:100%">
                  ${metricOpts || '<option value="">— no metrics yet —</option>'}
                </select>
              </td>
            </tr>
            <tr id="aw-dir-row">
              <th><label for="aw-dir">Direction</label></th>
              <td>
                <select id="aw-dir" style="width:100%">
                  <option value="max">Higher is better</option>
                  <option value="min">Lower is better</option>
                </select>
              </td>
            </tr>
            <tr id="aw-limit-row" style="display:none">
              <th><label for="aw-limit">Top N</label></th>
              <td><input type="number" id="aw-limit" value="5" min="1" max="20" style="width:80px"/></td>
            </tr>
          </table>
          <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:8px">
            <button id="aw-cancel">Cancel</button>
            <button id="aw-save" class="btn-primary">Add</button>
          </div>
        </div>`;
      document.body.appendChild(wrap);

      const close = () => wrap.remove();
      wrap.addEventListener("click", e => { if (e.target === wrap) close(); });
      $("#aw-cancel").addEventListener("click", close);

      const updateRows = () => {
        const t = $("#aw-type").value;
        $("#aw-metric-row").style.display = (t === "run_count") ? "none" : "";
        $("#aw-dir-row").style.display = (t === "metric_trend" || t === "run_count") ? "none" : "";
        $("#aw-limit-row").style.display = (t === "param_leaderboard") ? "" : "none";
      };
      $("#aw-type").addEventListener("change", updateRows);
      updateRows();

      $("#aw-save").addEventListener("click", () => {
        const type = $("#aw-type").value;
        const title = $("#aw-title").value.trim() || ({
          run_count: "Run count",
          latest_best: "Latest best",
          param_leaderboard: "Leaderboard",
          metric_trend: "Metric trend",
        })[type];
        const cfg = { type, title, config: {} };
        if (type !== "run_count") cfg.config.metric = $("#aw-metric").value;
        if (type === "latest_best" || type === "param_leaderboard") {
          cfg.config.direction = $("#aw-dir").value;
        }
        if (type === "param_leaderboard") {
          cfg.config.sort_metric = $("#aw-metric").value;
          cfg.config.limit = parseInt($("#aw-limit").value, 10) || 5;
        }
        onAdd(cfg);
        close();
      });
    },

    // ── Analytics (v1.1) ─────────────────────────────────────────────────────
    async renderAnalytics() {
      const main = $("#app");

      // Persisted query and saved-queries list (per-workspace).
      const wsKey = `litemlflow.analytics.${Workspace.get() || "default"}.last`;
      const savedKey = `litemlflow.analytics.${Workspace.get() || "default"}.saved`;
      const loadJSON = (k, def) => { try { return JSON.parse(localStorage.getItem(k)) || def; } catch { return def; } };
      const saveJSON = (k, v) => localStorage.setItem(k, JSON.stringify(v));

      let query = loadJSON(wsKey, {
        metric: "",
        agg: "max",
        group_by: "",
        where: { lifecycle: "active" },
        order_by: "value_desc",
        limit: 100,
      });
      const savedQueries = loadJSON(savedKey, []); // [{name, query}]

      // Fetch experiments (for the experiment-id picker) + project tags.
      let experiments = [];
      try {
        experiments = await fetchExperiments();
      } catch {}

      // Pull a sample of metric/param/tag keys via a probe run from each
      // experiment (best effort — keys are autocomplete hints, not required).
      const sampleSize = Math.min(experiments.length, 8);
      const sampleRuns = await Promise.all(
        experiments.slice(0, sampleSize).map(e =>
          fetchJSON("/api/2.0/mlflow/runs/search", {
            method: "POST",
            body: JSON.stringify({ experiment_ids: [String(e.experiment_id)], max_results: 5 }),
          }).then(r => r.runs || []).catch(() => [])
        )
      );
      if (!main.isConnected) return;
      const allRuns = sampleRuns.flat();
      const metricKeys = [...new Set(allRuns.flatMap(r => (r.data?.metrics || []).map(m => m.key)))].sort();
      const paramKeys  = [...new Set(allRuns.flatMap(r => (r.data?.params  || []).map(p => p.key)))].sort();
      const tagKeys    = [...new Set(allRuns.flatMap(r => (r.data?.tags    || []).map(t => t.key).filter(k => !k.startsWith("mlflow.") && !k.startsWith("lmf."))))].sort();

      const metricOpts = metricKeys.length
        ? metricKeys.map(k => `<option value="${escapeHTML(k)}">${escapeHTML(k)}</option>`).join("")
        : `<option value="">(no metrics seen — type a key)</option>`;
      const groupOpts = `
        <option value="">(no grouping)</option>
        <option value="experiment_id">experiment_id</option>
        <option value="status">status</option>
        ${paramKeys.map(k => `<option value="params.${escapeHTML(k)}">params.${escapeHTML(k)}</option>`).join("")}
        ${tagKeys.map(k => `<option value="tags.${escapeHTML(k)}">tags.${escapeHTML(k)}</option>`).join("")}
      `;

      // Helpers: time-window presets
      const windowPresets = [
        { label: "All time", value: 0 },
        { label: "Last 24 hours", value: 24 * 3600 * 1000 },
        { label: "Last 7 days", value: 7 * 24 * 3600 * 1000 },
        { label: "Last 30 days", value: 30 * 24 * 3600 * 1000 },
        { label: "Last 90 days", value: 90 * 24 * 3600 * 1000 },
      ];

      const buildToolbar = () => `
        <div class="toolbar" style="align-items:flex-end;flex-wrap:wrap;gap:12px">
          <label class="aq-field">
            <span>Metric</span>
            <input type="text" list="aq-metric-list" id="aq-metric" placeholder="e.g. eval/f1" value="${escapeHTML(query.metric || "")}" />
            <datalist id="aq-metric-list">${metricOpts}</datalist>
          </label>
          <label class="aq-field">
            <span>Agg</span>
            <select id="aq-agg">
              <option value="max"${query.agg === "max" ? " selected" : ""}>max</option>
              <option value="min"${query.agg === "min" ? " selected" : ""}>min</option>
              <option value="avg"${query.agg === "avg" ? " selected" : ""}>avg</option>
            </select>
          </label>
          <label class="aq-field">
            <span>Group by</span>
            <select id="aq-group">${groupOpts}</select>
          </label>
          <label class="aq-field">
            <span>Time window</span>
            <select id="aq-window">
              ${windowPresets.map(w => `<option value="${w.value}"${(query._window === w.value || (w.value === 0 && !query._window)) ? " selected" : ""}>${escapeHTML(w.label)}</option>`).join("")}
            </select>
          </label>
          <div class="aq-field" role="group" aria-label="Status">
            <span>Status (none = any)</span>
            <div class="aq-checks">${["FINISHED", "FAILED", "RUNNING", "KILLED"].map(st =>
              `<label class="check"><input type="checkbox" class="aq-status" value="${st}" ${((query.where || {}).status || []).includes(st) ? "checked" : ""}/> ${st.toLowerCase()}</label>`).join("")}</div>
          </div>
          <label class="aq-field">
            <span>Order</span>
            <select id="aq-order">
              <option value="value_desc"${query.order_by === "value_desc" ? " selected" : ""}>value desc</option>
              <option value="value_asc"${query.order_by === "value_asc" ? " selected" : ""}>value asc</option>
              <option value="count_desc"${query.order_by === "count_desc" ? " selected" : ""}>run count desc</option>
              <option value="group_asc"${query.order_by === "group_asc" ? " selected" : ""}>group asc</option>
            </select>
          </label>
          <label class="aq-field">
            <span>Limit</span>
            <input type="number" id="aq-limit" min="1" max="1000" value="${query.limit || 100}" style="width:80px;min-width:0"/>
          </label>
          <button id="aq-run" class="btn-primary">Run query</button>
          <button id="aq-save">Save</button>
          <button id="aq-clear" class="btn-ghost">Clear</button>
        </div>`;

      const buildSavedList = () => savedQueries.length === 0 ? "" : `
        <div class="saved-queries">
          <strong>Saved:</strong>
          ${savedQueries.map((s, i) => `
            <button class="saved-q" data-saved-idx="${i}" title="Load this query">${escapeHTML(s.name)}</button>
            <button class="saved-q-rm btn-ghost" data-saved-idx="${i}" title="Delete">✕</button>
          `).join("")}
        </div>`;

      const renderResultRows = (result) => {
        const rows = (result.rows || []).map(r => `
          <tr>
            <td>${r.group != null && r.group !== "" ? escapeHTML(String(r.group)) : `<span style="color:var(--fg-muted)">— total —</span>`}</td>
            <td class="numeric mono">${formatNum(r.agg_value)}</td>
            <td class="numeric">${r.run_count}</td>
            <td>${r.best_run_id ? `<a href="#/experiments/${r.best_experiment_id}/runs/${r.best_run_id}">${escapeHTML(r.best_run_name || r.best_run_id.slice(0,8))}</a>` : "—"}</td>
          </tr>`).join("");
        return rows || `<tr><td colspan="4" class="empty">No matching runs.</td></tr>`;
      };

      const renderResultChart = (result) => {
        const rows = (result.rows || []).filter(r => r.group != null && r.group !== "");
        if (rows.length < 2) return "";
        // Horizontal bars around a shared zero line: long group names stay
        // readable and negative values point the other way.
        const MAX = 30;
        const shown = rows.slice(0, MAX);
        const hi = Math.max(0, ...shown.map(r => r.agg_value));
        const lo = Math.min(0, ...shown.map(r => r.agg_value));
        const span = hi - lo || 1;
        const zero = (-lo / span) * 100;
        return `
          <div class="card hbars">
            ${shown.map(r => {
              const w = (Math.abs(r.agg_value) / span) * 100;
              const neg = r.agg_value < 0;
              return `
              <div class="hbar" title="${escapeHTML(String(r.group))}: ${r.agg_value} (${r.run_count} run${r.run_count === 1 ? "" : "s"})">
                <span class="hbar-label">${escapeHTML(String(r.group))}</span>
                <span class="hbar-track"><i class="${neg ? "neg" : ""}" style="left:${(neg ? zero - w : zero).toFixed(2)}%;width:${w.toFixed(2)}%"></i></span>
                <span class="hbar-value">${formatNum(r.agg_value)}</span>
              </div>`;
            }).join("")}
            ${rows.length > MAX ? `<div class="u-muted-xs">First ${MAX} of ${rows.length} groups; the table below has all of them.</div>` : ""}
          </div>`;
      };

      const renderResults = (result) => {
        const meta = `<div style="color:var(--fg-muted);font-size:12px;margin-bottom:8px">
          ${(result.rows || []).length} groups · ${result.total_runs_scanned} runs scanned · ${result.execution_ms}ms
        </div>`;
        return `
          ${meta}
          ${renderResultChart(result)}
          <div class="card" style="padding:0;margin-top:10px">
            <table>
              <thead>
                <tr><th>Group</th><th class="numeric">${escapeHTML(query.agg.toUpperCase())} ${escapeHTML(query.metric)}</th><th class="numeric">Runs</th><th>Best run</th></tr>
              </thead>
              <tbody>${renderResultRows(result)}</tbody>
            </table>
          </div>`;
      };

      const collectQuery = () => {
        const selected = $$(".aq-status:checked", main).map(cb => cb.value);
        const win = parseInt($("#aq-window").value, 10) || 0;
        return {
          metric: $("#aq-metric").value.trim(),
          agg: $("#aq-agg").value,
          group_by: $("#aq-group").value,
          order_by: $("#aq-order").value,
          limit: parseInt($("#aq-limit").value, 10) || 100,
          where: {
            lifecycle: "active",
            status: selected,
            time_after: win > 0 ? Date.now() - win : 0,
          },
          _window: win, // UI-only, not sent
        };
      };

      const runQuery = async () => {
        const out = $("#aq-results", main);
        const q = collectQuery();
        if (!q.metric) {
          out.innerHTML = `<div class="empty">Enter a metric key (e.g. <code>eval/f1</code>, <code>loss</code>) and run.</div>`;
          return;
        }
        out.innerHTML = `<div class="loading">Running query…</div>`;
        const body = { ...q };
        delete body._window;
        body.where = { ...body.where };
        if (!body.where.status || !body.where.status.length) delete body.where.status;
        if (!body.where.time_after) delete body.where.time_after;
        try {
          const result = await fetchJSON("/api/v1/analytics/query", {
            method: "POST",
            body: JSON.stringify(body),
          });
          query = q;
          saveJSON(wsKey, query);
          out.innerHTML = renderResults(result);
        } catch (err) {
          out.innerHTML = `<div class="empty">Query failed: ${errText(err)}</div>`;
        }
      };

      main.innerHTML = `
        <div class="toolbar">
          <h1 style="margin:0">Analytics</h1>
          <span style="color:var(--fg-muted);font-size:13px">Best, worst or average of a metric across all experiments, grouped by a param or tag.</span>
        </div>
        ${buildToolbar()}
        ${buildSavedList()}
        <div id="aq-results" style="margin-top:14px">
          <div class="empty">Enter a metric and press <strong>Run query</strong>.</div>
        </div>`;

      // A saved grouping may be a key that the sampled runs do not have.
      const group = $("#aq-group", main), groupBy = query.group_by || "";
      if (![...group.options].some(o => o.value === groupBy)) group.add(new Option(groupBy, groupBy));
      group.value = groupBy;

      // Wire main run button
      $("#aq-run").addEventListener("click", runQuery);
      $("#aq-clear").addEventListener("click", () => {
        localStorage.removeItem(wsKey);
        App.route();
      });
      $("#aq-save").addEventListener("click", async () => {
        const name = await Modal.prompt({
          title: "Save query",
          label: "Name",
          placeholder: "e.g. F1 by optimizer (last 30 days)",
        });
        if (!name) return;
        const q = collectQuery();
        savedQueries.push({ name, query: q });
        saveJSON(savedKey, savedQueries);
        App.route();
      });

      // Saved-query buttons
      $$(".saved-q", main).forEach(b => b.addEventListener("click", () => {
        const idx = parseInt(b.dataset.savedIdx, 10);
        const q = savedQueries[idx]?.query;
        if (!q) return;
        query = q;
        saveJSON(wsKey, query);
        App.route();
      }));
      $$(".saved-q-rm", main).forEach(b => b.addEventListener("click", (e) => {
        e.stopPropagation();
        const idx = parseInt(b.dataset.savedIdx, 10);
        savedQueries.splice(idx, 1);
        saveJSON(savedKey, savedQueries);
        App.route();
      }));

      // Auto-run if we have a stored query with a metric.
      if (query.metric) {
        runQuery();
      }
    },

    // ── About ────────────────────────────────────────────────────────────────
    renderAbout() {
      $("#app").innerHTML = `
        <h1>About LiteMLflow</h1>
        <div class="card">
          <p>Single-binary, MLflow-compatible experiment tracker with first-class LLM trace support.</p>
          <ul>
            <li>Storage: SQLite (WAL) + filesystem artifacts</li>
            <li>API: <code>/api/2.0/mlflow/*</code> compat + <code>/api/v1/*</code> native</li>
            <li>License: Apache 2.0</li>
            <li>Version: <code>${escapeHTML(Features._cache._version)}</code></li>
          </ul>
          <h2 style="margin-top:16px">Keyboard shortcuts</h2>
          <p>Press <kbd>?</kbd> to see all shortcuts, or <kbd>⌘K</kbd>/<kbd>Ctrl+K</kbd> to open the command palette.</p>
        </div>`;
    },
  };

  // ─── File size formatter ──────────────────────────────────────────────────────
  function formatBytes(n) {
    if (n == null || isNaN(n)) return "—";
    if (n < 1024) return n + " B";
    if (n < 1048576) return (n / 1024).toFixed(1) + " KB";
    if (n < 1073741824) return (n / 1048576).toFixed(1) + " MB";
    return (n / 1073741824).toFixed(2) + " GB";
  }

  // One row per run: attributes, then every param and metric seen.
  function runsToCSV(runs) {
    const keys = kind => [...new Set(runs.flatMap(r => (r.data[kind] || []).map(x => x.key)))].sort();
    const params = keys("params"), metrics = keys("metrics");
    const field = v => {
      let t = v == null ? "" : String(v);
      // Spreadsheets run cells that start like a formula; numbers stay as is.
      if (/^[=+\-@\t\r]/.test(t) && !Number.isFinite(Number(t))) t = "'" + t;
      return /[",\r\n]/.test(t) ? `"${t.replace(/"/g, '""')}"` : t;
    };
    const iso = ms => (ms ? new Date(ms).toISOString() : "");
    const rows = [["run_id", "name", "status", "start_time", "end_time", "duration_ms",
      ...params.map(k => "params." + k), ...metrics.map(k => "metrics." + k)]];
    runs.forEach(r => {
      const p = new Map((r.data.params || []).map(x => [x.key, x.value]));
      const m = new Map((r.data.metrics || []).map(x => [x.key, x.value]));
      const i = r.info;
      rows.push([i.run_id, i.run_name, i.status, iso(i.start_time), iso(i.end_time),
        i.end_time ? i.end_time - i.start_time : "", ...params.map(k => p.get(k)), ...metrics.map(k => m.get(k))]);
    });
    return rows.map(r => r.map(field).join(",")).join("\r\n") + "\r\n";
  }

  // ─── CSV table preview (first 10 rows + header) ───────────────────────────────
  function renderCSVPreview(text, partial) {
    if (partial) text = text.slice(0, text.lastIndexOf("\n") + 1) || text; // drop the cut row
    const lines = text.split(/\r?\n/).filter(l => l.trim() !== "");
    const rows = lines.slice(0, 11); // header + 10 data rows
    if (!rows.length) return `<span style="color:var(--fg-muted);font-size:11px">Empty CSV.</span>`;

    const parse = line => {
      // Naive CSV splitter — handles quoted fields with embedded commas.
      const fields = [];
      let cur = "";
      let inQuote = false;
      for (let i = 0; i < line.length; i++) {
        const ch = line[i];
        if (ch === '"' && !inQuote) { inQuote = true; continue; }
        if (ch === '"' && inQuote) {
          if (line[i + 1] === '"') { cur += '"'; i++; } else { inQuote = false; }
          continue;
        }
        if (ch === "," && !inQuote) { fields.push(cur); cur = ""; continue; }
        cur += ch;
      }
      fields.push(cur);
      return fields;
    };

    const header = parse(rows[0]);
    const dataRows = rows.slice(1);
    const thCells = header.map(h => `<th>${escapeHTML(h)}</th>`).join("");
    const bodyRows = dataRows.map(r => {
      const cols = parse(r);
      const tds = header.map((_, i) => `<td class="mono">${escapeHTML(cols[i] || "")}</td>`).join("");
      return `<tr>${tds}</tr>`;
    }).join("");
    const truncNote = lines.length > 11 ? `<p style="font-size:11px;color:var(--fg-muted);margin:4px 0 0">Showing the first 10 ${partial ? "rows" : `of ${lines.length - 1} rows`}.</p>` : "";
    return `<div style="overflow-x:auto"><table style="font-size:11px"><thead><tr>${thCells}</tr></thead><tbody>${bodyRows}</tbody></table></div>${truncNote}`;
  }

  // ─── Line diff helper ─────────────────────────────────────────────────────────
  function renderLineDiff(textA, textB) {
    const linesA = textA.split("\n");
    const linesB = textB.split("\n");
    // Simple LCS-based unified diff
    const lcs = computeLCS(linesA, linesB);
    const out = [];
    let ia = 0, ib = 0, il = 0;
    while (ia < linesA.length || ib < linesB.length) {
      if (il < lcs.length && ia === lcs[il][0] && ib === lcs[il][1]) {
        out.push(`<div class="diff-ctx">&nbsp;${escapeHTML(linesA[ia])}</div>`);
        ia++; ib++; il++;
      } else if (ib < linesB.length && (il >= lcs.length || ib < lcs[il][1])) {
        out.push(`<div class="diff-add">+${escapeHTML(linesB[ib])}</div>`);
        ib++;
      } else {
        out.push(`<div class="diff-del">-${escapeHTML(linesA[ia])}</div>`);
        ia++;
      }
    }
    return out.join("") || `<div class="empty">No differences.</div>`;
  }

  function computeLCS(a, b) {
    // DP table — keeps track of (ia, ib) pairs in the LCS
    const m = a.length, n = b.length;
    const dp = Array.from({ length: m + 1 }, () => new Int32Array(n + 1));
    for (let i = m - 1; i >= 0; i--) {
      for (let j = n - 1; j >= 0; j--) {
        if (a[i] === b[j]) dp[i][j] = 1 + dp[i + 1][j + 1];
        else dp[i][j] = Math.max(dp[i + 1][j], dp[i][j + 1]);
      }
    }
    const pairs = [];
    let i = 0, j = 0;
    while (i < m && j < n) {
      if (a[i] === b[j]) { pairs.push([i, j]); i++; j++; }
      else if (dp[i + 1][j] >= dp[i][j + 1]) i++;
      else j++;
    }
    return pairs;
  }

  // Used by traces.js.
  window.LMF = { copy: copyText };

  document.addEventListener("DOMContentLoaded", () => App.init());
})();

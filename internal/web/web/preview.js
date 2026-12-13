// klupko preview: rendered markdown of the document in the editor, live via SSE.
"use strict";
(() => {
  const $ = (id) => document.getElementById(id);
  const ui = {
    content: $("k-content"), title: $("k-title"), path: $("k-path"),
    follow: $("k-follow"), status: $("k-status"), graph: $("k-graph"),
  };
  const FOLLOW_KEY = "klupko.preview.follow";

  let doc = new URLSearchParams(location.search).get("doc") || "";
  let anchor = decodeURIComponent(location.hash.slice(1));
  let shown = ""; // document currently rendered
  let line = -1; // editor line to scroll to once the document is shown
  let loading = false, again = false;
  let offline = false;

  // ---------- loading

  async function load() {
    if (!doc) {
      placeholder("Open a markdown file in the editor.");
      return;
    }
    if (loading) { again = true; return; }
    loading = true;
    const want = doc;
    try {
      const res = await fetch("api/preview?doc=" + encodeURIComponent(want), { cache: "no-store" });
      if (want !== doc) return;
      if (!res.ok) {
        placeholder(res.status === 404
          ? "This document is not in the vault and not open in the editor."
          : "Cannot render: " + (await res.text()));
        return;
      }
      apply(await res.json());
    } catch {
      setOffline(true);
    } finally {
      loading = false;
      if (again) { again = false; load(); }
    }
  }

  function placeholder(text) {
    shown = "";
    ui.content.replaceChildren();
    const p = document.createElement("p");
    p.className = "placeholder";
    p.textContent = text;
    ui.content.append(p);
    ui.title.textContent = "";
    ui.path.textContent = "";
    document.title = "klupko preview";
  }

  function apply(page) {
    document.title = page.title + " · klupko";
    ui.title.textContent = page.title;
    ui.path.textContent = page.path;
    const switched = shown !== page.doc;
    if (switched) ui.content.replaceChildren();
    shown = page.doc;

    const tpl = document.createElement("template");
    tpl.innerHTML = page.html;
    const fresh = [...tpl.content.childNodes].filter((n) => n.nodeType === 1 || n.textContent.trim());
    enhance(patch(ui.content, fresh));

    if (switched) {
      if (anchor) scrollToAnchor(anchor);
      else if (line >= 0) scrollToLine(line, false);
      else window.scrollTo(0, 0);
    }
  }

  // patch updates container to show fresh, keeping the nodes that did not change
  // (so diagrams, math and images are not redrawn on every keystroke). Nodes are
  // compared by their HTML from the server, ignoring data-line, which shifts when
  // lines are added above. Returns the inserted nodes.
  function patch(container, fresh) {
    const key = (n) => n.nodeType === 1 ? n.outerHTML.replace(/ data-line="\d+"/g, "") : n.textContent;
    for (const n of fresh) n._key = key(n);
    const old = [...container.childNodes];
    let a = 0;
    while (a < old.length && a < fresh.length && old[a]._key === fresh[a]._key) a++;
    let eo = old.length, ef = fresh.length;
    while (eo > a && ef > a && old[eo - 1]._key === fresh[ef - 1]._key) { eo--; ef--; }
    for (let i = 0; i < a; i++) syncLines(old[i], fresh[i]);
    for (let i = eo, j = ef; i < old.length; i++, j++) syncLines(old[i], fresh[j]);
    const before = old[eo] || null;
    for (let i = a; i < eo; i++) old[i].remove();
    const added = fresh.slice(a, ef);
    for (const n of added) container.insertBefore(n, before);
    return added;
  }

  function syncLines(from, to) {
    if (from.nodeType !== 1) return;
    const lines = (n) => [n, ...n.querySelectorAll("[data-line]")].filter((e) => e.hasAttribute("data-line"));
    const a = lines(from), b = lines(to);
    if (a.length !== b.length) return;
    a.forEach((e, i) => e.setAttribute("data-line", b[i].getAttribute("data-line")));
  }

  // ---------- math and diagrams

  const loaded = {};
  function loadScript(src) {
    return loaded[src] ??= new Promise((resolve, reject) => {
      const s = document.createElement("script");
      s.src = src;
      s.onload = resolve;
      s.onerror = () => reject(new Error("cannot load " + src));
      document.head.append(s);
    });
  }

  function loadKatex() {
    if (!loaded.katexCSS) {
      const l = document.createElement("link");
      l.rel = "stylesheet";
      l.href = "vendor/katex/katex.min.css";
      document.head.append(l);
      loaded.katexCSS = true;
    }
    return loadScript("vendor/katex/katex.min.js");
  }

  const dark = matchMedia("(prefers-color-scheme: dark)");
  const diagrams = new Map(); // source -> svg, for the current theme
  let diagramSeq = 0;
  let mermaidQueue = Promise.resolve();

  async function loadMermaid() {
    await loadScript("vendor/mermaid/mermaid.min.js");
    if (!loaded.mermaidInit) {
      window.mermaid.initialize({ startOnLoad: false, securityLevel: "strict", theme: dark.matches ? "dark" : "default" });
      loaded.mermaidInit = true;
    }
  }

  function enhance(nodes) {
    const find = (sel) => nodes.flatMap((n) => n.nodeType !== 1 ? [] : [...(n.matches(sel) ? [n] : []), ...n.querySelectorAll(sel)]);
    const math = find(".math");
    if (math.length) {
      loadKatex().then(() => {
        for (const el of math) {
          try {
            window.katex.render(el.textContent, el, { displayMode: el.classList.contains("display"), throwOnError: false });
          } catch (e) {
            el.classList.add("error");
            el.title = e.message;
          }
        }
      }).catch(showError);
    }
    const charts = find("pre.mermaid");
    for (const el of charts) el._src = el.textContent;
    if (charts.length) drawDiagrams(charts);
  }

  function drawDiagrams(els) {
    mermaidQueue = mermaidQueue.then(async () => {
      try {
        await loadMermaid();
      } catch (e) {
        showError(e);
        return;
      }
      for (const el of els) {
        if (!el.isConnected) continue;
        const src = el._src;
        let svg = diagrams.get(src);
        if (!svg) {
          const id = "k-mermaid-" + ++diagramSeq;
          try {
            svg = (await window.mermaid.render(id, src)).svg;
            diagrams.set(src, svg);
          } catch (e) {
            document.getElementById("d" + id)?.remove();
            document.getElementById(id)?.remove();
            el.classList.add("error");
            el.textContent = src + "\n" + (e.message || e);
            continue;
          }
        }
        el.classList.remove("error");
        el.innerHTML = svg;
        el.classList.add("drawn");
      }
    });
  }

  dark.addEventListener("change", () => {
    if (!loaded.mermaidInit) return;
    loaded.mermaidInit = false;
    diagrams.clear();
    drawDiagrams([...ui.content.querySelectorAll("pre.mermaid")]);
  });

  function showError(e) {
    ui.status.textContent = String(e.message || e);
    ui.status.classList.add("bad");
  }

  // ---------- scrolling

  let current = null; // block with the editor cursor

  function scrollToLine(n, smooth = true) {
    let best = null;
    for (const el of ui.content.querySelectorAll("[data-line]")) {
      if (+el.getAttribute("data-line") <= n) best = el;
    }
    if (current !== best) {
      current?.classList.remove("k-cursor");
      best?.classList.add("k-cursor");
      current = best;
    }
    if (!best) {
      if (n === 0) window.scrollTo({ top: 0, behavior: smooth ? "smooth" : "auto" });
      return;
    }
    const r = best.getBoundingClientRect();
    if (r.top >= 60 && r.top <= innerHeight * 0.75) return; // already in view
    window.scrollTo({ top: scrollY + r.top - innerHeight * 0.3, behavior: smooth ? "smooth" : "auto" });
  }

  function scrollToAnchor(id) {
    const el = ui.content.querySelector(`[id="${CSS.escape(id)}"]`);
    if (el) el.scrollIntoView({ block: "start" });
  }

  // ---------- navigation

  function setDoc(d, a) {
    if (d === doc && !a) return;
    const same = d === doc;
    doc = d;
    anchor = a || "";
    const u = new URL(location.href);
    u.searchParams.set("doc", d);
    u.hash = anchor ? encodeURIComponent(anchor) : "";
    history.replaceState(null, "", u);
    if (same) scrollToAnchor(anchor);
    else load();
  }

  ui.content.addEventListener("click", (e) => {
    const a = e.target.closest("a");
    if (!a || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    const href = a.getAttribute("href") || "";
    if (a.dataset.doc) {
      e.preventDefault();
      line = -1;
      setDoc(a.dataset.doc, a.dataset.anchor || "");
      fetch("api/open", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ doc: a.dataset.doc }),
      }).catch(() => {});
    } else if (href.startsWith("#")) {
      e.preventDefault();
      scrollToAnchor(decodeURIComponent(href.slice(1)));
    } else if (/^[a-z][a-z0-9+.-]*:/i.test(href) || href.startsWith("file?")) {
      a.target = "_blank";
      a.rel = "noopener";
    }
  });

  ui.follow.checked = localStorage.getItem(FOLLOW_KEY) !== "0";
  ui.follow.addEventListener("change", () => {
    localStorage.setItem(FOLLOW_KEY, ui.follow.checked ? "1" : "0");
    if (ui.follow.checked && lastCursor) onCursor(lastCursor);
  });

  let lastCursor = null;
  function onCursor(c) {
    lastCursor = c;
    if (c.doc !== doc) {
      if (!ui.follow.checked) return;
      line = c.line;
      setDoc(c.doc, "");
      return;
    }
    line = c.line;
    if (c.line >= 0 && shown === doc) scrollToLine(c.line);
  }

  // ---------- live updates

  function setOffline(v) {
    offline = v;
    document.body.classList.toggle("offline", v);
    ui.status.classList.toggle("bad", v);
    ui.status.textContent = v ? "offline" : "";
  }

  function connect() {
    let opened = false;
    const es = new EventSource("events");
    es.addEventListener("changed", () => load());
    es.addEventListener("cursor", (e) => {
      try { onCursor(JSON.parse(e.data)); } catch { /* ignore */ }
    });
    es.addEventListener("open", () => {
      if (opened || offline) load(); // reconnected: we may have missed changes
      opened = true;
      setOffline(false);
    });
    es.addEventListener("error", () => setOffline(true));
  }

  connect();
  load();
})();

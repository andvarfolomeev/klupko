// klupko graph view: canvas force-directed layout, live via SSE.
"use strict";
(() => {
  const $ = (id) => document.getElementById(id);
  const canvas = $("graph");
  const ctx = canvas.getContext("2d");
  const ui = {
    search: $("search"), local: $("local"), depth: $("depth"),
    unresolved: $("unresolved"), orphans: $("orphans"), tags: $("tags"),
    status: $("status"),
  };

  // ---------- state

  const nodes = new Map(); // id -> node (all, including filtered out)
  let edges = []; // {s, t} node refs, undirected and deduplicated
  let edgeKeys = new Set();
  let vis = []; // visible nodes
  let visSet = new Set();
  let visEdges = [];
  let adj = new Map(); // node -> Set<node>, visible edges only
  let focusId = "";
  let hover = null;
  let matches = null; // Set<node> while searching
  let loaded = false;

  const view = { k: 1, x: 0, y: 0 }; // screen = world * k + (x, y)
  let W = 0, H = 0, dpr = 1;
  let anim = null; // camera animation
  let autoFit = true; // keep fitting the view until the user takes over
  let dirty = true;
  let theme = {};

  const PALETTE = [
    "#e5484d", "#f76b15", "#e2a336", "#46a758", "#12a594",
    "#0090ff", "#3e63dd", "#8e4ec6", "#d6409f", "#a18072",
  ];

  const SIM = {
    charge: -200, // many-body strength (negative = repulsion)
    theta2: 0.81, // Barnes–Hut accuracy (theta = 0.9)
    linkDist: 42,
    gravity: 0.035, // pull towards the origin
    decay: 0.6, // velocity retained per tick
  };
  const alphaMin = 0.004;
  const alphaDecay = 1 - Math.pow(alphaMin, 1 / 280);
  let alpha = 0, alphaTarget = 0;

  const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));

  // ---------- settings

  const SETTINGS = "klupko.graph";
  const toggles = ["local", "unresolved", "orphans", "tags"];

  function loadSettings() {
    try {
      const s = JSON.parse(localStorage.getItem(SETTINGS) || "{}");
      for (const k of toggles) if (typeof s[k] === "boolean") ui[k].checked = s[k];
      if (["1", "2", "3"].includes(s.depth)) ui.depth.value = s.depth;
    } catch { /* ignore */ }
    ui.depth.disabled = !ui.local.checked;
  }

  function saveSettings() {
    const s = { depth: ui.depth.value };
    for (const k of toggles) s[k] = ui[k].checked;
    try { localStorage.setItem(SETTINGS, JSON.stringify(s)); } catch { /* ignore */ }
  }

  function readTheme() {
    const cs = getComputedStyle(document.documentElement);
    const v = (name) => cs.getPropertyValue(name).trim();
    theme = {
      bg: v("--bg"), fg: v("--fg"), edge: v("--edge"), edgeHi: v("--edge-hi"),
      node: v("--node"), accent: v("--accent"), unresolved: v("--unresolved"),
    };
    dirty = true;
  }

  function hash(s) {
    let h = 2166136261;
    for (let i = 0; i < s.length; i++) {
      h ^= s.charCodeAt(i);
      h = Math.imul(h, 16777619);
    }
    return h >>> 0;
  }

  function color(n) {
    if (n.unresolved) return theme.unresolved;
    if (ui.tags.checked && n.tagColor) return n.tagColor;
    return theme.node;
  }

  // ---------- data

  let loading = false, reloadQueued = false;

  async function load() {
    if (loading) { reloadQueued = true; return; }
    loading = true;
    try {
      const res = await fetch("api/graph", { cache: "no-store" });
      if (!res.ok) throw new Error("HTTP " + res.status);
      merge(await res.json());
    } catch (err) {
      console.error("klupko: load graph:", err);
      ui.status.textContent = "failed to load graph";
    }
    loading = false;
    if (reloadQueued) { reloadQueued = false; load(); }
  }

  // merge applies a snapshot, keeping positions of nodes we already have.
  function merge(data) {
    const seen = new Set();
    const fresh = [];
    let changed = false;
    for (const d of data.nodes || []) {
      seen.add(d.id);
      let n = nodes.get(d.id);
      if (!n) {
        n = { id: d.id, x: 0, y: 0, vx: 0, vy: 0, fx: null, fy: null, deg: 0, vdeg: 0, r: 4 };
        nodes.set(d.id, n);
        fresh.push(n);
        changed = true;
      }
      n.name = d.name || d.id;
      n.lname = n.name.toLowerCase();
      n.tags = d.tags || [];
      n.unresolved = !!d.unresolved;
      n.tagColor = n.tags.length ? PALETTE[hash(n.tags[0]) % PALETTE.length] : null;
    }
    for (const [id, n] of nodes) {
      if (seen.has(id)) continue;
      nodes.delete(id);
      if (hover === n) hover = null;
      changed = true;
    }

    const keys = new Set();
    const next = [];
    for (const e of data.edges || []) {
      const s = nodes.get(e.source), t = nodes.get(e.target);
      if (!s || !t || s === t) continue;
      const key = s.id < t.id ? s.id + "\0" + t.id : t.id + "\0" + s.id;
      if (keys.has(key)) continue;
      keys.add(key);
      next.push({ s, t });
    }
    if (!changed) changed = keys.size !== edgeKeys.size || [...keys].some((k) => !edgeKeys.has(k));
    edges = next;
    edgeKeys = keys;

    for (const n of nodes.values()) n.deg = 0;
    for (const e of edges) { e.s.deg++; e.t.deg++; }
    for (const n of nodes.values()) n.r = 3.5 + Math.min(Math.sqrt(n.deg) * 1.8, 16);

    place(fresh);
    refilter();

    if (!loaded) {
      loaded = true;
      alpha = 1;
      // Pre-settle a bit so the first frame is not an explosion.
      const t0 = performance.now();
      while (alpha > 0.15 && performance.now() - t0 < 250) tick();
      const f = nodes.get(focusId);
      if (f && visSet.has(f)) centerOn(f, false);
      else fit(false);
    } else if (changed) {
      reheat(fresh.length ? 0.5 : 0.3);
    }
    dirty = true;
  }

  // place gives new nodes a position next to an already placed neighbour,
  // or a phyllotaxis spot around the centroid.
  function place(fresh) {
    const pending = new Set(fresh);
    for (let pass = 0; pass < 4 && pending.size; pass++) {
      for (const e of edges) {
        let a = null, b = null;
        if (pending.has(e.s) && !pending.has(e.t)) { a = e.s; b = e.t; }
        else if (pending.has(e.t) && !pending.has(e.s)) { a = e.t; b = e.s; }
        if (!a) continue;
        const ang = Math.random() * Math.PI * 2, d = 15 + Math.random() * 20;
        a.x = b.x + Math.cos(ang) * d;
        a.y = b.y + Math.sin(ang) * d;
        pending.delete(a);
      }
    }
    let ox = 0, oy = 0, placed = 0;
    for (const n of nodes.values()) {
      if (!pending.has(n)) { ox += n.x; oy += n.y; placed++; }
    }
    if (placed) { ox /= placed; oy /= placed; }
    let i = 0;
    for (const n of pending) {
      const r = 14 * Math.sqrt(i + 0.5), a = i * 2.399963;
      n.x = ox + r * Math.cos(a);
      n.y = oy + r * Math.sin(a);
      i++;
    }
  }

  // refilter recomputes the visible subgraph from the toolbar toggles.
  function refilter() {
    let cand = new Set();
    for (const n of nodes.values()) if (ui.unresolved.checked || !n.unresolved) cand.add(n);
    let es = edges.filter((e) => cand.has(e.s) && cand.has(e.t));

    if (!ui.orphans.checked) {
      const linked = new Set();
      for (const e of es) { linked.add(e.s); linked.add(e.t); }
      cand = linked;
    }

    const f = nodes.get(focusId);
    if (ui.local.checked && f) {
      const nb = new Map();
      for (const e of es) {
        if (!nb.has(e.s)) nb.set(e.s, []);
        if (!nb.has(e.t)) nb.set(e.t, []);
        nb.get(e.s).push(e.t);
        nb.get(e.t).push(e.s);
      }
      const reached = new Set([f]);
      let frontier = [f];
      for (let d = 0; d < +ui.depth.value && frontier.length; d++) {
        const next = [];
        for (const n of frontier) {
          for (const m of nb.get(n) || []) {
            if (!reached.has(m) && cand.has(m)) { reached.add(m); next.push(m); }
          }
        }
        frontier = next;
      }
      cand = reached;
      es = es.filter((e) => cand.has(e.s) && cand.has(e.t));
    }

    vis = [...cand];
    visSet = cand;
    visEdges = es;
    adj = new Map();
    for (const n of vis) { n.vdeg = 0; adj.set(n, new Set()); }
    for (const e of es) {
      e.s.vdeg++; e.t.vdeg++;
      adj.get(e.s).add(e.t);
      adj.get(e.t).add(e.s);
    }
    if (hover && !visSet.has(hover)) hover = null;
    updateMatches();
    dirty = true;
  }

  function updateMatches() {
    const q = ui.search.value.trim().toLowerCase();
    matches = q ? new Set(vis.filter((n) => n.lname.includes(q))) : null;
    updateStatus();
    dirty = true;
  }

  function bestMatch() {
    const q = ui.search.value.trim().toLowerCase();
    if (!q || !matches || !matches.size) return null;
    const score = (n) => (n.lname === q ? 0 : n.lname.startsWith(q) ? 1 : 2);
    let best = null;
    for (const n of matches) {
      if (!best || score(n) < score(best) ||
          (score(n) === score(best) && n.name.length < best.name.length)) best = n;
    }
    return best;
  }

  let offline = false;

  function updateStatus() {
    let s = `${vis.length} nodes · ${visEdges.length} links`;
    if (matches) s += ` · ${matches.size} found`;
    if (ui.local.checked && !nodes.has(focusId)) s += " · no focused note";
    if (offline) s = "disconnected · " + s;
    ui.status.textContent = s;
  }

  function setFocus(id, center) {
    focusId = id || "";
    if (ui.local.checked) { refilter(); reheat(0.4); }
    updateStatus();
    const n = nodes.get(focusId);
    if (n && center && visSet.has(n)) centerOn(n, true);
    dirty = true;
  }

  // ---------- simulation

  function reheat(a) { alpha = Math.max(alpha, a); }
  function running() { return alpha >= alphaMin || alphaTarget > 0; }

  function tick() {
    alpha += (alphaTarget - alpha) * alphaDecay;
    if (!vis.length) return;

    // Springs (d3-style, biased by degree so hubs move less).
    for (const e of visEdges) {
      const s = e.s, t = e.t;
      let x = t.x + t.vx - s.x - s.vx, y = t.y + t.vy - s.y - s.vy;
      let l = Math.sqrt(x * x + y * y) || 1e-6;
      l = (l - SIM.linkDist) / l * alpha / Math.min(s.vdeg, t.vdeg);
      x *= l; y *= l;
      const b = s.vdeg / (s.vdeg + t.vdeg);
      t.vx -= x * b; t.vy -= y * b;
      s.vx += x * (1 - b); s.vy += y * (1 - b);
    }

    // Repulsion via Barnes–Hut quadtree.
    const root = buildTree(vis);
    const k = SIM.charge * alpha;
    for (const n of vis) charge(root, n, k);

    // Centering towards the centroid (not the origin, so a filtered subgraph
    // does not drift away from the camera) and integration.
    const g = SIM.gravity * alpha;
    const cx = root.cx, cy = root.cy;
    for (const n of vis) {
      if (n.fx !== null) { n.x = n.fx; n.y = n.fy; n.vx = n.vy = 0; continue; }
      n.vx = (n.vx - (n.x - cx) * g) * SIM.decay;
      n.vy = (n.vy - (n.y - cy) * g) * SIM.decay;
      n.x += n.vx;
      n.y += n.vy;
    }
  }

  function buildTree(ns) {
    let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
    for (const n of ns) {
      if (n.x < x0) x0 = n.x;
      if (n.y < y0) y0 = n.y;
      if (n.x > x1) x1 = n.x;
      if (n.y > y1) y1 = n.y;
    }
    return build(ns, x0, y0, Math.max(x1 - x0, y1 - y0) + 1, 0);
  }

  function build(ns, x0, y0, size, depth) {
    let cx = 0, cy = 0;
    for (const n of ns) { cx += n.x; cy += n.y; }
    const q = { size, mass: ns.length, cx: cx / ns.length, cy: cy / ns.length, kids: null, leaf: null };
    if (ns.length <= 3 || depth > 22) { q.leaf = ns; return q; }
    const h = size / 2, mx = x0 + h, my = y0 + h;
    const parts = [[], [], [], []];
    for (const n of ns) parts[(n.x >= mx ? 1 : 0) | (n.y >= my ? 2 : 0)].push(n);
    q.kids = [];
    for (let i = 0; i < 4; i++) {
      if (parts[i].length) q.kids.push(build(parts[i], i & 1 ? mx : x0, i & 2 ? my : y0, h, depth + 1));
    }
    return q;
  }

  function charge(q, n, k) {
    const dx = q.cx - n.x, dy = q.cy - n.y, l = dx * dx + dy * dy;
    if (q.size * q.size < SIM.theta2 * l) {
      const f = k * q.mass / l;
      n.vx += dx * f;
      n.vy += dy * f;
      return;
    }
    if (q.kids) {
      for (const c of q.kids) charge(c, n, k);
      return;
    }
    for (const m of q.leaf) {
      if (m === n) continue;
      let x = m.x - n.x, y = m.y - n.y;
      if (x === 0 && y === 0) { x = (Math.random() - 0.5) * 1e-3; y = (Math.random() - 0.5) * 1e-3; }
      const f = k / Math.max(x * x + y * y, 1);
      n.vx += x * f;
      n.vy += y * f;
    }
  }

  // ---------- camera

  function toWorld(sx, sy) { return { x: (sx - view.x) / view.k, y: (sy - view.y) / view.k }; }

  function bounds(ns) {
    let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
    for (const n of ns) {
      x0 = Math.min(x0, n.x - n.r); y0 = Math.min(y0, n.y - n.r);
      x1 = Math.max(x1, n.x + n.r); y1 = Math.max(y1, n.y + n.r);
    }
    return { x0, y0, x1, y1 };
  }

  function fitTarget() {
    if (!vis.length) return { k: 1, cx: 0, cy: 0 };
    const b = bounds(vis), pad = 60;
    const k = clamp(Math.min((W - pad * 2) / (b.x1 - b.x0 || 1), (H - pad * 2) / (b.y1 - b.y0 || 1)), 0.03, 2);
    return { k, cx: (b.x0 + b.x1) / 2, cy: (b.y0 + b.y1) / 2 };
  }

  function setCamera(k, cx, cy) {
    view.k = k;
    view.x = W / 2 - cx * k;
    view.y = H / 2 - cy * k;
    dirty = true;
  }

  function fit(animate) {
    const t = fitTarget();
    if (animate) startAnim(t.k, () => ({ x: t.cx, y: t.cy }));
    else setCamera(t.k, t.cx, t.cy);
  }

  function centerOn(n, animate) {
    autoFit = false;
    const k = Math.max(view.k, 1);
    if (animate) startAnim(k, () => ({ x: n.x, y: n.y }));
    else setCamera(k, n.x, n.y);
  }

  // startAnim eases the camera to zoom k centred on target(), which is
  // re-evaluated every frame so a moving node stays tracked.
  function startAnim(k, target) {
    anim = {
      t0: performance.now(), ms: 450, k0: view.k, k1: k, target,
      c0: { x: (W / 2 - view.x) / view.k, y: (H / 2 - view.y) / view.k },
    };
  }

  function stepAnim(now) {
    const t = clamp((now - anim.t0) / anim.ms, 0, 1);
    const e = t < 0.5 ? 4 * t * t * t : 1 - Math.pow(-2 * t + 2, 3) / 2;
    const c = anim.target();
    const k = anim.k0 * Math.pow(anim.k1 / anim.k0, e);
    setCamera(k, anim.c0.x + (c.x - anim.c0.x) * e, anim.c0.y + (c.y - anim.c0.y) * e);
    if (t >= 1) anim = null;
  }

  function zoomAt(sx, sy, factor) {
    const k = clamp(view.k * factor, 0.02, 8), r = k / view.k;
    view.x = sx - (sx - view.x) * r;
    view.y = sy - (sy - view.y) * r;
    view.k = k;
    autoFit = false;
    anim = null;
    dirty = true;
  }

  // ---------- rendering

  function highlight() {
    if (hover) return new Set([hover, ...(adj.get(hover) || [])]);
    return matches;
  }

  function draw() {
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.globalAlpha = 1;
    ctx.fillStyle = theme.bg;
    ctx.fillRect(0, 0, W, H);

    const k = view.k;
    const tl = toWorld(0, 0), br = toWorld(W, H);
    const m = 20 / k;
    const x0 = tl.x - m, y0 = tl.y - m, x1 = br.x + m, y1 = br.y + m;
    const onScreen = (n) => n.x > x0 && n.x < x1 && n.y > y0 && n.y < y1;
    const hi = highlight();
    const focus = nodes.get(focusId);

    ctx.setTransform(dpr * k, 0, 0, dpr * k, dpr * view.x, dpr * view.y);

    // Edges: one batched path for the normal ones, another for highlighted.
    const hot = [];
    ctx.beginPath();
    for (const e of visEdges) {
      const s = e.s, t = e.t;
      if (Math.max(s.x, t.x) < x0 || Math.min(s.x, t.x) > x1 ||
          Math.max(s.y, t.y) < y0 || Math.min(s.y, t.y) > y1) continue;
      if (hover && (s === hover || t === hover)) { hot.push(e); continue; }
      ctx.moveTo(s.x, s.y);
      ctx.lineTo(t.x, t.y);
    }
    ctx.lineWidth = 1 / k;
    ctx.strokeStyle = theme.edge;
    ctx.globalAlpha = hi ? 0.3 : 1;
    ctx.stroke();
    if (hot.length) {
      ctx.beginPath();
      for (const e of hot) { ctx.moveTo(e.s.x, e.s.y); ctx.lineTo(e.t.x, e.t.y); }
      ctx.lineWidth = 1.5 / k;
      ctx.strokeStyle = theme.edgeHi;
      ctx.globalAlpha = 1;
      ctx.stroke();
    }

    // Nodes.
    const minR = 1.5 / k;
    const shown = [];
    for (const n of vis) {
      if (!onScreen(n)) continue;
      shown.push(n);
      const r = Math.max(n.r, minR);
      ctx.globalAlpha = hi && !hi.has(n) ? 0.15 : 1;
      ctx.beginPath();
      ctx.arc(n.x, n.y, r, 0, Math.PI * 2);
      if (n.unresolved) {
        ctx.fillStyle = theme.bg;
        ctx.fill();
        ctx.lineWidth = 1.2 / k;
        ctx.strokeStyle = theme.unresolved;
        ctx.stroke();
      } else {
        ctx.fillStyle = n === hover ? theme.accent : color(n);
        ctx.fill();
      }
    }
    if (focus && visSet.has(focus)) {
      ctx.globalAlpha = 1;
      ctx.beginPath();
      ctx.arc(focus.x, focus.y, Math.max(focus.r, minR) + 3 / k, 0, Math.PI * 2);
      ctx.lineWidth = 2 / k;
      ctx.strokeStyle = theme.accent;
      ctx.stroke();
    }

    // Labels in screen space so text stays crisp.
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.font = "12px system-ui, -apple-system, 'Segoe UI', sans-serif";
    ctx.textAlign = "center";
    ctx.textBaseline = "top";
    ctx.lineJoin = "round";
    ctx.lineWidth = 3;
    ctx.strokeStyle = theme.bg;
    ctx.fillStyle = theme.fg;
    const zoomAlpha = shown.length > 1500 ? 0 : clamp((k - 0.6) / 0.5, 0, 1);
    for (const n of shown) {
      const forced = n === hover || n === focus || (hover && hi.has(n)) ||
        (matches && matches.size <= 200 && matches.has(n));
      let a = forced ? 1 : zoomAlpha;
      if (!forced && hi && !hi.has(n)) a *= 0.2;
      if (a <= 0.02) continue;
      ctx.globalAlpha = n.unresolved && !forced ? a * 0.7 : a;
      const sx = n.x * k + view.x, sy = (n.y + Math.max(n.r, minR)) * k + view.y + 3;
      ctx.strokeText(n.name, sx, sy);
      ctx.fillText(n.name, sx, sy);
    }
    ctx.globalAlpha = 1;
  }

  function frame(now) {
    requestAnimationFrame(frame);
    let moved = false;
    if (running()) { tick(); moved = true; }
    if (anim) stepAnim(now);
    else if (autoFit && moved) {
      const t = fitTarget();
      const c = toWorld(W / 2, H / 2);
      const f = 0.08;
      setCamera(view.k + (t.k - view.k) * f, c.x + (t.cx - c.x) * f, c.y + (t.cy - c.y) * f);
    }
    if (moved || dirty) { draw(); dirty = false; }
  }

  function resize() {
    dpr = window.devicePixelRatio || 1;
    const c = toWorld(W / 2, H / 2);
    W = window.innerWidth;
    H = window.innerHeight;
    canvas.width = Math.round(W * dpr);
    canvas.height = Math.round(H * dpr);
    setCamera(view.k, c.x, c.y);
  }

  // ---------- interaction

  function pick(sx, sy) {
    const p = toWorld(sx, sy);
    const slack = 3 / view.k;
    let best = null, bestD = Infinity;
    for (const n of vis) {
      const dx = n.x - p.x, dy = n.y - p.y, d = dx * dx + dy * dy;
      const r = Math.max(n.r, 1.5 / view.k) + slack;
      if (d < r * r && d < bestD) { best = n; bestD = d; }
    }
    return best;
  }

  function setHover(n) {
    if (n === hover) return;
    hover = n;
    canvas.classList.toggle("pointer", !!n);
    dirty = true;
  }

  function open(n) {
    if (n.unresolved) return;
    setFocus(n.id, false);
    fetch("api/open", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ id: n.id }),
    }).catch((err) => console.error("klupko: open:", err));
  }

  let drag = null;

  canvas.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    canvas.setPointerCapture(e.pointerId);
    drag = { node: pick(e.offsetX, e.offsetY), sx: e.offsetX, sy: e.offsetY, vx: view.x, vy: view.y, moved: false };
    anim = null;
  });

  canvas.addEventListener("pointermove", (e) => {
    if (!drag) { setHover(pick(e.offsetX, e.offsetY)); return; }
    const dx = e.offsetX - drag.sx, dy = e.offsetY - drag.sy;
    if (!drag.moved) {
      if (dx * dx + dy * dy < 16) return;
      drag.moved = true;
      canvas.classList.add("dragging");
    }
    if (drag.node) {
      const p = toWorld(e.offsetX, e.offsetY);
      drag.node.fx = p.x;
      drag.node.fy = p.y;
      alphaTarget = 0.3;
      reheat(0.3);
      setHover(drag.node);
    } else {
      view.x = drag.vx + dx;
      view.y = drag.vy + dy;
      autoFit = false;
      dirty = true;
    }
  });

  function endDrag() {
    if (!drag) return;
    const d = drag;
    drag = null;
    canvas.classList.remove("dragging");
    if (!d.node) return;
    if (d.moved) {
      d.node.fx = d.node.fy = null;
      alphaTarget = 0;
    } else {
      open(d.node);
    }
  }
  canvas.addEventListener("pointerup", endDrag);
  canvas.addEventListener("pointercancel", endDrag);
  canvas.addEventListener("pointerleave", () => { if (!drag) setHover(null); });

  canvas.addEventListener("dblclick", (e) => {
    if (!pick(e.offsetX, e.offsetY)) fit(true);
  });

  canvas.addEventListener("wheel", (e) => {
    e.preventDefault();
    const unit = e.deltaMode === 1 ? 0.05 : e.deltaMode === 2 ? 1 : 0.0015;
    zoomAt(e.offsetX, e.offsetY, Math.exp(-e.deltaY * unit * (e.ctrlKey ? 4 : 1)));
  }, { passive: false });

  ui.search.addEventListener("input", updateMatches);
  ui.search.addEventListener("keydown", (e) => {
    if (e.key === "Enter") {
      const n = bestMatch();
      if (n) centerOn(n, true);
    } else if (e.key === "Escape") {
      ui.search.value = "";
      updateMatches();
      ui.search.blur();
    }
  });

  for (const el of [ui.local, ui.depth, ui.unresolved, ui.orphans]) {
    el.addEventListener("change", () => {
      ui.depth.disabled = !ui.local.checked;
      saveSettings();
      refilter();
      reheat(0.4);
      if (ui.local.checked) {
        const f = nodes.get(focusId);
        if (f) centerOn(f, true);
      }
    });
  }
  ui.tags.addEventListener("change", () => { saveSettings(); dirty = true; });

  document.addEventListener("keydown", (e) => {
    if (e.key === "/" && document.activeElement !== ui.search) {
      e.preventDefault();
      ui.search.focus();
      ui.search.select();
    }
  });

  window.addEventListener("resize", resize);
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", readTheme);

  // ---------- live updates

  function connect() {
    const params = new URLSearchParams(location.search);
    // An explicit ?focus= wins over the server's remembered focus, which is
    // sent as the first event of the stream.
    let skipFirst = params.has("focus");
    if (skipFirst) focusId = params.get("focus");
    let opened = false;

    const es = new EventSource("events");
    es.addEventListener("changed", () => load());
    es.addEventListener("focus", (e) => {
      if (skipFirst) { skipFirst = false; return; }
      setFocus(e.data, true);
    });
    es.addEventListener("open", () => {
      if (opened) load(); // reconnected: we may have missed changes
      opened = true;
      offline = false;
      document.body.classList.remove("offline");
      updateStatus();
    });
    es.addEventListener("error", () => {
      offline = true;
      document.body.classList.add("offline");
      updateStatus();
    });
  }

  loadSettings();
  readTheme();
  resize();
  connect();
  load();
  requestAnimationFrame(frame);
})();

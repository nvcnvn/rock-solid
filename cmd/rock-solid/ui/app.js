"use strict";
// Each document field is read as var.field off a variable named for its type, which
// TestPageReadsDocumentFields checks against the json tags of internal/ops: st Status, n NodeStatus,
// d DiskStatus, p PGStatus, g GroupStatus, m MountStatus, c Capacity, r Rebuild, it Item, v Violation,
// cm MapSource, pl PoolState, pd PoolDisk. The test refuses ?., a document variable indexed with [ or
// destructured, and var.field.field, which it could not check.
const LEARN = document.body.dataset.learn, ACTIONS = document.body.dataset.actions === "true";
const expanded = new Set();
let lastGood = 0, doc = null, drawerCmd = "";

function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, val] of Object.entries(attrs || {})) {
    if (k.startsWith("on")) e.addEventListener(k.slice(2), val);
    else if (k === "style") e.style.cssText = val;
    else if (val !== undefined && val !== null && val !== false) e.setAttribute(k, val);
  }
  for (const k of kids.flat(Infinity)) if (k !== null && k !== undefined && k !== false) e.append(k.nodeType ? k : String(k));
  return e;
}
const nodeName = (id) => "node-" + id;
const learn = (post, anchor, text) => h("a", { class: "learn", href: LEARN + "blogs/" + post + "#" + anchor, target: "_blank", rel: "noreferrer" }, "Learn: " + text);
const bytes = (b) => { const u = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"]; let i = 0; while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; } return (i ? b.toFixed(1) : b) + " " + u[i]; };
const pct = (x) => (x < 10 ? x.toFixed(1) : Math.round(x)) + "%";

// explainArgs is the kind and name of a `rock-solid explain <kind> <name>` command, null for another command.
function explainArgs(cmd) {
  const match = /^rock-solid explain (\S+) (\S+)$/.exec(cmd || "");
  return match ? { kind: match[1], name: match[2] } : null;
}
async function showExplain() {
  const cmd = drawerCmd, a = explainArgs(cmd), text = document.getElementById("drawer-text"), at = document.getElementById("drawer-at");
  if (!a) { text.textContent = "Run this on a terminal: the UI shows only explain's answers."; at.textContent = ""; return; }
  const res = await fetch("/api/explain?kind=" + encodeURIComponent(a.kind) + "&name=" + encodeURIComponent(a.name));
  if (drawerCmd !== cmd) return;
  text.textContent = await res.text();
  at.textContent = res.headers.get("X-Read-At") ? "read at " + res.headers.get("X-Read-At") : "";
}
function openExplain(cmd) {
  drawerCmd = cmd;
  document.getElementById("drawer-cmd").textContent = cmd;
  document.getElementById("drawer-text").textContent = "";
  document.getElementById("drawer").classList.add("open");
  history.replaceState(null, "", "/#" + encodeURIComponent(cmd));
  showExplain();
}
function closeExplain() {
  drawerCmd = "";
  document.getElementById("drawer").classList.remove("open");
  history.replaceState(null, "", "/");
}
function command(cmd) {
  if (!cmd) return null;
  return h("button", { class: "cmd", title: explainArgs(cmd) ? "show what it explains" : "a command to run", onclick: () => openExplain(cmd) }, h("code", {}, cmd));
}
const explainLink = (cmd, text) => h("a", { onclick: () => openExplain(cmd), title: cmd }, text);

function items(title, list) {
  return h("section", {}, h("h2", {}, title, h("span", { class: "none" }, String(list.length))),
    list.length === 0 ? h("div", { class: "none" }, "nothing") :
    h("ul", { class: "items" }, list.map((it) => h("li", { class: "s" + it.state },
      h("span", { class: "badge" }, it.state_name), h("span", { class: "text" }, it.text), h("span", { class: "rule" }, it.rule), command(it.explain)))));
}

// tile is a count of things by state, the ones not fine named below with a link to their explain.
function tile(title, segments, bad, learnLink) {
  const total = segments.reduce((sum, x) => sum + x.n, 0), open = expanded.has(title), shown = open ? bad : bad.slice(0, 6);
  return h("section", { class: "tile" }, h("h2", {}, title, learnLink),
    h("div", { class: "total" }, total),
    total ? h("div", { class: "bar" }, segments.filter((x) => x.n > 0).map((x) => h("span", { class: x.cls, style: "flex:" + x.n, title: x.n + " " + x.label }))) : null,
    h("div", { class: "legend" }, segments.filter((x) => x.n > 0).map((x) => h("span", { class: x.cls }, h("i"), x.n + " " + x.label))),
    bad.length ? h("ul", { class: "bad" }, shown.map((b) => h("li", { class: b.cls }, explainLink(b.cmd, b.text))),
      bad.length > 6 ? h("li", {}, h("button", { class: "more", onclick: () => { open ? expanded.delete(title) : expanded.add(title); render(doc); } },
        open ? "show fewer" : "and " + (bad.length - 6) + " more")) : null) : null);
}
function count(list, classify) {
  const segs = new Map();
  for (const x of list) { const [cls, label] = classify(x); const k = cls + label; if (!segs.has(k)) segs.set(k, { cls, label, n: 0 }); segs.get(k).n++; }
  return [...segs.values()].sort((a, b) => a.cls.localeCompare(b.cls));
}

// groupState names a metadata group's state: halted, without a majority of its voters up, short a voter, or healthy.
function groupState(g) {
  if (g.halted > 0) return ["s4", "halted"];
  if (g.health >= 3 && 2 * g.up <= g.voters.length) return ["s3", "no majority"];
  if (g.health >= 3) return ["s3", "unavailable"];
  if (g.health > 0) return ["s" + g.health, "short a voter"];
  return ["s0", "healthy"];
}

function tiles(st) {
  const reach = (n) => n.answered ? ["s3", "answer unreadable"] : !n.read ? ["s3", "can't reach"] : null;
  const nodes = st.nodes.filter((n) => n.node !== 0);
  const nodeBad = nodes.filter((n) => n.mark && n.mark !== "up" || !n.read || n.out_of_service).map((n) => ({
    cls: n.mark === "down" ? "s3" : "s1", cmd: "rock-solid explain node " + nodeName(n.node),
    text: nodeName(n.node) + ": " + [n.mark && n.mark !== "up" ? n.mark + " in the cluster map" : "", n.out_of_service ? "out of service" : "", reach(n) ? reach(n)[1] : ""].filter(Boolean).join(", ") }));
  const diskState = (d) => d.mark !== "up" ? ["s3", d.mark] : d.failing ? ["s2", "failing"] : d.drain ? ["s1", "draining"] : d.maintenance ? ["s1", "maintenance"] : ["s0", "up"];
  const pgState = (p) => p.health === 3 ? ["s3", "unavailable"] : !p.known ? ["s5", "unknown"] : p.health === 2 ? ["s2", "at risk"] : p.health === 1 ? ["s1", "short"] : ["s0", "all copies"];
  const mountState = (m) => m.state === "working" ? ["s0", "working"] : m.state === "cut off" ? ["s3", "cut off"] : m.state === "can't reach" ? ["s5", "can't reach"] : ["s1", m.state];
  const pgs = [5, 4, 3, 2, 1, 0].flatMap((worst) => st.pgs.filter((p) => p.health === worst && pgState(p)[0] !== "s0"));
  return h("div", { class: "tiles" },
    tile("Nodes", count(nodes, (n) => reach(n) || (n.mark === "down" ? ["s3", "down"] : ["s0", "read"])), nodeBad, learn("03b-leases-failure-detection-and-fencing.md", "4-failure-detection", "failure detection")),
    tile("Disks", count(st.disks, diskState), st.disks.filter((d) => diskState(d)[0] !== "s0").map((d) => ({ cls: diskState(d)[0], cmd: "rock-solid explain disk " + d.disk,
      text: "disk " + d.disk + " on " + nodeName(d.node) + ": " + diskState(d)[1] + (d.cause ? " (" + d.cause + ")" : "") }))),
    tile("Placement groups", count(st.pgs, pgState), pgs.map((p) => ({ cls: pgState(p)[0], cmd: "rock-solid explain pg " + p.pool + "." + p.pg,
      text: "PG " + p.pool + "." + p.pg + ": " + (p.known ? p.clean + " of " + p.replicas + " clean" : "copies unknown") + (p.recovering ? ", recovering" : "") })),
      learn("02-chunks-and-placement.md", "placement-groups-hash-chunks-into-buckets", "placement groups")),
    tile("Metadata groups", count(st.groups, groupState), st.groups.filter((g) => groupState(g)[0] !== "s0").map((g) => ({ cls: groupState(g)[0], cmd: "rock-solid explain group " + g.group,
      text: (g.control_plane ? "control plane" : "group " + g.group) + ": " + groupState(g)[1] + ", " + g.up + " of " + g.voters.length + " voters up" })),
      learn("08-the-metastore.md", "multi-raft-many-small-groups", "metadata groups")),
    tile("Mounts", count(st.mounts, mountState), st.mounts.filter((m) => m.state !== "working").map((m) => ({ cls: mountState(m)[0], cmd: "rock-solid explain mount " + (m.name || m.path),
      text: (m.pod || m.name || m.path) + " on " + nodeName(m.node) + ": " + m.state + (m.why ? " (" + m.why + ")" : "") })), learn("03b-leases-failure-detection-and-fencing.md", "6-fencing-client-sessions", "fencing client sessions")));
}

// fullest is a pool's fullest disk and its fill, the share of its size its live blocks take, null when no disk reports one.
function fullest(st, pool) {
  const pl = st.pools.find((pl) => pl.pool === pool);
  let best = null;
  for (const pd of pl ? pl.disks : []) {
    const d = st.disks.find((d) => d.disk === pd.disk);
    if (d && d.blocks > 0 && (!best || d.fill_blocks / d.blocks > best.fill)) best = { disk: d.disk, fill: d.fill_blocks / d.blocks };
  }
  return best;
}

function capacity(st) {
  if (!st.capacity.length) return null;
  return h("section", { class: "cap" }, h("h2", {}, "Capacity", learn("05-the-cleaner-and-free-space.md", "why-it-explodes-near-full", "why a full disk slows down")),
    h("div", { class: "tiles" }, st.capacity.map((c) => {
      const used = c.usable_bytes ? Math.min(100, 100 * c.stored_bytes / c.usable_bytes) : 0, full = fullest(st, c.pool);
      const overhead = c.usable_bytes ? c.raw_bytes * c.write_limit_percent / 100 / c.usable_bytes : 0;
      if (!c.raw_bytes) return h("div", { class: "card" }, h("b", {}, "Pool " + c.pool),
        h("div", { class: "row" }, h("span", {}, "stored " + bytes(c.stored_bytes)), h("span", {}, "free " + bytes(c.free_bytes))),
        h("div", { class: "why" }, "Capacity unknown: the pool reports no raw size, so neither its usable size nor whether it fits after losing the largest node can be told."));
      return h("div", { class: "card" }, h("b", {}, "Pool " + c.pool),
        h("div", { class: "capline" }, h("div", { class: "capbar", title: pct(used) + " of usable stored" }, h("span", { style: "width:" + used + "%" })), h("b", {}, pct(used))),
        h("div", { class: "row" }, h("span", {}, "stored " + bytes(c.stored_bytes) + " of " + bytes(c.usable_bytes) + " usable"), h("span", {}, "free " + bytes(c.free_bytes))),
        h("div", { class: "why" }, "Usable is the " + bytes(c.raw_bytes) + " raw up to the " + c.write_limit_percent + "% write limit, divided by " + overhead.toFixed(1) +
          " for the pool's copies or erasure-code parity, as far as its failure domains balance."),
        h("div", { class: "why" }, "A disk takes new data until it is " + c.write_limit_percent + "% full; the pool reads near full from " + c.near_full_percent + "%" +
          (full ? ". Fullest disk now: disk " + full.disk + " at " + pct(100 * full.fill) + "." : ".")),
        h("div", { class: "row " + (c.fits_after_losing_largest ? "s0" : "s1") }, h("span", { class: "fg" }, c.fits_after_losing_largest ? "fits after losing the largest node" : "does not fit after losing the largest node")));
    })));
}

function recovery(st) {
  const rs = st.rebuilds;
  return h("section", {}, h("h2", {}, "Recovery", h("span", { class: "none" }, String(rs.length)), learn("07-pools-and-redundancy.md", "recovery-and-rebuild-per-placement-group", "recovery and rebuild")),
    rs.length === 0 ? h("div", { class: "none" }, "no rebuild running") :
    h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["PG", "reads from", "fills", "size", "takes"].map((t) => h("th", {}, t))),
      rs.map((r) => h("tr", {}, h("td", {}, explainLink("rock-solid explain pg " + r.pool + "." + r.pg, r.pool + "." + r.pg)),
        h("td", {}, explainLink("rock-solid explain disk " + r.source_disk, "disk " + r.source_disk)),
        h("td", {}, (r.destination_disks || []).map((id) => "disk " + id).join(", ")), h("td", {}, bytes(r.estimated_bytes)),
        h("td", {}, r.estimate || h("span", { class: "none" }, "no rate measured yet")))))));
}

function mapSource(cm) {
  switch (cm.from) {
    case "leader": return "the leading voter " + nodeName(cm.node) + "'s, applied index " + cm.applied + ", table " + cm.table_epoch;
    case "voter": return nodeName(cm.node) + "'s view, no leader: the highest applied index read, " + cm.applied + ", table " + cm.table_epoch;
    case "table": return nodeName(cm.node) + "'s table " + cm.table_epoch + ", the newest read: no sessions or groups";
  }
  return "none read";
}

// clusterMap sets each node's cluster map record beside what this UI read from the node itself.
function clusterMap(st) {
  const disks = (n) => st.disks.filter((d) => d.node === n.node);
  const report = (n) => n.answered ? h("span", { class: "s3 fg" }, "answer unreadable: " + n.error) :
    !n.read ? h("span", { class: "s3 fg" }, "can't reach" + (n.error ? ": " + n.error : "") + " (loop port " + (n.loop_port ? "open" : "closed") + ", admin port " + (n.admin_port ? "open" : "closed") + ")") :
    "read" + (n.release ? ", release " + n.release + (n.build ? " (" + n.build + ")" : "") : ", release unknown");
  return h("section", {}, h("h2", {}, "Cluster map beside node reports"),
    h("div", { class: "none", style: "margin-bottom:8px" }, "cluster map: " + mapSource(st.cluster_map) + (st.format_level ? " · format level " + st.format_level : "") + (st.upgrade_in_progress ? " · upgrade in progress" : "")),
    h("div", { class: "scroll" }, h("table", {}, h("tr", {}, h("th", {}, "node"), h("th", {}, "roles"), h("th", { class: "split" }, "cluster map"), h("th", {}, "its disks there"), h("th", { class: "split" }, "its own report"), h("th", {}, "Kubernetes")),
      st.nodes.map((n) => h("tr", {},
        h("td", {}, n.node ? explainLink("rock-solid explain node " + nodeName(n.node), nodeName(n.node)) : n.addr),
        h("td", {}, (n.roles || []).join(", ")),
        h("td", { class: "split" + (n.mark === "down" ? " s3" : "") }, h("span", { class: n.mark === "down" ? "fg" : "" }, (n.mark || "no mark") + (n.out_of_service ? ", out of service" : ""))),
        h("td", {}, disks(n).map((d, i) => [i ? ", " : "", explainLink("rock-solid explain disk " + d.disk, "disk " + d.disk + " " + d.mark + (d.drain ? " draining" : ""))])),
        h("td", { class: "split" }, report(n)),
        h("td", {}, n.kubernetes))))));
}

function render(st) {
  const read = st.nodes.filter((n) => n.read).length, known = st.nodes.filter((n) => n.node !== 0).length;
  document.getElementById("meta").textContent = st.cluster + " · read at " + st.at + " · read " + read + " of " + known + " nodes" + (ACTIONS ? "" : " · actions off");
  document.title = st.state_name + " · " + st.cluster + " · rock-solid";
  const viol = st.violations.length ? h("section", { class: "s4" }, h("h2", {}, "Safety check failed"),
    h("ul", { class: "items" }, st.violations.map((v) => h("li", {}, h("span", { class: "rule" }, v.check), h("span", { class: "text" }, v.text))))) : null;
  document.getElementById("main").replaceChildren(...[
    h("section", { class: "headline s" + st.state }, h("div", { class: "state" }, st.state_name),
      h("div", { class: "summary" }, st.summary),
      st.action ? h("div", { class: "next" }, h("b", {}, "Next:"), command(st.action), st.rule ? h("span", { class: "rule" }, st.rule) : null) : null),
    viol,
    h("div", { class: "cols" }, items("Now", st.now), items("Coming up", st.coming_up)),
    tiles(st), capacity(st), recovery(st), clusterMap(st)].filter(Boolean));
}

async function poll() {
  try {
    const res = await fetch("/api/status");
    if (res.ok) { doc = await res.json(); lastGood = Date.now(); render(doc); if (drawerCmd) showExplain(); }
    else if (!doc) document.getElementById("meta").textContent = await res.text();
  } catch (e) { /* shown below as a stale read */ }
  const el = document.getElementById("poll"), age = (Date.now() - lastGood) / 1000;
  el.className = lastGood && age > 6 ? "stale" : "";
  el.textContent = !lastGood ? "" : age > 6 ? "no answer from rock-solid ui for " + Math.round(age) + " s: the page shows an old read" : "updates every 2 s";
}
document.getElementById("drawer-close").onclick = closeExplain;
document.addEventListener("keydown", (e) => { if (e.key === "Escape") closeExplain(); });
if (location.hash.length > 1) openExplain(decodeURIComponent(location.hash.slice(1)));
poll();
setInterval(poll, 2000);

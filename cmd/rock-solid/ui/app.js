"use strict";
// Each document field is read as var.field off a variable named for its type, which
// TestPageReadsDocumentFields checks against the json tags of internal/ops: st Status, n NodeStatus,
// d DiskStatus, p PGStatus, g GroupStatus, m MountStatus, c Capacity, pio PoolIO, r Rebuild, it Item, v Violation,
// cm MapSource, pl PoolState, pd PoolDisk; of explain's document x ExplainDoc, pm PGMember, src Source,
// pn PGName, wd WaitedDisk, gr GroupReplica, vo Voter, vc VoterChange, lc LeaderChange, hl DiskHealth, lf LogFill,
// sg Segments and au AuditRecord; of the timeline's document tl Timeline, ev TimelineEvent, inc Incident
// and rr RecorderReach. The test refuses ?., a document variable indexed with [ or destructured,
// var.field.field, which it could not check, and explain's lines, the command line's text.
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
const mountNode = (m) => m.node >= 1 << 24 && m.kube_node ? m.kube_node : mountNode(m);
const learn = (post, anchor, text) => h("a", { class: "learn", href: LEARN + "blogs/" + post + "#" + anchor, target: "_blank", rel: "noreferrer" }, "Learn: " + text);
const bytes = (b) => { const u = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"]; let i = 0; while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; } return (i ? b.toFixed(1) : b) + " " + u[i]; };
const plural = (k, what) => k + " " + what + (k === 1 ? "" : "s");
const pct = (f) => (f < 10 ? f.toFixed(1) : Math.round(f)) + "%";
// stampBefore is the time us microseconds before at, a read's "2006-01-02 15:04:05 UTC" stamp, in that form.
const stampBefore = (at, us) => new Date(Date.parse(at.replace(" UTC", "Z").replace(" ", "T")) - us / 1000).toISOString().slice(0, 19).replace("T", " ") + " UTC";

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
  const a = explainArgs(cmd);
  if (a && SCREENS.includes(a.kind)) { closeExplain(); location.hash = a.kind + "/" + encodeURIComponent(a.name); return; }
  drawerCmd = cmd;
  document.getElementById("drawer-cmd").textContent = cmd;
  document.getElementById("drawer-text").textContent = "";
  document.getElementById("drawer").classList.add("open");
  if (!screen) history.replaceState(null, "", "/#" + encodeURIComponent(cmd));
  showExplain();
}
function closeExplain() {
  drawerCmd = "";
  document.getElementById("drawer").classList.remove("open");
  if (!screen && location.hash) history.replaceState(null, "", "/");
}
function command(cmd) {
  if (!cmd) return null;
  return h("button", { class: "cmd", title: explainArgs(cmd) ? "show what it explains" : "a command to run", onclick: () => openExplain(cmd) }, h("code", {}, cmd));
}
const explainLink = (cmd, text) => h("a", { onclick: () => openExplain(cmd), title: cmd }, text);

// items lists list's items, each with its action and the command that explains it, unless that
// is self, the screen showing them.
function items(title, list, self) {
  return h("section", {}, h("h2", {}, title, h("span", { class: "none" }, String(list.length))),
    list.length === 0 ? h("div", { class: "none" }, "nothing") :
    h("ul", { class: "items" }, list.map((it) => h("li", { class: "s" + it.state },
      h("span", { class: "badge" }, it.state_name), h("span", { class: "text" }, it.text, it.action ? h("div", { class: "none" }, "→ " + it.action) : null),
      h("span", { class: "rule" }, it.rule), command(it.explain !== self ? it.explain : null)))));
}

// tile is a count of things by state, the ones not fine named below with a link to their explain.
function tile(title, segments, bad, learnLink, href) {
  const total = segments.reduce((sum, seg) => sum + seg.n, 0), open = expanded.has(title), shown = open ? bad : bad.slice(0, 6);
  return h("section", { class: "tile" }, h("h2", {}, href ? h("a", { href }, title) : title, learnLink),
    h("div", { class: "total" }, total),
    total ? h("div", { class: "bar" }, segments.filter((seg) => seg.n > 0).map((seg) => h("span", { class: seg.cls, style: "flex:" + seg.n, title: seg.n + " " + seg.label }))) : null,
    h("div", { class: "legend" }, segments.filter((seg) => seg.n > 0).map((seg) => h("span", { class: seg.cls }, h("i"), seg.n + " " + seg.label))),
    bad.length ? h("ul", { class: "bad" }, shown.map((b) => h("li", { class: b.cls }, explainLink(b.cmd, b.text))),
      bad.length > 6 ? h("li", {}, h("button", { class: "more", onclick: () => { open ? expanded.delete(title) : expanded.add(title); render(doc); } },
        open ? "show fewer" : "and " + (bad.length - 6) + " more")) : null) : null);
}
function count(list, classify) {
  const segs = new Map();
  for (const x of list) { const [cls, label] = classify(x); const k = cls + label; if (!segs.has(k)) segs.set(k, { cls, label, n: 0 }); segs.get(k).n++; }
  return [...segs.values()].sort((a, b) => a.cls.localeCompare(b.cls));
}

// diskState is a disk's verdict; a healthy one its node did not report shows grey, as nothing says it is healthy but the leader.
const diskState = (d) => !d.state && d.not_reported_by_its_node ? ["s5", "healthy as far as reported"] : ["s" + d.state, d.state_name];
const pgState = (p) => p.health === 3 ? ["s3", "unavailable"] : !p.known ? ["s5", "unknown"] : p.health === 2 ? ["s2", "at risk"] : p.health === 1 ? ["s1", "short"] : ["s0", "all copies"];

// groupState names a metadata group's state: halted, without a majority of its voters up, short a voter, or healthy.
function groupState(g) {
  if (g.halted > 0) return ["s4", "halted"];
  if (g.no_majority) return ["s3", "no majority"];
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
  const mountState = (m) => ["s" + m.health, m.state];
  const pgs = [5, 4, 3, 2, 1, 0].flatMap((worst) => st.pgs.filter((p) => p.health === worst && pgState(p)[0] !== "s0"));
  return h("div", { class: "tiles" },
    tile("Nodes", count(nodes, (n) => reach(n) || (n.mark === "down" ? ["s3", "down"] : ["s0", "read"])), nodeBad, learn("03b-leases-failure-detection-and-fencing.md", "4-failure-detection", "failure detection"), "#nodes"),
    tile("Disks", count(st.disks, diskState), st.disks.filter((d) => diskState(d)[0] !== "s0").map((d) => ({ cls: diskState(d)[0], cmd: "rock-solid explain disk " + d.disk,
      text: "disk " + d.disk + " on " + nodeName(d.node) + ": " + d.concerns.join("; ") + (d.cause ? " (" + d.cause + ")" : "") })), null, "#nodes"),
    tile("Placement groups", count(st.pgs, pgState), pgs.map((p) => ({ cls: pgState(p)[0], cmd: "rock-solid explain pg " + p.pool + "." + p.pg,
      text: "PG " + p.pool + "." + p.pg + ": " + (p.known ? p.clean + " of " + p.replicas + " clean" : "copies unknown") + (p.recovering ? ", recovering" : "") })),
      learn("02-chunks-and-placement.md", "placement-groups-hash-chunks-into-buckets", "placement groups")),
    tile("Metadata groups", count(st.groups, groupState), st.groups.filter((g) => groupState(g)[0] !== "s0").map((g) => ({ cls: groupState(g)[0], cmd: "rock-solid explain group " + g.group,
      text: (g.control_plane ? "control plane" : "group " + g.group) + ": " + groupState(g)[1] + ", " + g.up + " of " + g.voters.length + " voters up" })),
      learn("08-the-metastore.md", "multi-raft-many-small-groups", "metadata groups"), "#groups"),
    tile("Mounts", count(st.mounts, mountState), st.mounts.filter((m) => m.health > 0).map((m) => ({ cls: mountState(m)[0], cmd: "rock-solid explain mount " + (m.pod || m.volume),
      text: (m.pod || m.name || m.path) + " on " + mountNode(m) + ": " + m.state + (m.why ? " (" + m.why + ")" : "") })), learn("03b-leases-failure-detection-and-fencing.md", "6-fencing-client-sessions", "fencing client sessions"), "#volumes"),
    tile("Volumes", count(st.volumes, (vl) => ["s" + vl.state, vl.state_name]), st.volumes.filter((vl) => vl.state > 0).map((vl) => ({ cls: "s" + vl.state, cmd: vl.mounts ? "rock-solid explain volume " + (vl.claim || vl.volume) : vl.pool ? "rock-solid explain pool " + vl.pool : "rock-solid status",
      text: (vl.claim || "volume " + vl.volume) + ": " + vl.concerns.join("; ") })), null, "#volumes"));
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

// poolIO is each pool's latency beside its throughput: the slowest acknowledgement p99 a primary
// reports of its disks, and what its disks read and wrote, copies included.
function poolIO(st) {
  if (!st.pool_io.length) return null;
  return h("section", {}, h("h2", {}, "Latency and throughput"),
    h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["pool", "slowest disk's ack p99", "read", "written"].map((t) => h("th", {}, t))),
      st.pool_io.map((pio) => h("tr", {}, h("td", {}, "Pool " + pio.pool),
        h("td", {}, pio.member_ack_p99_us ? ms(pio.member_ack_p99_us) : h("span", { class: "none" }, "none reported")),
        h("td", {}, bytes(pio.read_bytes_per_s) + "/s"), h("td", {}, bytes(pio.written_bytes_per_s) + "/s"))))),
    h("div", { class: "none" }, "Over the last minute, on the pool's disks: a write counts once per copy, and a disk shared by pools counts in each."));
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
        h("td", {}, disks(n).map((d, i) => [i ? ", " : "", explainLink("rock-solid explain disk " + d.disk, "disk " + d.disk + " " + d.mark + (d.drain || d.class_drain ? " draining" : ""))])),
        h("td", { class: "split" }, report(n)),
        h("td", {}, n.kubernetes))))));
}

// SCREENS are the explain kinds with a screen of their own; screen is the one shown, null for the
// overview, and xdoc the newest explain document read for it.
const SCREENS = ["pg", "disk", "group"];
let screen = null, xdoc = null;

function route() {
  const hash = decodeURIComponent(location.hash.slice(1));
  const [kind, name] = hash.split("/");
  if (hash.startsWith("rock-solid ")) { screen = null; openExplain(hash); }
  else if (kind === "timeline") screen = { kind, window: WINDOWS.includes(name) ? name : "24h" };
  else screen = kind === "groups" || kind === "nodes" || kind === "volumes" ? { kind } : SCREENS.includes(kind) && name ? { kind, name } : null;
  if (!screen || xdoc && (xdoc.kind !== screen.kind || xdoc.name !== screen.name)) xdoc = null;
  window.scrollTo(0, 0);
  poll();
}

const back = () => h("a", { class: "back", href: "#" }, "← Overview");
const screenLink = (kind, name, text) => h("a", { href: "#" + kind + "/" + encodeURIComponent(name) }, text);
// fact is a number or verdict with what it means.
const fact = (label, value, meaning) => h("div", { class: "fact" }, h("span", { class: "label" }, label), h("b", {}, value), h("span", { class: "meaning" }, meaning));
const facts = (...rows) => h("div", { class: "facts" }, rows);
function itemsOf(x) {
  const self = "rock-solid explain " + x.kind + " " + x.name;
  return h("div", { class: "cols" }, items("Now", x.now || [], self), items("What happens next", x.coming_up || [], self));
}
function title(cls, text, stateText, learnLink, why) {
  return h("section", { class: "headline " + cls }, back(), h("div", { class: "state" }, text), h("div", { class: "summary" }, stateText),
    why && why.length ? h("ul", { class: "plain why" }, why.map((w) => h("li", {}, w))) : null, learnLink);
}

// pgScreen is `explain pg`'s document: what it serves, each copy, what it waits on and what comes next.
function pgScreen(x) {
  const p = x.pg;
  if (!p) return [title("s5", "PG " + x.name, "no PG " + x.name + " in the cluster map")];
  const [cls, state] = pgState(p);
  const data = (pm) => !p.known ? ["s5", "unknown", "no active primary's report says what it holds"]
    : pm.mark !== "up" ? ["s3", "not serving", "its disk is " + pm.mark + "; it counts again once it is up and recovery has filled what it missed"]
    : pm.short && pm.lacking ? ["s1", "behind by " + pm.lacking + (pm.lacking === 1 ? " chunk" : " chunks"), "it lacks " + pm.lacking + (pm.lacking === 1 ? " chunk copy" : " chunk copies") + ", which recovery writes to it"]
    : pm.short ? ["s1", "behind", "it lacks copies of some chunks, which recovery writes to it"]
    : ["s0", "up to date", "it holds every chunk's newest version"];
  const source = (disk) => (x.sources || []).find((src) => src.disk === disk);
  const copies = h("section", {}, h("h2", {}, "Copies", h("span", { class: "none" }, p.known ? p.clean + " of " + p.replicas + " clean" : "unknown")),
    h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["disk", "node", "role", "data", "recovery source"].map((t) => h("th", {}, t))),
      p.members.map((pm) => {
        const [dcls, dtext, dwhy] = data(pm), src = source(pm.disk);
        return h("tr", {}, h("td", {}, screenLink("disk", pm.disk, "disk " + pm.disk)), h("td", {}, explainLink("rock-solid explain node " + nodeName(pm.node), nodeName(pm.node))),
          h("td", {}, pm.disk === x.acting_primary_disk ? "primary" : pm.leaving ? "leaving" : "copy", h("div", { class: "none" }, pm.mark)),
          h("td", { class: dcls }, h("b", { class: "fg" }, dtext), h("div", { class: "none" }, dwhy)),
          h("td", {}, src ? [h("b", {}, src.verdict), h("div", { class: "none" }, src.why)] : ""));
      }))),
    p.lacking ? h("p", {}, "Between them the members lack " + p.lacking + " chunk copies" + (p.recovering ? ", which recovery is writing now." : ".")) : null,
    p.unfound ? h("p", { class: "s3 fg" }, p.unfound + " chunks are unfound: no up member holds them.") : null);
  const waits = (x.peering_waited_disks || []).map((wd) => h("li", {}, screenLink("disk", wd.disk, "disk " + wd.disk), " on " + (wd.node ? nodeName(wd.node) : "a node not read"),
    wd.log_full ? h("span", { class: "s3 fg" }, ": its log is full with " + wd.persisting_missing_lists + " missing lists to persist, so it answers no peering request until room frees") : ": has not answered"));
  const noAddr = x.primary_has_no_address_for || [];
  const serves = h("section", {}, h("h2", {}, "Serves"), x.mounts && x.mounts.length ? h("ul", { class: "plain" }, x.mounts.map((m) =>
    h("li", {}, explainLink("rock-solid explain mount " + (m.pod || m.volume), m.pod || m.name || "volume " + m.volume), " — volume " + (m.name || m.volume) + " on " + mountNode(m) + ", " + m.state)))
    : h("div", { class: "none" }, "No mount names pool " + p.pool + ": its volumes are not mounted, or their nodes run a release before mounts name their pool. Every volume of pool " + p.pool + " keeps some of its chunks here."));
  return [title(cls, "PG " + p.pool + "." + p.pg, state + ": " + (p.known ? p.clean + " of " + p.replicas + " copies clean" : "copies unknown") + ", " + p.state + (p.recovering ? ", recovering" : ""),
      learn("02-chunks-and-placement.md", "placement-groups-hash-chunks-into-buckets", "placement groups")),
    itemsOf(x), serves, copies,
    waits.length ? h("section", {}, h("h2", {}, "Peering waits on"), h("ul", { class: "plain" }, waits), h("div", { class: "none" }, "The primary asked " + p.peering_asked + " times" + (p.peering_persist ? "; they owe it their persisted missing lists." : "; they owe it an answer."))) : null,
    noAddr.length ? h("section", { class: "s3" }, h("h2", {}, "Unreachable members"), h("p", {}, "The primary's node has no address for " + noAddr.map(nodeName).join(", ") + " in its -peers, so it cannot reach their copies.")) : null,
    h("details", { class: "raw" }, h("summary", {}, "Raw numbers"), facts(
      fact("interval", p.interval, "the version of its member list, raised at each change"),
      fact("replicas", p.replicas, "copies it keeps of each chunk"),
      fact("min_live", p.min_live, "members that must be up for it to take writes"),
      fact("up", p.up, "members up now"),
      fact("clean", p.clean, "clean copies of its worst chunk"),
      fact("lacking", p.lacking, "chunk copies its members lack"),
      fact("unfound", p.unfound, "chunks no up member holds"),
      fact("from", p.from || "none", "whose report these numbers are"),
      fact("peering_asked", p.peering_asked, "times its peering primary asked the members it waits on")))];
}

// diskScreen is `explain disk`'s document: its health, what its loss costs, its space, wear and drain.
function diskScreen(x) {
  const d = (x.disks || [])[0];
  if (!d) return [title("s5", "disk " + x.name, x.retired ? "retired: the record holds it gone" : "no disk " + x.name + " in the disk record"), x.retired ? h("section", {}, command("rock-solid explain disk " + x.name)) : null];
  const [cls, state] = diskState(d), hl = d.health, lf = d.log_fill, sg = d.segments;
  const share = (b) => d.blocks ? pct(100 * b / d.blocks) : "unknown";
  const health = facts(
    fact("cluster map", d.mark, d.mark === "up" ? "it serves its PGs" : "the leader holds it " + d.mark + (x.cause ? ": " + x.cause : "")),
    x.rejoin ? fact("rejoins", x.rejoin, "what its return to the cluster map waits on") : null,
    d.failing ? fact("failing", "yes", d.failing) : null,
    d.error ? fact("store", "stopped", d.error) : null,
    d.drain || d.class_drain ? fact("drain", "under way", d.class_drain || "its PG members are moving to other disks") : null,
    d.maintenance ? fact("maintenance", "on", "an operator's mark: no refill while it lasts") : null,
    fact("flaps", d.flaps, "times it was marked within flap_window; many mean an unstable disk or link"));
  const pgsOf = (list) => list.map((pn, i) => [i ? ", " : "", screenLink("pg", pn.pool + "." + pn.pg, pn.pool + "." + pn.pg)]);
  const only = x.pgs_of_one_copy_pools || [], unknown = x.pgs_copies_unknown || [], pgs = x.pgs || [], down = d.mark === "down";
  const one = (x.pgs_left_one_copy_if_lost || []).filter((pn) => !only.some((o) => o.pool === pn.pool && o.pg === pn.pg));
  const every = only.length && only.length === pgs.length && !one.length && !unknown.length;
  const rebuild = (x.coming_up || []).find((it) => it.rule === "rebuild_pending");
  const lost = h("section", {}, h("h2", {}, down ? "While it is down" : "If it fails"),
    down && pgs.length ? h("p", {}, "Its copies are unavailable, so " + (pgs.length === 1 ? "the PG with a member here is" : "the " + pgs.length + " PGs with a member here are each") + " short a copy" + (rebuild ? "; " + rebuild.text + "." : ".")) : null,
    every ? h("p", {}, h("b", {}, "Every PG it holds (one copy)"), down ? ": their only copy is here." : " goes with it if it fails: its pool keeps one copy.")
      : only.length ? h("p", {}, h("b", {}, plural(only.length, "PG") + " of one-copy pools" + (down ? ", their only copy here: " : ", lost with it: ")), pgsOf(only)) : null,
    one.length ? h("p", {}, h("b", {}, plural(one.length, "PG") + (down ? " at one clean copy or none: " : " left with one clean copy or none if it fails: ")), pgsOf(one)) : null,
    unknown.length ? h("p", {}, h("b", {}, "Copies not known for " + plural(unknown.length, "PG") + ": "), pgsOf(unknown), ", as no active primary's report gives them.") : null,
    !down && !one.length && !only.length && !unknown.length ? h("p", {}, "Every PG it holds keeps two clean copies or more.") : null,
    h("div", { class: "none" }, pgs.length ? [plural(pgs.length, "PG") + " with a member here: ", pgsOf(pgs)] : "No PG has a member here."));
  const tenths = sg.used_by_live_tenth, most = Math.max(1, ...tenths);
  const unread = d.not_reported_by_its_node ? h("div", { class: "none" }, "Not reported: its node was not read, or its report does not name it, so nothing says how full it is.")
    : d.blocks ? null : h("div", { class: "none" }, "Its node reports no size for it yet.");
  const space = h("section", {}, h("h2", {}, "Space", learn("04-one-log-per-disk.md", "the-layout-superblock-segments-records", "blocks and segments")), unread || [
    facts(
      fact("fill", share(d.fill_blocks), d.fill_blocks + " of its " + d.blocks + " blocks hold live data"),
      lf.limit_blocks ? fact("write limit", share(lf.limit_blocks), "it refuses writes that add data once its live blocks and grants reach " + lf.limit_blocks + " blocks") : null,
      lf.used_blocks ? fact("segments in use", share(lf.used_blocks), "the blocks its used segments take, live data and garbage the cleaner has not freed yet") : null),
    sg.used + sg.free ? [facts(
      fact("free segments", sg.free, "empty segments, the reserve among them, ready for new writes"),
      fact("used segments", sg.used, "segments holding records, live or not"),
      sg.quarantined ? fact("quarantined", sg.quarantined, "segments set aside after a read error; never written again") : null,
      fact("chunk-slot segments", sg.slot, "segments holding whole chunks written at once"),
      sg.slots_per_segment ? fact("chunk slots in use", sg.slots_in_use + " of " + sg.slot * sg.slots_per_segment, sg.slots_releasing + " of them emptied and not given back yet, most waiting for the replay floor to pass the write that emptied them") : null,
      ...(sg.streams || []).filter((sm) => sm.stream).map((sm) => fact(sm.stream + " stream", sm.used + " segments", sm.live_blocks + " live blocks" +
        (sm.stream === "meta" ? ": index runs, the MetaStore's among them, and manifests" : sm.stream === "hot" ? ", " + sg.raft_blob_blocks + " of MetaStore Raft blobs among the chunk streams'" : "")))),
      h("div", { class: "hist", title: "used segments by live share" }, tenths.map((c, i) => h("div", { class: "col", title: c + " used segments " + i * 10 + "–" + (i + 1) * 10 + "% live" },
        h("span", { style: "height:" + Math.round(100 * c / most) + "%" }), h("small", {}, i * 10 + "%")))),
      h("div", { class: "none" }, "Used segments by the share of their blocks still live. The cleaner frees the emptiest first, so segments to the left cost little to clean.")]
      : h("div", { class: "none" }, "Segment counts not reported: its node runs a release before them.")]);
  const wear = h("section", {}, h("h2", {}, "Wear", learn("05-the-cleaner-and-free-space.md", "write-amplification-from-scratch", "write amplification")),
    facts(
      x.write_amplification ? fact("write amplification", x.write_amplification.toFixed(1) + " · " + x.write_amplification_verdict,
        "blocks written per block of data since its store opened, " + x.write_amplification_why)
        : d.not_reported_by_its_node ? fact("write amplification", "not reported", "its node was not read, or its report does not name it") : fact("write amplification", "not measured", "its log has written no data since its store opened, or its node runs a release before the counters"),
      d.not_reported_by_its_node ? fact("SMART", "not reported", "its node was not read, or its report does not name it") : hl.smart_error ? fact("SMART", "unread", hl.smart_error) :
        fact("endurance used", hl.wear_percent + "%", "of the drive's rated endurance, as it reports it"),
      !d.not_reported_by_its_node && !hl.smart_error && hl.temperature_kelvin ? fact("temperature", (hl.temperature_kelvin - 273) + " °C",
        d.over_temperature ? "outside the drive's thresholds, by its own warning: check its cooling" : "within the drive's thresholds") : null,
      !d.not_reported_by_its_node && !hl.smart_error ? fact("written last day", bytes(hl.written_last_day_bytes), "what the drive took in the last day; amplification multiplies the data written into this") : null,
      hl.media_errors ? fact("media errors", hl.media_errors, hl.media_errors_last_day + " of them in the last day") : null));
  const remove = command("rock-solid disk remove " + d.disk), drainIt = command("rock-solid disk drain " + d.disk);
  const drain = h("section", {}, h("h2", {}, "Drain"),
    d.class_drain ? [h("p", {}, "It drains on its own, as " + d.class_drain + ". Once no PG has a member here, remove it."), remove]
      : !pgs.length && d.drain ? [h("p", {}, "Drained: no PG has a member here. Remove it."), remove]
      : !pgs.length ? [h("p", {}, "No PG has a member here. If no pool takes its class, remove it as it is; otherwise drain it first, so that nothing is placed here again."), remove, drainIt]
      : [h("p", {}, down ? "Draining moves every PG member off this disk before you remove it; while it is down, each move rebuilds from the PG's other copies."
        : "Draining moves every PG member off this disk before you remove it; its copies stay readable until each move is done."), drainIt]);
  return [title(cls, "disk " + d.disk, state + " · " + d.mark + " on " + nodeName(d.node) + (d.path ? " · " + d.path : ""), null, d.concerns), itemsOf(x),
    h("section", {}, h("h2", {}, "Health"), health), lost, space, wear, drain];
}

// groupRank orders metadata groups worst first: halted, then by health.
const groupRank = (g) => g.halted > 0 ? 10 : g.health;
const groupName = (g) => g.control_plane ? "control-plane" : String(g.group);

// groupsScreen is `status`'s metadata groups, worst first.
function groupsScreen(st) {
  const gs = [...st.groups].sort((a, b) => groupRank(b) - groupRank(a)), noSpare = st.groups_losing_majority_if_one_more_node_stops;
  const actionOf = (g) => st.now.filter((it) => it.explain === "rock-solid explain group " + groupName(g)).map((it) => it.action).filter(Boolean)[0];
  return [h("section", { class: "headline " + (noSpare.length ? "s2" : "s0") }, back(), h("div", { class: "state" }, "Metadata groups"),
      h("div", { class: "summary" }, plural(gs.length, "group") + ", " + st.groups_short_a_voter + " short a voter. " + (noSpare.length ? "Metadata cannot lose one more node: " + noSpare.join(", ") + " would lose its majority." : "Metadata can lose one more node: every group keeps a majority of its voters.")),
      learn("08-the-metastore.md", "what-metadata-is-and-why-it-is-not-chunk-data", "metadata groups against placement groups")),
    h("section", {}, h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["group", "state", "voters up", "leader", "why"].map((t) => h("th", {}, t))),
      gs.map((g) => {
        const [cls, label] = groupState(g), action = actionOf(g);
        return h("tr", {}, h("td", {}, screenLink("group", groupName(g), g.control_plane ? "control plane" : "group " + g.group)),
          h("td", { class: cls }, h("b", { class: "fg" }, label)), h("td", {}, g.up + " of " + g.voters.length),
          h("td", {}, g.leader ? "replica " + g.leader : h("span", { class: "s3 fg" }, "none")),
          h("td", {}, g.text, action ? h("div", { class: "none" }, "Do: " + action) : null));
      })))),
    h("section", {}, h("h2", {}, "Words"), h("ul", { class: "plain" },
      h("li", {}, h("b", {}, "Short a voter: "), "fewer voters up than placed; the group works while a majority is up."),
      h("li", {}, h("b", {}, "Halted: "), "a replica stopped applying its log at an entry it could not apply. It serves nothing until the cause is fixed; its item says what to do."),
      h("li", {}, h("b", {}, "No majority: "), "half its voters or more are down, so it commits nothing until they return or a restore brings it back.")))];
}

// groupScreen is `explain group`'s document: each voter's progress and what the group can lose.
function groupScreen(x) {
  const g = x.group;
  if (!g) return [title("s5", "group " + x.name, "no group " + x.name)];
  const [cls, label] = groupState(g), reps = g.replicas || [];
  const progress = (gr) => !gr ? ["s5", "not read", "its node did not answer"] : gr.progress === "leader" ? ["s0", "leader", "commit " + gr.commit + ", term " + gr.term]
    : gr.progress === "up to date" ? ["s0", "up to date", "it holds every entry the leader committed"]
    : gr.progress === "catching up" ? ["s1", "catching up", gr.entries_behind + " entries behind the leader's commit"]
    : gr.progress === "cut off" ? ["s3", "cut off", "the leader does not hear it; " + gr.entries_behind + " entries behind its commit"]
    : ["s5", "unknown", "no leader read to compare with"];
  const summary = label + ": " + g.up + " of " + g.voters.length + " voters up" + ((x.now || []).length ? "" : "; " + g.text);
  return [title(cls, g.control_plane ? "control-plane group" : "metadata group " + g.group, summary,
      learn("08-the-metastore.md", "what-metadata-is-and-why-it-is-not-chunk-data", "metadata groups against placement groups")),
    itemsOf(x),
    h("section", { class: g.keeps_majority_losing_one_more ? "" : g.no_majority ? "s3" : "s2" }, h("h2", {}, "Can it lose one more node?"),
      h("p", {}, h("b", { class: "fg" }, g.keeps_majority_losing_one_more ? "Yes. " : "No. "), g.up + " of " + g.voters.length + " voters are up; " +
        (g.keeps_majority_losing_one_more ? "a majority stays up if one more node holding a voter stops."
          : g.no_majority ? "it has no majority already, so it commits nothing until its voters return."
          : "one more node holding a voter stopping leaves it without a majority, so it would commit nothing.")),
      g.halted ? h("p", { class: "s4 fg" }, g.halted + " replicas halted: they stopped applying the log at an entry they could not apply, and serve nothing until the cause is fixed.") : null),
    h("section", {}, h("h2", {}, "Voters"), h("div", { class: "scroll" }, h("table", { class: "fit" }, h("tr", {}, ["node", "replica", "disk", "progress"].map((t) => h("th", {}, t))),
      g.voters.map((vo) => {
        const [pcls, ptext, pwhy] = progress(reps.find((gr) => gr.id === vo.id));
        return h("tr", {}, h("td", {}, explainLink("rock-solid explain node " + nodeName(vo.node), nodeName(vo.node))), h("td", {}, vo.id || "unknown"),
          h("td", {}, vo.disk ? screenLink("disk", vo.disk, "disk " + vo.disk) : ""), h("td", { class: pcls }, h("b", { class: "fg" }, ptext), h("div", { class: "none" }, pwhy)));
      })))),
    (g.leader_changes || []).length ? h("section", {}, h("h2", {}, "Leader changes"), h("div", { class: "scroll" }, h("table", { class: "fit" }, h("tr", {}, ["term", "leader", "node", "learned"].map((t) => h("th", {}, t))),
      g.leader_changes.map((lc) => {
        const vo = g.voters.find((vo) => vo.id === lc.leader);
        return h("tr", {}, h("td", {}, lc.term), h("td", {}, "replica " + lc.leader), h("td", {}, vo ? explainLink("rock-solid explain node " + nodeName(vo.node), nodeName(vo.node)) : "not a voter now"), h("td", {}, stampBefore(x.at, lc.age_us)));
      }))), h("div", { class: "none" }, "Each change is a new term's leader, dated by the replica that learned it first; a replica keeps its last few since it started.")) : null,
    g.purge ? h("section", {}, h("h2", {}, "Purger"), h("p", {}, g.purge)) : null,
    (g.voter_changes || []).length ? h("section", {}, h("h2", {}, "Voter changes"), h("ul", { class: "plain" }, g.voter_changes.map((vc) => h("li", {}, nodeName(vc.node) + ": " + vc.text + (vc.done ? " (done)" : ""))))) : null];
}

// nodesScreen is `status`'s nodes and disks: each node's cluster map mark, Kubernetes status and
// this UI's reach apart, its release, errors and actions; each disk's verdict, errors, latency and SMART.
function nodesScreen(st) {
  const g = st.groups.find((g) => g.control_plane), nodes = st.nodes.filter((n) => n.node !== 0);
  const noLeader = !g || !g.leader;
  const why = !ACTIONS ? "Actions are off: this UI runs over saved answers, without --ctl, or with --listen and no --actions."
    : noLeader ? "Actions are disabled: no control-plane leader was read, so nothing would commit them." : "";
  const disks = (n) => st.disks.filter((d) => d.node === n.node);
  const actions = (n) => {
    if (!ACTIONS) return null;
    const ds = disks(n), maint = ds.some((d) => d.maintenance), held = ds.some((d) => d.hold);
    const btn = (action, end, text) => h("button", { class: "cmd", disabled: noLeader, title: noLeader ? why : "preview, then run, rock-solid node " + action + " " + n.node,
      onclick: () => openAction(n.node, action, end) }, text);
    return [maint ? btn("maintenance", true, "end maintenance") : btn("maintenance", false, "maintenance…"),
      held ? btn("hold", true, "end hold") : btn("hold", false, "hold refills…"), btn("refill", false, "refill now"),
      n.out_of_service ? btn("out-of-service", true, "end out of service") : btn("out-of-service", false, "out of service")];
  };
  const reach = (n) => n.read ? h("span", {}, "read", n.answer_age_us > 1e6 ? h("div", { class: "none" }, "its answer was " + Math.round(n.answer_age_us / 1e6) + " s old") : null)
    : h("span", { class: "s3 fg" }, n.answered ? "answer unreadable" : "can't reach", h("div", { class: "none" }, n.cant_reach || n.error));
  const nodeRows = nodes.map((n) => h("tr", {},
    h("td", {}, explainLink("rock-solid explain node " + nodeName(n.node), nodeName(n.node)), h("div", { class: "none" }, (n.roles || []).join(", "))),
    h("td", {}, reach(n)),
    h("td", { class: n.mark === "down" ? "s3" : "" }, n.mark ? h("b", { class: n.mark === "down" ? "fg" : "" }, n.mark) : h("span", { class: "none" }, "no disks in it"),
      n.out_of_service ? h("div", { class: "none" }, "out of service: the leader refuses its sessions") : null),
    h("td", {}, n.kubernetes || h("span", { class: "none" }, "not read")),
    h("td", { class: "nowrap" }, n.release ? "release " + n.release : h("span", { class: "none" }, "unknown"), n.build ? h("div", { class: "none" }, n.build) : null),
    h("td", {}, n.read && n.error ? n.error : "", (n.unanswered_loops || []).length ? h("div", { class: "s1 fg" }, "loops " + n.unanswered_loops.join(", ") + " did not answer") : null),
    ACTIONS ? h("td", { class: "acts" }, actions(n)) : null));
  const smart = (d) => {
    const hl = d.health;
    if (d.not_reported_by_its_node) return h("span", { class: "none" }, "not reported");
    if (hl.smart_error) return h("span", { class: "none" }, "unread: " + hl.smart_error);
    return [hl.wear_percent + "% worn", hl.temperature_kelvin ? h("div", { class: d.over_temperature ? "s2 fg" : "none" },
      (hl.temperature_kelvin - 273) + " °C, " + (d.over_temperature ? "outside the drive's thresholds, by its own warning" : "within the drive's thresholds")) : null];
  };
  const errors = (d) => {
    const hl = d.health, list = [hl.io_errors ? plural(hl.io_errors, "I/O error") : "", hl.checksum_errors ? plural(hl.checksum_errors, "checksum failure") : "",
      hl.media_errors ? plural(hl.media_errors, "media error") : ""].filter(Boolean);
    if (d.not_reported_by_its_node) return h("span", { class: "none" }, "not reported");
    return !list.length ? h("span", { class: "none" }, "none") : h("span", { class: d.failing ? "s2 fg" : "", title: d.failing ? "failing: " + d.failing : "none recent enough to make it failing" }, list.join(", "));
  };
  const diskRows = st.disks.map((d) => h("tr", {},
    h("td", {}, screenLink("disk", d.disk, "disk " + d.disk), h("div", { class: "none" }, nodeName(d.node))),
    h("td", { class: diskState(d)[0] }, h("b", { class: "fg" }, diskState(d)[1]), d.concerns.map((w) => h("div", { class: "none" }, w))),
    h("td", {}, d.mark, d.drain || d.class_drain ? h("div", { class: "none" }, "draining") : null),
    h("td", {}, d.not_reported_by_its_node ? h("span", { class: "none" }, "not reported") : d.blocks ? pct(100 * d.fill_blocks / d.blocks) : h("span", { class: "none" }, "no size reported")),
    h("td", {}, d.member_ack_p99_us ? (d.member_ack_p99_us / 1000).toFixed(1) + " ms" : h("span", { class: "none" }, "none reported")),
    h("td", {}, errors(d)), h("td", {}, smart(d))));
  const log = g ? [...g.audit_log].reverse() : [];
  return [h("section", { class: "headline" }, back(), h("div", { class: "state" }, "Nodes and disks"),
      h("div", { class: "summary" }, plural(nodes.length, "node") + ", " + nodes.filter((n) => n.read).length + " read by this UI; " + plural(st.disks.length, "disk") + "."),
      why ? h("div", { class: "none" }, why) : null),
    h("section", {}, h("h2", {}, "Nodes"), h("div", { class: "scroll" }, h("table", {},
      h("tr", {}, ["node", "this UI's read", "cluster map", "Kubernetes", "release", "errors"].map((t) => h("th", {}, t)), ACTIONS ? h("th", {}, "actions") : null), nodeRows)),
      h("div", { class: "none" }, "The cluster map's mark is the leader's, Kubernetes' the node's Ready condition, and this UI's read whether it reached the node's admin port: three views that can disagree.")),
    h("section", {}, h("h2", {}, "Disks"), h("div", { class: "scroll" }, h("table", {},
      h("tr", {}, ["disk", "state", "cluster map", "fill", "ack p99", "errors", "SMART"].map((t) => h("th", {}, t))), diskRows)),
      h("div", { class: "none" }, "Fill is its live blocks against its size; ack p99 the slowest 99th-percentile time a PG primary reports for its acknowledgments; errors its store's I/O errors and checksum failures since it opened and the drive's media errors; SMART the drive's rated endurance used and its temperature.")),
    h("section", {}, h("h2", {}, "Audit log", h("span", { class: "none" }, String(log.length))), log.length ? h("div", { class: "scroll" }, h("table", { class: "fit" },
      h("tr", {}, ["#", "at (UTC)", "by", "command"].map((t) => h("th", {}, t))),
      log.map((au) => h("tr", {}, h("td", {}, au.seq), h("td", {}, new Date(au.at * 1000).toISOString().slice(0, 19).replace("T", " ")), h("td", {}, au.operator || "unnamed"),
        h("td", {}, au.command + " " + au.args, au.note ? h("div", { class: "none" }, au.note) : null))))) : h("div", { class: "none" }, "No action recorded, or no control-plane voter read."))];
}

const ms = (us) => us >= 1000 ? (us / 1000).toFixed(1) + " ms" : us + " µs";
const mountRate = (m) => m.answered_per_s_known ? m.answered_per_s + " req/s" : h("span", { class: "none" }, "not measured yet");
const mountP99 = (m) => m.latency_requests ? h("span", { title: "over " + plural(m.latency_requests, "request") }, ms(m.latency_p99_us)) : h("span", { class: "none" }, "none finished");
const mountClass = (m) => m.health ? "s" + m.health : "";

// volumesScreen is status's volumes, each with its verdict, size and pool's free bytes, and their
// mounts: pods and node, state, latency, throughput and the files each holds open.
function volumesScreen(st) {
  const mounts = (vl) => st.mounts.filter((m) => m.volume === vl.volume);
  const volRows = st.volumes.map((vl) => h("tr", {},
    h("td", {}, vl.mounts ? explainLink("rock-solid explain volume " + (vl.claim || vl.volume), h("b", {}, vl.claim || "volume " + vl.volume)) : h("b", {}, vl.claim || "volume " + vl.volume), h("div", { class: "none" }, "volume " + vl.volume + (vl.pool ? ", pool " + vl.pool : ""))),
    h("td", { class: "s" + vl.state }, h("b", { class: "fg" }, vl.state_name), vl.concerns.map((w) => h("div", { class: "none" }, w))),
    h("td", {}, vl.size_bytes ? bytes(vl.size_bytes) : h("span", { class: "none" }, "unknown")),
    h("td", {}, vl.pool_free_known ? bytes(vl.pool_free_bytes) : h("span", { class: "none" }, "unknown")),
    h("td", {}, vl.mounts ? mounts(vl).map((m) => h("div", { class: mountClass(m) ? mountClass(m) + " fg" : "" }, (m.pods.length ? m.pods.join(", ") : m.pod || "no pod known") + " on " + mountNode(m))) : h("span", { class: "none" }, "not mounted")),
    h("td", {}, vl.mounts ? (vl.latency_p99_us ? ms(vl.latency_p99_us) : h("span", { class: "none" }, "none finished")) : ""),
    h("td", {}, vl.mounts ? vl.answered_per_s + " req/s" : "")));
  const mountRows = st.mounts.map((m) => h("tr", {},
    h("td", {}, m.name || (m.volume ? "volume " + m.volume : h("span", { class: "none" }, "unknown"))),
    h("td", {}, m.pods.length ? m.pods.map((p) => h("div", {}, p)) : m.pod || h("span", { class: "none" }, "none known"), h("div", { class: "none" }, mountNode(m))),
    h("td", { class: mountClass(m) }, explainLink("rock-solid explain mount " + (m.pod || m.volume), h("b", { class: mountClass(m) ? "fg" : "" }, m.state)), m.why ? h("div", { class: "none" }, m.why) : null),
    h("td", {}, mountP99(m)), h("td", {}, mountRate(m)),
    h("td", {}, m.state === "can't reach" ? h("span", { class: "none" }, "not read") : [plural(m.open_handles, "handle") + " open", h("div", { class: "none" }, bytes(m.buffered_bytes) + " buffered"),
      m.pending_errors ? h("div", { class: "s1 fg" }, plural(m.pending_errors, "file handle") + " failing") : null,
      m.lost_files ? h("div", { class: "none" }, plural(m.lost_files, "file") + " lost writes after the last close") : null])));
  const unlisted = st.kubernetes_read ? "Volumes no node mounts come from Kubernetes' persistent volumes of this driver; outside Kubernetes only mounted volumes show."
    : "Kubernetes was not read, so only mounted volumes show: an unmounted volume is listed by its persistent volume alone.";
  return [h("section", { class: "headline" }, back(), h("div", { class: "state" }, "Volumes"),
      h("div", { class: "summary" }, plural(st.volumes.length, "volume") + ", " + plural(st.mounts.length, "mount") + "."), h("div", { class: "none" }, unlisted)),
    h("section", {}, h("h2", {}, "Volumes"), st.volumes.length ? h("div", { class: "scroll" }, h("table", {},
      h("tr", {}, ["volume", "state", "size", "pool free", "mounted by", "p99", "throughput"].map((t) => h("th", {}, t))), volRows)) : h("div", { class: "none" }, "No volume."),
      h("div", { class: "none" }, "State is the worst of its pool's PGs and of its mounts. Size is its persistent volume's; pool free what its pool can still take, shared by every volume in it. p99 is the slowest of its mounts' 99th-percentile answer times and throughput the requests they answered a second, both over each mount's last 10 s window.")),
    h("section", {}, h("h2", {}, "Mounts"), st.mounts.length ? h("div", { class: "scroll" }, h("table", {},
      h("tr", {}, ["volume", "pods and node", "state", "p99", "throughput", "files"].map((t) => h("th", {}, t))), mountRows)) : h("div", { class: "none" }, "No node mounts a volume."),
      h("div", { class: "none" }, "A mount is a node's one daemon for a volume, which every pod on that node using the volume shares. Files are its open handles, the bytes its write-back buffers hold and the file handles whose next request fails (writes lost or its session fenced), which the application must reopen."),
      learn("03b-leases-failure-detection-and-fencing.md", "6-fencing-client-sessions", "fencing client sessions"))];
}

// WINDOWS are the windows /api/timeline serves; tdoc is the newest timeline read and tdocAt when,
// tbusy the window of the read in flight, "" for none, ttried the last read's window and start, and
// terr why it failed.
const WINDOWS = ["1h", "24h", "7d"];
let tdoc = null, tdocAt = 0, tbusy = "", ttried = { window: "", at: 0 }, terr = "";
// readTimeline reads the shown window's timeline, apart from the status poll: one read at a time,
// again each minute or when the window changes, 10 s after a read that failed.
function readTimeline() {
  const w = screen && screen.kind === "timeline" ? screen.window : "";
  if (!w || tbusy || w === ttried.window && Date.now() - ttried.at < 60000) return;
  tbusy = w; ttried = { window: w, at: Date.now() };
  fetch("/api/timeline?window=" + w).then(async (res) => { if (!res.ok) throw new Error(await res.text()); return res.json(); })
    .then((t) => { tdoc = t; tdocAt = Date.now(); terr = ""; }, (e) => { terr = e.message; ttried.at -= 50000; })
    .finally(() => { tbusy = ""; if (doc) render(doc); readTimeline(); });
}
// timelineRead says whether the timeline shown is being read again, or how old it is and why the last read failed.
function timelineRead() {
  const ago = (at) => Math.round((Date.now() - at) / 1000) + " s";
  const stale = terr ? "stale since " + new Date(tdocAt).toLocaleTimeString([], { hour12: false }) + ": the last read failed: " + terr : "";
  return tbusy ? "Reading the recorders again, for " + ago(ttried.at) + "; this read is " + ago(tdocAt) + " old." : stale || "Read " + ago(tdocAt) + " ago; read again each minute.";
}
const utc = (at) => at.slice(0, 23).replace("T", " ") + " UTC";
const local = (at) => new Date(at).toLocaleString([], { hour12: false }) + " local";
const evWho = (ev) => ev.source === "audit" ? "operator" : ev.source === "kubernetes" ? "Kubernetes" : nodeName(ev.node);
function evRow(ev) {
  return h("li", { class: "src-" + ev.source }, h("span", { class: "when" }, utc(ev.at), h("small", {}, local(ev.at))),
    h("span", { class: "who" }, evWho(ev)), h("span", { class: "text" }, h("b", {}, ev.text), h("div", { class: "none" }, ev.meaning)));
}

// timelineAxis is one UTC axis over the window, a lane for each node's recorder, shaded from the
// oldest record it holds, one for the operators' audit entries and one for Kubernetes, with each
// event a mark and each incident a band.
function timelineAxis(tl) {
  const from = Date.parse(tl.from), span = Math.max(Date.parse(tl.until) - from, 1);
  const pos = (at) => Math.max(0, Math.min(100, (Date.parse(at) - from) / span * 100));
  const lane = (label, evs, since) => h("div", { class: "lane" }, h("span", { class: "label" }, label),
    h("div", { class: "track" }, since ? h("span", { class: "reach", style: "left:" + pos(since) + "%" }) : null,
      tl.incidents.map((inc) => h("span", { class: "band", style: "left:" + pos(inc.from) + "%;width:" + Math.max(pos(inc.until) - pos(inc.from), 0.5) + "%" })),
      evs.map((ev) => h("span", { class: "mark src-" + ev.source, style: "left:" + pos(ev.at) + "%", title: utc(ev.at) + ": " + ev.text }))));
  const mid = new Date(from + span / 2).toISOString();
  return h("div", { class: "axis" },
    tl.recorders.map((rr) => lane(nodeName(rr.node), tl.events.filter((ev) => ev.source === "recorder" && ev.node === rr.node), rr.since)),
    lane("operator", tl.events.filter((ev) => ev.source === "audit"), tl.from),
    lane("Kubernetes", tl.events.filter((ev) => ev.source === "kubernetes"), tl.from),
    h("div", { class: "lane ticks" }, h("span", { class: "label" }), h("div", { class: "track" },
      h("span", {}, utc(tl.from).slice(0, 16)), h("span", {}, utc(mid).slice(0, 16)), h("span", {}, utc(tl.until).slice(0, 16)))));
}

// timelineScreen is the timeline's document: the window's events on one UTC axis, its incidents
// newest first told in steps, every event with what it means, how far back each source reaches,
// and the support bundle that saves the window.
function timelineScreen(tl) {
  return [h("section", { class: "headline" }, back(), h("div", { class: "state" }, "Timeline"),
      h("div", { class: "summary" }, plural(tl.events.length, "event") + " and " + plural(tl.incidents.length, "incident") + " from " + utc(tl.from) + " to " + utc(tl.until) + "."),
      tl.older ? h("div", { class: "none" }, "The " + plural(tl.older, "older event") + " of the window are left out; a support bundle holds them.") : null,
      h("div", { class: "next" }, WINDOWS.map((w) => h("a", { class: "cmd" + (w === tl.window ? " on" : ""), href: "#timeline/" + w }, "last " + w)),
        h("span", { class: "none" }, "Times are UTC, with your browser's local time beside. " + timelineRead()))),
    h("section", {}, h("h2", {}, "Axis"), timelineAxis(tl),
      h("div", { class: "legend" }, h("span", { class: "src-recorder" }, h("i"), "recorder"), h("span", { class: "src-audit" }, h("i"), "operator command"),
        h("span", { class: "src-kubernetes" }, h("i"), "Kubernetes"), tl.recorders.some((rr) => rr.since) ? h("span", { class: "reachkey" }, h("i"), "a recorder's reach") : null, h("span", { class: "bandkey" }, h("i"), "incident"))),
    h("section", {}, h("h2", {}, "Incidents", h("span", { class: "none" }, String(tl.incidents.length))),
      tl.incidents.length ? [...tl.incidents].reverse().map((inc) => h("div", { class: "incident" },
        h("h3", {}, "Incident " + inc.number + ", " + utc(inc.from)), h("div", { class: "none" }, inc.text + "."),
        h("ol", { class: "events" }, tl.events.filter((ev) => ev.incident === inc.number).map(evRow))))
      : h("div", { class: "none" }, "No two events within " + "two minutes of each other in this window.")),
    h("section", {}, h("h2", {}, "Every event", h("span", { class: "none" }, String(tl.events.length))),
      tl.events.length ? h("ul", { class: "events" }, tl.events.map(evRow)) : h("div", { class: "none" }, "Nothing was kept in this window by a recorder, the audit log or Kubernetes: nothing kept, not nothing happened.")),
    h("section", {}, h("h2", {}, "What each source reaches"), h("ul", { class: "plain" }, tl.recorders.map((rr) => h("li", {}, rr.text)), h("li", {}, tl.audit), h("li", {}, tl.kubernetes))),
    h("section", {}, h("h2", {}, "Support bundle"), h("div", { class: "next" }, command(tl.bundle)), h("p", { class: "none" }, tl.redaction))];
}

// act is the node action the action panel holds, null while it is closed, with the command its
// last good preview gave and whether a request is in flight.
let act = null;
// ACTION_WHAT says what each action does, by name and whether it ends one, as docs/operator/how-to/nodes.md says.
const ACTION_WHAT = {
  "maintenance": "Before a planned stop: keeps the node's copies from being rebuilt elsewhere while it is away, and lets its PGs keep taking writes on the copies left. Refused when stopping it is not safe (a last clean copy, a group's majority), unless -force; a group's majority is never forced.",
  "maintenance-end": "Ends the maintenance mark once the node is back; otherwise it ends at its deadline.",
  "hold": "For a down node coming back later than refill_after: holds the rebuild of its copies elsewhere until then.",
  "hold-end": "Ends the hold: the down node's copies are rebuilt elsewhere from refill_after on, as usual.",
  "refill": "For a down node gone for good: rebuilds its copies on other disks now rather than waiting. The old copies stay as sources until the new ones are complete.",
  "out-of-service": "For a node that is off with every disk down, whose pods Kubernetes keeps: fences its sessions, then taints it so Kubernetes moves its pods (Longhorn's node eviction).",
  "out-of-service-end": "Removes the taint and the fact once the node is back and Ready.",
};
const ACT = (id) => document.getElementById("act-" + id);
function actCmd() {
  const timed = act.action === "maintenance" || act.action === "hold";
  return "node " + act.action + " " + act.node + (act.end ? " -end" : timed ? " -for " + ACT("for").value.trim() : "") + (ACT("force").checked ? " -force" : "");
}
function openAction(node, action, end) {
  act = { node, action, end, previewed: "", busy: false };
  ACT("title").textContent = (end ? "end " : "") + action + " on " + nodeName(node);
  ACT("what").textContent = ACTION_WHAT[action + (end ? "-end" : "")];
  ACT("for-row").hidden = end || !(action === "maintenance" || action === "hold");
  ACT("force-row").hidden = end || action !== "maintenance";
  ACT("force").checked = false;
  ACT("out").textContent = "Preview first: the leader says what would change, or why it refuses.";
  ACT("out").className = "";
  showActCmd();
  document.getElementById("act").classList.add("open");
}
function showActCmd() {
  ACT("cmd").textContent = "rock-solid " + actCmd();
  ACT("run").disabled = act.busy || act.previewed !== actCmd();
  ACT("preview").disabled = ACT("cancel").disabled = act.busy;
}
function closeAction() { if (act && act.busy) return; act = null; document.getElementById("act").classList.remove("open"); }
async function sendAction(extra) {
  const cmd = actCmd(), out = ACT("out"), mine = act;
  out.textContent = "asking the leader…"; out.className = "";
  act.busy = true; showActCmd();
  let ans;
  try {
    const res = await fetch("/api/action", { method: "POST", body: new URLSearchParams({ cmd: cmd + extra }) });
    ans = res.ok ? await res.json() : { code: res.status, output: await res.text() };
  } catch (e) { ans = { code: -1, output: "no answer from rock-solid ui: " + e }; }
  mine.busy = false;
  if (act !== mine) return;
  if (actCmd() !== cmd) { out.textContent = "The command changed while the leader answered: preview it again."; showActCmd(); return; }
  out.textContent = (ans.code === 0 ? "" : "refused or failed, exit " + ans.code + ":\n") + ans.output;
  out.className = ans.code === 0 ? "" : "s3 fg";
  act.previewed = extra === " -dry-run" && ans.code === 0 ? cmd : "";
  if (extra === " -yes" && ans.code === 0) out.textContent += "\nIts audit entry shows in the audit log once the next read holds it.";
  showActCmd();
}

function overview(st) {
  const viol = st.violations.length ? h("section", { class: "s4" }, h("h2", {}, "Safety check failed"),
    h("ul", { class: "items" }, st.violations.map((v) => h("li", {}, h("span", { class: "rule" }, v.check), h("span", { class: "text" }, v.text))))) : null;
  return [
    h("section", { class: "headline s" + st.state }, h("div", { class: "state" }, st.state_name),
      h("div", { class: "summary" }, st.summary),
      st.action ? h("div", { class: "next" }, h("b", {}, "Next:"), command(st.action), st.rule ? h("span", { class: "rule" }, st.rule) : null) : null),
    viol,
    h("div", { class: "cols" }, items("Now", st.now), items("Coming up", st.coming_up)),
    tiles(st), capacity(st), poolIO(st), recovery(st), clusterMap(st)];
}

function render(st) {
  const read = st.nodes.filter((n) => n.read).length, known = st.nodes.filter((n) => n.node !== 0).length;
  document.getElementById("meta").textContent = st.cluster + " · read at " + st.at + " · read " + read + " of " + known + " nodes" + (ACTIONS ? "" : " · actions off");
  document.title = (screen ? (screen.name || screen.window ? screen.kind + " " + (screen.name || screen.window) : screen.kind) : st.state_name) + " · " + st.cluster + " · rock-solid";
  const views = { pg: pgScreen, disk: diskScreen, group: groupScreen };
  const body = !screen ? overview(st) : screen.kind === "timeline" ? (tdoc && tdoc.window === screen.window ? timelineScreen(tdoc) : [h("section", {}, back(), terr && !tbusy ? " The timeline was not read: " + terr : " reading the recorders, for " + Math.round((Date.now() - ttried.at) / 1000) + " s…")]) : screen.kind === "groups" ? groupsScreen(st) : screen.kind === "nodes" ? nodesScreen(st) : screen.kind === "volumes" ? volumesScreen(st) : xdoc ? views[screen.kind](xdoc) : [h("section", {}, back(), " reading…")];
  document.getElementById("main").replaceChildren(...body.filter(Boolean));
}

async function poll() {
  readTimeline();
  try {
    const res = await fetch("/api/status");
    if (res.ok) {
      doc = await res.json(); lastGood = Date.now();
      const want = screen && screen.name ? screen : null;
      if (want) {
        const xr = await fetch("/api/explain?o=json&kind=" + encodeURIComponent(want.kind) + "&name=" + encodeURIComponent(want.name));
        if (screen === want) xdoc = xr.ok ? await xr.json() : { kind: want.kind, name: want.name };
      }
      render(doc); if (drawerCmd) showExplain();
    } else if (!doc) document.getElementById("meta").textContent = await res.text();
  } catch (e) { /* shown below as a stale read */ }
  const el = document.getElementById("poll"), age = (Date.now() - lastGood) / 1000;
  el.className = lastGood && age > 6 ? "stale" : "";
  el.textContent = !lastGood ? "" : age > 6 ? "no answer from rock-solid ui for " + Math.round(age) + " s: the page shows an old read" : "updates every 2 s";
}
document.getElementById("drawer-close").onclick = closeExplain;
ACT("cancel").onclick = closeAction;
ACT("preview").onclick = () => sendAction(" -dry-run");
ACT("run").onclick = () => sendAction(" -yes");
ACT("for").oninput = showActCmd;
ACT("force").onchange = showActCmd;
document.addEventListener("keydown", (e) => { if (e.key === "Escape") { closeExplain(); closeAction(); } });
window.addEventListener("hashchange", route);
route();
setInterval(poll, 2000);

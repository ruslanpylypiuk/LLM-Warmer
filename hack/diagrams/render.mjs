// Renders docs/diagrams/how-it-works{.excalidraw,-light.svg,-dark.svg} from one scene.
// The .excalidraw file opens on excalidraw.com for editing; the SVGs are what the README shows.
// Run: cd hack/diagrams && npm install && npm run render
import { readFileSync, writeFileSync, mkdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import rough from "roughjs";

const here = dirname(fileURLToPath(import.meta.url));
const outDir = join(here, "../../docs/diagrams");
const font = readFileSync(join(here, "fonts/Virgil-Regular.woff2")).toString("base64");

const W = 1470;
const H = 682;

// Fill keys map to Excalidraw's palette in light mode and a muted equivalent in dark mode.
const themes = {
  light: {
    stroke: "#1e1e1e", text: "#1e1e1e", muted: "#495057", badge: "#e8590c", badgeText: "#ffffff",
    fill: { blue: "#a5d8ff", violet: "#d0bfff", yellow: "#ffec99", green: "#b2f2bb", red: "#ffc9c9", gray: "#e9ecef", orange: "#ffd8a8" },
  },
  dark: {
    stroke: "#ced4da", text: "#e9ecef", muted: "#adb5bd", badge: "#f76707", badgeText: "#ffffff",
    fill: { blue: "#1e3a5f", violet: "#3b2d63", yellow: "#5c4a12", green: "#1f4d2b", red: "#5c1f1f", gray: "#343a40", orange: "#5c3412" },
  },
};

const box = (x, y, w, h, fill, title, sub) => ({ kind: "rect", x, y, w, h, fill, title, sub });
const cylinder = (x, y, w, h, fill, title, sub) => ({ kind: "cylinder", x, y, w, h, fill, title, sub });
const arrow = (points, dashed = false) => ({ kind: "arrow", points, dashed });
const label = (x, y, text, size = 20, anchor = "middle", muted = true) => ({ kind: "text", x, y, text, size, anchor, muted });
const badge = (x, y, n) => ({ kind: "badge", x, y, n });

// Control plane along the top, the node along the bottom; both read left to right.
// Badges are the numbered steps in the README's list under the diagram.
const scene = [
  box(30, 190, 210, 100, "blue", "ModelCache", "namespace team-a"),
  box(310, 200, 180, 80, "violet", "controller", null),
  cylinder(770, 20, 220, 120, "yellow", "Hugging Face", null),
  box(770, 190, 220, 100, "green", "ModelRevision", "files + checksums"),
  box(770, 330, 220, 90, "gray", "NodeCache", "one per node"),
  box(770, 490, 220, 100, "violet", "node agent", "DaemonSet"),
  box(30, 500, 210, 80, "blue", "inference pod", null),
  cylinder(1220, 370, 230, 150, "orange", "node NVMe", "content-addressed\nstore"),
  cylinder(1220, 570, 230, 100, "red", "node RAM", null),

  arrow([[240, 240], [310, 240]]),

  arrow([[490, 222], [510, 222], [510, 80], [770, 80]]),
  label(640, 38, "resolve with"),
  label(640, 61, "team-a's token"),

  arrow([[490, 240], [770, 240]]),
  label(640, 221, "create once, shared"),

  arrow([[490, 258], [510, 258], [510, 375], [770, 375]]),
  label(640, 356, "desired revisions"),

  arrow([[880, 420], [880, 490]]),

  arrow([[240, 540], [770, 540]]),
  label(505, 521, "CSI read-only mount"),

  arrow([[990, 515], [1020, 515], [1020, 445], [1220, 445]]),
  label(1120, 426, "fetch + verify"),

  arrow([[990, 565], [1020, 565], [1020, 632], [1220, 632]]),
  label(1112, 590, "reader pod warms"),
  label(1112, 613, "page cache"),

  badge(990, 190, 1),
  badge(990, 330, 2),
  badge(1450, 382, 3),
  badge(1450, 580, 4),
  badge(240, 500, 5),
];

const gen = rough.generator();
let seedCounter = 0;
const nextSeed = () => 1000 + seedCounter++ * 7919;

function roundedRectPath(x, y, w, h, r) {
  return `M${x + r},${y} L${x + w - r},${y} Q${x + w},${y} ${x + w},${y + r} L${x + w},${y + h - r} Q${x + w},${y + h} ${x + w - r},${y + h} L${x + r},${y + h} Q${x},${y + h} ${x},${y + h - r} L${x},${y + r} Q${x},${y} ${x + r},${y}`;
}

// Cylinder body (sides and bottom arc) plus its top ellipse; ry is the cap's half height.
const capRy = (el) => Math.min(18, el.h / 6);
function cylinderBodyPath(x, y, w, h, ry) {
  const rx = w / 2;
  return `M${x},${y + ry} L${x},${y + h - ry} A${rx},${ry} 0 0 0 ${x + w},${y + h - ry} L${x + w},${y + ry} A${rx},${ry} 0 0 0 ${x},${y + ry}`;
}

function arrowHead([x1, y1], [x2, y2], len = 16, spread = Math.PI / 7) {
  const a = Math.atan2(y2 - y1, x2 - x1);
  return [a + Math.PI - spread, a + Math.PI + spread].map((t) => [x2 + len * Math.cos(t), y2 + len * Math.sin(t)]);
}

function svgPaths(drawable) {
  return gen.toPaths(drawable).map((p) => {
    const fill = p.fill && p.fill !== "none" ? p.fill : "none";
    return `<path d="${p.d}" stroke="${p.stroke}" stroke-width="${p.strokeWidth}" fill="${fill}" stroke-linecap="round" stroke-linejoin="round"${p.dashed ? ' stroke-dasharray="10 8"' : ""}/>`;
  });
}

const esc = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

// Label offsets inside a shape: title above center, subtitle below.
function shapeText(el) {
  const top = el.kind === "cylinder" ? capRy(el) : 0;
  const cx = el.x + el.w / 2;
  const cy = el.y + top + (el.h - top) / 2;
  if (!el.sub) return [[cx, cy + 1, el.title, 26, false]];
  const sub = el.sub.split("\n");
  const top0 = cy - (sub.length * 23) / 2 - 1;
  return [[cx, top0, el.title, 26, false], ...sub.map((s, i) => [cx, top0 + 34 + i * 23, s, 19, true])];
}

const alt = "ModelWarm: a ModelCache in namespace team-a goes to the controller, which resolves it on Hugging Face with team-a's token, creates one shared ModelRevision with files and checksums, and writes desired revisions into a NodeCache per node. The node agent DaemonSet fetches and verifies the files into the node's content-addressed NVMe store. An inference pod mounts them read-only through CSI, and a reader pod warms them into node RAM.";

function renderSVG(theme) {
  seedCounter = 0;
  const t = themes[theme];
  const out = [];
  const text = (x, y, s, size, anchor, color) =>
    out.push(`<text x="${x}" y="${y}" font-family="Virgil, Segoe Print, Comic Sans MS, cursive" font-size="${size}" fill="${color}" text-anchor="${anchor}" dominant-baseline="middle">${esc(s)}</text>`);

  for (const el of scene) {
    const opts = { seed: nextSeed(), roughness: 1, bowing: 1, strokeWidth: 2, stroke: t.stroke };
    if (el.kind === "rect" || el.kind === "cylinder") {
      const shapeOpts = { ...opts, fill: t.fill[el.fill], fillStyle: "solid" };
      if (el.kind === "rect") {
        out.push(...svgPaths(gen.path(roundedRectPath(el.x, el.y, el.w, el.h, Math.min(16, el.h / 4)), shapeOpts)));
      } else {
        const ry = capRy(el);
        out.push(...svgPaths(gen.path(cylinderBodyPath(el.x, el.y, el.w, el.h, ry), shapeOpts)));
        out.push(...svgPaths(gen.ellipse(el.x + el.w / 2, el.y + ry, el.w, ry * 2, { ...shapeOpts, seed: nextSeed() })));
      }
      for (const [x, y, s, size, muted] of shapeText(el)) text(x, y, s, size, "middle", muted ? t.muted : t.text);
    } else if (el.kind === "arrow") {
      const lines = gen.linearPath(el.points, opts);
      for (const p of gen.toPaths(lines)) {
        out.push(`<path d="${p.d}" stroke="${p.stroke}" stroke-width="${p.strokeWidth}" fill="none" stroke-linecap="round" stroke-linejoin="round"${el.dashed ? ' stroke-dasharray="10 8"' : ""}/>`);
      }
      const n = el.points.length;
      for (const tip of arrowHead(el.points[n - 2], el.points[n - 1])) {
        out.push(...svgPaths(gen.line(el.points[n - 1][0], el.points[n - 1][1], tip[0], tip[1], { ...opts, seed: nextSeed() })));
      }
    } else if (el.kind === "text") {
      text(el.x, el.y, el.text, el.size, el.anchor, el.muted ? t.muted : t.text);
    } else if (el.kind === "badge") {
      out.push(...svgPaths(gen.circle(el.x, el.y, 30, { ...opts, stroke: t.badge, fill: t.badge, fillStyle: "solid" })));
      text(el.x, el.y + 1, String(el.n), 18, "middle", t.badgeText);
    }
  }

  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${W} ${H}" width="${W}" height="${H}" role="img" aria-label="${esc(alt)}">
<style>@font-face{font-family:"Virgil";src:url(data:font/woff2;base64,${font}) format("woff2");}</style>
${out.join("\n")}
</svg>
`;
}

// Excalidraw scene: same geometry, editable on excalidraw.com.
function renderExcalidraw() {
  seedCounter = 0;
  const elements = [];
  let n = 0;
  const base = (type, x, y, w, h, extra = {}) => ({
    id: `mw-${n++}`, type, x, y, width: w, height: h, angle: 0,
    strokeColor: "#1e1e1e", backgroundColor: "transparent", fillStyle: "solid",
    strokeWidth: 2, strokeStyle: "solid", roughness: 1, opacity: 100,
    groupIds: [], frameId: null, roundness: null, seed: nextSeed(), version: 1,
    versionNonce: n * 31, isDeleted: false, boundElements: null, updated: 1, link: null, locked: false,
    ...extra,
  });
  const textEl = (x, y, s, size, align = "center", color = "#1e1e1e", groupIds = []) => {
    const w = s.length * size * 0.55;
    return base("text", align === "center" ? x - w / 2 : align === "right" ? x - w : x, y - size * 0.625, w, size * 1.25, {
      strokeColor: color, text: s, originalText: s, fontSize: size, fontFamily: 1, groupIds,
      textAlign: align, verticalAlign: "middle", containerId: null, autoResize: true, lineHeight: 1.25,
    });
  };
  const L = themes.light;

  for (const el of scene) {
    if (el.kind === "rect") {
      elements.push(base("rectangle", el.x, el.y, el.w, el.h, { backgroundColor: L.fill[el.fill], roundness: { type: 3 } }));
      for (const [x, y, s, size, muted] of shapeText(el)) elements.push(textEl(x, y, s, size, "center", muted ? L.muted : L.text));
    } else if (el.kind === "cylinder") {
      // Excalidraw has no cylinder: a closed line for the body and an ellipse for the cap, grouped.
      const g = [`mw-cyl-${n}`];
      const ry = capRy(el);
      const rx = el.w / 2;
      const arc = (from, to, cy) => Array.from({ length: 9 }, (_, i) => {
        const a = from + ((to - from) * i) / 8;
        return [rx + rx * Math.cos(a), cy + ry * Math.sin(a)];
      });
      const body = [[0, ry], ...arc(Math.PI, 0, el.h - ry), [el.w, ry], ...arc(0, -Math.PI, ry).slice(1)];
      elements.push(base("line", el.x, el.y, el.w, el.h, {
        points: body, backgroundColor: L.fill[el.fill], groupIds: g,
        roundness: null, startBinding: null, endBinding: null, startArrowhead: null, endArrowhead: null, lastCommittedPoint: null, polygon: true,
      }));
      elements.push(base("ellipse", el.x, el.y, el.w, ry * 2, { backgroundColor: L.fill[el.fill], roundness: { type: 2 }, groupIds: g }));
      for (const [x, y, s, size, muted] of shapeText(el)) elements.push(textEl(x, y, s, size, "center", muted ? L.muted : L.text, g));
    } else if (el.kind === "arrow") {
      const [x0, y0] = el.points[0];
      const xs = el.points.map((p) => p[0]);
      const ys = el.points.map((p) => p[1]);
      elements.push(base("arrow", x0, y0, Math.max(...xs) - Math.min(...xs), Math.max(...ys) - Math.min(...ys), {
        points: el.points.map(([x, y]) => [x - x0, y - y0]),
        strokeStyle: el.dashed ? "dashed" : "solid",
        roundness: null, startBinding: null, endBinding: null,
        startArrowhead: null, endArrowhead: "arrow", lastCommittedPoint: null, elbowed: false,
      }));
    } else if (el.kind === "text") {
      elements.push(textEl(el.x, el.y, el.text, el.size, el.anchor === "start" ? "left" : el.anchor === "end" ? "right" : "center", L.muted));
    } else if (el.kind === "badge") {
      const g = [`mw-badge-${n}`];
      elements.push(base("ellipse", el.x - 15, el.y - 15, 30, 30, { strokeColor: L.badge, backgroundColor: L.badge, roundness: { type: 2 }, groupIds: g }));
      elements.push(textEl(el.x, el.y, String(el.n), 18, "center", L.badgeText, g));
    }
  }

  return JSON.stringify({
    type: "excalidraw", version: 2, source: "https://github.com/ruslanpylypiuk/LLM-Warmer",
    elements, appState: { viewBackgroundColor: "#ffffff", gridSize: null }, files: {},
  }, null, 2) + "\n";
}

mkdirSync(outDir, { recursive: true });
writeFileSync(join(outDir, "how-it-works-light.svg"), renderSVG("light"));
writeFileSync(join(outDir, "how-it-works-dark.svg"), renderSVG("dark"));
writeFileSync(join(outDir, "how-it-works.excalidraw"), renderExcalidraw());
console.log("wrote docs/diagrams/how-it-works{-light.svg,-dark.svg,.excalidraw}");

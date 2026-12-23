// Captioned cartoon on the Help page. draw(t) renders any moment, so play and seek share one path.
(function () {
  "use strict";

  const root = document.getElementById("help-film");
  if (!root) return;
  const $ = (i) => document.getElementById("film-" + i),
    W = $("world"),
    O = $("overlay");
  const parser = new DOMParser();
  // Frames contain only constants from this file. XML parsing keeps raw HTML sinks out of the page.
  const paint = (el, markup) => {
    const doc = parser.parseFromString('<svg xmlns="http://www.w3.org/2000/svg">' + markup + "</svg>", "image/svg+xml");
    el.replaceChildren(...document.importNode(doc.documentElement, true).childNodes);
  };
  // The transcript in help.html is the only copy of the captions and timings.
  const SC = [...root.querySelectorAll("[data-seconds]")].map((li) => [
    +li.dataset.seconds,
    [...li.querySelectorAll("[data-at]")].map((c) => [
      +c.dataset.at,
      "silent" in c.dataset ? "" : c.textContent.trim(),
    ]),
  ]);
  let a = 0;
  const ST = SC.map((s) => {
      const x = a;
      a += s[0];
      return x;
    }),
    END = a;
  /* ---------- helpers ---------- */
  const cl = (x) => Math.max(0, Math.min(1, x)),
    pr = (t, a, b) => cl((t - a) / (b - a)),
    L = (a, b, p) => a + (b - a) * p,
    E = (p) => p * p * (3 - 2 * p),
    back = (p) => 1 + 2.7 * Math.pow(p - 1, 3) + 1.7 * Math.pow(p - 1, 2),
    rnd = (i) => {
      const x = Math.sin(i * 127.1 + 3) * 43758.5;
      return x - Math.floor(x);
    },
    bnc = (p) =>
      p < 0.6
        ? (p / 0.6) ** 2
        : p < 0.85
          ? 1 - 0.12 * (1 - ((p - 0.725) / 0.125) ** 2)
          : 1 - 0.03 * (1 - ((p - 0.925) / 0.075) ** 2),
    g = (x, y, s, r, c, o = 1) =>
      `<g transform="translate(${x.toFixed(1)} ${y.toFixed(1)}) rotate(${r.toFixed(1)}) scale(${s.toFixed(3)})"${o < 1 ? ` opacity="${o}"` : ""}>${c}</g>`,
    tx = (x, y, s, n, f = "#1d1424", an = "middle", w = 800) =>
      `<text x="${x}" y="${y}" font-size="${n}" font-weight="${w}" fill="${f}" text-anchor="${an}" font-family="Atkinson Hyperlegible Next,Verdana,sans-serif">${s}</text>`,
    R = (x, y, w, h, f, r = 0, st = "") =>
      `<rect x="${x}" y="${y}" width="${w}" height="${h}" rx="${r}" fill="${f}" ${st}/>`,
    C = (x, y, r, f, st = "") => `<circle cx="${x}" cy="${y}" r="${r}" fill="${f}" ${st}/>`,
    P = (d, f, st = "none", w = 0) =>
      `<path d="${d}" fill="${f}" stroke="${st}" stroke-width="${w}" stroke-linecap="round" stroke-linejoin="round"/>`,
    K = "#1d1424",
    SK = `stroke="${K}" stroke-width="3"`;
  const eyes = (x, y, r, lx, ly, bl, lid = 0) =>
    bl
      ? P(`M${x - r * 1.9} ${y}h${r * 1.6}M${x + r * 0.4} ${y}h${r * 1.6}`, "none", K, r * 0.35)
      : [-1.15, 1.15]
          .map(
            (d) =>
              C(x + d * r, y, r, "#fff", SK) +
              C(x + d * r + lx * r * 0.5, y + ly * r * 0.5, r * 0.42, K) +
              (lid
                ? P(
                    `M${x + d * r - r} ${y - r * 0.1}A${r} ${r} 0 0 1 ${x + d * r + r} ${y - r * 0.1}Z`,
                    "#e9a77c",
                    K,
                    3,
                  )
                : ""),
          )
          .join("");
  /* envelope with feelings */
  const env = (x, y, o = {}) => {
    const t = o.t || 0;
    let c = "";
    if (o.legs) {
      const k = Math.sin(t * 22 + (o.i || 0)) * 9;
      c += P(`M-13 20L${-13 + k} 40M13 20L${13 - k} 40`, "none", K, 4);
    }
    c += '<use href="#film-envelope"/>';
    if (o.eyes) c += eyes(0, 2, 8, o.lx || 0, o.ly || 0, (t * 1.3 + (o.i || 0) * 0.37) % 3 < 0.12);
    if (o.brow) c += P("M-20-13L-4-5M20-13L4-5", "none", K, 4);
    if (o.hand) c += P(`M34 0q14-6 ${12 + Math.sin(t * 12) * 6}-24`, "none", K, 4);
    return g(x, y, o.s || 1, o.r || 0, c, o.o || 1);
  };
  const blob = "M-24 6Q-28-10-12-12Q-6-24 6-16Q20-20 22-5Q32 8 18 14Q4 24-8 16Q-22 18-24 6Z";
  const frost = (x, y, s = 1) =>
    g(
      x,
      y,
      s,
      0,
      P(blob, "#ff4f9e", "#a80f57", 3) +
        P("M-12 0Q0-10 12 2", "none", "#ffc0dc", 4) +
        R(-10, 4, 10, 4, "#33b6ff", 2) +
        R(6, 6, 4, 9, "#ffe04a", 2) +
        R(3, -10, 9, 4, "#5fe08a", 2),
    );
  /* Sam. o: lx ly bl lid brow mouth sweat y hands noF */
  const sam = (x, y, o = {}) => {
    const m = {
        flat: "M-16 44h32",
        smile: "M-22 38Q0 62 22 38",
        worry: "M-20 50Q-10 38 0 48T20 46",
        grin: "M-30 34Q0 74 30 34Z",
        o: "",
        chew: "",
      }[o.mouth || "flat"],
      b = o.brow || 0,
      h = o.hands || [
        [-92, 215],
        [92, 215],
      ];
    return (
      `<g transform="translate(${x} ${y})">` +
      P("M-100 270Q-104 110-40 98H40Q104 110 100 270Z", "#3c8dd9", K, 4) +
      P("M-22 70V104Q0 124 22 104V70Z", "#d98f62", K, 4) +
      P("M-78-10Q-84-92 0-96Q84-92 78-10Q80 82 0 86Q-80 82-78-10Z", "#f2b48a", K, 4) +
      C(-78, 8, 13, "#f2b48a", SK) +
      C(78, 8, 13, "#f2b48a", SK) +
      P(
        "M-82-8Q-100-74-52-96Q-50-124-18-108Q4-132 26-108Q60-118 62-88Q98-66 82-8Q70-40 52-52Q10-36-30-56Q-68-44-82-8Z",
        "#5b2e1a",
        K,
        4,
      ) +
      eyes(0, 2, 20, o.lx || 0, o.ly || 0, o.bl, o.lid) +
      P(
        `M-40 ${-28 - b * 4}L-10 ${-28 + b * -12 + (b < 0 ? -4 : 0)}M40 ${-28 - b * 4}L10 ${-28 + b * -12 + (b < 0 ? -4 : 0)}`,
        "none",
        "#5b2e1a",
        7,
      ) +
      P("M-4 20Q8 28-2 32", "none", K, 3.5) +
      (o.mouth == "o"
        ? `<ellipse cx="0" cy="50" rx="11" ry="14" fill="#7a1f35" ${SK}/>`
        : o.mouth == "chew"
          ? C(-44, 40, 26, "#f2b48a", SK) + C(44, 40, 26, "#f2b48a", SK) + P("M-10 46q10 6 20 0", "none", K, 4)
          : P(m, o.mouth == "grin" ? "#fff" : "none", K, 4)) +
      (o.noF ? "" : frost(46, 38, 0.95)) +
      (o.sweat != null ? g(-58, L(-50, 70, o.sweat), 1.5, 0, P("M0-14Q12 4 0 10Q-12 4 0-14Z", "#4db8ff", K, 2)) : "") +
      h
        .map((q, i) => {
          const s = i ? 1 : -1;
          return (
            P(`M${s * 80} 150Q${s * (Math.abs(q[0]) + 40)} ${(150 + q[1]) / 2 + 30} ${q[0]} ${q[1]}`, "none", K, 34) +
            P(
              `M${s * 80} 150Q${s * (Math.abs(q[0]) + 40)} ${(150 + q[1]) / 2 + 30} ${q[0]} ${q[1]}`,
              "none",
              "#3c8dd9",
              27,
            ) +
            C(q[0], q[1], 19, "#f2b48a", SK)
          );
        })
        .join("") +
      (o.top || "") +
      "</g>"
    );
  };
  /* Olga: always serious, always in a party hat */
  const olga = (x, y, o = {}) =>
    `<g transform="translate(${x} ${y})">` +
    P("M-90 400V150Q-88 104-36 96H36Q88 104 90 150V400Z", "#8c2f5f", K, 4) +
    P("M-18 66V100Q0 114 18 100V66Z", "#b9764c", K, 4) +
    C(0, -64, 34, "#d8d4de", SK) +
    P("M-66-6Q-70-80 0-82Q70-80 66-6Q64 74 0 78Q-64 74-66-6Z", "#d6996c", K, 4) +
    P("M-70 4Q-78-84 0-88Q78-84 70 4Q58-38 0-46Q-58-38-70 4Z", "#d8d4de", K, 4) +
    eyes(0, 4, 15, o.lx || 0, o.ly || 0, o.bl) +
    P("M-34-20h24M34-20h-24", "none", K, 6) +
    P(o.soft ? "M-14 46Q0 52 14 46" : "M-14 48h28", "none", K, 4) +
    P("M-30-78L4-168L38-76Q4-64-30-78Z", "#33c1b1", K, 4) +
    P("M-20-102L28-100M-10-126L18-126", "none", "#ffe04a", 7) +
    C(4, -168, 12, "#ff4f9e", SK) +
    "</g>";
  /* ---------- board ---------- */
  const BX = 885,
    BIN = {
      inbox: [600, "Inbox", "#1d4ed8"],
      office: [742, "Office", "#166534"],
      news: [884, "News", "#0f766e"],
      unsure: [1026, "Unsure", "#b45309"],
      del: [1168, "Deleted", "#9f1239"],
    };
  const S = (i) => ST[i - 1],
    kk = (t) => E(pr(t, S(7) + 8.7, S(7) + 9.5)),
    cy = (j, t) => [138, L(170, 214, kk(t)), L(262, 290, kk(t)), L(378, 388, kk(t))][j];
  const card = (j, t, o = {}) => {
    const y = cy(j, t),
      f = ["#9f1239", "#334155", "#334155", "#3730a3"][j],
      s = ["Is it about “cake”?", "Is it from Olga?", "Is it a reply?", "AI card"][j],
      h = j == 3 ? 92 : 58;
    let c = R(-125, -h / 2 + 5, 250, h, K, 12) + R(-125, -h / 2, 250, h, f, 12, SK);
    if (j < 3) c += tx(0, 9, s, 26, "#fff");
    else {
      c += eyes(-68, 2, 17, o.lx || 0, o.ly || 0, o.bl) + tx(48, 9, s, 28, "#fff");
      if (o.gl != null)
        c += g(
          -68,
          L(-190, 2, bnc(o.gl)),
          1,
          0,
          C(-20, 0, 23, "none", 'stroke="#ffe04a" stroke-width="6"') +
            C(20, 0, 23, "none", 'stroke="#ffe04a" stroke-width="6"'),
        );
    }
    return g(BX + (o.dx || 0), y, 1, o.r || 0, c);
  };
  const bin = (k, n, t, o = {}) => {
    const [x, l, f] = BIN[k];
    let c = "";
    const m = Math.min(n, 48),
      b = o.b || 0;
    c += R(x - 62 - b, 540, 124 + 2 * b, 130, "#fff8e6", 10, SK);
    for (let i = 0; i < m; i++) {
      const r = i % 4,
        q = Math.floor(i / 4);
      c += env(x - 38 + r * 25 + rnd(i) * 8, 650 - q * (n > 20 ? 11 : 26) - rnd(i + 9) * 5, {
        s: 0.62,
        r: rnd(i) * 30 - 15,
        eyes: o.eyes,
        i,
        t,
        lx: -1,
        hand: o.eyes && i % 7 == 3,
      });
    }
    c += R(x - 65 - b, 628, 130 + 2 * b, 46, f, 8, SK) + tx(x, 660, l, 27, "#fff");
    if (n > 1) c += C(x + 52 + b, 545, 25, "#e6257f", SK) + tx(x + 52 + b, 554, n, 25, "#fff");
    return c;
  };
  /* route through the tree: n = matching card, b = bin */
  const route = (n, b, t, k = 0) => {
    const w = [[0, BX, -60, 0]],
      first = kk(t) > 0.5 ? 0 : 1,
      mk = [];
    let T = 0;
    const ad = (d, x, y, h) => {
      T += d;
      w.push([T, x, y, h]);
    };
    for (let j = first; j <= n; j++) {
      const y = cy(j, t) - (j == 3 ? 70 : 53);
      ad(j == first ? 0.5 : 0.32, BX, y, j == first ? 0 : 12);
      mk.push([T, j, j == n]);
      if (j < n) {
        ad(0.3, BX + (j % 2 ? 160 : -160), y + 18, 45);
      }
    }
    const x = BIN[b][0];
    if (b == "news") {
      ad(0.4, BX + 150, cy(3, t) - 20, 50);
      ad(0.35, x, 520, 20);
    } else ad(0.5, x, cy(n, t) - 10, 70);
    ad(0.35, x, 600, 0);
    return { w, mk, T };
  };
  const at = (r, u) => {
    if (u <= 0) return null;
    for (let i = 1; i < r.w.length; i++) {
      const A = r.w[i - 1],
        B = r.w[i];
      if (u < B[0]) {
        const p = (u - A[0]) / (B[0] - A[0]),
          f = B[3] ? p : p * p;
        return [L(A[1], B[1], p), L(A[2], B[2], f) - 4 * B[3] * p * (1 - p)];
      }
    }
    return null;
  };
  /* travel with a pause of h seconds on the matching card */
  const hold = (r, u, h) => {
    const m = r.mk[r.mk.length - 1][0];
    return u < m ? u : u < m + h ? m - 0.001 : u - h;
  };
  const tags = (r, u, t) =>
    r.mk
      .map(([T, j, y]) => {
        const p = u - T;
        return p > 0 && p < 0.8
          ? g(
              BX + (j % 2 || y ? 165 : -165),
              cy(j, t) - 8,
              back(cl(p * 6)),
              0,
              R(-36, -24, 72, 46, y ? "#1f9d4d" : "#fff", 10, SK) + tx(0, 9, y ? "Yes" : "No", 28, y ? "#fff" : K),
            )
          : "";
      })
      .join("");
  const letter = (x, y, p, l, o = {}) =>
    p <= 0
      ? ""
      : g(
          x,
          y,
          back(cl(p)) * (o.s || 1),
          o.r || -2,
          R(-230, -110, 460, 220, K, 10) +
            R(-236, -118, 460, 220, "#fff", 10, SK) +
            R(-236, -118, 460, 52, o.f || "#ffe9a8", 10, SK) +
            tx(-216, -82, l[0], 27, K, "start") +
            l
              .slice(1)
              .map((s, i) => tx(-6, (l.length > 2 ? -8 : 14) + i * 48, s, o.n || 38))
              .join(""),
        );
  const bub = (x, y, p, s, o = {}) => {
    if (p <= 0) return "";
    const w = s.length * (o.n || 28) * 0.54 + 44;
    return g(
      x,
      y,
      back(cl(p)),
      0,
      P("M-8 18L-26 50L20 20Z", "#fff", K, 3) + R(-w / 2, -30, w, 56, "#fff", 16, SK) + tx(0, 9, s, o.n || 28),
    );
  };
  /* ---------- camera ---------- */
  const CAM = [
    [0, 640, 360, 1],
    [4.6, 300, 370, 1.75],
    [S(2) - 0.1, 640, 360, 1],
    [S(3) + 4.1, 760, 420, 1.3],
    [S(3) + 7.3, 270, 340, 1.8],
    [S(4), 640, 360, 1],
    [S(4) + 2.2, 900, 340, 1.6],
    [S(4) + 7.2, 820, 380, 2.1],
    [S(4) + 9.2, 260, 330, 2.2],
    [S(5), 640, 360, 1],
    [S(5) + 1.9, 960, 400, 1.45],
    [S(5) + 6.7, 250, 330, 2.1],
    [S(6), 640, 360, 1],
    [S(7), 640, 360, 1],
    [S(8), 640, 360, 1],
    [S(8) + 7.8, 480, 480, 1.6],
    [S(9), 640, 360, 1],
    [S(9) + 7.4, 1040, 560, 1.9],
    [S(10), 640, 360, 1],
    [S(12) + 8.8, 340, 350, 1.55],
  ];
  const cam = (t) => {
    let i = CAM.length - 1;
    while (i && t < CAM[i][0]) i--;
    const B = CAM[i],
      A = CAM[Math.max(0, i - 1)],
      p = E(pr(t, B[0], B[0] + 0.55));
    return [1, 2, 3].map((n) => L(A[n], B[n], p));
  };
  /* ---------- the room ---------- */
  const flag = (t) => {
    const d = t > S(9) ? 34 : t > S(6) ? 14 : 0;
    return (
      `<g transform="rotate(${d} 40 60)">` +
      P("M40 60Q250 92 490 60", "none", K, 4) +
      [..."HAPPY BIRTHDAY OLGA"]
        .map((c, i) =>
          c == " "
            ? ""
            : P(
                `M${52 + i * 23} ${66 + Math.sin((i / 18) * 3.14) * 13}h21v24l-10.5 10l-10.5-10z`,
                ["#ff4f9e", "#33c1b1", "#fff"][i % 3],
                K,
                2,
              ) + tx(62.5 + i * 23, 86 + Math.sin((i / 18) * 3.14) * 13, c, 19),
        )
        .join("") +
      "</g>"
    );
  };
  const phot = (n) => {
    /* security camera pictures */
    const f =
      n == 1 ? { mouth: "chew", ly: 0.6 } : n == 2 ? { mouth: "o", brow: 1 } : { mouth: "grin", lx: 0.8, ly: 0.8 };
    return (
      `<g clip-path="url(#film-photo)">` +
      R(250, 70, 780, 560, "#9fb3a8") +
      R(250, 480, 780, 150, "#7d9187") +
      R(780, 130, 190, 250, "#e8efe9", 6, SK) +
      C(800, 260, 7, K) +
      tx(510, 170, "HAPPY BIRTHDAY OLGA", 30, K) +
      sam(600, 330, {
        ...f,
        noF: n == 0,
        hands:
          n == 1
            ? [
                [-20, 95],
                [110, 190],
              ]
            : [
                [-95, 205],
                [95, 205],
              ],
      }) +
      g(
        600,
        535,
        1,
        0,
        n == 0
          ? P("M-105-10h210v70h-210z", "#ff8fc0", K, 4) +
              P("M-105-10q18 34 35 0q18 34 35 0q18 34 35 0q18 34 35 0q18 34 35 0q18 34 35 0", "#fff", K, 3) +
              tx(0, 48, "OLGA", 36, "#fff") +
              P("M0-12v-34", "none", "#33b6ff", 9) +
              C(0, -54, 8, "#ffb400")
          : n == 1
            ? P("M-105-10h95l-14 24l16 20l-10 26h-87z", "#ff8fc0", K, 4) + tx(-62, 46, "OL", 34, "#fff")
            : R(-120, 54, 240, 10, "#fff", 5, SK) + C(-40, 48, 5, "#ff8fc0") + C(30, 49, 4, "#ff8fc0"),
      ) +
      R(250, 70, 780, 560, "#1c4a35", 0, 'opacity=".22"') +
      C(286, 106, 11, "#ff2b2b") +
      tx(306, 116, "REC  Kitchen", 28, "#fff", "start") +
      tx(1005, 116, ["12:01", "12:02", "12:03"][n], 28, "#fff", "end") +
      tx(272, 606, ["Photo 1 of 3", "Photo 2 of 3", "Photo 3 of 3"][n], 28, "#fff", "start") +
      "</g>" +
      R(250, 70, 780, 560, "none", 4, 'stroke="#fff" stroke-width="14"')
    );
  };
  const win = (title, p, body) =>
    p <= 0
      ? ""
      : g(
          885,
          350,
          back(cl(p)),
          0,
          R(-340, -250, 690, 510, K, 16) +
            R(-350, -260, 690, 510, "#fffdf6", 16, SK) +
            R(-350, -260, 690, 64, "#3730a3", 16, SK) +
            tx(-326, -217, title, 32, "#fff", "start") +
            body,
        );
  const btn = (x, y, w, s, f, dn) =>
    R(x - w / 2, y - 28 + (dn ? 5 : 0), w, 58, f, 12, SK) + tx(x, y + 11 + (dn ? 5 : 0), s, 29, "#fff");
  /* ---------- counters ---------- */
  const flow = (u, s, d, n) => Math.floor(cl((u - s) / d) * n);
  /* ---------- one frame ---------- */
  function draw(t) {
    let i = SC.length;
    while (i > 1 && t < S(i)) i--;
    const u = t - S(i),
      bl = t % 3.7 < 0.13;
    let w = "",
      o = "",
      f = "";
    /* wall */
    w += R(-500, -400, 2300, 1500, "#ffcf4a") + R(-500, 560, 2300, 700, "#c9793a") + P("M-500 560H1800", "none", K, 4);
    const wo = i == 6 ? L(-60, 270, pr(u, 1, 7)) : i == 8 && u > 2 ? 100 : -200;
    w +=
      R(24, 130, 150, 180, "#bfe9ff", 4, SK) +
      `<g clip-path="url(#film-window)">${wo > -100 ? g(wo, 240, 0.62, 0, olga(0, 0, { lx: i == 8 ? 0.9 : 0, bl })) : ""}</g>` +
      P("M99 130V310", "none", K, 4) +
      R(18, 124, 162, 192, "none", 6, `stroke="${K}" stroke-width="8"`) +
      flag(t);
    /* Sam */
    let sm = { bl },
      sx = 250,
      sy = 330;
    const type = {
      hands: [
        [-60, 205 + Math.sin(t * 30) * 7],
        [60, 205 - Math.sin(t * 30) * 7],
      ],
    };
    if (i == 1) ((sm.lx = 0), (sm.ly = u < 4.6 ? -0.8 : 0));
    if (i == 1 && u > 6.6) sm.lx = 0.9;
    if (i == 2)
      ((sm = { bl, lx: 0.9, ly: u < 1 ? -0.9 : 0, mouth: u > 0.7 && u < 2.6 ? "o" : "flat", brow: u < 2.6 ? 1 : 0 }),
        (sy -= u > 0.65 && u < 1.1 ? Math.sin(((u - 0.65) / 0.45) * 3.14) * 45 : 0));
    if (i == 3)
      ((sm =
        u < 4
          ? { bl, lx: 0.9, mouth: "smile" }
          : { lx: u > 8.4 ? -0.9 : u > 7.6 ? 0.9 : 0.9, brow: 1, mouth: "worry", ly: 0.2 }),
        (sy += u > 7.4 ? E(pr(u, 8, 9.6)) * 55 : 0));
    if (i == 4) sm = u < 7.2 ? { lx: 0.9, brow: 0.5, bl } : { lx: u > 10.6 ? -0.9 : 0.9, brow: 1, mouth: "worry" };
    if (i == 5) sm = { lx: 0.9, brow: 1, mouth: "worry", sweat: u > 6.7 ? pr(u, 7.2, 9.2) : null, bl: 0 };
    if (i == 6) sm = u < 8.6 ? { lx: 0.9, brow: 1, mouth: "o", bl } : { lx: -0.9, ly: -0.6, brow: 0.4, mouth: "flat" };
    if (i == 7) sm = u < 4 ? { lx: 0.7, ly: 0.7, ...type } : { lx: 0.9, lid: 1, mouth: "smile", bl };
    if (i == 8)
      sm =
        u < 5.4
          ? {
              lx: 0.9,
              mouth: "grin",
              lid: 1,
              hands: [
                [-92, 215],
                [120, 60 + Math.sin(t * 14) * 16],
              ],
            }
          : u < 7.4
            ? { bl: u < 5.7, mouth: "flat", lx: 0.9, ly: 0.7 }
            : { lx: 0.9, ly: 0.8, mouth: "worry", brow: 1 };
    if (i == 9) ((sm = { lid: 1, mouth: u % 5 > 2 && u % 5 < 3.4 ? "flat" : "smile", lx: 0, bl }), (sm.cup = 1));
    if (i == 10)
      sm =
        u < 9.6
          ? { bl: u < 8.6, mouth: "smile", cup: 1 }
          : { lx: u < 10.6 ? 0.9 : 0.9, ly: -0.4, brow: 1, mouth: "worry", cup: 1 };
    if (i == 11) sm = { lx: u < 3 ? 0.9 : 0, brow: 1, mouth: "worry" };
    if (i == 12)
      sm =
        u < 3.2
          ? { lx: 0.6, ly: 0.7, mouth: "flat", ...type }
          : u < 8.8
            ? { lx: 0.9, brow: 1, mouth: "worry" }
            : u < 10.4
              ? { lx: 0.9, ly: 0.7 }
              : u < 11.6
                ? { lx: 0 }
                : u < 13.2
                  ? {
                      lx: 0.6,
                      ly: 0.7,
                      hands: [
                        [-92, 215],
                        [L(92, 50, E(pr(u, 11.8, 12.6))), L(215, 46, E(pr(u, 11.8, 12.6)))],
                      ],
                    }
                  : u < 14.8
                    ? {
                        noF: 1,
                        lx: 0,
                        mouth: "o",
                        hands: [
                          [-92, 215],
                          [L(50, 8, E(pr(u, 13.2, 13.9))), L(46, 66, E(pr(u, 13.2, 13.9)))],
                        ],
                        top: frost(
                          L(50, 8, E(pr(u, 13.2, 13.9))),
                          L(30, 50, E(pr(u, 13.2, 13.9))),
                          u > 14.3 ? 0.01 : 0.7,
                        ),
                      }
                    : { noF: 1, mouth: "smile", bl, lid: 1 };
    if (sm.cup) {
      const q = u % 5 > 2 && u % 5 < 3.4 && !(i == 10 && u > 8.6) ? 1 : 0,
        hx = q ? 34 : 96,
        hy = q ? 92 : 170;
      sm.hands = [
        [-92, 215],
        [hx, hy],
      ];
      sm.top = g(hx - 14, hy - 22, 1, q ? -18 : 0, R(-22, -20, 44, 44, "#fff", 6, SK) + tx(0, 14, "S", 28, "#e6257f"));
    }
    /* Olga rises behind Sam */
    let oy = null,
      ol = {};
    if (i == 10 && u > 5.2) ((oy = L(760, 235, E(pr(u, 5.2, 8.2)))), (ol = { lx: u < 8.8 ? -0.9 : 0.9, ly: 0.3 }));
    if (i == 11) ((oy = 235), (ol = { lx: u < 3 ? 0.9 : -0.9 }));
    if (i == 12)
      ((oy = 235),
        (ol = { lx: u > 13.2 ? -0.9 : u < 8.6 ? 0.9 : -0.9, ly: 0.2, bl: u > 14.9 && u < 15.3, soft: u > 15.4 }));
    if (oy != null) w += olga(430, oy, ol);
    w += sam(sx, sy, sm);
    /* desk, laptop, evidence */
    w +=
      R(-500, 575, 1010, 500, "#8a4b22", 0, SK) +
      R(-500, 560, 1025, 30, "#a95f2e", 6, SK) +
      P("M165 470h170l12 92h-194z", "#c9ced6", K, 4) +
      C(250, 515, 11, "#fff", SK) +
      R(420, 505, 46, 58, "#33c1b1", 6, SK) +
      P("M430 505l-6-44M442 505v-52", "none", K, 6) +
      P("M456 505l6-50M455 455l-3-20M462 455v-22M469 455l3-20", "none", "#8e97a3", 5) +
      C(462, 436, 8, "#ff4f9e");
    w +=
      P("M30 622h110l-12 98h-86z", "#6d7683", K, 4) +
      g(86, 606, 1, -14, R(-50, -28, 100, 48, "#fff", 4, SK) + tx(0, 4, "OLGA", 26, "#e6257f")) +
      (i == 7 || i == 9 ? C(110, 600 + ((t * 70) % 110), 4, "#33b6ff") : "");
    if (i == 12 && u > 9) {
      const p = E(pr(u, 9, 9.8));
      w +=
        P(`M400 440Q360 500 ${L(420, 365, p)} 455`, "none", K, 32) +
        P(`M400 440Q360 500 ${L(420, 365, p)} 455`, "none", "#8c2f5f", 25) +
        C(L(420, 365, p), 455, 17, "#d6996c", SK) +
        P(`M${L(420, 365, p) - 46} 398l48-6l6 50l-50 8z`, "#fff", K, 3);
    }
    /* paper pile */
    if (i == 1 || (i == 2 && u < 2.4)) {
      const dn = i == 2 ? pr(u, 0.7, 1.9) ** 2 * 600 : 0;
      for (let n = 0; n < 110; n++) {
        const q = n / 110,
          r = Math.floor(n / 11),
          x = 250 + ((n % 11) - 5) * 46 * (1 - r * 0.045) + rnd(n) * 20 - 10,
          y = 600 - r * 19 - rnd(n + 5) * 10,
          ld = 0.3 + q * 3.6,
          p = i == 1 ? pr(u, ld - 0.55, ld) : 1;
        if (p > 0)
          w += env(
            x + (dn ? ((x - 250) * dn) / 500 : 0),
            L(-120, y, p * p) + dn - (i == 2 && u > 0.65 ? Math.sin(cl((u - 0.65) / 0.5) * 3.14) * 60 * rnd(n) : 0),
            { r: rnd(n + 2) * 50 - 25, s: 1.05 },
          );
      }
      if (i == 1 && u > 4) w += g(250, L(-100, 212, bnc(pr(u, 4, 4.6))), 1, -6, '<use href="#film-envelope"/>');
    }
    /* board */
    const by = i == 1 ? -900 : i == 2 ? L(-900, 0, bnc(pr(u, 0.1, 1.1))) : 0;
    if (i > 1) {
      let b =
        P("M740-60h290l-90 100h-110z", "#33c1b1", K, 4) +
        R(518, 28, 738, 668, K, 22) +
        R(512, 18, 738, 668, "#f3dcae", 22, `stroke="${K}" stroke-width="5"`) +
        P("M825 18h120l-14 40h-92z", "#33c1b1", K, 4);
      for (let y = 0; y < 5; y++)
        for (let x = 0; x < 11; x++) {
          const X = 560 + x * 65 + (y % 2) * 28;
          if (X < 1235) b += C(X, 95 + y * 90, 6, "#c49a55");
        }
      let gl = null,
        al = { lx: 0 };
      if (i == 4) {
        gl = pr(u, 2.6, 3.3);
        al = u < 4.4 ? { lx: 0, ly: -0.8 } : u > 7.2 ? { lx: -1, ly: 0.1 } : { ly: 0.8 };
      }
      if (i > 4) gl = 1;
      if (i == 5) al = u < 3.2 ? { ly: -0.8, lx: Math.sin(u * 5) } : { lx: 0.7, ly: 0.8 };
      if (kk(t) > 0 || i > 7) {
        const p = i == 7 ? E(pr(u, 8.4, 9.3)) : 1;
        b += g(L(-300, 0, p), L(200, 0, p), 1, 0, card(0, t));
      }
      const og = i == 7 && u > 8.9 ? Math.sin(u * 9) * 3 * (1 - pr(u, 9, 11)) : 0;
      b += card(1, t, { r: og }) + card(2, t) + card(3, t, { ...al, gl, bl });
      /* state of the bins */
      const n6 = i == 6 ? 1 + flow(u, 2.6, 5.2, 46) : 47,
        ib =
          i < 3 || (i == 3 && u < 3.2)
            ? 0
            : i < 6
              ? 1
              : i == 6
                ? n6
                : i == 7
                  ? 47
                  : i == 8
                    ? u > 3.6
                      ? 48
                      : 47
                    : i == 9
                      ? 48
                      : i == 10
                        ? 48 + flow(u, 10.5, 2.6, 46)
                        : i == 11 && u < 1.6
                          ? 94
                          : 95;
      const dl = i < 9 ? 0 : i == 9 ? flow(u, 2.2, 4.4, 46) : i == 10 ? 46 - flow(u, 9.4, 2.6, 46) : 0;
      b +=
        bin("inbox", ib, t, { b: cl((ib - 20) / 60) * 14, eyes: i == 8 && u > 7.6 }) +
        bin("office", i > 4 || (i == 4 && u > 6.6) ? 1 : 0, t) +
        bin("news", i > 2 || (i == 2 && u > 8.9) ? 1 : 0, t) +
        bin("unsure", i > 5 || (i == 5 && u > 5.4) ? 1 : 0, t) +
        bin("del", dl, t, { eyes: 1 });
      if (i >= 8) {
        const m =
          i == 8
            ? ["Practice mode", "#b45309"]
            : i < 10 || (i == 10 && u < 9.3)
              ? i == 9 && u < 0.7
                ? ["Practice mode", "#b45309"]
                : ["Live moves", "#1f9d4d"]
              : ["Sorting paused", "#c81e1e"];
        b += g(
          640,
          72,
          i == 9 && u > 0.6 && u < 1 ? 1.25 : 1,
          2,
          R(-108, -30, 216, 58, m[1], 10, SK) + tx(0, 10, m[0], 28, "#fff"),
        );
      }
      /* moving mail */
      const one = (n, bn, s, h, op = {}) => {
        const r = route(n, bn, t),
          uu = hold(r, u - s, h),
          q = at(r, uu);
        return (q ? env(q[0], q[1], { t, ...op }) : "") + tags(r, u - s < r.mk[r.mk.length - 1][0] ? u - s : u - s, t);
      };
      if (i == 2) b += one(3, "news", 4.6, 0, { eyes: 1, s: 1.1 });
      if (i == 3) b += one(1, "inbox", 1.2, 0.8, { eyes: 1, brow: 1, s: 1.2 });
      if (i == 4) b += one(3, "office", 0.4, 3.4, { s: 1.2, eyes: u < 2.4 });
      if (i == 5)
        b += one(3, "unsure", 0.2, 2.2, {
          s: 1.2,
          eyes: u < 1.9,
          r: u > 2 && u < 3.8 ? Math.sin(u * 6) * 170 * 0 + Math.floor((u - 2) * 3) * 90 : 0,
        });
      const st = (s, d, n, fn) => {
        let z = "";
        for (let k = 0; k < n; k++) z += fn(u - s - (k * d) / n, k);
        return z;
      };
      if (i == 6)
        b += st(0.9, 5.2, 46, (q, k) => {
          const r = route(2, "inbox", t),
            a = at(r, q);
          return a ? env(a[0] + (rnd(k) - 0.5) * 24, a[1], { t, i: k, legs: 1, eyes: 1, s: k == 45 ? 0.6 : 0.9 }) : "";
        });
      if (i == 8) {
        const r = route(0, "del", t),
          a = at(r, u - 1.6);
        if (a) b += env(a[0], a[1], { t, eyes: 1, o: 0.4, s: 1.2 });
        b += tags(r, u - 1.6, t);
        if (u > 1.6 && u < 3.8) {
          const p = pr(u, 2, 3.7);
          b += env(L(BX, 600, E(p)), u < 2 ? L(-50, 85, pr(u, 1.6, 2)) : L(85, 590, p) - Math.sin(p * 3.14) * 30, {
            t,
            eyes: 1,
            legs: 1,
            brow: 1,
            s: 1.1,
          });
        }
        if (u > 5.4)
          b += env(545, 500 - Math.abs(Math.sin(u * 7)) * 6, { t, eyes: 1, legs: 1, brow: 1, lx: -1, s: 1.35 });
      }
      if (i == 9)
        b += st(0.9, 4.4, 46, (q, k) => {
          const r = route(0, "del", t),
            a = at(r, q);
          return a ? env(a[0] + (rnd(k) - 0.5) * 24, a[1], { t, i: k, legs: 1, eyes: 1, s: 0.9 }) : "";
        });
      if (i == 10)
        b += st(9.4, 2.6, 46, (q, k) => {
          const p = q / 1.1;
          return p > 0 && p < 1
            ? env(L(1168, 600, p), L(560, 500, Math.sin(p * 3.14)) - Math.abs(Math.sin(q * 16)) * 14, {
                t,
                i: k,
                legs: 1,
                eyes: 1,
                lx: -1,
                s: 0.85,
              })
            : "";
        });
      if (i == 11 && u < 1.7) {
        const p = pr(u, 0.3, 1.6);
        b += env(L(BX, 600, p), L(-60, 590, p * p), { t, eyes: 1, s: 1.2 });
      }
      f += `<g transform="translate(0 ${by})">${b}</g>`;
    }
    /* scene extras, in the room */
    if (i == 3) {
      f += letter(860, 300, u > 4.3 && u < 7.4 ? (u - 4.3) * 4 : 0, ["From: Olga", "Who ate my", "birthday cake?"], {
        n: 44,
      });
    }
    if (i == 4)
      f += letter(
        900,
        222,
        u > 3.4 && u < 6 ? (u - 3.4) * 4 : 0,
        ["Subject: Kitchen", "Why is there cake", "on the printer?"],
        { s: 0.8, n: 42, f: "#dfe3ff" },
      );
    if (i == 5)
      f +=
        letter(930, 250, u > 2 && u < 4.6 ? (u - 2) * 4 : 0, ["Subject: Hello", "Is it gone?"], {
          s: 0.72,
          n: 58,
          f: "#fdf3e4",
        }) + (u > 3 && u < 6 ? g(700, 370, back(cl((u - 3) * 4)), 0, tx(0, 20, "?", 110, "#b45309")) : "");
    if (i == 6) {
      const B = [
        [2.6, 700, 150, "Not me."],
        [3.3, 1080, 190, "Also not me."],
        [4.1, 690, 350, "Was it a good cake?"],
        [4.9, 1000, 268, "Please stop replying to all."],
        [5.7, 760, 470, "I agree. Please stop."],
        [6.5, 1080, 470, "I also agree."],
      ];
      if (u < 8.4) B.forEach((q) => (f += bub(q[1], q[2], (u - q[0]) * 5, q[3])));
      else f += letter(890, 320, (u - 8.6) * 4, ["From: Sam", "What is a cake?"], { s: 1.25, n: 50 });
    }
    if (i == 7 && u < 8.4) {
      const s = "Delete every email about cake.",
        n = flow(u, 0.8, 2.8, s.length),
        p = u > 8 ? 1 - (u - 8) * 3 : (u - 0.1) * 4;
      f += win(
        "Rule Assistant",
        p,
        R(-310, -160, 610, 76, "#fff", 12, SK) +
          tx(-290, -111, s.slice(0, n) + (u % 1 < 0.5 ? "|" : ""), 33, K, "start", 600) +
          (u > 4.2
            ? tx(-310, -30, "Your new card:", 29, K, "start", 600) +
              g(
                -5,
                38,
                back(cl((u - 4.2) * 4)),
                0,
                R(-290, -36, 580, 74, "#9f1239", 12, SK) + tx(0, 12, "Is it about “cake”?  Delete it", 35, "#fff"),
              ) +
              (u < 6.2
                ? btn(-5, 165, 300, "Looks good", "#166534", u > 5.9)
                : btn(-5, 165, 300, "Publish", "#1d4ed8", u > 7.3 && u < 7.6))
            : ""),
      );
    }
    if (i == 10 && u < 9.5) {
      const p = u > 9.1 ? 1 - (u - 9.1) * 3 : (u - 0.1) * 4;
      f += win(
        "Activity: Sam",
        p,
        [0, 1, 2]
          .map(
            (n) =>
              g(-310, -150 + n * 66, 1, 0, "") +
              R(-310, -172 + n * 66, 610, 56, "#fdf2f4", 10, SK) +
              tx(-292, -134 + n * 66, "RE: My birthday cake", 29, K, "start", 600) +
              tx(284, -134 + n * 66, "Deleted", 27, "#9f1239", "end"),
          )
          .join("") +
          tx(-5, 62, "and 43 more", 30, K, "middle", 600) +
          btn(-5, 150, 430, "Undo and pause sorting", "#c81e1e", u > 8.8),
      );
    }
    if (i == 10 && u > 8 && u < 10.4) {
      const q = E(pr(u, 8.1, 8.8)) * (1 - E(pr(u, 9.5, 10.3))),
        X = L(470, 790, q),
        Y = L(440, 508, q);
      f +=
        P(`M475 420Q${L(500, 620, q)} ${L(500, 360, q)} ${X} ${Y}`, "none", K, 36) +
        P(`M475 420Q${L(500, 620, q)} ${L(500, 360, q)} ${X} ${Y}`, "none", "#8c2f5f", 29) +
        C(X, Y, 20, "#d6996c", SK) +
        P(`M${X} ${Y}l34 4`, "none", K, 17) +
        P(`M${X} ${Y}l34 4`, "none", "#d6996c", 11);
    }
    if (i == 11) {
      if (u > 1.9 && u < 3.4)
        f += letter(885, 320, (u - 1.9) * 4, ["From: Security", "3 photos attached"], { s: 1.2, n: 46 });
      if (u >= 3.4) {
        const n = u < 6.2 ? 0 : u < 8.8 ? 1 : 2;
        o = R(0, 0, 1280, 720, K, 0, 'opacity=".8"') + phot(n);
      }
    }
    if (i == 12 && u < 8.8) {
      const s = "Write an apology to Olga.",
        n = flow(u, 0.7, 2.3, s.length),
        p = u > 8.4 ? 1 - (u - 8.4) * 3 : (u - 0.1) * 4;
      f += win(
        "Rule Assistant",
        p,
        R(-310, -150, 610, 80, "#fff", 12, SK) +
          tx(-290, -98, s.slice(0, n) + (u % 1 < 0.5 ? "|" : ""), 36, K, "start", 600) +
          (u > 4.2
            ? g(
                -5,
                70,
                back(cl((u - 4.2) * 4)),
                0,
                R(-300, -85, 600, 180, "#eef0fb", 16, SK) +
                  tx(0, -10, "No.", 58) +
                  tx(0, 54, "This one is yours, Sam.", 38, K, "middle", 600),
              )
            : ""),
      );
    }
    if (i == 12 && u > 17.6) {
      const p = E(pr(u, 17.6, 18.3));
      o =
        `<g transform="translate(0 ${L(760, 0, p)})">` +
        R(0, 0, 1280, 760, "#ffcf4a") +
        frost(640, 170, 4.2) +
        tx(640, 400, "Mailchute", 130) +
        tx(640, 480, "Every email in the right place.", 44, "#9c1257") +
        env(420, 590, { t, eyes: 1, legs: 1, s: 1.6, lx: 0.8 }) +
        env(640, 590, { t, eyes: 1, legs: 1, s: 1.6, i: 2, lx: 0.8 }) +
        env(860, 590, { t, eyes: 1, legs: 1, s: 1.6, i: 4, lx: -0.8 }) +
        "</g>";
    }
    let [cx, cY, z] = cam(t);
    if (i == 2 && u > 0.65 && u < 1.2 && !calm) cY += Math.sin(u * 70) * 12 * (1.2 - u);
    W.setAttribute("transform", `translate(640 360) scale(${z}) translate(${-cx} ${-cY})`);
    paint(W, w + f);
    paint(O, o);
    let c = "";
    for (const [s, x] of SC[i - 1][1]) if (u >= s) c = x;
    if ($("cap").textContent !== c) $("cap").textContent = c;
  }
  /* ---------- sound: tiny synth ---------- */
  let ac,
    out,
    on = true;
  const calm = matchMedia("(prefers-reduced-motion:reduce)").matches;
  const tone = (f, d = 0.12, ty = "triangle", v = 0.2, to = f) => {
    if (!ac || !on) return;
    const o = ac.createOscillator(),
      n = ac.createGain(),
      T = ac.currentTime;
    o.type = ty;
    o.frequency.setValueAtTime(f, T);
    o.frequency.exponentialRampToValueAtTime(to, T + d);
    n.gain.setValueAtTime(v, T);
    n.gain.exponentialRampToValueAtTime(0.001, T + d);
    o.connect(n).connect(out);
    o.start(T);
    o.stop(T + d);
  };
  const X = {
    tick: () => tone(900, 0.05, "square", 0.05),
    thud: () => tone(130, 0.35, "sine", 0.6, 40),
    ding: () => (tone(1046, 0.4), setTimeout(() => tone(1568, 0.5), 110)),
    no: () => tone(320, 0.1, "square", 0.07),
    gulp: () => tone(240, 0.25, "sine", 0.45, 80),
    pop: () => tone(420, 0.12, "sine", 0.35, 900),
    step: () => tone(620, 0.04, "triangle", 0.12, 300),
    click: () => tone(1400, 0.05, "square", 0.14),
    wooo: () => tone(380, 0.9, "sine", 0.2, 760),
    down: () => tone(520, 0.8, "sawtooth", 0.09, 90),
    drip: () => tone(1300, 0.12, "sine", 0.3, 500),
    shot: () => (tone(2200, 0.06, "square", 0.12), setTimeout(() => tone(1500, 0.07, "square", 0.12), 80)),
    boop: () => tone(220, 0.35, "square", 0.1, 165),
    end: () => [523, 659, 784, 1046].forEach((f, i) => setTimeout(() => tone(f, 0.5), i * 130)),
  };
  const EV = [];
  const ev = (i, ...l) => l.forEach(([s, n]) => EV.push([S(i) + s, n])),
    rep = (i, s, d, n, k) => {
      for (let q = 0; q < n; q++) EV.push([S(i) + s + (q * d) / n, k]);
    };
  rep(1, 0.4, 3.6, 22, "step");
  ev(1, [4.4, "thud"], [5.2, "pop"]);
  ev(2, [0.65, "thud"], [5.1, "no"], [5.7, "no"], [6.4, "ding"]);
  ev(3, [1.7, "ding"], [4.3, "pop"], [7.6, "gulp"]);
  ev(4, [0.9, "no"], [1.5, "no"], [3, "pop"], [3.5, "pop"], [7.3, "drip"], [9.5, "gulp"]);
  ev(5, [0.7, "no"], [1.3, "no"], [3, "wooo"], [5.4, "pop"], [7.6, "drip"]);
  rep(6, 1.4, 5.2, 46, "step");
  ev(6, [2.6, "pop"], [3.3, "pop"], [4.1, "pop"], [4.9, "pop"], [5.7, "pop"], [6.5, "pop"], [8.6, "thud"]);
  rep(7, 0.8, 2.8, 22, "tick");
  ev(7, [4.2, "pop"], [5.9, "click"], [7.3, "click"], [9.2, "thud"]);
  ev(8, [2.1, "ding"], [2.5, "wooo"], [5.5, "thud"], [8, "boop"]);
  ev(9, [0.65, "click"]);
  rep(9, 1.4, 4.4, 46, "step");
  ev(10, [0.2, "pop"], [5.4, "wooo"], [8.8, "click"], [9.2, "down"]);
  rep(10, 9.5, 2.6, 46, "step");
  ev(11, [1.6, "thud"], [1.9, "pop"], [3.4, "shot"], [6.2, "shot"], [8.8, "shot"]);
  rep(12, 0.7, 2.3, 18, "tick");
  ev(12, [4.2, "boop"], [9.2, "pop"], [12.6, "pop"], [14.3, "gulp"], [17.7, "end"]);
  /* bass line; it stops when Olga appears, because silence is worse */
  const BA = [131, 0, 196, 0, 165, 0, 196, 220, 147, 0, 220, 0, 175, 0, 196, 0];
  for (let q = 0; q * 0.28 < S(10) + 5.2; q++) if (BA[q % 16]) EV.push([q * 0.28, BA[q % 16]]);
  EV.sort((a, b) => a[0] - b[0]);
  /* ---------- player ---------- */
  let T = 0,
    run = false,
    last = 0,
    started = false;
  const POSTER = 5.8;
  $("seek").max = END;
  const ui = () => {
    $("play").textContent = run ? "Pause" : T >= END ? "Again" : "Play";
    $("big").classList.toggle("is-started", started);
  };
  const show = () => {
    draw(started ? Math.min(T, END - 0.01) : POSTER);
    $("seek").value = T;
    $("seek").setAttribute("aria-valuetext", Math.floor(T) + " of " + END + " seconds");
  };
  const loop = (n) => {
    if (!run) return;
    const d = Math.min(0.1, (n - last) / 1000) * +$("speed").value;
    last = n;
    const p = T;
    T += d;
    for (const [s, k] of EV) if (s >= p && s < T) typeof k == "number" ? tone(k, 0.2, "triangle", 0.11) : X[k]();
    if (T >= END) {
      T = END;
      run = false;
      ui();
    }
    show();
    if (run) requestAnimationFrame(loop);
  };
  const go = (v = !run) => {
    if (v) {
      if (!ac)
        try {
          ac = new AudioContext();
          out = ac.createGain();
          out.gain.value = 0.6;
          out.connect(ac.destination);
        } catch {}
      ac?.resume().catch(() => {});
      if (T >= END) T = 0;
      started = true;
      if (!run) {
        run = true;
        last = performance.now();
        requestAnimationFrame(loop);
      }
    } else run = false;
    ui();
  };
  $("play").onclick = $("big").onclick = () => go();
  $("seek").oninput = (e) => {
    started = true;
    T = +e.target.value;
    ui();
    show();
  };
  $("snd").onclick = (e) => {
    on = !on;
    e.target.textContent = on ? "Sound on" : "Sound off";
    e.target.setAttribute("aria-pressed", on);
  };
  $("full").onclick = () => {
    const p = document.fullscreenElement ? document.exitFullscreen() : $("film").requestFullscreen?.();
    p?.catch(() => {});
  };
  $("player").hidden = false;
  ui();
  show();
})();

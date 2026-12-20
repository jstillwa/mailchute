import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(__dirname, "..", "..");

const VIEWPORT = { width: 1280, height: 720 };
const VERTICAL_DRIFT_TOLERANCE_PX = 4;
const HORIZONTAL_DRIFT_TOLERANCE_PX = 2;
const SERVER_STARTUP_TIMEOUT_MS = 15_000;
const CHROME_STARTUP_TIMEOUT_MS = 15_000;
const CDP_CALL_TIMEOUT_MS = 15_000;
const ACTION_SETTLE_TIMEOUT_MS = 10_000;

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.unref();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      server.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

function stopProcess(proc, timeoutMs = 3000) {
  if (!proc || proc.exitCode !== null || proc.signalCode !== null) {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    let settled = false;
    const done = () => {
      if (settled) return;
      settled = true;
      clearTimeout(killTimer);
      clearTimeout(hardTimer);
      proc.off("exit", done);
      resolve();
    };
    proc.once("exit", done);

    try {
      proc.kill("SIGTERM");
    } catch {
      done();
      return;
    }

    const killTimer = setTimeout(() => {
      if (proc.exitCode === null && proc.signalCode === null) {
        try {
          proc.kill("SIGKILL");
        } catch {
          // Process already exited.
        }
      }
    }, Math.min(2000, timeoutMs));
    killTimer.unref();

    const hardTimer = setTimeout(done, timeoutMs);
    hardTimer.unref();
  });
}

function buildDevmodeBinary(tmpDir) {
  const binPath = path.join(tmpDir, "mailchute");
  const result = spawnSync(
    "go",
    [
      "build",
      "-tags",
      "devmode",
      "-ldflags=-X main.version=v1.2.1-e2e -X main.releaseDate=2026-12-20",
      "-o",
      binPath,
      "./cmd/mailchute",
    ],
    {
      cwd: REPO_ROOT,
      encoding: "utf8",
      timeout: 60_000,
    },
  );
  if (result.status !== 0) {
    throw new Error(
      `go build failed (exit ${result.status}): ${result.stderr || result.stdout}`,
    );
  }
  return binPath;
}

async function startServer(binPath, tmpDir, port) {
  const dbPath = path.join(tmpDir, "test.db");
  const origin = `http://127.0.0.1:${port}`;
  let logs = "";
  const proc = spawn(binPath, [], {
    cwd: REPO_ROOT,
    env: {
      PATH: process.env.PATH ?? "",
      HOME: tmpDir,
      TMPDIR: tmpDir,
      ENV: "development",
      DEV_MODE: "1",
      LISTEN_ADDR: `127.0.0.1:${port}`,
      BASE_URL: origin,
      DB_PATH: dbPath,
      SESSION_SECRET: crypto.randomBytes(32).toString("hex"),
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  proc.stdout.on("data", (chunk) => {
    logs += chunk.toString();
  });
  proc.stderr.on("data", (chunk) => {
    logs += chunk.toString();
  });

  const deadline = Date.now() + SERVER_STARTUP_TIMEOUT_MS;
  while (Date.now() < deadline) {
    if (proc.exitCode !== null) {
      throw new Error(
        `mailchute exited early with code ${proc.exitCode}:\n${logs}`,
      );
    }
    try {
      const res = await fetch(`${origin}/health`);
      if (res.ok) {
        return { proc, origin };
      }
    } catch {
      // Server still starting.
    }
    await sleep(100);
  }
  await stopProcess(proc, 3000);
  throw new Error(
    `mailchute did not become healthy within ${SERVER_STARTUP_TIMEOUT_MS}ms:\n${logs}`,
  );
}

async function startChrome(tmpDir) {
  const profileDir = path.join(tmpDir, "chrome-profile");
  fs.mkdirSync(profileDir, { recursive: true });
  const env = {
    PATH: process.env.PATH ?? "",
    HOME: tmpDir,
    TMPDIR: tmpDir,
  };
  for (const key of ["XDG_RUNTIME_DIR", "DISPLAY", "WAYLAND_DISPLAY"]) {
    if (process.env[key]) env[key] = process.env[key];
  }
  const proc = spawn(
    "google-chrome",
    [
      "--headless=new",
      "--no-sandbox",
      "--disable-gpu",
      "--disable-dev-shm-usage",
      "--disable-background-networking",
      "--disable-default-apps",
      "--no-first-run",
      "--remote-debugging-port=0",
      `--user-data-dir=${profileDir}`,
      `--window-size=${VIEWPORT.width},${VIEWPORT.height}`,
      "about:blank",
    ],
    {
      env,
      stdio: ["ignore", "pipe", "pipe"],
    },
  );

  let wsUrl;
  try {
    wsUrl = await new Promise((resolve, reject) => {
      let stderrBuf = "";
      const timer = setTimeout(() => {
        reject(
          new Error(
            `Chrome did not expose DevTools endpoint within ${CHROME_STARTUP_TIMEOUT_MS}ms:\n${stderrBuf}`,
          ),
        );
      }, CHROME_STARTUP_TIMEOUT_MS);

      const onData = (chunk) => {
        stderrBuf += chunk.toString();
        const match = stderrBuf.match(/DevTools listening on (ws:\/\/\S+)/);
        if (match) {
          clearTimeout(timer);
          proc.stderr.off("data", onData);
          resolve(match[1]);
        }
      };
      proc.stderr.on("data", onData);
      proc.once("exit", (code, signal) => {
        clearTimeout(timer);
        reject(
          new Error(
            `Chrome exited early (code=${code}, signal=${signal}):\n${stderrBuf}`,
          ),
        );
      });
    });
  } catch (err) {
    await stopProcess(proc, 3000);
    throw err;
  }

  const parsed = new URL(wsUrl);
  const cdpPort = Number(parsed.port);
  return { proc, wsUrl, cdpPort };
}

class CdpClient {
  constructor(ws) {
    this.ws = ws;
    this.nextId = 1;
    this.pending = new Map();
    this.listeners = new Map();
    this.closed = false;

    ws.addEventListener("message", (event) => {
      const msg = JSON.parse(String(event.data));
      if (msg.id !== undefined) {
        const entry = this.pending.get(msg.id);
        if (!entry) return;
        this.pending.delete(msg.id);
        clearTimeout(entry.timer);
        if (msg.error) {
          entry.reject(
            new Error(
              `CDP ${entry.method} failed: ${msg.error.message} (${msg.error.code})`,
            ),
          );
        } else {
          entry.resolve(msg.result ?? {});
        }
        return;
      }
      if (msg.method) {
        const set = this.listeners.get(msg.method);
        if (set) {
          for (const handler of [...set]) {
            handler(msg.params ?? {});
          }
        }
      }
    });

    ws.addEventListener("close", () => {
      this.closed = true;
      for (const [id, entry] of this.pending) {
        clearTimeout(entry.timer);
        entry.reject(new Error(`CDP WebSocket closed during ${entry.method}`));
        this.pending.delete(id);
      }
    });
  }

  static async connect(wsUrl) {
    const ws = new WebSocket(wsUrl);
    await new Promise((resolve, reject) => {
      const timer = setTimeout(
        () => reject(new Error(`Timed out connecting to ${wsUrl}`)),
        CDP_CALL_TIMEOUT_MS,
      );
      ws.addEventListener(
        "open",
        () => {
          clearTimeout(timer);
          resolve();
        },
        { once: true },
      );
      ws.addEventListener(
        "error",
        (err) => {
          clearTimeout(timer);
          reject(new Error(`WebSocket error for ${wsUrl}: ${err.message ?? err}`));
        },
        { once: true },
      );
    });
    return new CdpClient(ws);
  }

  send(method, params = {}, timeoutMs = CDP_CALL_TIMEOUT_MS) {
    if (this.closed) {
      return Promise.reject(new Error(`CDP client closed before ${method}`));
    }
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`CDP ${method} timed out after ${timeoutMs}ms`));
      }, timeoutMs);
      this.pending.set(id, { method, resolve, reject, timer });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }

  on(method, handler) {
    let set = this.listeners.get(method);
    if (!set) {
      set = new Set();
      this.listeners.set(method, set);
    }
    set.add(handler);
    return () => this.off(method, handler);
  }

  off(method, handler) {
    const set = this.listeners.get(method);
    if (set) set.delete(handler);
  }

  waitForEvent(method, predicate = () => true, timeoutMs = ACTION_SETTLE_TIMEOUT_MS) {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.off(method, handler);
        reject(new Error(`Timed out waiting for CDP event ${method}`));
      }, timeoutMs);
      const handler = (params) => {
        if (!predicate(params)) return;
        clearTimeout(timer);
        this.off(method, handler);
        resolve(params);
      };
      this.on(method, handler);
    });
  }

  async eval(expression, timeoutMs = CDP_CALL_TIMEOUT_MS) {
    const res = await this.send(
      "Runtime.evaluate",
      {
        expression,
        returnByValue: true,
        awaitPromise: true,
      },
      timeoutMs,
    );
    if (res.exceptionDetails) {
      const desc =
        res.exceptionDetails.exception?.description ||
        res.exceptionDetails.text ||
        "Runtime evaluation error";
      throw new Error(`Page eval error: ${desc}`);
    }
    return res.result?.value;
  }

  close() {
    if (!this.closed) {
      this.closed = true;
      try {
        this.ws.close();
      } catch {
        // Ignore close errors.
      }
    }
  }
}

function extractHiddenInput(html, name) {
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match =
    html.match(new RegExp(`name="${escaped}"[^>]*value="([^"]+)"`)) ||
    html.match(new RegExp(`value="([^"]+)"[^>]*name="${escaped}"`));
  return match ? match[1] : "";
}

function extractNodeIds(html) {
  const ids = new Set();
  for (const m of html.matchAll(/<article[^>]*data-node-id="([^"]+)"/g)) {
    if (m[1] !== "start") ids.add(m[1]);
  }
  return ids;
}

function extractLaneBranchId(html, parentId, labelText) {
  const escapedParent = parentId.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const escapedLabel = labelText.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const re = new RegExp(
    `<li class="lane"[^>]*data-parent-id="${escapedParent}"[^>]*data-branch-id="([^"]+)"[^>]*>\\s*<span class="lane-label[^"]*">${escapedLabel}</span>`,
  );
  const match = html.match(re);
  return match ? match[1] : "";
}

async function seedTallWideWorkflow(origin, email) {
  let sessionCookie = "";

  async function postForm(pathname, params, extraHeaders = {}) {
    const body = new URLSearchParams(params).toString();
    const headers = {
      Origin: origin,
      "Content-Type": "application/x-www-form-urlencoded",
      ...extraHeaders,
    };
    if (sessionCookie) headers.Cookie = sessionCookie;
    const res = await fetch(`${origin}${pathname}`, {
      method: "POST",
      headers,
      body,
      redirect: "manual",
    });
    const sc = res.headers.get("set-cookie");
    if (sc) sessionCookie = sc.split(";")[0];
    const text = await res.text();
    return { status: res.status, text };
  }

  async function getPage(pathname = "/") {
    const res = await fetch(`${origin}${pathname}`, {
      headers: sessionCookie ? { Cookie: sessionCookie } : {},
      redirect: "manual",
    });
    const text = await res.text();
    return { status: res.status, text };
  }

  const login = await postForm("/dev/login", {
    email,
    display_name: "Scroll Tester",
  });
  assert.equal(login.status, 303, `dev login failed: ${login.status}`);
  assert.ok(sessionCookie.startsWith("mailchute_session="), "missing session cookie");

  let page = await getPage("/");
  const csrf = extractHiddenInput(page.text, "csrf_token");
  let rev = extractHiddenInput(page.text, "draft_revision");
  assert.ok(csrf, "missing csrf_token");

  const dismiss = await postForm("/tutorial/dismiss", { csrf_token: csrf });
  assert.ok(
    dismiss.status === 303 || dismiss.status === 200,
    `tutorial dismiss failed: ${dismiss.status}`,
  );

  const load = await postForm(
    "/templates/load",
    { csrf_token: csrf, draft_revision: rev, template: "it_ops" },
    { "HX-Request": "true" },
  );
  assert.equal(load.status, 200, `templates/load failed: ${load.status}`);
  let html = load.text;
  rev = extractHiddenInput(html, "draft_revision");

  // Add 13 extra buckets to it_buckets so the tree exceeds 2.5x board width even with Assistant closed.
  for (let i = 1; i <= 13; i++) {
    const res = await postForm(
      "/draft/nodes/it_buckets/buckets",
      {
        csrf_token: csrf,
        draft_revision: rev,
        op: "add",
        name: `Branch ${i}`,
        hint: `Test branch ${i}`,
      },
      { "HX-Request": "true" },
    );
    assert.equal(res.status, 200, `add bucket ${i} failed: ${res.status}`);
    html = res.text;
    rev = extractHiddenInput(html, "draft_revision");
  }

  // Pick a middle-right bucket (Branch 6) for Branch A so horizontal scroll is well > 150px.
  const targetBranchId = extractLaneBranchId(html, "it_buckets", "Branch 6");
  assert.ok(targetBranchId, "could not locate Branch 6 lane branch_id");

  // Add deepRuleId on Branch 6, then add deepActionId on its "no" lane (leaving "yes" lane open).
  const beforeRuleIds = extractNodeIds(html);
  const addRule = await postForm(
    "/draft/nodes",
    {
      csrf_token: csrf,
      draft_revision: rev,
      parent_id: "it_buckets",
      branch_id: targetBranchId,
      kind: "rule",
    },
    { "HX-Request": "true" },
  );
  assert.equal(addRule.status, 200, `add rule on Branch 6 failed: ${addRule.status}`);
  html = addRule.text;
  rev = extractHiddenInput(html, "draft_revision");
  const deepRuleId = [...extractNodeIds(html)].find((id) => !beforeRuleIds.has(id));
  assert.ok(deepRuleId, "could not identify newly added deepRuleId");

  const beforeActionIds = extractNodeIds(html);
  const addAction = await postForm(
    "/draft/nodes",
    {
      csrf_token: csrf,
      draft_revision: rev,
      parent_id: deepRuleId,
      branch_id: "no",
      kind: "action",
    },
    { "HX-Request": "true" },
  );
  assert.equal(addAction.status, 200, `add action under deepRuleId failed: ${addAction.status}`);
  html = addAction.text;
  rev = extractHiddenInput(html, "draft_revision");
  const deepActionId = [...extractNodeIds(html)].find((id) => !beforeActionIds.has(id));
  assert.ok(deepActionId, "could not identify newly added deepActionId");

  // Push Branch A deep with linear Modify & continue steps (adds height without widening the tree).
  for (let i = 0; i < 30; i++) {
    const res = await postForm(
      `/draft/nodes/${deepRuleId}/insert-before`,
      { csrf_token: csrf, draft_revision: rev, kind: "action" },
      { "HX-Request": "true" },
    );
    assert.equal(res.status, 200, `insert-before Branch A step ${i} failed: ${res.status}`);
    html = res.text;
    rev = extractHiddenInput(html, "draft_revision");
  }

  // Push Branch B (it_act_other) substantially deeper so Branch A stays unclamped above and below.
  for (let i = 0; i < 58; i++) {
    const res = await postForm(
      "/draft/nodes/it_act_other/insert-before",
      { csrf_token: csrf, draft_revision: rev, kind: "action" },
      { "HX-Request": "true" },
    );
    assert.equal(res.status, 200, `insert-before Branch B step ${i} failed: ${res.status}`);
    html = res.text;
    rev = extractHiddenInput(html, "draft_revision");
  }

  const cookieValue = sessionCookie.slice("mailchute_session=".length);
  return {
    cookieValue,
    csrf,
    rev,
    postForm,
    deepRuleId,
    deepActionId,
    deepOpenLaneParentId: deepRuleId,
    deepOpenLaneBranchId: "yes",
  };
}

async function openIsolatedPage(browserCdp, cdpPort, origin, cookieValue, { disableJs = false } = {}) {
  const { browserContextId } = await browserCdp.send("Target.createBrowserContext", {});
  const { targetId } = await browserCdp.send("Target.createTarget", {
    url: "about:blank",
    browserContextId,
  });
  const pageWsUrl = `ws://127.0.0.1:${cdpPort}/devtools/page/${targetId}`;
  const page = await CdpClient.connect(pageWsUrl);

  await page.send("Page.enable");
  await page.send("Runtime.enable");
  await page.send("Network.enable");
  await page.send("Emulation.setDeviceMetricsOverride", {
    width: VIEWPORT.width,
    height: VIEWPORT.height,
    deviceScaleFactor: 1,
    mobile: false,
  });
  await page.send("Network.setCookie", {
    name: "mailchute_session",
    value: cookieValue,
    url: origin,
    httpOnly: true,
    sameSite: "Lax",
  });
  if (disableJs) {
    await page.send("Emulation.setScriptExecutionDisabled", { value: true });
  }

  const cleanup = async () => {
    page.close();
    try {
      await browserCdp.send("Target.disposeBrowserContext", { browserContextId });
    } catch {
      // Context may already be disposed.
    }
  };

  return { page, cleanup };
}

async function waitForFrames(page, count = 3) {
  await page.eval(`new Promise((resolve) => {
    let n = ${count};
    const tick = () => { if (--n <= 0) resolve(); else requestAnimationFrame(tick); };
    requestAnimationFrame(tick);
  })`);
}

async function waitForScrollYToStabilize(page, { consecutiveFrames = 5, timeoutMs = 2000 } = {}) {
  const result = await page.eval(
    `new Promise((resolve) => {
      const deadline = performance.now() + ${timeoutMs};
      let lastY = window.scrollY;
      let stable = 0;
      const tick = () => {
        const curY = window.scrollY;
        if (Math.abs(curY - lastY) < 0.5) {
          stable++;
          if (stable >= ${consecutiveFrames}) {
            resolve({ settled: true, winY: curY });
            return;
          }
        } else {
          lastY = curY;
          stable = 0;
        }
        if (performance.now() >= deadline) {
          resolve({ settled: false, winY: curY });
          return;
        }
        requestAnimationFrame(tick);
      };
      requestAnimationFrame(tick);
    })`,
    timeoutMs + 2000,
  );
  assert.ok(
    result.settled,
    `window.scrollY did not stabilize within ${timeoutMs}ms (last=${result.winY})`,
  );
  return result.winY;
}

async function navigateAndWait(page, url) {
  const loaded = page.waitForEvent("Page.loadEventFired", () => true, ACTION_SETTLE_TIMEOUT_MS);
  await page.send("Page.navigate", { url });
  await loaded;
  await waitForFrames(page, 3);
  await sleep(60);
}

async function mouseClickPoint(page, x, y) {
  await page.send("Input.dispatchMouseEvent", {
    type: "mouseMoved",
    x,
    y,
    button: "none",
  });
  await page.send("Input.dispatchMouseEvent", {
    type: "mousePressed",
    x,
    y,
    button: "left",
    clickCount: 1,
  });
  await page.send("Input.dispatchMouseEvent", {
    type: "mouseReleased",
    x,
    y,
    button: "left",
    clickCount: 1,
  });
}

async function clickSelector(page, selector) {
  const box = await page.eval(`(() => {
    const el = document.querySelector(${JSON.stringify(selector)});
    if (!el) return null;
    const r = el.getBoundingClientRect();
    const x = r.left + r.width / 2;
    const y = r.top + r.height / 2;
    const hit = document.elementFromPoint(x, y);
    return {
      x,
      y,
      width: r.width,
      height: r.height,
      hitMatches: Boolean(hit && (hit === el || el.contains(hit))),
      hitTag: hit ? hit.tagName + (hit.id ? "#" + hit.id : "") + (hit.className ? "." + String(hit.className).trim().replace(/\\s+/g, ".") : "") : "null",
    };
  })()`);
  assert.ok(box && box.width > 0 && box.height > 0, `Element not clickable: ${selector}`);
  assert.ok(
    box.x >= 0 && box.x <= VIEWPORT.width && box.y >= 0 && box.y <= VIEWPORT.height,
    `Element ${selector} center (${box.x.toFixed(1)}, ${box.y.toFixed(1)}) is outside viewport`,
  );
  assert.ok(
    box.hitMatches,
    `Element ${selector} at (${box.x.toFixed(1)}, ${box.y.toFixed(1)}) (${box.width.toFixed(1)}x${box.height.toFixed(1)}) is obscured by ${box.hitTag}`,
  );
  await mouseClickPoint(page, box.x, box.y);
}

async function pressEnterKey(page) {
  await page.send("Input.dispatchKeyEvent", {
    type: "rawKeyDown",
    key: "Enter",
    code: "Enter",
    windowsVirtualKeyCode: 13,
    nativeVirtualKeyCode: 13,
    text: "\r",
  });
  await page.send("Input.dispatchKeyEvent", {
    type: "keyUp",
    key: "Enter",
    code: "Enter",
    windowsVirtualKeyCode: 13,
    nativeVirtualKeyCode: 13,
  });
}

// Tracks both HTMX partial swaps and full-page navigations so unexpected full reloads surface as
// explicit behavioral assertion failures instead of hanging on HTMX-only events.
async function runNetworkActionAndSettle(page, actionFn) {
  const pending = new Set();
  const responses = [];
  let sawAnyRequest = false;
  let sawDocumentRequest = false;
  let loadFired = false;

  const offWillSend = page.on("Network.requestWillBeSent", (p) => {
    if (!p.request?.url?.startsWith("http://127.0.0.1")) return;
    sawAnyRequest = true;
    if (p.type === "Document") sawDocumentRequest = true;
    pending.add(p.requestId);
  });
  const offResponse = page.on("Network.responseReceived", (p) => {
    if (!p.response?.url?.startsWith("http://127.0.0.1")) return;
    responses.push({
      url: p.response.url,
      status: p.response.status,
    });
  });
  const offFinished = page.on("Network.loadingFinished", (p) => {
    pending.delete(p.requestId);
  });
  const offFailed = page.on("Network.loadingFailed", (p) => {
    pending.delete(p.requestId);
  });
  const offLoad = page.on("Page.loadEventFired", () => {
    loadFired = true;
  });
  const offDialog = page.on("Page.javascriptDialogOpening", () => {
    page.send("Page.handleJavaScriptDialog", { accept: true }).catch(() => {});
  });

  try {
    await actionFn();

    const deadline = Date.now() + ACTION_SETTLE_TIMEOUT_MS;
    while (Date.now() < deadline) {
      if (sawAnyRequest && pending.size === 0 && (!sawDocumentRequest || loadFired)) {
        break;
      }
      await sleep(25);
    }
    assert.ok(sawAnyRequest, "Expected action to trigger an HTTP request");
    assert.equal(pending.size, 0, "HTTP request did not finish before timeout");
    if (sawDocumentRequest) {
      assert.ok(loadFired, "Document navigation did not finish loading");
    }

    await waitForFrames(page, 3);
    await sleep(80);
    return { responses, fullReload: sawDocumentRequest || loadFired };
  } finally {
    offWillSend();
    offResponse();
    offFinished();
    offFailed();
    offLoad();
    offDialog();
  }
}

async function getBoardMetrics(page) {
  return page.eval(`(() => {
    const board = document.getElementById("board");
    const tree = board?.querySelector(".tree");
    const zoomBtn = document.getElementById("board-zoom-toggle");
    const assistantBtn = document.getElementById("assistant-drawer-toggle");
    const assistantDrawer = document.getElementById("assistant-drawer");
    const drawerRect = assistantDrawer?.getBoundingClientRect();
    const doc = document.documentElement;
    return {
      scrollHeight: doc.scrollHeight,
      boardClientWidth: board?.clientWidth ?? 0,
      boardScrollWidth: board?.scrollWidth ?? 0,
      treeScrollWidth: tree?.scrollWidth ?? 0,
      zoomPressed: zoomBtn?.getAttribute("aria-pressed") ?? null,
      assistantExpanded: assistantBtn?.getAttribute("aria-expanded") ?? null,
      assistantVisible: Boolean(
        assistantDrawer &&
        getComputedStyle(assistantDrawer).display !== "none" &&
        drawerRect &&
        drawerRect.width > 10
      ),
    };
  })()`);
}

async function assertBoardGeometryPreconditions(page, { expect100Zoom }) {
  const m = await getBoardMetrics(page);
  assert.ok(
    m.scrollHeight >= VIEWPORT.height * 2.5,
    `Board must be tall (>= ${VIEWPORT.height * 2.5}px), got ${m.scrollHeight}px`,
  );
  assert.ok(
    m.treeScrollWidth > m.boardClientWidth * 2.5,
    `Board tree must be wide (> 2.5x board clientWidth ${m.boardClientWidth}px), got ${m.treeScrollWidth}px`,
  );
  if (expect100Zoom) {
    assert.equal(m.zoomPressed, "false", "Expected 100% zoom mode (aria-pressed=false)");
    assert.ok(
      m.boardScrollWidth - m.boardClientWidth >= 300,
      `Expected >= 300px horizontal overflow in 100% zoom, got ${m.boardScrollWidth - m.boardClientWidth}px`,
    );
  } else {
    assert.equal(m.zoomPressed, "true", "Expected Fit-to-width mode (aria-pressed=true)");
  }
  return m;
}

async function configureBoardMode(page, { zoom100, assistantOpen }) {
  const initial = await getBoardMetrics(page);
  const wantZoomPressed = zoom100 ? "false" : "true";
  if (initial.zoomPressed !== wantZoomPressed) {
    await clickSelector(page, "#board-zoom-toggle");
    await waitForFrames(page, 3);
    await sleep(60);
  }

  const afterZoom = await getBoardMetrics(page);
  const wantAssistantExpanded = assistantOpen ? "true" : "false";
  if (afterZoom.assistantExpanded !== wantAssistantExpanded) {
    await clickSelector(page, "#assistant-drawer-toggle");
    await waitForFrames(page, 3);
    await sleep(60);
  }

  const final = await assertBoardGeometryPreconditions(page, { expect100Zoom: zoom100 });
  assert.equal(
    final.assistantExpanded,
    wantAssistantExpanded,
    assistantOpen ? "Assistant drawer failed to open" : "Assistant drawer should be closed",
  );
  if (assistantOpen) {
    assert.ok(final.assistantVisible, "Assistant drawer is not visibly rendered");
  }
}

async function positionElementInViewport(page, selector, { targetTop = 300, centerHorizontally = false, minScrollLeft = 0 }) {
  const pos = await page.eval(`(() => {
    const el = document.querySelector(${JSON.stringify(selector)});
    const board = document.getElementById("board");
    if (!el || !board) return null;

    if (${JSON.stringify(centerHorizontally)}) {
      const bRect = board.getBoundingClientRect();
      const eRect = el.getBoundingClientRect();
      const desiredLeft = board.scrollLeft + (eRect.left - bRect.left) - (board.clientWidth / 2) + (eRect.width / 2);
      const maxLeft = Math.max(0, board.scrollWidth - board.clientWidth);
      board.scrollLeft = Math.max(${minScrollLeft}, Math.min(maxLeft, Math.round(desiredLeft)));
    }

    const rect1 = el.getBoundingClientRect();
    const desiredWinY = Math.round(window.scrollY + rect1.top - ${targetTop});
    const maxWinY = Math.max(0, document.documentElement.scrollHeight - window.innerHeight);
    window.scrollTo(0, Math.max(0, Math.min(maxWinY, desiredWinY)));

    const rect2 = el.getBoundingClientRect();
    return {
      top: rect2.top,
      bottom: rect2.bottom,
      winY: window.scrollY,
      maxWinY,
      boardLeft: board.scrollLeft,
    };
  })()`);
  await waitForFrames(page, 2);
  assert.ok(pos, `Could not position element ${selector}`);
  return pos;
}

async function readCardState(page, nodeId) {
  return page.eval(`(() => {
    const card = document.querySelector('article.peg[data-node-id=' + ${JSON.stringify(nodeId)} + ']');
    const board = document.getElementById("board");
    const active = document.activeElement;
    const activeCard = active?.closest?.(".peg[data-node-id]");
    const assistantBtn = document.getElementById("assistant-drawer-toggle");
    const assistantDrawer = document.getElementById("assistant-drawer");
    const drawerRect = assistantDrawer?.getBoundingClientRect();
    const doc = document.documentElement;
    const toggle = card?.querySelector(".peg-toggle");
    const rect = card?.getBoundingClientRect();
    return {
      exists: Boolean(card),
      isOpen: Boolean(card?.classList.contains("is-open")),
      ariaExpanded: toggle?.getAttribute("aria-expanded") ?? null,
      top: rect ? rect.top : null,
      winY: window.scrollY,
      maxScrollY: Math.max(0, doc.scrollHeight - window.innerHeight),
      boardLeft: board?.scrollLeft ?? 0,
      activeId: active?.id ?? null,
      activeInAssistantPanel: Boolean(
        active && document.getElementById("assistant-panel")?.contains(active)
      ),
      activeIsToggleForNode: Boolean(
        active?.classList?.contains("peg-toggle") &&
        activeCard?.getAttribute("data-node-id") === ${JSON.stringify(nodeId)}
      ),
      assistantExpanded: assistantBtn?.getAttribute("aria-expanded") ?? null,
      assistantVisible: Boolean(
        assistantDrawer &&
        getComputedStyle(assistantDrawer).display !== "none" &&
        drawerRect &&
        drawerRect.width > 10
      ),
    };
  })()`);
}

function assertAnchorDrift(label, beforeTop, afterTop, beforeBoardLeft, afterBoardLeft) {
  assert.equal(typeof afterTop, "number", `${label}: anchor element missing after swap`);
  const vDrift = Math.abs(afterTop - beforeTop);
  const hDrift = Math.abs(afterBoardLeft - beforeBoardLeft);
  assert.ok(
    vDrift <= VERTICAL_DRIFT_TOLERANCE_PX,
    `${label}: vertical anchor drift ${vDrift.toFixed(1)}px exceeds ${VERTICAL_DRIFT_TOLERANCE_PX}px (beforeTop=${beforeTop.toFixed(1)}, afterTop=${afterTop.toFixed(1)})`,
  );
  assert.ok(
    hDrift <= HORIZONTAL_DRIFT_TOLERANCE_PX,
    `${label}: #board.scrollLeft drift ${hDrift.toFixed(1)}px exceeds ${HORIZONTAL_DRIFT_TOLERANCE_PX}px (before=${beforeBoardLeft.toFixed(1)}, after=${afterBoardLeft.toFixed(1)})`,
  );
}

// Scenario 1 (4 combinations): Card select & collapse at bottom of branch.
async function runScenario1Combination(ctx, { name, email, zoom100, assistantOpen }) {
  const seed = await seedTallWideWorkflow(ctx.origin, email);
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);
    await configureBoardMode(page, { zoom100, assistantOpen });

    const cardSelector = `article.peg[data-node-id="${seed.deepActionId}"]`;
    const toggleSelector = `${cardSelector} .peg-toggle`;

    const pos = await positionElementInViewport(page, cardSelector, {
      targetTop: 300,
      centerHorizontally: true,
      minScrollLeft: zoom100 ? 160 : 0,
    });
    assert.ok(
      pos.top >= 250 && pos.top <= 400,
      `${name}: precondition failed — expected card top in [250, 400], got ${pos.top.toFixed(1)}`,
    );
    assert.ok(pos.winY >= 300, `${name}: expected deep vertical scroll, got winY=${pos.winY}`);
    assert.ok(
      pos.maxWinY - pos.winY >= 150,
      `${name}: card vertical position should be unclamped below (remaining=${pos.maxWinY - pos.winY})`,
    );
    if (zoom100) {
      assert.ok(
        pos.boardLeft > 150,
        `${name}: expected #board.scrollLeft > 150 in 100% zoom, got ${pos.boardLeft}`,
      );
    }

    const beforeOpen = await readCardState(page, seed.deepActionId);
    assert.equal(beforeOpen.isOpen, false, `${name}: card should start collapsed`);

    // Click .peg-toggle to open card.
    const openResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, toggleSelector),
    );
    const afterOpen = await readCardState(page, seed.deepActionId);

    assert.equal(afterOpen.isOpen, true, `${name}: card should be open (.is-open) after click`);
    assertAnchorDrift(
      `${name} (open)`,
      beforeOpen.top,
      afterOpen.top,
      beforeOpen.boardLeft,
      afterOpen.boardLeft,
    );
    assert.equal(
      openResult.fullReload,
      false,
      `${name} (open): expected HTMX partial swap without full page reload`,
    );
    assert.equal(
      afterOpen.ariaExpanded,
      "true",
      `${name}: .peg-toggle should have aria-expanded="true" when open`,
    );
    if (assistantOpen) {
      assert.equal(
        afterOpen.assistantExpanded,
        "true",
        `${name} (open): Assistant drawer should remain open`,
      );
      assert.ok(afterOpen.assistantVisible, `${name} (open): Assistant drawer should stay visible`);
      assert.equal(
        afterOpen.activeInAssistantPanel,
        false,
        `${name} (open): focus must not be stolen into #assistant-panel (activeId=${afterOpen.activeId})`,
      );
      assert.notEqual(
        afterOpen.activeId,
        "assistant-prompt",
        `${name} (open): focus must not be stolen to #assistant-prompt`,
      );
    }

    // Click .peg-toggle again to collapse card.
    const collapseResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, toggleSelector),
    );
    const afterCollapse = await readCardState(page, seed.deepActionId);

    assert.equal(afterCollapse.isOpen, false, `${name}: card should be collapsed after second click`);
    assertAnchorDrift(
      `${name} (collapse)`,
      afterOpen.top,
      afterCollapse.top,
      afterOpen.boardLeft,
      afterCollapse.boardLeft,
    );
    assert.equal(
      collapseResult.fullReload,
      false,
      `${name} (collapse): expected HTMX partial swap without full page reload`,
    );
    assert.equal(
      afterCollapse.ariaExpanded,
      "false",
      `${name}: .peg-toggle should have aria-expanded="false" when collapsed`,
    );
    if (assistantOpen) {
      assert.equal(
        afterCollapse.assistantExpanded,
        "true",
        `${name} (collapse): Assistant drawer should remain open`,
      );
      assert.ok(
        afterCollapse.assistantVisible,
        `${name} (collapse): Assistant drawer should stay visible`,
      );
      assert.equal(
        afterCollapse.activeInAssistantPanel,
        false,
        `${name} (collapse): focus must not be stolen into #assistant-panel (activeId=${afterCollapse.activeId})`,
      );
      assert.notEqual(
        afterCollapse.activeId,
        "assistant-prompt",
        `${name} (collapse): focus must not be stolen to #assistant-prompt`,
      );
    }
  } finally {
    await cleanup();
  }
}

// Scenario 2: + Add step -> Action and Save action on a deep branch.
async function runScenario2(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s2@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);
    await configureBoardMode(page, { zoom100: true, assistantOpen: false });

    const laneSelector = `li.lane[data-parent-id="${seed.deepOpenLaneParentId}"][data-branch-id="${seed.deepOpenLaneBranchId}"]`;
    const slotSummarySelector = `${laneSelector} details.add-slot > summary.add-step`;
    const actionBtnSelector = `${laneSelector} details.add-slot button[name="kind"][value="action"]`;

    const pos = await positionElementInViewport(page, laneSelector, {
      targetTop: 180,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(pos.winY >= 400, `Scenario 2: expected deep vertical scroll, got winY=${pos.winY}`);
    assert.ok(pos.boardLeft > 150, `Scenario 2: expected #board.scrollLeft > 150, got ${pos.boardLeft}`);

    // Open the + Add step details menu.
    await clickSelector(page, slotSummarySelector);
    await waitForFrames(page, 2);

    const beforeAdd = await page.eval(`(() => {
      const lane = document.querySelector(${JSON.stringify(laneSelector)});
      const board = document.getElementById("board");
      return { top: lane.getBoundingClientRect().top, boardLeft: board.scrollLeft };
    })()`);

    // Submit + Add step with kind=action.
    const addResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, actionBtnSelector),
    );
    assert.equal(
      addResult.fullReload,
      false,
      "Scenario 2 (+ Add step): expected HTMX partial swap without full page reload",
    );

    const afterAdd = await page.eval(`(() => {
      const lane = document.querySelector(${JSON.stringify(laneSelector)});
      const board = document.getElementById("board");
      const newCard = lane?.querySelector("article.peg.peg--action.is-open[data-node-id]");
      return {
        top: lane?.getBoundingClientRect().top ?? null,
        boardLeft: board?.scrollLeft ?? 0,
        newNodeId: newCard?.getAttribute("data-node-id") ?? null,
      };
    })()`);

    assert.ok(afterAdd.newNodeId, "Scenario 2: new open action card was not created in target lane");
    assertAnchorDrift(
      "Scenario 2 (+ Add step -> Action)",
      beforeAdd.top,
      afterAdd.top,
      beforeAdd.boardLeft,
      afterAdd.boardLeft,
    );

    // Position the newly created action card so both card top and Save button are in viewport.
    const newCardSelector = `article.peg[data-node-id="${afterAdd.newNodeId}"]`;
    const saveBtnSelector = `${newCardSelector} form.editor-form button[type="submit"]`;
    const savePos = await positionElementInViewport(page, newCardSelector, {
      targetTop: 110,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(savePos.boardLeft > 150, `Scenario 2 (Save): expected #board.scrollLeft > 150`);

    await page.eval(`(() => {
      const card = document.querySelector(${JSON.stringify(newCardSelector)});
      const titleInput = card.querySelector('input[name="title"]');
      titleInput.value = "Deep Saved Action";
      titleInput.dispatchEvent(new Event("input", { bubbles: true }));
      titleInput.dispatchEvent(new Event("change", { bubbles: true }));
    })()`);

    const beforeSave = await readCardState(page, afterAdd.newNodeId);
    const saveResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, saveBtnSelector),
    );
    assert.equal(
      saveResult.fullReload,
      false,
      "Scenario 2 (Save action): expected HTMX partial swap without full page reload",
    );
    const afterSave = await readCardState(page, afterAdd.newNodeId);

    const savedTitle = await page.eval(`(() => {
      const card = document.querySelector(${JSON.stringify(newCardSelector)});
      return card?.querySelector(".peg-title")?.textContent?.trim() ?? "";
    })()`);
    assert.equal(savedTitle, "Deep Saved Action", "Scenario 2: saved action title did not update");
    assertAnchorDrift(
      "Scenario 2 (Save action)",
      beforeSave.top,
      afterSave.top,
      beforeSave.boardLeft,
      afterSave.boardLeft,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 3: Validation failure (422) inside an open editor.
async function runScenario3(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s3@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/?edit=${seed.deepActionId}`);
    await configureBoardMode(page, { zoom100: true, assistantOpen: false });

    const cardSelector = `article.peg[data-node-id="${seed.deepActionId}"]`;
    const saveBtnSelector = `${cardSelector} form.editor-form button[type="submit"]`;

    const pos = await positionElementInViewport(page, cardSelector, {
      targetTop: 110,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(pos.winY >= 400, `Scenario 3: expected deep vertical scroll, got winY=${pos.winY}`);
    assert.ok(pos.boardLeft > 150, `Scenario 3: expected #board.scrollLeft > 150, got ${pos.boardLeft}`);

    // Set placement=move_folder with an empty folder name to trigger HTTP 422 server validation.
    await page.eval(`(() => {
      const card = document.querySelector(${JSON.stringify(cardSelector)});
      const place = card.querySelector('select[name="placement"]');
      const folder = card.querySelector('input[name="folder"]');
      place.value = "move_folder";
      place.dispatchEvent(new Event("change", { bubbles: true }));
      folder.value = "";
      folder.dispatchEvent(new Event("input", { bubbles: true }));
      folder.dispatchEvent(new Event("change", { bubbles: true }));
    })()`);

    const beforeSubmit = await readCardState(page, seed.deepActionId);
    assert.equal(beforeSubmit.isOpen, true, "Scenario 3: card editor must be open before submit");

    const { responses, fullReload } = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, saveBtnSelector),
    );
    assert.equal(
      fullReload,
      false,
      "Scenario 3 (422): expected HTMX partial swap without full page reload",
    );
    const has422 = responses.some(
      (r) => r.url.includes(`/draft/nodes/${seed.deepActionId}`) && r.status === 422,
    );
    assert.ok(
      has422,
      `Scenario 3: expected HTTP 422 from /draft/nodes/${seed.deepActionId}, got ${JSON.stringify(responses.map((r) => ({ url: r.url, status: r.status })))}`,
    );

    const afterSubmit = await readCardState(page, seed.deepActionId);
    const errState = await page.eval(`(() => {
      const card = document.querySelector(${JSON.stringify(cardSelector)});
      const fieldErr = card?.querySelector(".field-error");
      const invalidField = card?.querySelector('[aria-invalid="true"]');
      const alertBanner = document.querySelector('#board-fragment [role="alert"]');
      return {
        fieldErrText: fieldErr?.textContent?.trim() ?? "",
        hasInvalidField: Boolean(invalidField),
        alertText: alertBanner?.textContent?.trim() ?? "",
      };
    })()`);

    assert.equal(afterSubmit.isOpen, true, "Scenario 3: editor must remain open after 422 error");
    assert.ok(
      errState.fieldErrText.length > 0 && errState.hasInvalidField,
      `Scenario 3: expected inline validation error in open editor, got ${JSON.stringify(errState)}`,
    );
    assertAnchorDrift(
      "Scenario 3 (422 validation error)",
      beforeSubmit.top,
      afterSubmit.top,
      beforeSubmit.boardLeft,
      afterSubmit.boardLeft,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 4: Delete step & below (anchor-deleted fallback).
async function runScenario4(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s4@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/?edit=${seed.deepActionId}`);
    await configureBoardMode(page, { zoom100: true, assistantOpen: false });

    const cardSelector = `article.peg[data-node-id="${seed.deepActionId}"]`;
    const deleteBtnSelector = `${cardSelector} form[action$="/delete"] button[type="submit"]`;

    // Position the Delete button comfortably above the sticky bottom bins bar while keeping deep scroll.
    const pos = await positionElementInViewport(page, deleteBtnSelector, {
      targetTop: 420,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(pos.winY >= 400, `Scenario 4: expected window.scrollY >= 400, got ${pos.winY}`);
    assert.ok(pos.boardLeft > 150, `Scenario 4: expected #board.scrollLeft > 150, got ${pos.boardLeft}`);

    const beforeDelete = await readCardState(page, seed.deepActionId);
    assert.equal(beforeDelete.isOpen, true, "Scenario 4: leaf node must be open before deleting");

    const delResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, deleteBtnSelector),
    );
    assert.equal(
      delResult.fullReload,
      false,
      "Scenario 4 (Delete): expected HTMX partial swap without full page reload",
    );
    const afterDelete = await readCardState(page, seed.deepActionId);

    assert.equal(afterDelete.exists, false, "Scenario 4: deleted leaf node must be gone from DOM");
    assert.ok(afterDelete.winY > 0, "Scenario 4: window.scrollY jumped to 0 after deletion");
    const expectedWinY = Math.min(beforeDelete.winY, afterDelete.maxScrollY);
    const winYDrift = Math.abs(afterDelete.winY - expectedWinY);
    assert.ok(
      winYDrift <= VERTICAL_DRIFT_TOLERANCE_PX,
      `Scenario 4: window.scrollY drift ${winYDrift.toFixed(1)}px exceeds ${VERTICAL_DRIFT_TOLERANCE_PX}px (beforeWinY=${beforeDelete.winY.toFixed(1)}, afterMaxScrollY=${afterDelete.maxScrollY.toFixed(1)}, expected ~${expectedWinY.toFixed(1)}, got ${afterDelete.winY.toFixed(1)}; boardLeft ${beforeDelete.boardLeft.toFixed(1)} -> ${afterDelete.boardLeft.toFixed(1)})`,
    );
    const hDrift = Math.abs(afterDelete.boardLeft - beforeDelete.boardLeft);
    assert.ok(
      hDrift <= HORIZONTAL_DRIFT_TOLERANCE_PX,
      `Scenario 4: #board.scrollLeft drift ${hDrift.toFixed(1)}px exceeds ${HORIZONTAL_DRIFT_TOLERANCE_PX}px (before=${beforeDelete.boardLeft.toFixed(1)}, after=${afterDelete.boardLeft.toFixed(1)})`,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 5: Delayed response while user scrolls mid-request (no snap-back).
async function runScenario5(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s5@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  let fetchEnabled = false;
  let pausedRequestId = null;

  try {
    await navigateAndWait(page, `${ctx.origin}/`);
    await configureBoardMode(page, { zoom100: false, assistantOpen: false });

    const cardSelector = `article.peg[data-node-id="${seed.deepActionId}"]`;
    const toggleSelector = `${cardSelector} .peg-toggle`;

    // Position around top=420px so scrolling +200px mid-request keeps the card comfortably visible.
    const pos = await positionElementInViewport(page, cardSelector, {
      targetTop: 420,
      centerHorizontally: true,
    });
    assert.ok(pos.winY >= 300, `Scenario 5: expected deep scroll, got winY=${pos.winY}`);
    assert.ok(
      pos.maxWinY - pos.winY >= 300,
      `Scenario 5: need >= 300px scroll headroom below for +200px mid-request scroll (got ${pos.maxWinY - pos.winY})`,
    );

    const beforeClick = await readCardState(page, seed.deepActionId);

    await page.send("Fetch.enable", {
      patterns: [{ urlPattern: "*\\?edit=*", requestStage: "Request" }],
    });
    fetchEnabled = true;

    const pausedPromise = page.waitForEvent(
      "Fetch.requestPaused",
      (p) => p.request?.url?.includes(`?edit=${seed.deepActionId}`),
      ACTION_SETTLE_TIMEOUT_MS,
    );

    let midWinY = 0;
    let midTop = 0;

    await runNetworkActionAndSettle(page, async () => {
      await clickSelector(page, toggleSelector);
      const paused = await pausedPromise;
      pausedRequestId = paused.requestId;

      assert.notEqual(
        paused.resourceType,
        "Document",
        "Scenario 5: clicking .peg-toggle triggered a full Document navigation instead of an HTMX partial request",
      );

      // Hold the response ~400ms while scrolling +200px down, and wait for smooth scrolling to settle.
      const holdStart = Date.now();
      await sleep(150);
      await page.send("Input.dispatchMouseEvent", {
        type: "mouseWheel",
        x: VIEWPORT.width / 2,
        y: VIEWPORT.height / 2,
        deltaX: 0,
        deltaY: 200,
      });
      await waitForScrollYToStabilize(page, { consecutiveFrames: 5, timeoutMs: 2000 });
      const remainingHold = 400 - (Date.now() - holdStart);
      if (remainingHold > 0) await sleep(remainingHold);

      const mid = await readCardState(page, seed.deepActionId);
      midWinY = mid.winY;
      midTop = mid.top;
      assert.ok(
        midWinY - beforeClick.winY >= 150,
        `Scenario 5: expected mid-request scroll by ~200px, got delta=${(midWinY - beforeClick.winY).toFixed(1)}px`,
      );
      assert.ok(
        Math.abs((beforeClick.top - midTop) - (midWinY - beforeClick.winY)) <= 3,
        `Scenario 5: card midTop (${midTop}) did not shift with scroll delta (${midWinY - beforeClick.winY})`,
      );

      const reqId = pausedRequestId;
      pausedRequestId = null;
      await page.send("Fetch.continueRequest", { requestId: reqId });
    });

    const afterSwap = await readCardState(page, seed.deepActionId);
    assert.equal(afterSwap.isOpen, true, "Scenario 5: card should be open after delayed response");
    assert.equal(afterSwap.ariaExpanded, "true", "Scenario 5: aria-expanded should be true");
    const driftFromMid = Math.abs(afterSwap.top - midTop);
    assert.ok(
      driftFromMid <= VERTICAL_DRIFT_TOLERANCE_PX,
      `Scenario 5: card snapped away from mid-request scroll position (midTop=${midTop.toFixed(1)}, afterTop=${afterSwap.top?.toFixed(1)}, drift=${driftFromMid.toFixed(1)}px)`,
    );
    assert.ok(
      Math.abs(afterSwap.winY - beforeClick.winY) >= 100,
      `Scenario 5: window.scrollY snapped back toward pre-scroll position (beforeWinY=${beforeClick.winY}, midWinY=${midWinY}, afterWinY=${afterSwap.winY})`,
    );
  } finally {
    if (pausedRequestId) {
      try {
        await page.send("Fetch.continueRequest", { requestId: pausedRequestId });
      } catch {
        // Ignore cleanup failure.
      }
    }
    if (fetchEnabled) {
      try {
        await page.send("Fetch.disable");
      } catch {
        // Ignore cleanup failure.
      }
    }
    await cleanup();
  }
}

// Scenario 6: Keyboard focus restoration on .peg-toggle without scrolling.
async function runScenario6(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s6@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);
    // 100% zoom keeps .peg-toggle tall enough (~45px) that top=-24px leaves it partially in viewport.
    await configureBoardMode(page, { zoom100: true, assistantOpen: false });

    const cardSelector = `article.peg[data-node-id="${seed.deepActionId}"]`;
    const toggleSelector = `${cardSelector} .peg-toggle`;

    // Focus with preventScroll, then scroll so .peg-toggle is partially above the top edge (-24px).
    // If focus restoration omits { preventScroll: true }, Chromium scrolls the toggle back into view.
    await page.eval(`(() => {
      const toggle = document.querySelector(${JSON.stringify(toggleSelector)});
      toggle.focus({ preventScroll: true });
    })()`);
    const pos = await positionElementInViewport(page, toggleSelector, {
      targetTop: -24,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(pos.winY >= 300, `Scenario 6: expected deep vertical scroll, got winY=${pos.winY}`);
    assert.ok(
      pos.maxWinY - pos.winY >= 200,
      `Scenario 6: expected unclamped scroll below (remaining=${pos.maxWinY - pos.winY})`,
    );
    assert.ok(
      pos.top <= -15 && pos.top >= -40 && pos.bottom > 0,
      `Scenario 6: expected .peg-toggle partially above viewport (top=${pos.top.toFixed(1)}, bottom=${pos.bottom.toFixed(1)})`,
    );

    const beforeOpen = await readCardState(page, seed.deepActionId);
    assert.equal(
      beforeOpen.activeIsToggleForNode,
      true,
      "Scenario 6: focus must start on target card .peg-toggle",
    );

    // Open via keyboard Enter.
    const openResult = await runNetworkActionAndSettle(page, () => pressEnterKey(page));
    const afterOpen = await readCardState(page, seed.deepActionId);

    assert.equal(afterOpen.isOpen, true, "Scenario 6: Enter should open the card");
    assert.equal(
      afterOpen.activeIsToggleForNode,
      true,
      `Scenario 6 (open): focus must return to target .peg-toggle (activeId=${afterOpen.activeId})`,
    );
    assert.equal(
      openResult.fullReload,
      false,
      "Scenario 6 (open): expected HTMX partial swap without full page reload",
    );
    assert.equal(
      afterOpen.ariaExpanded,
      "true",
      'Scenario 6 (open): aria-expanded must be "true"',
    );
    assertAnchorDrift(
      "Scenario 6 (keyboard open)",
      beforeOpen.top,
      afterOpen.top,
      beforeOpen.boardLeft,
      afterOpen.boardLeft,
    );

    // Collapse via keyboard Enter without re-focusing while toggle remains partially clipped at top.
    const collapseResult = await runNetworkActionAndSettle(page, () => pressEnterKey(page));
    const afterCollapse = await readCardState(page, seed.deepActionId);

    assert.equal(afterCollapse.isOpen, false, "Scenario 6: second Enter should collapse the card");
    assert.equal(
      afterCollapse.activeIsToggleForNode,
      true,
      `Scenario 6 (collapse): focus must return to target .peg-toggle (activeId=${afterCollapse.activeId})`,
    );
    assert.equal(
      collapseResult.fullReload,
      false,
      "Scenario 6 (collapse): expected HTMX partial swap without full page reload",
    );
    assert.equal(
      afterCollapse.ariaExpanded,
      "false",
      'Scenario 6 (collapse): aria-expanded must be "false"',
    );
    assertAnchorDrift(
      "Scenario 6 (keyboard collapse)",
      afterOpen.top,
      afterCollapse.top,
      afterOpen.boardLeft,
      afterCollapse.boardLeft,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 7: JavaScript-disabled click on .peg-toggle (progressive enhancement).
async function runScenario7(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s7@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
    { disableJs: true },
  );
  try {
    await page.send("DOM.enable");

    const initialLoad = page.waitForEvent("Page.loadEventFired", () => true, ACTION_SETTLE_TIMEOUT_MS);
    await page.send("Page.navigate", { url: `${ctx.origin}/` });
    await initialLoad;
    await sleep(100);

    // Use CDP DOM commands rather than Runtime.evaluate because page script execution is disabled.
    const { root } = await page.send("DOM.getDocument", { depth: 0 });
    const toggleSel = `article.peg[data-node-id="${seed.deepActionId}"] .peg-toggle`;
    const { nodeId: toggleNodeId } = await page.send("DOM.querySelector", {
      nodeId: root.nodeId,
      selector: toggleSel,
    });
    assert.ok(toggleNodeId > 0, `Scenario 7: could not locate ${toggleSel}`);

    await page.send("DOM.scrollIntoViewIfNeeded", { nodeId: toggleNodeId });
    await sleep(100);

    const { model } = await page.send("DOM.getBoxModel", { nodeId: toggleNodeId });
    const quad = model.content;
    const x = (quad[0] + quad[2] + quad[4] + quad[6]) / 4;
    const y = (quad[1] + quad[3] + quad[5] + quad[7]) / 4;

    const navLoad = page.waitForEvent("Page.loadEventFired", () => true, ACTION_SETTLE_TIMEOUT_MS);
    await mouseClickPoint(page, x, y);
    await navLoad;
    await sleep(100);

    const history = await page.send("Page.getNavigationHistory");
    const currentUrl = history.entries[history.currentIndex]?.url ?? "";
    const expectedUrl = `${ctx.origin}/?edit=${seed.deepActionId}#node-${seed.deepActionId}`;
    assert.equal(
      currentUrl,
      expectedUrl,
      `Scenario 7: expected browser URL ${expectedUrl}, got ${currentUrl}`,
    );

    const { root: afterRoot } = await page.send("DOM.getDocument", { depth: 0 });
    const { nodeId: openCardId } = await page.send("DOM.querySelector", {
      nodeId: afterRoot.nodeId,
      selector: `article.peg.is-open[data-node-id="${seed.deepActionId}"]`,
    });
    assert.ok(openCardId > 0, "Scenario 7: server must render target card as .peg.is-open");

    const { nodeId: editorId } = await page.send("DOM.querySelector", {
      nodeId: openCardId,
      selector: ".peg-editor",
    });
    assert.ok(editorId > 0, "Scenario 7: server must render .peg-editor inside open card");
  } finally {
    await cleanup();
  }
}

// Scenario 8: Standalone ResizeObserver reflow preserves scroll without HTMX swap.
async function runScenario8(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s8@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);
    await configureBoardMode(page, { zoom100: false, assistantOpen: false });

    const cardSelector = `article.peg[data-node-id="${seed.deepActionId}"]`;
    const fitMetrics = await getBoardMetrics(page);
    const fitOverflow = fitMetrics.boardScrollWidth - fitMetrics.boardClientWidth;
    assert.ok(
      fitOverflow > 100,
      `Scenario 8: expected horizontal overflow (> 100px) in Fit-to-width mode at scale floor, got ${fitOverflow}px`,
    );

    const pos = await positionElementInViewport(page, cardSelector, {
      targetTop: 300,
      centerHorizontally: true,
      minScrollLeft: 110,
    });
    assert.ok(pos.winY >= 300, `Scenario 8 (Fit): expected deep vertical scroll, got winY=${pos.winY}`);
    assert.ok(
      pos.maxWinY - pos.winY >= 150,
      `Scenario 8 (Fit): expected unclamped scroll below (remaining=${pos.maxWinY - pos.winY})`,
    );
    assert.ok(
      pos.boardLeft > 100,
      `Scenario 8 (Fit): expected #board.scrollLeft > 100 in Fit-to-width mode, got ${pos.boardLeft}`,
    );

    const beforeFitResize = await readCardState(page, seed.deepActionId);

    // Trigger a non-swap ResizeObserver reflow in Fit-to-width mode by shrinking viewport width by 60px.
    await page.send("Emulation.setDeviceMetricsOverride", {
      width: VIEWPORT.width - 60,
      height: VIEWPORT.height,
      deviceScaleFactor: 1,
      mobile: false,
    });
    await waitForFrames(page, 6);
    await sleep(100);

    const afterFitResize = await readCardState(page, seed.deepActionId);
    assertAnchorDrift(
      "Scenario 8 (ResizeObserver reflow in Fit-to-width)",
      beforeFitResize.top,
      afterFitResize.top,
      beforeFitResize.boardLeft,
      afterFitResize.boardLeft,
    );
    const fitWinYDrift = Math.abs(afterFitResize.winY - beforeFitResize.winY);
    assert.ok(
      fitWinYDrift <= VERTICAL_DRIFT_TOLERANCE_PX,
      `Scenario 8 (Fit): window.scrollY drifted ${fitWinYDrift.toFixed(1)}px during ResizeObserver reflow (before=${beforeFitResize.winY.toFixed(1)}, after=${afterFitResize.winY.toFixed(1)})`,
    );

    // Repeat non-swap ResizeObserver reflow check in 100% zoom mode with wide horizontal scroll.
    await page.eval(`window.scrollTo(0, 0)`);
    await waitForFrames(page, 2);
    await configureBoardMode(page, { zoom100: true, assistantOpen: false });
    const zoomPos = await positionElementInViewport(page, cardSelector, {
      targetTop: 300,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(zoomPos.winY >= 300, `Scenario 8 (100%): expected deep vertical scroll, got winY=${zoomPos.winY}`);
    assert.ok(
      zoomPos.boardLeft > 150,
      `Scenario 8 (100%): expected #board.scrollLeft > 150, got ${zoomPos.boardLeft}`,
    );

    const beforeZoomResize = await readCardState(page, seed.deepActionId);
    await page.send("Emulation.setDeviceMetricsOverride", {
      width: VIEWPORT.width,
      height: VIEWPORT.height,
      deviceScaleFactor: 1,
      mobile: false,
    });
    await waitForFrames(page, 6);
    await sleep(100);

    const afterZoomResize = await readCardState(page, seed.deepActionId);
    assertAnchorDrift(
      "Scenario 8 (ResizeObserver reflow in 100% zoom)",
      beforeZoomResize.top,
      afterZoomResize.top,
      beforeZoomResize.boardLeft,
      afterZoomResize.boardLeft,
    );
    const zoomWinYDrift = Math.abs(afterZoomResize.winY - beforeZoomResize.winY);
    assert.ok(
      zoomWinYDrift <= VERTICAL_DRIFT_TOLERANCE_PX,
      `Scenario 8 (100%): window.scrollY drifted ${zoomWinYDrift.toFixed(1)}px during ResizeObserver reflow (before=${beforeZoomResize.winY.toFixed(1)}, after=${afterZoomResize.winY.toFixed(1)})`,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 9: Fresh user welcome-tutorial upgrades to top-layer modal across board morph and dismiss.
async function runScenario9(ctx) {
  const loginRes = await fetch(`${ctx.origin}/dev/login`, {
    method: "POST",
    headers: {
      Origin: ctx.origin,
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: new URLSearchParams({
      email: "scroll-s9-fresh@example.com",
      display_name: "Fresh Tutorial User",
    }).toString(),
    redirect: "manual",
  });
  assert.equal(loginRes.status, 303, `Scenario 9: dev login failed: ${loginRes.status}`);
  const sc = loginRes.headers.get("set-cookie") ?? "";
  assert.ok(sc.startsWith("mailchute_session="), "Scenario 9: missing session cookie");
  const cookieValue = sc.split(";")[0].slice("mailchute_session=".length);

  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);

    const initialModal = await page.eval(`(() => {
      const dlg = document.querySelector("#welcome-tutorial");
      return { exists: Boolean(dlg), isModal: Boolean(dlg?.matches(":modal")) };
    })()`);
    assert.equal(initialModal.exists, true, "Scenario 9: fresh user should see #welcome-tutorial");
    assert.equal(
      initialModal.isModal,
      true,
      "Scenario 9: #welcome-tutorial must upgrade to a top-layer modal (:modal)",
    );

    // Trigger a #board-fragment morph while the tutorial remains undismissed and no card editor is open.
    const morphResult = await runNetworkActionAndSettle(page, async () => {
      await page.eval(`(() => {
        const form = document.querySelector('form.sorting-form[action="/workflow/toggle"]');
        if (!form) throw new Error("missing /workflow/toggle form");
        form.requestSubmit();
      })()`);
    });
    assert.equal(
      morphResult.fullReload,
      false,
      "Scenario 9 (morph): expected HTMX partial morph without full page reload",
    );

    const afterMorphModal = await page.eval(`(() => {
      const dlg = document.querySelector("#welcome-tutorial");
      return { exists: Boolean(dlg), isModal: Boolean(dlg?.matches(":modal")) };
    })()`);
    assert.equal(
      afterMorphModal.exists,
      true,
      "Scenario 9: #welcome-tutorial should remain rendered after board morph prior to dismiss",
    );
    assert.equal(
      afterMorphModal.isModal,
      true,
      "Scenario 9: #welcome-tutorial must remain a top-layer modal (:modal) after board morph",
    );

    // Dismiss the tutorial through its HTMX form and verify clean removal without full reload.
    const dismissSelector = '#welcome-tutorial form[action="/tutorial/dismiss"] button[type="submit"]';
    const dismissResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, dismissSelector),
    );
    assert.equal(
      dismissResult.fullReload,
      false,
      "Scenario 9 (dismiss): expected HTMX partial morph without full page reload",
    );

    const afterDismiss = await page.eval(`Boolean(document.querySelector("#welcome-tutorial"))`);
    assert.equal(
      afterDismiss,
      false,
      "Scenario 9: #welcome-tutorial must be removed after clicking Dismiss",
    );
  } finally {
    await cleanup();
  }
}

// Scenario 10: + Insert step above a deep card opens the newly inserted card within the viewport.
async function runScenario10(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s10@example.com");
  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);
    await configureBoardMode(page, { zoom100: true, assistantOpen: false });

    const formSelector = `form[action="/draft/nodes/${seed.deepActionId}/insert-before"]`;
    const slotSelector = `details.add-slot:has(${formSelector})`;
    const summarySelector = `${slotSelector} > summary.insert-step`;
    const ruleBtnSelector = `${formSelector} button[name="kind"][value="rule"]`;

    const pos = await positionElementInViewport(page, summarySelector, {
      targetTop: 180,
      centerHorizontally: true,
      minScrollLeft: 160,
    });
    assert.ok(pos.winY >= 400, `Scenario 10: expected deep vertical scroll, got winY=${pos.winY}`);
    assert.ok(pos.boardLeft > 150, `Scenario 10: expected #board.scrollLeft > 150, got ${pos.boardLeft}`);

    await clickSelector(page, summarySelector);
    await waitForFrames(page, 2);

    const beforeInsert = await page.eval(`(() => {
      const slot = document.querySelector(${JSON.stringify(slotSelector)});
      const board = document.getElementById("board");
      return {
        oldSlotTop: slot?.getBoundingClientRect().top ?? null,
        boardLeft: board?.scrollLeft ?? 0,
      };
    })()`);
    assert.equal(
      typeof beforeInsert.oldSlotTop,
      "number",
      "Scenario 10: could not measure insert slot position",
    );

    const insertResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, ruleBtnSelector),
    );
    assert.equal(
      insertResult.fullReload,
      false,
      "Scenario 10: expected HTMX partial swap without full page reload",
    );

    const afterInsert = await page.eval(`(() => {
      const openCard = document.querySelector("article.peg.is-open[data-node-id]");
      const board = document.getElementById("board");
      const rect = openCard?.getBoundingClientRect();
      return {
        nodeId: openCard?.getAttribute("data-node-id") ?? null,
        top: rect ? rect.top : null,
        boardLeft: board?.scrollLeft ?? 0,
      };
    })()`);

    assert.ok(
      afterInsert.nodeId && afterInsert.nodeId !== seed.deepActionId,
      `Scenario 10: expected a newly inserted open card above ${seed.deepActionId}, got ${afterInsert.nodeId}`,
    );
    assert.equal(typeof afterInsert.top, "number", "Scenario 10: newly inserted card missing rect");
    assert.ok(
      afterInsert.top >= 0,
      `Scenario 10: newly inserted card scrolled off top of viewport (top=${afterInsert.top.toFixed(1)}, oldSlotTop=${beforeInsert.oldSlotTop.toFixed(1)})`,
    );
    assert.ok(
      Math.abs(afterInsert.top - beforeInsert.oldSlotTop) <= 80,
      `Scenario 10: newly inserted card top (${afterInsert.top.toFixed(1)}) drifted > 80px from old slot top (${beforeInsert.oldSlotTop.toFixed(1)})`,
    );
    assert.ok(
      afterInsert.top < VIEWPORT.height - 100,
      `Scenario 10: newly inserted card top (${afterInsert.top.toFixed(1)}) is too close to bottom of viewport (< ${VIEWPORT.height - 100})`,
    );
    const hDrift = Math.abs(afterInsert.boardLeft - beforeInsert.boardLeft);
    assert.ok(
      hDrift <= HORIZONTAL_DRIFT_TOLERANCE_PX,
      `Scenario 10: #board.scrollLeft drift ${hDrift.toFixed(1)}px exceeds ${HORIZONTAL_DRIFT_TOLERANCE_PX}px (before=${beforeInsert.boardLeft.toFixed(1)}, after=${afterInsert.boardLeft.toFixed(1)})`,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 11: Publish safety notices start collapsed, expand with readable links,
// keep open state across HTMX morph, and jump/scroll/focus the referenced deep card.
async function runScenario11(ctx) {
  const seed = await seedTallWideWorkflow(ctx.origin, "scroll-s11@example.com");
  const updateRes = await seed.postForm(
    `/draft/nodes/${seed.deepActionId}`,
    {
      csrf_token: seed.csrf,
      draft_revision: seed.rev,
      title: "Delete Stale Alert",
      placement: "delete",
    },
    { "HX-Request": "true" },
  );
  assert.equal(
    updateRes.status,
    200,
    `Scenario 11: failed updating deepActionId to delete: ${updateRes.status}`,
  );

  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    seed.cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);

    const initialState = await page.eval(`(() => {
      const details = document.getElementById("safety-notices-details");
      const count = document.querySelector(".safety-notices-count")?.textContent?.trim() ?? "";
      return {
        exists: Boolean(details),
        open: Boolean(details?.open),
        count,
      };
    })()`);
    assert.equal(initialState.exists, true, "Scenario 11: missing #safety-notices-details");
    assert.equal(initialState.open, false, "Scenario 11: #safety-notices-details must start collapsed");
    assert.equal(initialState.count, "1", `Scenario 11: expected notice count "1", got ${initialState.count}`);

    await clickSelector(page, "#safety-notices-summary");
    await waitForFrames(page, 2);

    const expandedState = await page.eval(`(() => {
      const details = document.getElementById("safety-notices-details");
      const links = Array.from(document.querySelectorAll(".safety-notice-link")).map((a) => ({
        text: (a.textContent || "").trim(),
        nodeId: a.getAttribute("data-jump-node") || "",
      }));
      return { open: Boolean(details?.open), links };
    })()`);
    assert.equal(expandedState.open, true, "Scenario 11: clicking summary should expand notices");
    assert.equal(expandedState.links.length, 2, `Scenario 11: expected 2 notice links, got ${expandedState.links.length}`);
    for (const link of expandedState.links) {
      assert.ok(link.text.length > 0, "Scenario 11: safety notice link text must be non-empty");
      assert.ok(
        !/^n_[0-9a-f]+$/i.test(link.text),
        `Scenario 11: safety notice link leaked raw node ID ${link.text}`,
      );
    }
    const targetLink = expandedState.links[1];
    assert.equal(targetLink.nodeId, seed.deepActionId, "Scenario 11: target link should reference deepActionId");
    assert.equal(targetLink.text, "Delete Stale Alert", `Scenario 11: target link text = ${targetLink.text}`);

    const targetLinkSelector = `.safety-notice-link[data-jump-node="${seed.deepActionId}"]`;
    const jumpResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, targetLinkSelector),
    );
    assert.equal(
      jumpResult.fullReload,
      false,
      "Scenario 11: clicking safety notice link should perform HTMX partial morph",
    );

    const afterJump = await page.eval(`(() => {
      const details = document.getElementById("safety-notices-details");
      const card = document.getElementById(${JSON.stringify("node-" + seed.deepActionId)});
      const toggle = card?.querySelector(".peg-toggle");
      const toggleRect = toggle?.getBoundingClientRect();
      return {
        detailsOpen: Boolean(details?.open),
        cardIsOpen: Boolean(card?.classList.contains("is-open")),
        winY: window.scrollY,
        toggleRect: toggleRect
          ? {
              top: toggleRect.top,
              bottom: toggleRect.bottom,
              left: toggleRect.left,
              right: toggleRect.right,
            }
          : null,
        activeIsToggle: Boolean(toggle && document.activeElement === toggle),
      };
    })()`);

    assert.equal(afterJump.detailsOpen, true, "Scenario 11: #safety-notices-details must stay open after morph");
    assert.equal(afterJump.cardIsOpen, true, `Scenario 11: #node-${seed.deepActionId} must be .is-open`);
    assert.ok(afterJump.winY > 400, `Scenario 11: expected page to scroll down to deep card, got winY=${afterJump.winY}`);
    assert.ok(afterJump.toggleRect, "Scenario 11: missing target .peg-toggle rect");
    assert.ok(
      afterJump.toggleRect.top >= 0 &&
        afterJump.toggleRect.bottom <= VIEWPORT.height &&
        afterJump.toggleRect.left >= 0 &&
        afterJump.toggleRect.right <= VIEWPORT.width,
      `Scenario 11: target card toggle outside viewport: ${JSON.stringify(afterJump.toggleRect)}`,
    );
    assert.equal(
      afterJump.activeIsToggle,
      true,
      "Scenario 11: document.activeElement must be the target card's .peg-toggle",
    );
  } finally {
    await cleanup();
  }
}

// Scenario 12: Brand logo tooltip reflects -ldflags metadata and toggles on hover and focus.
async function runScenario12(ctx) {
  const expectedTip = "Mailchute v1.2.1-e2e · Released 2026-12-20";
  const loginRes = await fetch(`${ctx.origin}/dev/login`, {
    method: "POST",
    headers: {
      Origin: ctx.origin,
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: new URLSearchParams({
      email: "scroll-s12@example.com",
      display_name: "Tooltip Tester",
    }).toString(),
    redirect: "manual",
  });
  assert.equal(loginRes.status, 303, `Scenario 12: dev login failed: ${loginRes.status}`);
  const sc = loginRes.headers.get("set-cookie") ?? "";
  assert.ok(sc.startsWith("mailchute_session="), "Scenario 12: missing session cookie");
  const cookieHeader = sc.split(";")[0];
  const cookieValue = cookieHeader.slice("mailchute_session=".length);

  // Dismiss welcome tutorial so its top-layer dialog does not obscure pointer hover on .brand.
  const homeRes = await fetch(`${ctx.origin}/`, {
    headers: { Cookie: cookieHeader },
  });
  assert.equal(homeRes.status, 200, `Scenario 12: initial GET / failed: ${homeRes.status}`);
  const csrf = extractHiddenInput(await homeRes.text(), "csrf_token");
  assert.ok(csrf, "Scenario 12: missing csrf_token");
  const dismissRes = await fetch(`${ctx.origin}/tutorial/dismiss`, {
    method: "POST",
    headers: {
      Origin: ctx.origin,
      Cookie: cookieHeader,
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: new URLSearchParams({ csrf_token: csrf }).toString(),
    redirect: "manual",
  });
  assert.ok(
    dismissRes.status === 303 || dismissRes.status === 200,
    `Scenario 12: tutorial dismiss failed: ${dismissRes.status}`,
  );

  async function waitForTooltipState(page, wantVisible) {
    const wantVisibility = wantVisible ? "visible" : "hidden";
    const wantOpacity = wantVisible ? "1" : "0";
    const deadline = Date.now() + 2000;
    let last = null;
    while (Date.now() < deadline) {
      last = await page.eval(`(() => {
        const tip = document.getElementById("brand-version-tip");
        if (!tip) return null;
        const style = getComputedStyle(tip);
        const r = tip.getBoundingClientRect();
        return {
          text: (tip.textContent || "").trim(),
          role: tip.getAttribute("role"),
          visibility: style.visibility,
          opacity: style.opacity,
          rect: { top: r.top, left: r.left, bottom: r.bottom, right: r.right, width: r.width, height: r.height },
          scrollWidth: document.documentElement.scrollWidth,
          clientWidth: document.documentElement.clientWidth,
        };
      })()`);
      if (last && last.visibility === wantVisibility && last.opacity === wantOpacity) {
        return last;
      }
      await sleep(30);
    }
    throw new Error(
      `Scenario 12: timed out waiting for tooltip visibility=${wantVisibility} opacity=${wantOpacity}, last=${JSON.stringify(last)}`,
    );
  }

  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    cookieValue,
  );
  try {
    await navigateAndWait(page, `${ctx.origin}/`);

    const initial = await page.eval(`(() => {
      const brand = document.querySelector(".brand");
      const tip = document.getElementById("brand-version-tip");
      if (!brand || !tip) return null;
      const style = getComputedStyle(tip);
      const r = brand.getBoundingClientRect();
      return {
        describedBy: brand.getAttribute("aria-describedby"),
        hasTitle: brand.hasAttribute("title"),
        text: (tip.textContent || "").trim(),
        role: tip.getAttribute("role"),
        visibility: style.visibility,
        opacity: style.opacity,
        centerX: r.left + r.width / 2,
        centerY: r.top + r.height / 2,
      };
    })()`);
    assert.ok(initial, "Scenario 12: missing .brand or #brand-version-tip");
    assert.equal(initial.describedBy, "brand-version-tip", "Scenario 12: wrong aria-describedby");
    assert.equal(initial.hasTitle, false, "Scenario 12: .brand must not have a title attribute");
    assert.equal(initial.role, "tooltip", "Scenario 12: #brand-version-tip must have role=tooltip");
    assert.equal(initial.text, expectedTip, `Scenario 12: tooltip text = ${initial.text}`);
    assert.equal(initial.visibility, "hidden", "Scenario 12: tooltip should start hidden");
    assert.equal(initial.opacity, "0", "Scenario 12: tooltip should start with opacity 0");

    await page.send("Input.dispatchMouseEvent", {
      type: "mouseMoved",
      x: initial.centerX,
      y: initial.centerY,
      button: "none",
    });
    const hovered = await waitForTooltipState(page, true);
    assert.ok(
      hovered.rect.top >= 0 &&
        hovered.rect.left >= 0 &&
        hovered.rect.bottom <= VIEWPORT.height &&
        hovered.rect.right <= VIEWPORT.width,
      `Scenario 12: hovered tooltip outside viewport: ${JSON.stringify(hovered.rect)}`,
    );
    assert.ok(
      hovered.scrollWidth <= hovered.clientWidth,
      `Scenario 12: hovered tooltip caused horizontal overflow (${hovered.scrollWidth} > ${hovered.clientWidth})`,
    );

    await page.send("Input.dispatchMouseEvent", {
      type: "mouseMoved",
      x: VIEWPORT.width - 20,
      y: VIEWPORT.height - 20,
      button: "none",
    });
    await waitForTooltipState(page, false);

    const activeIsBrand = await page.eval(`(() => {
      const brand = document.querySelector(".brand");
      brand?.focus();
      return document.activeElement === brand;
    })()`);
    assert.equal(activeIsBrand, true, "Scenario 12: failed to focus .brand");
    const focused = await waitForTooltipState(page, true);
    assert.ok(
      focused.rect.top >= 0 &&
        focused.rect.left >= 0 &&
        focused.rect.bottom <= VIEWPORT.height &&
        focused.rect.right <= VIEWPORT.width,
      `Scenario 12: focused tooltip outside viewport: ${JSON.stringify(focused.rect)}`,
    );
  } finally {
    await cleanup();
  }
}

// Scenario 13: Dynamic Rule Check, Action, and Integration continue_next editors.
async function runScenario13(ctx) {
  const loginRes = await fetch(`${ctx.origin}/dev/login`, {
    method: "POST",
    headers: {
      Origin: ctx.origin,
      "Content-Type": "application/x-www-form-urlencoded",
    },
    body: new URLSearchParams({
      email: "scroll-s13@example.com",
      display_name: "Editor Sweep Tester",
    }).toString(),
    redirect: "manual",
  });
  assert.equal(loginRes.status, 303, `Scenario 13: dev login failed: ${loginRes.status}`);
  const sc = loginRes.headers.get("set-cookie") ?? "";
  assert.ok(sc.startsWith("mailchute_session="), "Scenario 13: missing session cookie");
  const cookieHeader = sc.split(";")[0];
  const cookieValue = cookieHeader.slice("mailchute_session=".length);

  async function postForm(pathname, params, extraHeaders = {}) {
    return fetch(`${ctx.origin}${pathname}`, {
      method: "POST",
      headers: {
        Origin: ctx.origin,
        Cookie: cookieHeader,
        "Content-Type": "application/x-www-form-urlencoded",
        ...extraHeaders,
      },
      body: new URLSearchParams(params).toString(),
      redirect: "manual",
    });
  }

  const homeRes = await fetch(`${ctx.origin}/`, { headers: { Cookie: cookieHeader } });
  assert.equal(homeRes.status, 200, `Scenario 13: GET / failed: ${homeRes.status}`);
  const homeHtml = await homeRes.text();
  const csrf = extractHiddenInput(homeHtml, "csrf_token");
  assert.ok(csrf, "Scenario 13: missing csrf_token");

  await postForm("/tutorial/dismiss", { csrf_token: csrf });

  // Seed an offline Slack connection via devRoundTripper so Integration editor can save.
  const connRes = await postForm("/integrations", {
    csrf_token: csrf,
    provider: "slack",
    name: "E2E Slack",
    url: "https://hooks.slack.com/triggers/T1/B1/E2E",
  });
  assert.ok(
    connRes.status === 303 || connRes.status === 200,
    `Scenario 13: create Slack connection failed: ${connRes.status}`,
  );

  // Set default boss@example.com on n_boss to verify automatic default clearing on switch.
  const editInitRes = await fetch(`${ctx.origin}/?edit=n_boss`, { headers: { Cookie: cookieHeader } });
  const initRev = extractHiddenInput(await editInitRes.text(), "draft_revision");
  const setBossRes = await postForm(
    "/draft/nodes/n_boss",
    {
      csrf_token: csrf,
      draft_revision: initRev,
      title: "Boss Check",
      field: "from",
      value: "boss@example.com",
    },
    { "HX-Request": "true" },
  );
  assert.equal(setBossRes.status, 200, `Scenario 13: seed n_boss failed: ${setBossRes.status}`);

  const { page, cleanup } = await openIsolatedPage(
    ctx.browserCdp,
    ctx.cdpPort,
    ctx.origin,
    cookieValue,
  );
  try {
    // 1. Rule Check dynamic dropdown transitions.
    await navigateAndWait(page, `${ctx.origin}/?edit=n_boss`);

    const setRuleField = async (value) =>
      page.eval(`(() => {
        const sel = document.getElementById("field-n_boss");
        sel.value = ${JSON.stringify(value)};
        sel.dispatchEvent(new Event("change", { bubbles: true }));
        const form = sel.closest("form");
        const valInput = document.getElementById("val-n_boss");
        const grpCtrl = document.getElementById("group-val-n_boss");
        const fromPanel = form.querySelector('[data-rule-panel="from"]');
        const valPanel = form.querySelector('[data-rule-panel="value"]');
        const grpPanel = form.querySelector('[data-rule-panel="from_group"]');
        const flagPanel = form.querySelector('[data-rule-panel="flag"]');
        return {
          fromHidden: fromPanel.hidden,
          valHidden: valPanel.hidden,
          grpHidden: grpPanel.hidden,
          flagHidden: flagPanel.hidden,
          valDisabled: valInput.disabled,
          valType: valInput.type,
          valValue: valInput.value,
          valPlaceholder: valInput.placeholder,
          valLabel: form.querySelector('[data-rule-value-label]').textContent.trim(),
          flagHint: form.querySelector('[data-rule-flag-hint]').textContent.trim(),
          grpDisabled: grpCtrl.disabled,
          grpTag: grpCtrl.tagName,
        };
      })()`);

    const stStarts = await setRuleField("subject_starts");
    assert.equal(stStarts.fromHidden, true, "Scenario 13: from panel should hide for subject_starts");
    assert.equal(stStarts.valHidden, false, "Scenario 13: value panel should show for subject_starts");
    assert.equal(stStarts.valLabel, "Subject prefixes (comma-separated)");
    assert.equal(stStarts.valPlaceholder, "[Alert], Re: Quarterly, Action Required:");
    assert.equal(stStarts.valValue, "", "Scenario 13: default boss@example.com must clear on switch");

    await page.eval(`(() => {
      const el = document.getElementById("val-n_boss");
      el.value = "URGENT:";
    })()`);
    const saveStartsBtn = '#node-n_boss form.editor-form button[type="submit"]';
    await page.eval(`document.querySelector(${JSON.stringify(saveStartsBtn)})?.scrollIntoView({ block: "center" })`);
    await waitForFrames(page, 2);
    const saveStarts = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, saveStartsBtn),
    );
    assert.equal(saveStarts.fullReload, false, "Scenario 13: save subject_starts should use HTMX");
    const startsSummary = await page.eval(
      `document.querySelector('#node-n_boss .peg-summary')?.textContent?.trim() ?? ""`,
    );
    assert.equal(startsSummary, "Subject starts with: URGENT:");

    const stAge = await setRuleField("age_days");
    assert.equal(stAge.valType, "number", "Scenario 13: age_days should switch input type to number");
    assert.equal(stAge.valValue, "", "Scenario 13: non-numeric value must clear for age_days");

    const stAttach = await setRuleField("has_attachment");
    assert.equal(stAttach.valHidden, true, "Scenario 13: value panel should hide for has_attachment");
    assert.equal(stAttach.valDisabled, true, "Scenario 13: value input should disable for has_attachment");
    assert.equal(stAttach.flagHidden, false, "Scenario 13: flag panel should show for has_attachment");
    assert.ok(stAttach.flagHint.length > 0, "Scenario 13: flag hint should be non-empty");

    await page.eval(`document.querySelector(${JSON.stringify(saveStartsBtn)})?.scrollIntoView({ block: "center" })`);
    await waitForFrames(page, 2);
    const saveFlag = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, saveStartsBtn),
    );
    assert.equal(saveFlag.fullReload, false, "Scenario 13: save has_attachment should use HTMX");
    const flagResOk = saveFlag.responses.some((r) => r.url.includes("/draft/nodes/n_boss") && r.status === 200);
    assert.equal(flagResOk, true, "Scenario 13: saving has_attachment must succeed with HTTP 200");

    const stGroup = await setRuleField("from_group");
    assert.equal(stGroup.grpHidden, false, "Scenario 13: from_group panel should show");
    assert.equal(stGroup.grpDisabled, false, "Scenario 13: from_group control should enable");
    assert.equal(stGroup.grpTag, "SELECT", "Scenario 13: from_group should render GAL <select>");

    // 2. Action editor dynamic dropdown transitions.
    await navigateAndWait(page, `${ctx.origin}/?edit=n_act_boss`);
    const setActionPlacement = async (value) =>
      page.eval(`(() => {
        const sel = document.getElementById("place-n_act_boss");
        sel.value = ${JSON.stringify(value)};
        sel.dispatchEvent(new Event("change", { bubbles: true }));
        const form = sel.closest("form");
        const folderPanel = form.querySelector('[data-action-panel="folder"]');
        const folderInput = folderPanel.querySelector('input[name="folder"]');
        const trackPanel = form.querySelector('[data-action-panel="track_thread"]');
        const trackInput = trackPanel.querySelector('input[name="track_thread"]');
        return {
          folderHidden: folderPanel.hidden,
          folderDisabled: folderInput.disabled,
          trackHidden: trackPanel.hidden,
          trackDisabled: trackInput.disabled,
          hint: form.querySelector('[data-action-continue-hint]').textContent.trim(),
        };
      })()`);

    const actMove = await setActionPlacement("move_folder");
    assert.equal(actMove.folderHidden, false);
    assert.equal(actMove.folderDisabled, false);
    assert.equal(actMove.trackHidden, false);
    assert.ok(actMove.hint.includes("STOP"));

    const actArchive = await setActionPlacement("archive");
    assert.equal(actArchive.folderHidden, true);
    assert.equal(actArchive.folderDisabled, true);
    assert.equal(actArchive.trackHidden, false);
    assert.ok(actArchive.hint.includes("STOP"));

    const actNone = await setActionPlacement("none");
    assert.equal(actNone.folderHidden, true);
    assert.equal(actNone.folderDisabled, true);
    assert.equal(actNone.trackHidden, true);
    assert.equal(actNone.trackDisabled, true);
    assert.ok(actNone.hint.includes("automatically continue"));

    // 3. Insert Integration & continue, then toggle continue_next OFF/ON.
    await navigateAndWait(page, `${ctx.origin}/`);
    const insIntBtn = 'form[action="/draft/nodes/n_boss/insert-before"] button[name="kind"][value="integration"]';
    await page.eval(`(() => {
      const form = document.querySelector('form[action="/draft/nodes/n_boss/insert-before"]');
      const slot = form.closest('details.add-slot');
      if (slot) slot.open = true;
      document.querySelector(${JSON.stringify(insIntBtn)})?.scrollIntoView({ block: "center" });
    })()`);
    await waitForFrames(page, 2);
    const insIntResult = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, insIntBtn),
    );
    assert.equal(insIntResult.fullReload, false, "Scenario 13: insert integration should use HTMX");

    const intNodeId = await page.eval(
      `document.querySelector('article.peg.peg--int.is-open')?.getAttribute('data-node-id') ?? ""`,
    );
    assert.ok(intNodeId, "Scenario 13: expected newly inserted open integration card");
    const hasLaneInitially = await page.eval(
      `Boolean(document.querySelector('li.lane[data-parent-id=${JSON.stringify(intNodeId)}][data-branch-id="next"]'))`,
    );
    assert.equal(hasLaneInitially, true, "Scenario 13: inserted integration must show Then continue lane");

    const intSaveBtn = `#node-${intNodeId} form.editor-form button[type="submit"]`;
    await page.eval(`(() => {
      const cb = document.querySelector('#node-${intNodeId} input[name="continue_next"]');
      cb.checked = false;
      document.querySelector(${JSON.stringify(intSaveBtn)})?.scrollIntoView({ block: "center" });
    })()`);
    await waitForFrames(page, 2);
    const turnOffBlocked = await runNetworkActionAndSettle(page, () =>
      clickSelector(page, intSaveBtn),
    );
    assert.equal(
      turnOffBlocked.responses.some((r) => r.status === 422),
      true,
      "Scenario 13: turning off continue_next with child must return 422",
    );
    const errText = await page.eval(
      `document.getElementById('err-cont-${intNodeId}')?.textContent?.trim() ?? ""`,
    );
    assert.ok(errText.includes("Delete the steps after this integration"));

    // Delete child (n_boss), then toggle continue_next OFF -> lane disappears, ON -> lane reappears.
    const childRev = await page.eval(
      `document.querySelector('#node-${intNodeId} input[name="draft_revision"]')?.value ?? ""`,
    );
    const delChildRes = await postForm(
      "/draft/nodes/n_boss/delete",
      { csrf_token: csrf, draft_revision: childRev },
      { "HX-Request": "true" },
    );
    assert.equal(delChildRes.status, 200, `Scenario 13: delete n_boss failed: ${delChildRes.status}`);
    await navigateAndWait(page, `${ctx.origin}/?edit=${intNodeId}`);
    await page.eval(`(() => {
      document.querySelector('#node-${intNodeId} input[name="continue_next"]').checked = false;
      document.querySelector(${JSON.stringify(intSaveBtn)})?.scrollIntoView({ block: "center" });
    })()`);
    await waitForFrames(page, 2);
    await runNetworkActionAndSettle(page, () => clickSelector(page, intSaveBtn));
    const laneAfterOff = await page.eval(
      `Boolean(document.querySelector('li.lane[data-parent-id=${JSON.stringify(intNodeId)}][data-branch-id="next"]'))`,
    );
    assert.equal(laneAfterOff, false, "Scenario 13: Then continue lane must hide when continue_next is OFF");

    await page.eval(`(() => {
      document.querySelector('#node-${intNodeId} input[name="continue_next"]').checked = true;
      document.querySelector(${JSON.stringify(intSaveBtn)})?.scrollIntoView({ block: "center" });
    })()`);
    await waitForFrames(page, 2);
    await runNetworkActionAndSettle(page, () => clickSelector(page, intSaveBtn));
    const laneAfterOn = await page.eval(
      `Boolean(document.querySelector('li.lane[data-parent-id=${JSON.stringify(intNodeId)}][data-branch-id="next"]'))`,
    );
    assert.equal(laneAfterOn, true, "Scenario 13: Then continue lane must appear when continue_next is ON");
  } finally {
    await cleanup();
  }
}

async function main() {
  const tmpDir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "mailchute-e2e-")));
  let serverProc = null;
  let chromeProc = null;
  let browserCdp = null;
  let cleanupPromise = null;

  const cleanupAll = () => {
    if (cleanupPromise) return cleanupPromise;
    cleanupPromise = (async () => {
      if (browserCdp) {
        browserCdp.close();
        browserCdp = null;
      }
      const procs = [chromeProc, serverProc];
      chromeProc = null;
      serverProc = null;
      await Promise.all(procs.map((p) => stopProcess(p, 3000)));
      try {
        fs.rmSync(tmpDir, { recursive: true, force: true });
      } catch {
        // Ignore cleanup errors.
      }
    })();
    return cleanupPromise;
  };

  const onSignal = (sig) => {
    void cleanupAll().finally(() => {
      process.exit(sig === "SIGINT" ? 130 : 143);
    });
  };
  process.on("SIGINT", onSignal);
  process.on("SIGTERM", onSignal);

  try {
    const binPath = buildDevmodeBinary(tmpDir);
    const port = await getFreePort();
    const server = await startServer(binPath, tmpDir, port);
    serverProc = server.proc;

    const chrome = await startChrome(tmpDir);
    chromeProc = chrome.proc;
    browserCdp = await CdpClient.connect(chrome.wsUrl);

    const ctx = {
      origin: server.origin,
      cdpPort: chrome.cdpPort,
      browserCdp,
    };

    const tests = [
      {
        name: "1a. Card select & collapse (Fit-to-width + Assistant closed)",
        fn: () =>
          runScenario1Combination(ctx, {
            name: "1a",
            email: "scroll-s1a@example.com",
            zoom100: false,
            assistantOpen: false,
          }),
      },
      {
        name: "1b. Card select & collapse (100% zoom + Assistant closed)",
        fn: () =>
          runScenario1Combination(ctx, {
            name: "1b",
            email: "scroll-s1b@example.com",
            zoom100: true,
            assistantOpen: false,
          }),
      },
      {
        name: "1c. Card select & collapse (Fit-to-width + Assistant open)",
        fn: () =>
          runScenario1Combination(ctx, {
            name: "1c",
            email: "scroll-s1c@example.com",
            zoom100: false,
            assistantOpen: true,
          }),
      },
      {
        name: "1d. Card select & collapse (100% zoom + Assistant open)",
        fn: () =>
          runScenario1Combination(ctx, {
            name: "1d",
            email: "scroll-s1d@example.com",
            zoom100: true,
            assistantOpen: true,
          }),
      },
      {
        name: "2. + Add step -> Action and Save action on a deep branch",
        fn: () => runScenario2(ctx),
      },
      {
        name: "3. Validation failure (422) inside an open editor",
        fn: () => runScenario3(ctx),
      },
      {
        name: "4. Delete step & below (anchor-deleted fallback)",
        fn: () => runScenario4(ctx),
      },
      {
        name: "5. Delayed response while user scrolls mid-request (no snap-back)",
        fn: () => runScenario5(ctx),
      },
      {
        name: "6. Keyboard focus restoration on .peg-toggle without scrolling",
        fn: () => runScenario6(ctx),
      },
      {
        name: "7. JavaScript-disabled click on .peg-toggle (progressive enhancement)",
        fn: () => runScenario7(ctx),
      },
      {
        name: "8. ResizeObserver reflow preserves scroll without HTMX swap",
        fn: () => runScenario8(ctx),
      },
      {
        name: "9. Welcome tutorial stays top-layer modal across board morph and dismisses cleanly",
        fn: () => runScenario9(ctx),
      },
      {
        name: "10. + Insert step above deep card opens newly inserted card within viewport",
        fn: () => runScenario10(ctx),
      },
      {
        name: "11. Safety notices collapse by default, keep state across morph, and jump to deep card",
        fn: () => runScenario11(ctx),
      },
      {
        name: "12. Brand logo tooltip shows build version/date on hover and focus",
        fn: () => runScenario12(ctx),
      },
      {
        name: "13. Rule Check, Action, and Integration continue_next dynamic editors",
        fn: () => runScenario13(ctx),
      },
    ];

    let passed = 0;
    let failed = 0;
    for (const t of tests) {
      const started = Date.now();
      try {
        await t.fn();
        passed++;
        console.log(`PASS  ${t.name} (${Date.now() - started}ms)`);
      } catch (err) {
        failed++;
        const msg = err instanceof Error ? err.message : String(err);
        console.error(`FAIL  ${t.name} (${Date.now() - started}ms)\n      ${msg}`);
      }
    }

    console.log(`\nSummary: ${passed} passed, ${failed} failed (${tests.length} total)`);
    if (failed > 0) {
      process.exitCode = 1;
    }
  } finally {
    process.off("SIGINT", onSignal);
    process.off("SIGTERM", onSignal);
    await cleanupAll();
  }
}

await main();

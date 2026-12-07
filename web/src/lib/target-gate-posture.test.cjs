const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");
const ts = require("typescript");

const postureCode = ts.transpileModule(fs.readFileSync(path.join(__dirname, "target-gate-posture.ts"), "utf8"), {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
}).outputText;
const postureCtx = { exports: {}, AbortController, setTimeout, clearTimeout, Promise, Error };
vm.runInNewContext(postureCode, postureCtx, { filename: "target-gate-posture.js" });
const { createPostureRefresher } = postureCtx.exports;
const neverSettles = () => new Promise(() => undefined);

test("a hung initial request becomes unavailable within the deadline", async () => {
  let signal;
  let unavailable = 0;
  const refresher = createPostureRefresher(
    (receivedSignal) => {
      signal = receivedSignal;
      return neverSettles();
    },
    () => assert.fail("hung request must not produce a posture"),
    () => unavailable++,
    10,
  );
  await refresher.refresh();
  assert.equal(unavailable, 1);
  assert.equal(signal.aborted, true);
  refresher.dispose();
});

test("a hung refresh replaces an old value with unavailable", async () => {
  let calls = 0;
  let state = "loading";
  const refresher = createPostureRefresher(
    () => (++calls === 1 ? Promise.resolve({ count: 2 }) : neverSettles()),
    (value) => {
      state = `ready:${value.count}`;
    },
    () => {
      state = "unavailable";
    },
    10,
  );
  await refresher.refresh();
  assert.equal(state, "ready:2");
  await refresher.refresh();
  assert.equal(state, "unavailable");
  refresher.dispose();
});

test("a mutation queued behind a hung request gets a fresh read", async () => {
  let calls = 0;
  let resolveFresh;
  let unavailable = 0;
  const fresh = new Promise((resolve) => {
    resolveFresh = resolve;
  });
  const refresher = createPostureRefresher(
    () => (++calls === 1 ? neverSettles() : Promise.resolve({ count: 0 })),
    (value) => resolveFresh(value.count),
    () => unavailable++,
    10,
  );
  const first = refresher.refresh();
  void refresher.refresh();
  await first;
  assert.equal(await fresh, 0);
  assert.equal(calls, 2);
  assert.equal(unavailable, 1);
  refresher.dispose();
});

const apiCompiled = ts.transpileModule(fs.readFileSync(path.join(__dirname, "api.ts"), "utf8"), {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
}).outputText;

test("successful task mutation and revival paths refresh posture, failed mutations do not", async () => {
  const events = [];
  let responseStatus = 200;
  const apiExports = {};
  const configCompiled = ts.transpileModule(fs.readFileSync(path.join(__dirname, "../i18n/config.ts"), "utf8"), {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS },
  }).outputText;
  const configExports = {};
  vm.runInNewContext(configCompiled, { exports: configExports });

  vm.runInNewContext(apiCompiled, {
    exports: apiExports,
    process: { env: {} },
    URLSearchParams,
    Event: class {
      constructor(type) {
        this.type = type;
      }
    },
    window: {
      dispatchEvent: (ev) => events.push(ev.type),
      location: { href: "" },
    },
    require: (id) => {
      if (id === "@/lib/auth") return { auth: { getToken: () => "tok", hasEnterpriseSession: () => false, clearToken: () => {} } };
      if (id === "@/lib/mock/enabled") return { MOCK: false };
      if (id === "@/lib/mock/handler") return { mockHandle: () => assert.fail("unexpected mock") };
      if (id === "@/lib/sse") return { SSEStream: class SSEStream {} };
      if (id === "@/i18n/config") return configExports;
      if (id === "@/lib/workbench-path") return { requestProjectFromLocation: () => "" };
      throw new Error(`Unexpected runtime import: ${id}`);
    },
    fetch: async () => ({
      status: responseStatus,
      ok: responseStatus < 400,
      headers: { get: () => null },
      json: async () => (responseStatus < 400 ? { ok: true } : { error: "fixture failure" }),
    }),
  });

  const { http, TARGET_GATE_POSTURE_REFRESH_EVENT } = apiExports;
  for (const [method, p] of [
    ["POST", "/tasks/7/goals"],
    ["PATCH", "/tasks/7/goals/4"],
    ["POST", "/tasks/7/intents/3/rerun"],
    ["POST", "/tasks/7/intents/rerun-blocked"],
    ["POST", "/exploration/findings/8/deepen"],
  ]) {
    await http(p, { method });
  }
  assert.deepEqual(events, Array(5).fill(TARGET_GATE_POSTURE_REFRESH_EVENT));
  responseStatus = 500;
  await assert.rejects(http("/tasks/7/goals", { method: "POST" }), /fixture failure/);
  assert.equal(events.length, 5);
});

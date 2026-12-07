import {
  isLegacyOperatorPath,
  legacyOperatorDestination,
  rewriteOperatorHref,
  workbenchPath,
  workbenchProjectFromPath,
} from "./workbench-path.ts";
import assert from "node:assert/strict";
import test from "node:test";

test("project id comes from the workbench URL", () => {
  assert.equal(workbenchProjectFromPath("/workbench/p/proj-1/tasks/"), "proj-1");
  assert.equal(workbenchProjectFromPath("/workbench/p/_/tasks"), "");
  assert.equal(workbenchProjectFromPath("/function/tasks"), "");
});

test("operator links keep the current project", () => {
  assert.equal(
    rewriteOperatorHref("/function/tasks/detail?id=15&tab=findings", "proj-1"),
    "/workbench/p/proj-1/tasks/detail?id=15&tab=findings",
  );
  assert.equal(rewriteOperatorHref("/dashboard", "proj-1"), "/workbench/p/proj-1/dashboard");
  assert.equal(rewriteOperatorHref("/chat?c=3", "proj-1"), "/workbench/p/proj-1/chat?c=3");
  assert.equal(rewriteOperatorHref("/enterprise/admin", "proj-1"), "/enterprise/admin");
  assert.equal(workbenchPath("proj-1", "tasks"), "/workbench/p/proj-1/tasks");
});

test("old operator bookmarks can be sent into one project", () => {
  assert.equal(isLegacyOperatorPath("/function/tasks/"), true);
  assert.equal(isLegacyOperatorPath("/system/settings"), false);
  assert.equal(
    legacyOperatorDestination("/function/findings/detail?id=4", "proj-1"),
    "/workbench/p/proj-1/findings/detail?id=4",
  );
});

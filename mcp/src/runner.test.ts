import test from "node:test";
import assert from "node:assert/strict";
import { assertDownloadPath } from "./runner.js";

test("accepts import paths inside Plex downloads", () => {
  assert.equal(assertDownloadPath("/Volumes/Plex/downloads/example"), "/Volumes/Plex/downloads/example");
});

test("rejects traversal outside Plex downloads", () => {
  assert.throws(() => assertDownloadPath("/Volumes/Plex/downloads/../../etc"), /must be inside/);
});

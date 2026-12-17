import test from "node:test";
import assert from "node:assert/strict";
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";

const require = createRequire(import.meta.url);
const F = require("../../public/xs-bastion-files.js");

test("remote path helpers", () => {
  assert.equal(F.joinPath("/home/ops", "a.txt"), "/home/ops/a.txt");
  assert.equal(F.joinPath("/", "etc"), "/etc");
  assert.equal(F.joinPath("/home/ops", "../root/./x"), "/home/root/x");
  assert.equal(F.joinPath("/home/ops", "/var/log"), "/var/log");
  assert.equal(F.parentPath("/home/ops"), "/home");
  assert.equal(F.parentPath("/home"), "/");
  assert.equal(F.parentPath("/"), "/");
  assert.deepEqual(F.crumbs("/var/log").map((c) => c.path), ["/", "/var", "/var/log"]);
});

test("name validation and sizes", () => {
  assert.equal(F.badName("ok.txt"), "");
  assert.ok(F.badName(""));
  assert.ok(F.badName("a/b"));
  assert.ok(F.badName(".."));
  assert.equal(F.fmtBytes(512), "512 B");
  assert.equal(F.fmtBytes(1536), "1.5 KB");
  assert.equal(F.fmtBytes(100 * 1024 * 1024), "100 MB");
});

test("grant actions gate the panel", () => {
  assert.equal(F.allowed({ actions: ["connect", "download"] }, "upload"), false);
  assert.equal(F.allowed({ actions: ["connect", "download"] }, "download"), true);
  assert.equal(F.allowed({ actions: null }, "upload"), true);
});

test("transfer audit query drops empty filters", () => {
  assert.deepEqual(F.transferQuery({ q: "web", operation: "", status: "failed" }, 2, 20), { page: 2, size: 20, q: "web", status: "failed" });
});

test("terminal no longer puts access_token in the WebSocket URL when tickets are available", () => {
  const src = readFileSync(new URL("../../public/xs-bastion.js", import.meta.url), "utf8");
  assert.match(src, /X\.wsConnect\(WS_PATH \+ "\?" \+ qstr\(params\)\)/);
  assert.match(src, /xs-bastion-files\.js/);
  const html = readFileSync(new URL("../../public/index.html", import.meta.url), "utf8");
  assert.ok(html.indexOf('src="xs-vt.js"') < html.indexOf('src="xs-bastion.js"'), "VT renderer loads before the terminal");
  assert.match(html, /k: "filexfer", t: "文件传输"/);
});

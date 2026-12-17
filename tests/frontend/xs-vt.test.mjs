import test from "node:test";
import assert from "node:assert/strict";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const { Terminal, color256 } = require("../../public/xs-vt.js");

const screen = (t) => t.lines.map((l) => l.map((c) => c.ch).join("").replace(/\s+$/, ""));

test("plain text, CR/LF, backspace and tab", () => {
  const t = new Terminal(20, 4);
  t.write("hello\r\nwor\bX\tY");
  assert.deepEqual(screen(t).slice(0, 2), ["hello", "woX     Y"]);
  assert.equal(t.y, 1);
});

test("carriage return overwrites (progress bars)", () => {
  const t = new Terminal(20, 3);
  t.write("10%\r55%\r100%");
  assert.equal(screen(t)[0], "100%");
});

test("autowrap with deferred wrap at the last column", () => {
  const t = new Terminal(5, 3);
  t.write("abcde");
  assert.equal(t.y, 0, "cursor stays on the line until the next printable");
  t.write("f");
  assert.deepEqual(screen(t).slice(0, 2), ["abcde", "f"]);
  const t2 = new Terminal(5, 3);
  t2.write("abcde\r\nx");
  assert.deepEqual(screen(t2).slice(0, 2), ["abcde", "x"], "CR LF after a full line must not add an empty line");
});

test("scrolling pushes lines into scrollback", () => {
  const t = new Terminal(10, 3);
  t.write("1\r\n2\r\n3\r\n4");
  assert.deepEqual(screen(t), ["2", "3", "4"]);
  assert.equal(t.scrollback.length, 1);
  assert.equal(t.toText(), "1\n2\n3\n4");
});

test("cursor addressing and erase (clear screen)", () => {
  const t = new Terminal(10, 4);
  t.write("aaaa\r\nbbbb\r\ncccc");
  t.write("\x1b[2;3H");
  assert.equal(t.y, 1); assert.equal(t.x, 2);
  t.write("\x1b[K");
  assert.equal(screen(t)[1], "bb");
  t.write("\x1b[1A\x1b[2D\x1b[1K");
  assert.equal(screen(t)[0], " aaa");
  t.write("\x1b[H\x1b[2J");
  assert.deepEqual(screen(t), ["", "", "", ""]);
  assert.equal(t.x, 0); assert.equal(t.y, 0);
  t.write("\x1b[3J");
  assert.equal(t.scrollback.length, 0);
});

test("SGR colors: 16, bright, 256 and truecolor, reset", () => {
  const t = new Terminal(20, 2);
  t.write("\x1b[1;31mR\x1b[0m\x1b[92mG\x1b[38;5;196mX\x1b[48;2;1;2;3mY\x1b[39;49mZ");
  const row = t.lines[0];
  assert.equal(row[0].a.fg, "#cd3131"); assert.equal(row[0].a.bold, true);
  assert.equal(row[1].a.fg, "#23d18b"); assert.equal(row[1].a.bold, false);
  assert.equal(row[2].a.fg, color256(196)); assert.equal(color256(196), "#ff0000");
  assert.equal(row[3].a.bg, "#010203");
  assert.equal(row[4].a.fg, null); assert.equal(row[4].a.bg, null);
  const html = t.toHTML({ cursor: false });
  assert.match(html, /<span style="color:#cd3131;font-weight:700;">R<\/span>/);
  assert.match(html, /background:#010203/);
});

test("HTML is escaped and the cursor is drawn", () => {
  const t = new Terminal(20, 2);
  t.write("<b>&");
  const html = t.toHTML();
  assert.ok(html.startsWith("&lt;b&gt;&amp;"));
  assert.match(html, /class="xs-vt-cursor"/);
  t.write("\x1b[?25l");
  assert.doesNotMatch(t.toHTML(), /xs-vt-cursor/);
});

test("sequences split across chunks are buffered", () => {
  const t = new Terminal(20, 2);
  t.write("a\x1b[3");
  t.write("1mb\x1b]0;tit");
  t.write("le\x07c");
  assert.equal(screen(t)[0], "abc");
  assert.equal(t.lines[0][1].a.fg, "#cd3131");
  assert.equal(t.title, "title");
});

test("alternate screen (vim/top) restores the shell screen", () => {
  const t = new Terminal(10, 3);
  t.write("$ vim");
  t.write("\x1b[?1049h\x1b[H\x1b[2J~\r\n~");
  assert.deepEqual(screen(t), ["~", "~", ""]);
  t.write("\x1b[?1049l");
  assert.equal(screen(t)[0], "$ vim");
  assert.equal(t.x, 5);
});

test("scroll region, insert/delete line and characters", () => {
  const t = new Terminal(10, 5);
  t.write("1\r\n2\r\n3\r\n4\r\n5");
  t.write("\x1b[2;4r\x1b[4;1H\n"); // 在区域底部换行：只滚动 2–4 行
  assert.deepEqual(screen(t), ["1", "3", "4", "", "5"]);
  t.write("\x1b[r\x1b[1;1H\x1b[L");
  assert.deepEqual(screen(t), ["", "1", "3", "4", ""]);
  t.write("\x1b[2;1H\x1b[M");
  assert.deepEqual(screen(t), ["", "3", "4", "", ""]);
  const u = new Terminal(10, 2);
  u.write("abcdef\x1b[1;2H\x1b[2P");
  assert.equal(screen(u)[0], "adef");
  u.write("\x1b[2@");
  assert.equal(screen(u)[0], "a  def");
});

test("save/restore cursor and reverse index", () => {
  const t = new Terminal(10, 3);
  t.write("ab\x1b7\r\nxyz\x1b8c");
  assert.equal(screen(t)[0], "abc");
  t.write("\x1b[1;1H\x1bMtop");
  assert.equal(screen(t)[0], "top");
  assert.equal(screen(t)[1], "abc");
});

test("resize keeps content and clamps the cursor", () => {
  const t = new Terminal(10, 4);
  t.write("1\r\n2\r\n3\r\n4");
  t.resize(5, 2);
  assert.equal(t.rows, 2);
  assert.deepEqual(screen(t), ["3", "4"]);
  assert.ok(t.y <= 1 && t.x <= 4);
  t.resize(8, 3);
  assert.equal(t.lines.length, 3);
  assert.equal(t.lines[0].length, 8);
});

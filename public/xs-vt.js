/*
 * xs-vt.js —— 堡垒机 Web 终端的 VT100/xterm 子集渲染器（自写，无第三方依赖）。
 *
 * 支持：可打印字符与自动换行、CR/LF/BS/TAB/BEL、光标移动（CUU/CUD/CUF/CUB/CNL/CPL/CHA/CUP/HVP/VPA）、
 * 清屏 / 清行（ED/EL/ECH）、插入 / 删除字符与行（ICH/DCH/IL/DL）、滚动区域（DECSTBM）与 SU/SD、
 * IND/RI/NEL、保存 / 恢复光标（DECSC/DECRC、CSI s/u）、光标显隐（?25）、备用屏（?47/?1047/?1049）、
 * 自动换行开关（?7）、SGR：粗体 / 暗淡 / 斜体 / 下划线 / 反显 / 16 色 / 256 色 / 24 位真彩色。
 * OSC（窗口标题等）与其他未识别序列被安全丢弃；跨数据块截断的转义序列会被缓冲到下一块。
 *
 * 用法：var t = new XSVT.Terminal(cols, rows); t.write(text); el.innerHTML = t.toHTML();
 * Node 下 require("./xs-vt.js") 得到同一对象，便于 node --test。
 */
(function (root) {
  "use strict";

  var PALETTE16 = [
    "#000000", "#cd3131", "#0dbc79", "#e5e510", "#2472c8", "#bc3fbc", "#11a8cd", "#e5e5e5",
    "#666666", "#f14c4c", "#23d18b", "#f5f543", "#3b8eea", "#d670d6", "#29b8db", "#ffffff"
  ];
  function color256(n) {
    if (n < 16) return PALETTE16[n];
    if (n < 232) {
      n -= 16;
      var lv = [0, 95, 135, 175, 215, 255];
      return rgb(lv[Math.floor(n / 36)], lv[Math.floor(n / 6) % 6], lv[n % 6]);
    }
    var g = 8 + (n - 232) * 10;
    return rgb(g, g, g);
  }
  function rgb(r, g, b) {
    function h(v) { v = Math.max(0, Math.min(255, v | 0)); return (v < 16 ? "0" : "") + v.toString(16); }
    return "#" + h(r) + h(g) + h(b);
  }

  function defAttr() { return { fg: null, bg: null, bold: false, dim: false, italic: false, underline: false, inverse: false }; }
  function cloneAttr(a) { return { fg: a.fg, bg: a.bg, bold: a.bold, dim: a.dim, italic: a.italic, underline: a.underline, inverse: a.inverse }; }
  function sameAttr(a, b) {
    return a.fg === b.fg && a.bg === b.bg && a.bold === b.bold && a.dim === b.dim && a.italic === b.italic && a.underline === b.underline && a.inverse === b.inverse;
  }
  function blank(attr) { return { ch: " ", a: attr ? cloneAttr(attr) : defAttr() }; }
  function blankLine(cols, attr) { var l = []; for (var i = 0; i < cols; i++) l.push(blank(attr)); return l; }

  function Terminal(cols, rows, opts) {
    opts = opts || {};
    this.cols = Math.max(2, cols | 0 || 80);
    this.rows = Math.max(2, rows | 0 || 24);
    this.maxScrollback = opts.scrollback == null ? 1000 : opts.scrollback;
    this.reset();
  }

  Terminal.prototype.reset = function () {
    this.lines = [];
    for (var i = 0; i < this.rows; i++) this.lines.push(blankLine(this.cols));
    this.scrollback = [];
    this.x = 0; this.y = 0;
    this.attr = defAttr();
    this.top = 0; this.bottom = this.rows - 1;
    this.wrapPending = false;
    this.autowrap = true;
    this.cursorVisible = true;
    this.saved = null;
    this.alt = null; // 主屏备份（处于备用屏时）
    this.pending = "";
    this.title = "";
  };

  Terminal.prototype.resize = function (cols, rows) {
    cols = Math.max(2, cols | 0); rows = Math.max(2, rows | 0);
    if (cols === this.cols && rows === this.rows) return;
    var i;
    for (i = 0; i < this.lines.length; i++) {
      var l = this.lines[i];
      if (l.length > cols) l.length = cols;
      while (l.length < cols) l.push(blank());
    }
    while (this.lines.length > rows) {
      // 优先丢弃光标下方的空行，否则把顶部行推入回滚区
      if (this.lines.length - 1 > this.y && isBlank(this.lines[this.lines.length - 1])) this.lines.pop();
      else { this.pushScrollback(this.lines.shift()); this.y = Math.max(0, this.y - 1); }
    }
    while (this.lines.length < rows) this.lines.push(blankLine(cols));
    this.cols = cols; this.rows = rows;
    this.top = 0; this.bottom = rows - 1;
    this.x = Math.min(this.x, cols - 1); this.y = Math.min(this.y, rows - 1);
    this.wrapPending = false;
  };

  function isBlank(l) { for (var i = 0; i < l.length; i++) if (l[i].ch !== " " || l[i].a.bg !== null || l[i].a.inverse) return false; return true; }

  Terminal.prototype.pushScrollback = function (line) {
    if (this.alt || this.maxScrollback <= 0) return;
    this.scrollback.push(line);
    if (this.scrollback.length > this.maxScrollback) this.scrollback.splice(0, this.scrollback.length - this.maxScrollback);
  };

  Terminal.prototype.scrollUp = function (n) {
    for (var k = 0; k < n; k++) {
      var gone = this.lines.splice(this.top, 1)[0];
      if (this.top === 0) this.pushScrollback(gone);
      this.lines.splice(this.bottom, 0, blankLine(this.cols, bgOnly(this.attr)));
    }
  };
  Terminal.prototype.scrollDown = function (n) {
    for (var k = 0; k < n; k++) {
      this.lines.splice(this.bottom, 1);
      this.lines.splice(this.top, 0, blankLine(this.cols, bgOnly(this.attr)));
    }
  };
  function bgOnly(a) { var b = defAttr(); b.bg = a.bg; return b; }

  Terminal.prototype.lineFeed = function () {
    this.wrapPending = false;
    if (this.y === this.bottom) this.scrollUp(1);
    else if (this.y < this.rows - 1) this.y++;
  };

  Terminal.prototype.putChar = function (ch) {
    if (this.wrapPending) {
      this.wrapPending = false;
      if (this.autowrap) { this.x = 0; this.lineFeed(); }
    }
    this.lines[this.y][this.x] = { ch: ch, a: cloneAttr(this.attr) };
    if (this.x >= this.cols - 1) this.wrapPending = true;
    else this.x++;
  };

  Terminal.prototype.write = function (data) {
    var s = this.pending + String(data == null ? "" : data);
    this.pending = "";
    var i = 0, n = s.length;
    while (i < n) {
      var c = s.charAt(i);
      var code = s.charCodeAt(i);
      if (c === "\x1b") {
        var used = this.escape(s, i);
        if (used < 0) { this.pending = s.slice(i); if (this.pending.length > 256) this.pending = ""; return; }
        i += used;
        continue;
      }
      if (code < 0x20 || code === 0x7f) { this.control(c); i++; continue; }
      if (code >= 0xd800 && code <= 0xdbff && i + 1 < n) { this.putChar(s.substr(i, 2)); i += 2; continue; }
      this.putChar(c);
      i++;
    }
  };

  Terminal.prototype.control = function (c) {
    switch (c) {
      case "\r": this.x = 0; this.wrapPending = false; break;
      case "\n": case "\x0b": case "\x0c": this.lineFeed(); break;
      case "\b": if (this.wrapPending) this.wrapPending = false; else if (this.x > 0) this.x--; break;
      case "\t": this.x = Math.min(this.cols - 1, (Math.floor(this.x / 8) + 1) * 8); this.wrapPending = false; break;
      default: break; // BEL 等忽略
    }
  };

  // 解析 s[i] 处的转义序列，返回消耗的长度；序列不完整返回 -1。
  Terminal.prototype.escape = function (s, i) {
    if (i + 1 >= s.length) return -1;
    var c = s.charAt(i + 1);
    if (c === "[") {
      var j = i + 2;
      while (j < s.length) {
        var k = s.charCodeAt(j);
        if (k >= 0x40 && k <= 0x7e) break;
        j++;
      }
      if (j >= s.length) return -1;
      this.csi(s.slice(i + 2, j), s.charAt(j));
      return j - i + 1;
    }
    if (c === "]" || c === "P" || c === "_" || c === "^") { // OSC / DCS / APC / PM：到 BEL 或 ST 结束
      for (var m = i + 2; m < s.length; m++) {
        if (s.charAt(m) === "\x07") { if (c === "]") this.osc(s.slice(i + 2, m)); return m - i + 1; }
        if (s.charAt(m) === "\x1b" && m + 1 < s.length && s.charAt(m + 1) === "\\") { if (c === "]") this.osc(s.slice(i + 2, m)); return m - i + 2; }
      }
      return -1;
    }
    if (c === "(" || c === ")" || c === "*" || c === "+" || c === "#" || c === "%") return i + 2 < s.length ? 3 : -1;
    switch (c) {
      case "7": this.saveCursor(); break;
      case "8": this.restoreCursor(); break;
      case "D": this.lineFeed(); break;
      case "E": this.x = 0; this.lineFeed(); break;
      case "M": this.wrapPending = false; if (this.y === this.top) this.scrollDown(1); else if (this.y > 0) this.y--; break;
      case "c": this.reset(); break;
      default: break; // ESC = / ESC > 等
    }
    return 2;
  };

  Terminal.prototype.osc = function (body) {
    var p = body.indexOf(";");
    var k = p < 0 ? body : body.slice(0, p);
    if (k === "0" || k === "2") this.title = p < 0 ? "" : body.slice(p + 1);
  };

  Terminal.prototype.saveCursor = function () { this.saved = { x: this.x, y: this.y, attr: cloneAttr(this.attr), wrap: this.wrapPending }; };
  Terminal.prototype.restoreCursor = function () {
    if (!this.saved) { this.x = 0; this.y = 0; return; }
    this.x = Math.min(this.saved.x, this.cols - 1); this.y = Math.min(this.saved.y, this.rows - 1);
    this.attr = cloneAttr(this.saved.attr); this.wrapPending = this.saved.wrap;
  };

  Terminal.prototype.clamp = function () {
    this.x = Math.max(0, Math.min(this.cols - 1, this.x));
    this.y = Math.max(0, Math.min(this.rows - 1, this.y));
  };

  Terminal.prototype.eraseLine = function (y, from, to) {
    var l = this.lines[y], b = bgOnly(this.attr);
    for (var x = Math.max(0, from); x <= Math.min(this.cols - 1, to); x++) l[x] = blank(b);
  };

  Terminal.prototype.csi = function (body, fin) {
    var priv = "";
    if (body && "?>=<".indexOf(body.charAt(0)) >= 0) { priv = body.charAt(0); body = body.slice(1); }
    body = body.replace(/[ -/]+$/, ""); // 中间字节
    var ps = body === "" ? [] : body.split(/[;:]/).map(function (v) { return v === "" ? 0 : parseInt(v, 10) || 0; });
    var p0 = ps.length ? ps[0] : 0, n = Math.max(1, p0), y;
    if (priv === "?") {
      if (fin === "h" || fin === "l") this.mode(ps, fin === "h");
      return;
    }
    if (priv) return;
    switch (fin) {
      case "A": this.y = Math.max(this.y < this.top ? 0 : this.top, this.y - n); this.wrapPending = false; break;
      case "B": case "e": this.y = Math.min(this.y > this.bottom ? this.rows - 1 : this.bottom, this.y + n); this.wrapPending = false; break;
      case "C": case "a": this.x = Math.min(this.cols - 1, this.x + n); this.wrapPending = false; break;
      case "D": this.x = Math.max(0, this.x - n); this.wrapPending = false; break;
      case "E": this.x = 0; this.y = Math.min(this.rows - 1, this.y + n); this.wrapPending = false; break;
      case "F": this.x = 0; this.y = Math.max(0, this.y - n); this.wrapPending = false; break;
      case "G": case "`": this.x = n - 1; this.clamp(); this.wrapPending = false; break;
      case "d": this.y = n - 1; this.clamp(); this.wrapPending = false; break;
      case "H": case "f": this.y = Math.max(1, ps[0] || 1) - 1; this.x = Math.max(1, ps[1] || 1) - 1; this.clamp(); this.wrapPending = false; break;
      case "J":
        if (p0 === 0) { this.eraseLine(this.y, this.x, this.cols - 1); for (y = this.y + 1; y < this.rows; y++) this.eraseLine(y, 0, this.cols - 1); }
        else if (p0 === 1) { this.eraseLine(this.y, 0, this.x); for (y = 0; y < this.y; y++) this.eraseLine(y, 0, this.cols - 1); }
        else if (p0 === 2 || p0 === 3) {
          for (y = 0; y < this.rows; y++) this.eraseLine(y, 0, this.cols - 1);
          if (p0 === 3) this.scrollback = [];
        }
        break;
      case "K":
        if (p0 === 0) this.eraseLine(this.y, this.x, this.cols - 1);
        else if (p0 === 1) this.eraseLine(this.y, 0, this.x);
        else if (p0 === 2) this.eraseLine(this.y, 0, this.cols - 1);
        break;
      case "X": this.eraseLine(this.y, this.x, this.x + n - 1); break;
      case "@": { var l1 = this.lines[this.y]; for (var a = 0; a < n; a++) { l1.splice(this.x, 0, blank()); l1.pop(); } break; }
      case "P": { var l2 = this.lines[this.y]; for (var b = 0; b < n; b++) { l2.splice(this.x, 1); l2.push(blank(bgOnly(this.attr))); } break; }
      case "L": if (this.y >= this.top && this.y <= this.bottom) { var t0 = this.top; this.top = this.y; this.scrollDown(Math.min(n, this.bottom - this.y + 1)); this.top = t0; this.x = 0; } break;
      case "M": if (this.y >= this.top && this.y <= this.bottom) { var t1 = this.top; this.top = this.y; for (var z = 0; z < Math.min(n, this.bottom - this.y + 1); z++) { this.lines.splice(this.top, 1); this.lines.splice(this.bottom, 0, blankLine(this.cols, bgOnly(this.attr))); } this.top = t1; this.x = 0; } break;
      case "S": this.scrollUp(n); break;
      case "T": this.scrollDown(n); break;
      case "r": {
        var tp = Math.max(1, ps[0] || 1) - 1, bt = Math.min(this.rows, ps[1] || this.rows) - 1;
        if (tp < bt) { this.top = tp; this.bottom = bt; this.x = 0; this.y = 0; this.wrapPending = false; }
        break;
      }
      case "s": this.saveCursor(); break;
      case "u": this.restoreCursor(); break;
      case "m": this.sgr(ps); break;
      default: break; // 设备状态查询等不需要回应（只读渲染）
    }
  };

  Terminal.prototype.mode = function (ps, on) {
    for (var i = 0; i < ps.length; i++) {
      switch (ps[i]) {
        case 25: this.cursorVisible = on; break;
        case 7: this.autowrap = on; break;
        case 47: case 1047: case 1049:
          if (on && !this.alt) {
            if (ps[i] === 1049) this.saveCursor();
            this.alt = { lines: this.lines, top: this.top, bottom: this.bottom };
            this.lines = [];
            for (var r = 0; r < this.rows; r++) this.lines.push(blankLine(this.cols));
            this.top = 0; this.bottom = this.rows - 1;
          } else if (!on && this.alt) {
            this.lines = this.alt.lines; this.top = this.alt.top; this.bottom = this.alt.bottom; this.alt = null;
            // 备用屏期间可能 resize：补齐主屏尺寸
            var c = this.cols, rr = this.rows; this.cols = -1; this.resize(c, rr);
            if (ps[i] === 1049) this.restoreCursor();
          }
          break;
        default: break;
      }
    }
  };

  Terminal.prototype.sgr = function (ps) {
    if (!ps.length) ps = [0];
    var a = this.attr;
    for (var i = 0; i < ps.length; i++) {
      var p = ps[i];
      if (p === 0) { this.attr = a = defAttr(); }
      else if (p === 1) a.bold = true;
      else if (p === 2) a.dim = true;
      else if (p === 3) a.italic = true;
      else if (p === 4) a.underline = true;
      else if (p === 7) a.inverse = true;
      else if (p === 21 || p === 22) { a.bold = false; a.dim = false; }
      else if (p === 23) a.italic = false;
      else if (p === 24) a.underline = false;
      else if (p === 27) a.inverse = false;
      else if (p >= 30 && p <= 37) a.fg = PALETTE16[p - 30];
      else if (p === 39) a.fg = null;
      else if (p >= 40 && p <= 47) a.bg = PALETTE16[p - 40];
      else if (p === 49) a.bg = null;
      else if (p >= 90 && p <= 97) a.fg = PALETTE16[p - 90 + 8];
      else if (p >= 100 && p <= 107) a.bg = PALETTE16[p - 100 + 8];
      else if (p === 38 || p === 48) {
        var col = null;
        if (ps[i + 1] === 5 && i + 2 < ps.length) { col = color256(Math.max(0, Math.min(255, ps[i + 2]))); i += 2; }
        else if (ps[i + 1] === 2 && i + 4 < ps.length) { col = rgb(ps[i + 2], ps[i + 3], ps[i + 4]); i += 4; }
        else break;
        if (p === 38) a.fg = col; else a.bg = col;
      }
    }
  };

  // ---------- 输出 ----------

  function esc(t) { return t.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;"); }
  function lineText(l) { var t = ""; for (var i = 0; i < l.length; i++) t += l[i].ch; return t.replace(/\s+$/, ""); }

  Terminal.prototype.toText = function (withScrollback) {
    var out = [], i;
    if (withScrollback !== false) for (i = 0; i < this.scrollback.length; i++) out.push(lineText(this.scrollback[i]));
    for (i = 0; i < this.lines.length; i++) out.push(lineText(this.lines[i]));
    while (out.length && out[out.length - 1] === "") out.pop();
    return out.join("\n");
  };

  // 默认前景 / 背景（浅色主题终端区仍用深底，与 KubeSphere 控制台一致）
  Terminal.prototype.styleOf = function (a) {
    var fg = a.fg, bg = a.bg, css = "";
    if (a.inverse) { var t = fg; fg = bg || "#d1d5db"; bg = t || "#0d1117"; }
    if (fg) css += "color:" + fg + ";";
    if (bg) css += "background:" + bg + ";";
    if (a.bold) css += "font-weight:700;";
    if (a.dim) css += "opacity:.6;";
    if (a.italic) css += "font-style:italic;";
    if (a.underline) css += "text-decoration:underline;";
    return css;
  };

  Terminal.prototype.lineHTML = function (l, cursorX) {
    var html = "", run = "", runAttr = null, self = this;
    var end = l.length;
    while (end > 0 && l[end - 1].ch === " " && !l[end - 1].a.bg && !l[end - 1].a.inverse && end - 1 !== cursorX) end--;
    function flush() {
      if (!run) return;
      var css = runAttr ? self.styleOf(runAttr) : "";
      html += css ? '<span style="' + css + '">' + esc(run) + "</span>" : esc(run);
      run = "";
    }
    for (var x = 0; x < Math.max(end, cursorX + 1); x++) {
      var cell = l[x] || blank();
      if (x === cursorX) {
        flush();
        html += '<span class="xs-vt-cursor" style="background:#d1d5db;color:#0d1117">' + esc(cell.ch) + "</span>";
        runAttr = null;
        continue;
      }
      if (runAttr && !sameAttr(runAttr, cell.a)) flush();
      runAttr = cell.a;
      run += cell.ch;
    }
    flush();
    return html;
  };

  // toHTML 返回回滚区 + 当前屏幕的 HTML（每行以 \n 分隔，放进 white-space:pre 的元素）。
  Terminal.prototype.toHTML = function (opts) {
    opts = opts || {};
    var out = [], i;
    if (opts.scrollback !== false) for (i = 0; i < this.scrollback.length; i++) out.push(this.lineHTML(this.scrollback[i], -1));
    var last = this.lines.length - 1;
    if (!opts.fullScreen) { // 去掉光标下方的空行，避免底部大片空白
      while (last > this.y && isBlank(this.lines[last])) last--;
    }
    for (i = 0; i <= last; i++) out.push(this.lineHTML(this.lines[i], (this.cursorVisible && opts.cursor !== false && i === this.y) ? this.x : -1));
    return out.join("\n");
  };

  var XSVT = { Terminal: Terminal, color256: color256, PALETTE16: PALETTE16 };
  if (typeof module === "object" && module.exports) module.exports = XSVT;
  else root.XSVT = XSVT;
})(typeof window !== "undefined" ? window : this);

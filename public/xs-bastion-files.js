/*
 * 星枢 Matrix 堡垒机：Web 终端文件面板（SFTP）、在线会话只读旁观、文件传输审计页。
 * 由 xs-bastion.js 自动加载；通过 XSBastion.files 暴露 open(session) / watch(session)，并注册页面 "filexfer"。
 *
 * 后端（server/internal/modules/bastion/files.go、watch.go）：
 *   GET  /bastion/sessions/:id/files?path=              列目录（本人在线 SSH 会话；授权含上传或下载）
 *   GET  /bastion/sessions/:id/files/download?path=     下载
 *   POST /bastion/sessions/:id/files/upload?path=&overwrite=  multipart 字段 file
 *   POST /bastion/sessions/:id/files/{mkdir|rename|remove}    {path, to}
 *   GET  /bastion/sessions/:id/watch/ws（?ticket=）      只读旁观；下行 watch/resize/output/closed/error
 *   GET  /bastion/file-transfers                         文件传输审计；/:id/sha256 下载哈希
 */
(function (root) {
  "use strict";
  var B = root.XSBastion;

  /* ---------------- 纯函数（node --test 可直接测试） ---------------- */
  function fmtBytes(n) {
    n = +n || 0;
    if (n < 1024) return n + " B";
    var u = ["KB", "MB", "GB", "TB"], i = -1;
    do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
    return (n >= 100 ? n.toFixed(0) : n.toFixed(1)) + " " + u[i];
  }
  // 远端路径拼接与上一级（POSIX）
  function joinPath(dir, name) {
    dir = String(dir || "/");
    if (!name) return dir;
    if (name.charAt(0) === "/") return normPath(name);
    return normPath((dir === "/" ? "" : dir) + "/" + name);
  }
  function normPath(p) {
    var out = [];
    String(p || "/").split("/").forEach(function (seg) {
      if (!seg || seg === ".") return;
      if (seg === "..") out.pop(); else out.push(seg);
    });
    return "/" + out.join("/");
  }
  function parentPath(p) { p = normPath(p); return p === "/" ? "/" : normPath(p.replace(/\/[^/]*$/, "") || "/"); }
  function crumbs(p) {
    var parts = normPath(p).split("/").filter(Boolean), acc = "", out = [{ name: "/", path: "/" }];
    parts.forEach(function (x) { acc += "/" + x; out.push({ name: x, path: acc }); });
    return out;
  }
  // 文件名校验：不能为空、不能含 "/"、不能是 . 或 ..
  function badName(n) {
    n = String(n || "").trim();
    if (!n) return "名称不能为空";
    if (n.indexOf("/") >= 0) return "名称不能包含 /";
    if (n === "." || n === "..") return "名称不能是 . 或 ..";
    if (n.length > 255) return "名称过长";
    return "";
  }
  var OP_ZH = { upload: "上传", download: "下载", mkdir: "新建目录", remove: "删除", rename: "重命名" };
  var ST_ZH = { success: ["成功", "x-green"], failed: ["失败", "x-red"], denied: ["拒绝", "x-orange"] };
  function allowed(s, act) { return !s || !s.actions || s.actions.indexOf(act) >= 0; }
  function transferQuery(f, page, size) {
    var q = { page: page || 1, size: size || 20 };
    ["q", "operation", "status", "session_id"].forEach(function (k) { if (f && f[k]) q[k] = f[k]; });
    return q;
  }

  var pure = { fmtBytes: fmtBytes, joinPath: joinPath, normPath: normPath, parentPath: parentPath, crumbs: crumbs, badName: badName, allowed: allowed, transferQuery: transferQuery, OP_ZH: OP_ZH };
  if (typeof module === "object" && module.exports && !B) { module.exports = pure; return; }
  if (!B) return;

  var U = B.util, E = U.E, xs = U.xs, toast = U.toast, errText = U.errText, fmtTime = U.fmtTime, tag = U.tag, head = U.head, table = U.table, on = U.on;

  function authHeaders() { var X = xs(); return X.token && X.token() ? { Authorization: "Bearer " + X.token() } : {}; }
  function rawFetch(path, opts) {
    var X = xs();
    opts = opts || {};
    opts.headers = Object.assign({}, authHeaders(), opts.headers || {});
    opts.credentials = "same-origin";
    return fetch(X.base + path, opts).then(function (r) {
      if (r.ok) return r;
      return r.json().catch(function () { return {}; }).then(function (j) {
        throw new Error((j && j.message) || ("HTTP " + r.status));
      });
    });
  }
  function saveBlob(blob, name) {
    var a = root.document.createElement("a"), url = URL.createObjectURL(blob);
    a.href = url; a.download = name; root.document.body.appendChild(a); a.click();
    setTimeout(function () { URL.revokeObjectURL(url); a.remove(); }, 1000);
  }

  /* ---------------- 文件面板 ---------------- */
  function openFiles(s) {
    if (!s || !s.sid) { toast("会话尚未建立，稍后再打开文件面板"); return; }
    var st = { path: "", items: [], max: 0, busy: false };
    var base = "/bastion/sessions/" + encodeURIComponent(s.sid) + "/files";
    var m = U.modal("文件 · " + (s.acct || "") + "@" + (s.host || ""), '<p class="x-frac">正在读取…</p>', true);
    function load(path) {
      m.body.innerHTML = '<p class="x-frac">正在读取…</p>';
      xs().get(base, path ? { path: path } : {}).then(function (d) {
        st.path = d.path; st.items = d.items || []; st.max = d.max_bytes || 0;
        draw(d.truncated);
      }).catch(function (e) {
        m.body.innerHTML = '<p class="x-aerr" role="alert">' + E(errText(e)) + '</p><button class="x-btn x-btn--s" data-retry>重试</button>';
        on(m.body, "data-retry", function () { load(st.path); });
      });
    }
    function draw(truncated) {
      var canUp = allowed(s, "upload"), canDown = allowed(s, "download");
      var bc = crumbs(st.path).map(function (c, i) { return (i > 1 ? " / " : "") + '<a href="javascript:void 0" data-cd="' + E(c.path) + '">' + E(c.name) + "</a>"; }).join("");
      var rows = [];
      if (st.path !== "/") rows.push(['<a href="javascript:void 0" data-cd="' + E(parentPath(st.path)) + '">..</a>', "", "", "", ""]);
      st.items.forEach(function (f, i) {
        var full = joinPath(st.path, f.name);
        var name = f.is_dir ? '<a href="javascript:void 0" data-cd="' + E(full) + '">📁 ' + E(f.name) + "</a>" : E(f.name) + (f.is_link ? ' <span class="x-frac">↪</span>' : "");
        var ops = [];
        if (!f.is_dir && canDown) ops.push('<button class="x-act" data-dl="' + i + '">下载</button>');
        if (canUp) ops.push('<button class="x-act" data-mv="' + i + '">重命名</button><button class="x-act x-act--danger" data-rm="' + i + '">删除</button>');
        rows.push([name, f.is_dir ? "—" : E(fmtBytes(f.size)), '<span class="x-mono">' + E(f.perm || "") + "</span>", E(f.mod_time ? fmtTime(f.mod_time, true) : "—"), '<span class="xb-ops">' + ops.join("") + "</span>"]);
      });
      m.body.innerHTML = '<div class="xb-toolbar" style="display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin-bottom:8px">' +
        '<span class="x-mono" style="flex:1;min-width:200px">' + bc + "</span>" +
        '<input class="x-input" data-goto placeholder="输入路径回车跳转" style="width:200px">' +
        (canUp ? '<button class="x-btn x-btn--s" data-mk>新建目录</button><label class="x-btn x-btn--s x-btn--pri" style="cursor:pointer">上传文件<input type="file" data-up multiple style="display:none"></label>' : "") +
        '<button class="x-btn x-btn--s" data-re>刷新</button></div>' +
        table(["名称", "大小", "权限", "修改时间", "操作"], rows, "空目录") +
        (truncated ? '<p class="x-frac">目录内容过多，只显示前 2000 项。</p>' : "") +
        '<p class="x-frac xb-note">单个文件上限 ' + E(fmtBytes(st.max)) + "。每次上传、下载、删除、重命名都记入「文件传输」审计（含 SHA-256）。</p>";
      on(m.body, "data-cd", function (p) { load(p); });
      on(m.body, "data-re", function () { load(st.path); });
      var g = m.body.querySelector("[data-goto]");
      if (g) g.onkeydown = function (e) { if (e.key === "Enter" && g.value.trim()) load(joinPath(st.path, g.value.trim())); };
      on(m.body, "data-dl", function (i) { download(st.items[+i]); });
      on(m.body, "data-rm", function (i) { remove(st.items[+i]); });
      on(m.body, "data-mv", function (i) { rename(st.items[+i]); });
      on(m.body, "data-mk", function () { mkdir(); });
      var up = m.body.querySelector("[data-up]");
      if (up) up.onchange = function () { upload([].slice.call(up.files || [])); };
    }
    function download(f) {
      var p = joinPath(st.path, f.name);
      toast("正在下载 " + f.name + "…");
      rawFetch(base + "/download?path=" + encodeURIComponent(p)).then(function (r) { return r.blob(); })
        .then(function (b) { saveBlob(b, f.name); }, function (e) { toast("下载失败：" + errText(e)); });
    }
    function upload(files, overwrite) {
      if (!files.length) return;
      var big = files.filter(function (f) { return st.max && f.size > st.max; });
      if (big.length) { toast(big[0].name + " 超过单文件上限 " + fmtBytes(st.max)); return; }
      var exists = files.filter(function (f) { return st.items.some(function (x) { return x.name === f.name; }); });
      if (exists.length && !overwrite) {
        U.confirmBox("覆盖文件", "目标目录已有 <b>" + E(exists.map(function (f) { return f.name; }).join("、")) + "</b>，覆盖吗？", "覆盖", function () { upload(files, true); });
        return;
      }
      var fd = new FormData();
      files.forEach(function (f) { fd.append("file", f, f.name); });
      toast("正在上传 " + files.length + " 个文件…");
      rawFetch(base + "/upload?path=" + encodeURIComponent(st.path) + (overwrite ? "&overwrite=true" : ""), { method: "POST", body: fd })
        .then(function () { toast("上传完成"); load(st.path); }, function (e) { toast("上传失败：" + errText(e)); });
    }
    function op(kind, body, done) {
      return xs().post(base + "/" + kind, body).then(function () { toast(done); load(st.path); }, function (e) { toast(errText(e)); });
    }
    function ask(title, label, value, cb) {
      var d = U.modal(title, '<label class="x-frac">' + E(label) + '</label><input class="x-input" data-v style="width:100%" value="' + E(value || "") + '"><p class="x-aerr" data-err></p><button class="x-btn x-btn--pri" data-ok>确定</button>');
      var inp = d.body.querySelector("[data-v]"), err = d.body.querySelector("[data-err]");
      var go = function () { var bad = badName(inp.value); if (bad) { err.textContent = bad; return; } d.close(); cb(inp.value.trim()); };
      d.body.querySelector("[data-ok]").onclick = go;
      inp.onkeydown = function (e) { if (e.key === "Enter") go(); };
      if (inp.focus) inp.focus();
    }
    function mkdir() { ask("新建目录", "目录名", "", function (n) { op("mkdir", { path: joinPath(st.path, n) }, "已创建目录"); }); }
    function rename(f) { ask("重命名", "新名称", f.name, function (n) { if (n !== f.name) op("rename", { path: joinPath(st.path, f.name), to: joinPath(st.path, n) }, "已重命名"); }); }
    function remove(f) {
      U.confirmBox("删除" + (f.is_dir ? "目录" : "文件"), "确定删除 <b>" + E(joinPath(st.path, f.name)) + "</b>？" + (f.is_dir ? "只能删除空目录。" : "") + "此操作不可撤销，会记入审计。", "删除", function () {
        return op("remove", { path: joinPath(st.path, f.name) }, "已删除");
      });
    }
    load("");
  }

  /* ---------------- 在线会话旁观（只读） ---------------- */
  function watch(sess) {
    var m = U.modal("旁观 · " + sess.username + " → " + sess.account_user + "@" + sess.asset_name, '<p class="x-frac" data-ws>正在连接…</p>' +
      '<pre class="x-lterm-out xb-watch" data-out style="height:60vh;overflow:auto;margin:0;padding:8px;background:#0d1117;color:#d1d5db;font:13px/1.4 Menlo,Consolas,monospace;white-space:pre"></pre>', true);
    var out = m.body.querySelector("[data-out]"), info = m.body.querySelector("[data-ws]");
    var vt = root.XSVT ? new root.XSVT.Terminal(120, 32) : null, plain = "";
    var sock = null, closed = false;
    var paint = function () {
      if (vt) out.innerHTML = vt.toHTML({ cursor: true }); else out.textContent = plain;
      out.scrollTop = out.scrollHeight;
    };
    var status = function (t, bad) { info.textContent = t; info.className = bad ? "x-aerr" : "x-frac"; };
    m.onclose = function () { closed = true; if (sock) try { sock.close(); } catch (e) { /* ignore */ } };
    var X = xs(), path = "/bastion/sessions/" + encodeURIComponent(sess.id) + "/watch/ws";
    var p = typeof X.wsConnect === "function" ? X.wsConnect(path) : Promise.resolve().then(function () { return X.ws(path, {}); });
    p.then(function (ws) {
      if (closed) { ws.close(); return; }
      sock = ws;
      ws.onopen = function () { status("只读旁观中：你的键盘输入不会发送到会话。旁观行为已记入审计。"); };
      ws.onmessage = function (ev) {
        var msg; try { msg = JSON.parse(ev.data); } catch (e) { return; }
        if (msg.type === "output" && msg.data) { if (vt) vt.write(msg.data); else plain += msg.data.replace(/\x1b\[[0-9;?]*[ -/]*[@-~]/g, ""); paint(); }
        else if (msg.type === "resize" && vt && msg.cols && msg.rows) { vt.resize(msg.cols, msg.rows); paint(); }
        else if (msg.type === "closed") status("会话已结束", false);
        else if (msg.type === "error") status(msg.data || "旁观出错", true);
      };
      ws.onclose = function (e) { if (!closed && info.className !== "x-aerr") status("旁观连接已断开" + (e && e.code ? "（code=" + e.code + "）" : ""), e && e.code !== 1000); };
    }, function (e) { status("无法旁观：" + errText(e), true); });
  }

  /* ---------------- 文件传输审计页 ---------------- */
  var FX = { q: "", operation: "", status: "", page: 1 };
  function renderTransfers(el) {
    el.innerHTML = head("文件传输", "Web 终端文件面板的上传、下载、删除、重命名、新建目录记录；成功的上传 / 下载附 SHA-256。", '<button class="x-btn" data-refresh>刷新</button>') +
      '<div class="xb-body"><p class="x-frac">正在读取…</p></div>';
    var reload = function () { renderTransfers(el); };
    el.querySelector("[data-refresh]").onclick = reload;
    var size = 20;
    xs().get("/bastion/file-transfers", transferQuery(FX, FX.page, size)).then(function (p) {
      if (!el.isConnected) return;
      var items = U.items(p);
      var rows = items.map(function (t) {
        var s = ST_ZH[t.status] || [t.status, "x-grey"];
        return [E(fmtTime(t.created_at, true)), E(t.username), "<b>" + E(t.asset_name) + '</b><div class="x-frac x-mono">' + E(t.account_user) + "</div>", E(OP_ZH[t.operation] || t.operation),
          '<code class="x-mono xb-wrap">' + E(t.path) + (t.target_path ? " → " + E(t.target_path) : "") + "</code>",
          t.size ? E(fmtBytes(t.size)) : "—", tag(s[0], s[1]) + (t.error ? '<div class="x-frac xb-wrap">' + E(t.error) + "</div>" : ""),
          t.sha256 ? '<span class="x-mono" title="' + E(t.sha256) + '">' + E(t.sha256.slice(0, 12)) + '…</span> <button class="x-act" data-sha="' + t.id + '">下载</button>' : "—",
          '<span class="x-mono">' + E(t.client_ip || "—") + "</span>", t.session_id ? "#" + E(t.session_id) : "—"];
      });
      var sel = function (attr, cur, opts) { return '<select class="x-select" ' + attr + ">" + opts.map(function (o) { return '<option value="' + o[0] + '"' + (o[0] === cur ? " selected" : "") + ">" + o[1] + "</option>"; }).join("") + "</select>"; };
      el.querySelector(".xb-body").innerHTML = '<div class="xb-main"><div class="xb-toolbar"><div class="xb-tools">' +
        '<input class="x-input" data-q placeholder="搜索用户 / 资产 / 路径，回车" value="' + E(FX.q) + '">' +
        sel("data-op", FX.operation, [["", "全部操作"], ["upload", "上传"], ["download", "下载"], ["mkdir", "新建目录"], ["rename", "重命名"], ["remove", "删除"]]) +
        sel("data-st", FX.status, [["", "全部结果"], ["success", "成功"], ["failed", "失败"], ["denied", "拒绝"]]) + "</div></div>" +
        table(["时间", "用户", "资产 / 账号", "操作", "路径", "大小", "结果", "SHA-256", "来源 IP", "会话"], rows, "没有文件传输记录") + U.pager(p.total, FX.page, size) + "</div>";
      var q = el.querySelector("[data-q]");
      q.onkeydown = function (e) { if (e.key === "Enter") { FX.q = q.value.trim(); FX.page = 1; reload(); } };
      el.querySelector("[data-op]").onchange = function () { FX.operation = this.value; FX.page = 1; reload(); };
      el.querySelector("[data-st]").onchange = function () { FX.status = this.value; FX.page = 1; reload(); };
      on(el, "data-pg", function (n) { FX.page = Math.max(1, +n); reload(); });
      on(el, "data-sha", function (id) {
        rawFetch("/bastion/file-transfers/" + encodeURIComponent(id) + "/sha256").then(function (r) { return r.blob(); })
          .then(function (b) { saveBlob(b, "transfer-" + id + ".sha256"); }, function (e) { toast(errText(e)); });
      });
    }).catch(function (e) { el.querySelector(".xb-body").innerHTML = U.failBox(e); });
  }

  B.register("filexfer", renderTransfers);
  B.files = { open: openFiles, watch: watch, pure: pure };
})(typeof window !== "undefined" ? window : this);

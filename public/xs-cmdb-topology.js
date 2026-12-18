/*
 * 星枢统一拓扑（CMDB）
 * 已确认资源的分层拓扑、关系维护与 Agent 发现草稿人工确认。
 * 数据全部来自 /api/v1/cmdb 与 /api/v1/topology/graph，不含实时健康数据。
 */
(function (root) {
  "use strict";

  // 与后端 cmdb_relations 写入校验保持一致的关系类型白名单
  var types = ["runs_in", "hosts", "depends_on", "exposes", "monitors", "deploys", "connects_to", "belongs_to", "backup_of"];

  // SRE 直觉分层：接入 → 服务与计算 → 主机与资源池 → 数据与中间件
  var LAYER_ORDER = ["edge", "svc", "host", "data"];
  var LAYER_META = {
    edge: { label: "接入层", types: { load_balancer: 1, ingress: 1 } },
    svc: { label: "服务与计算", types: { app_service: 1, service: 1, workload: 1, cluster: 1, namespace: 1, pod: 1 } },
    host: { label: "主机与资源池", types: { host: 1, node: 1, vcenter: 1, idc: 1, region: 1, zone: 1, vpc: 1, subnet: 1 } },
    data: { label: "数据与中间件", types: { database: 1, middleware: 1, object_bucket: 1 } }
  };

  // 节点卡与画布度量（与 CSS 中的 .xcm-node 宽高保持一致）
  var NODE_W = 192, NODE_H = 74, COL_GAP = 88, ROW_GAP = 30, PAD = 24, HEADER_H = 30;

  function layerOf(type) {
    for (var i = 0; i < LAYER_ORDER.length; i++) {
      if (LAYER_META[LAYER_ORDER[i]].types[type]) return LAYER_ORDER[i];
    }
    return "svc";
  }

  /*
   * 纯函数分层布局：列 = 语义分层；列内先按到中心的 BFS 距离与名称排序，
   * 再做两轮重心排序（Sugiyama 简化版）减少连线交叉。
   * 返回 { pos, columns, width, height, sameColumnEdges }。
   */
  function layout(nodes, edges, centerId) {
    var adj = {};
    nodes.forEach(function (n) { adj[n.id] = []; });
    edges.forEach(function (e) {
      if (adj[e.from] && adj[e.to]) { adj[e.from].push(e.to); adj[e.to].push(e.from); }
    });

    var depth = {};
    if (centerId && adj[centerId]) {
      var queue = [centerId];
      depth[centerId] = 0;
      while (queue.length) {
        var cur = queue.shift();
        adj[cur].forEach(function (nx) {
          if (depth[nx] === undefined) { depth[nx] = depth[cur] + 1; queue.push(nx); }
        });
      }
    }

    var cols = [], colOf = {};
    LAYER_ORDER.forEach(function (key) {
      colOf[key] = cols.length;
      cols.push({ key: key, label: LAYER_META[key].label, ids: [], x: 0 });
    });
    nodes.forEach(function (n) { cols[colOf[layerOf(n.type)]].ids.push(n.id); });
    cols = cols.filter(function (c) { return c.ids.length; });

    var nameOf = {};
    nodes.forEach(function (n) { nameOf[n.id] = n.name; });
    cols.forEach(function (c) {
      c.ids.sort(function (a, b) {
        var da = depth[a] === undefined ? 99 : depth[a];
        var db = depth[b] === undefined ? 99 : depth[b];
        if (da !== db) return da - db;
        return nameOf[a] < nameOf[b] ? -1 : nameOf[a] > nameOf[b] ? 1 : 0;
      });
    });

    function rowIndex() {
      var idx = {};
      cols.forEach(function (c) { c.ids.forEach(function (id, r) { idx[id] = r; }); });
      return idx;
    }
    for (var pass = 0; pass < 2; pass++) {
      var idx = rowIndex();
      cols.forEach(function (c) {
        var bary = {};
        c.ids.forEach(function (id, r) {
          var nb = adj[id] || [], sum = 0, cnt = 0;
          nb.forEach(function (o) { if (idx[o] !== undefined) { sum += idx[o]; cnt++; } });
          bary[id] = cnt ? sum / cnt : r;
        });
        c.ids.sort(function (a, b) { return bary[a] - bary[b]; });
      });
    }

    var pos = {}, maxRows = 0;
    cols.forEach(function (c, ci) {
      c.x = PAD + ci * (NODE_W + COL_GAP);
      maxRows = Math.max(maxRows, c.ids.length);
      c.ids.forEach(function (id, r) {
        pos[id] = { x: c.x, y: PAD + HEADER_H + r * (NODE_H + ROW_GAP), layer: c.key };
      });
    });
    var width = PAD * 2 + cols.length * NODE_W + (cols.length - 1) * COL_GAP;
    var height = PAD * 2 + HEADER_H + maxRows * NODE_H + Math.max(0, maxRows - 1) * ROW_GAP;
    var sameColumnEdges = edges.some(function (e) {
      return pos[e.from] && pos[e.to] && pos[e.from].x === pos[e.to].x;
    });
    if (sameColumnEdges) width += COL_GAP * 0.72 + 12; // 同列关系在节点右侧绕行，预留走廊
    return { pos: pos, columns: cols, width: width, height: height, sameColumnEdges: sameColumnEdges };
  }

  // 正交连线：跨列走中点折线；同列从节点右侧走廊绕行，箭头始终指向目标
  function edgeGeom(a, b) {
    var sy = a.y + NODE_H / 2, ty = b.y + NODE_H / 2;
    var sx = a.x + NODE_W, tx = b.x;
    if (a.x === b.x) {
      // 同列关系在节点右侧走廊绕行。出发/到达点沿垂直方向错开 12px，
      // 避免与跨列连线在相同 y 上共线重叠（跨列连线恰好连接两列的同行节点）。
      var off = ty < sy ? 12 : -12;
      var mx = a.x + NODE_W + COL_GAP * 0.72;
      var exitY = sy + off, enterY = ty - off;
      return {
        d: "M" + sx + " " + exitY + " H" + mx + " V" + enterY + " H" + tx,
        lx: sx + 8, ly: exitY + (ty < sy ? 15 : -18), anchor: "start"
      };
    }
    var mid = (sx + tx) / 2;
    return { d: "M" + sx + " " + sy + " H" + mid + " V" + ty + " H" + tx, lx: mid, ly: (sy + ty) / 2 - 6, anchor: "middle" };
  }

  // 关系标签避让：估算文本盒，与已放置标签重叠时下移，最多尝试 4 次
  function avoidLabels(labels) {
    var placed = [];
    labels.forEach(function (L) {
      var w = Math.max(26, String(L.text).length * 6.1);
      var x0 = L.anchor === "middle" ? L.lx - w / 2 : L.anchor === "end" ? L.lx - w : L.lx;
      for (var tries = 0; tries < 4; tries++) {
        var hit = placed.some(function (p) {
          return x0 < p.x + p.w + 8 && x0 + w + 8 > p.x && Math.abs(L.ly - p.y) < 15;
        });
        if (!hit) break;
        L.ly += 16;
      }
      placed.push({ x: x0, y: L.ly, w: w });
    });
    return labels;
  }

  function esc(v) {
    return String(v == null ? "" : v).replace(/[&<>"']/g, function (c) {
      return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c];
    });
  }

  // 上游 = 沿 to→from 反向可达，下游 = 沿 from→to 正向可达；对环安全终止
  function impact(graph, id) {
    function walk(start, from, to) {
      var seen = new Set([start]), queue = [start];
      while (queue.length) {
        var n = queue.shift();
        graph.edges.forEach(function (e) {
          if (e[from] === n && !seen.has(e[to])) { seen.add(e[to]); queue.push(e[to]); }
        });
      }
      seen.delete(start);
      return Array.from(seen);
    }
    return { up: walk(id, "to", "from"), down: walk(id, "from", "to") };
  }

  function render(el) {
    var state = {
      env: "", center: "", view: "resource", rel: "", direction: "both", depth: "2",
      selected: "", selectedEdge: -1, graph: { nodes: [], edges: [] },
      resources: [], drafts: [], relations: [], environments: [],
      scale: 1, seq: 0, drawer: false, error: "", stamp: "", graphW: 780
    };
    var XS = root.XS;

    function api(path, options) { return XS.api(path, options || {}); }

    async function pages(path, query) {
      var all = [], page = 1, data;
      do {
        data = await api(path, { query: Object.assign({}, query, { page: page++, page_size: 200 }) });
        all = all.concat(data.items || []);
      } while (all.length < data.total && data.items && data.items.length);
      return all;
    }

    function byId(id) {
      return state.resources.find(function (r) { return r.uid === id; }) ||
        state.graph.nodes.find(function (n) { return n.id === id; });
    }
    function name(id) { var x = byId(id); return x ? x.name : id; }
    function options(items, current) {
      return items.map(function (x) {
        return '<option value="' + esc(x[0]) + '"' + (x[0] === current ? " selected" : "") + ">" + esc(x[1]) + "</option>";
      }).join("");
    }
    function err(e) { state.error = (e && e.message) || "请求失败"; draw(); }

    // 默认中心取连接度最高的已确认资源，让首屏直接呈现最丰富的依赖视图
    function pickCenter() {
      var deg = {};
      state.relations.forEach(function (r) {
        deg[r.from] = (deg[r.from] || 0) + 1;
        deg[r.to] = (deg[r.to] || 0) + 1;
      });
      var best = "", bestDeg = -1;
      state.resources.forEach(function (r) {
        var d = deg[r.uid] || 0;
        if (d > bestDeg) { bestDeg = d; best = r.uid; }
      });
      return best;
    }

    async function refresh() {
      var seq = ++state.seq;
      state.error = "";
      try {
        var query = { env: state.env };
        var data = await Promise.all([
          pages("/cmdb/resources", Object.assign({ status: "confirmed" }, query)),
          pages("/cmdb/resources", Object.assign({ status: "draft" }, query)),
          pages("/cmdb/relations", query)
        ]);
        if (seq !== state.seq || !el.isConnected) return;
        state.resources = data[0];
        state.drafts = data[1];
        state.relations = data[2];
        state.resources.concat(state.drafts).forEach(function (r) {
          if (r.env && state.environments.indexOf(r.env) < 0) state.environments.push(r.env);
        });
        if (!state.resources.some(function (r) { return r.uid === state.center; })) state.center = pickCenter();
        await loadGraph(seq);
      } catch (e) {
        if (seq === state.seq && el.isConnected) err(e);
      }
    }

    async function loadGraph(seq) {
      seq = seq || ++state.seq;
      if (!state.center) {
        state.graph = { nodes: [], edges: [] };
        state.selected = "";
        state.stamp = "";
        draw();
        return;
      }
      try {
        var graph = await api("/topology/graph", {
          query: { center: state.center, env: state.env, view: state.view, rel: state.rel, direction: state.direction, depth: state.depth }
        });
        if (seq !== state.seq || !el.isConnected) return;
        state.graph = graph;
        state.selectedEdge = -1;
        state.stamp = new Date().toLocaleString();
        if (!graph.nodes.some(function (n) { return n.id === state.selected; })) {
          state.selected = graph.nodes.some(function (n) { return n.id === state.center; }) ? state.center : "";
        }
        draw();
      } catch (e) {
        if (seq === state.seq && el.isConnected) err(e);
      }
    }

    function critChip(r) {
      var c = r && r.criticality;
      if (c !== "P0" && c !== "P1") return "";
      return '<em class="xcm-crit c-' + c + '" title="关键级别 ' + c + '">' + c + "</em>";
    }

    function graphHTML() {
      var nodes = state.graph.nodes || [], edges = state.graph.edges || [];
      if (!nodes.length) return '<p class="xcm-empty">没有匹配的已确认资源。请选择中心资源或调整筛选。</p>';

      var lay = layout(nodes, edges, state.center);
      var pos = lay.pos;
      state.graphW = lay.width;

      var highlighted = null;
      if (state.selected) {
        var sel = impact(state.graph, state.selected);
        highlighted = new Set(sel.up.concat(sel.down, [state.selected]));
      }

      var geoms = edges.map(function (e) {
        var a = pos[e.from], b = pos[e.to];
        if (!a || !b) return null;
        var g = edgeGeom(a, b);
        g.text = e.type;
        return g;
      });
      avoidLabels(geoms.filter(Boolean));

      var lines = edges.map(function (e, i) {
        var g = geoms[i];
        if (!g) return "";
        var active = !highlighted || (highlighted.has(e.from) && highlighted.has(e.to));
        var cls = "xcm-edge" + (highlighted && active ? " hi" : "") + (!active ? " dim" : "") + (state.selectedEdge === i ? " picked" : "");
        var marker = active ? "xcm-arrow-hi" : "xcm-arrow";
        return '<g class="' + cls + '" data-edge="' + i + '" role="button" tabindex="0" aria-label="查看关系 ' + esc(e.type) + '">' +
          '<path d="' + g.d + '" marker-end="url(#' + marker + ')"/>' +
          '<text x="' + g.lx + '" y="' + g.ly + '" text-anchor="' + g.anchor + '">' + esc(e.type) + "</text></g>";
      }).join("");

      var headers = lay.columns.map(function (c) {
        return '<span class="xcm-col" style="left:' + c.x + "px;width:" + NODE_W + 'px">' + esc(c.label) + "</span>";
      }).join("");

      var cards = nodes.map(function (n) {
        var p = pos[n.id], r = byId(n.id) || {};
        var dim = highlighted && !highlighted.has(n.id);
        var cls = "xcm-node" + (n.id === state.selected ? " selected" : "") + (dim ? " dim" : "");
        return '<button class="' + cls + '" data-node="' + esc(n.id) + '" style="left:' + p.x + "px;top:" + p.y + 'px" aria-pressed="' + (n.id === state.selected) + '">' +
          '<span class="xcm-nrow"><i class="xcm-dot" title="已确认（CMDB 台账）"></i><strong class="mono">' + esc(n.name) + "</strong>" + critChip(r) + "</span>" +
          '<span class="xcm-nrow"><em class="xcm-tag">' + esc(n.type) + "</em><small>" + esc(n.env || "") + "</small></span>" +
          '<span class="xcm-nrow mono xcm-ip">' + esc(r.ip || "—") + "</span></button>";
      }).join("");

      return '<div style="width:' + lay.width * state.scale + "px;height:" + lay.height * state.scale + 'px">' +
        '<div class="xcm-diagram" style="width:' + lay.width + "px;height:" + lay.height + "px;transform:scale(" + state.scale + ')">' +
        headers +
        '<svg width="' + lay.width + '" height="' + lay.height + '" aria-label="资源关系"><defs>' +
        '<marker id="xcm-arrow" markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto"><path d="M0 0 L7 3.5 L0 7z" fill="#98A1AB"/></marker>' +
        '<marker id="xcm-arrow-hi" markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto"><path d="M0 0 L7 3.5 L0 7z" fill="#D9531E"/></marker>' +
        "</defs>" + lines + "</svg>" + cards + "</div></div>";
    }

    function inspector() {
      var edge = state.graph.edges[state.selectedEdge];
      if (edge) {
        return "<h3>关系检查器</h3><p class=\"mono\">" + esc(name(edge.from)) + " → " + esc(name(edge.to)) + "</p>" +
          '<div class="xcm-line"><span>关系类型</span><b class="mono">' + esc(edge.type) + "</b></div>" +
          '<div class="xcm-line"><span>来源</span><b>' + (edge.inferred ? "推断" : "已记录") + "</b></div>" +
          '<div class="xcm-line"><span>置信度</span><b class="mono">' + esc(edge.confidence) + "</b></div>";
      }
      var n = byId(state.selected);
      if (!n) return "<h3>节点检查器</h3><p>选择节点查看资源与影响链。</p>";
      var imp = impact(state.graph, state.selected);
      var rows = [["类型", n.type], ["环境", n.env], ["IP 地址", n.ip || "未提供"], ["负责人", n.owner_team || "未提供"], ["关键级别", n.criticality || "未标注"]];
      return "<h3>节点检查器</h3><h2 class=\"mono\" style=\"margin-top:16px\">" + esc(n.name) + "</h2><p>已确认 · 健康状态未接入</p>" +
        rows.map(function (x) { return '<div class="xcm-line"><span>' + esc(x[0]) + '</span><b class="mono">' + esc(x[1]) + "</b></div>"; }).join("") +
        '<h3 style="margin-top:18px">上下游影响面</h3>' +
        "<p>上游：" + esc(imp.up.map(name).join("、") || "无") + "</p>" +
        "<p>下游：" + esc(imp.down.map(name).join("、") || "无") + "</p>";
    }

    function draw(refitted) {
      var active = document.activeElement, focusId = active && active.id;
      var envs = state.environments.slice().sort();
      var res = state.resources.map(function (r) { return [r.uid, r.name + " · " + r.env]; });
      el.innerHTML =
        '<div class="xcm">' +
          '<div class="xcm-head"><div><h1>统一拓扑</h1><p>查看已确认基础设施依赖与上下游影响范围</p></div>' +
          '<button class="xcm-alert" id="xcm-open">' + state.drafts.length + ' 条发现草稿待确认　查看</button></div>' +
          (state.error ? '<p role="alert" class="xcm-error">' + esc(state.error) + "</p>" : "") +
          '<div class="xcm-bar">' +
            "<label>环境 <select id=\"xcm-env\">" + options([[ "", "全部环境" ]].concat(envs.map(function (e) { return [e, e]; })), state.env) + "</select></label>" +
            "<label>中心资源 <select id=\"xcm-center\">" + options([["", "请选择"]].concat(res), state.center) + "</select></label>" +
            "<label>视图 <select id=\"xcm-view\">" + options([["resource", "资源"], ["service", "服务"], ["business", "全部类型"]], state.view) + "</select></label>" +
            "<label>关系 <select id=\"xcm-rel\">" + options([["", "全部关系"]].concat(types.map(function (t) { return [t, t]; })), state.rel) + "</select></label>" +
            "<label>方向 <select id=\"xcm-direction\">" + options([["both", "双向"], ["up", "上游"], ["down", "下游"]], state.direction) + "</select></label>" +
            "<label>深度 <select id=\"xcm-depth\">" + options([["1", "1"], ["2", "2"], ["3", "3"]], state.depth) + "</select></label>" +
            '<button id="xcm-refresh">刷新</button></div>' +
          '<div class="xcm-panel">' +
            '<div class="xcm-title"><strong>基础设施依赖</strong><span class="muted">仅已确认资源 · 无实时健康覆盖</span><span class="spacer"></span>' +
            "<span class=\"muted\">" + (state.stamp ? "读取时间 " + esc(state.stamp) : "") + "</span></div>" +
            (state.graph.truncated ? '<p class="xcm-error" role="status">拓扑已截断，最多显示 2000 个节点，请缩小范围。</p>' : "") +
            '<div class="xcm-work">' +
              '<div class="xcm-canvas">' +
                '<div class="xcm-title"><strong>拓扑画布</strong><span class="spacer"></span>' +
                '<button id="xcm-minus" aria-label="缩小">−</button><span>' + Math.round(state.scale * 100) + '%</span>' +
                '<button id="xcm-plus" aria-label="放大">+</button><button id="xcm-fit">适应画布</button></div>' +
                '<div class="xcm-graph">' + graphHTML() + "</div></div>" +
              '<aside class="xcm-inspect">' + inspector() + "</aside>" +
            "</div></div>" +
          '<section class="xcm-panel xcm-ledger">' +
            '<div class="xcm-title"><h3>已确认资源台账</h3><span class="muted">' + state.resources.length + " 个资源</span></div>" +
            '<div class="xcm-tablewrap"><table><thead><tr><th>资源名称</th><th>类型</th><th>IP 地址</th><th>环境</th><th>确认状态</th></tr></thead><tbody>' +
            state.resources.map(function (r) {
              return '<tr><td class="mono">' + esc(r.name) + "</td><td>" + esc(r.type) + '</td><td class="mono">' + esc(r.ip || "—") + "</td><td>" + esc(r.env) + "</td><td>已确认</td></tr>";
            }).join("") +
            "</tbody></table></div></section>" +
          '<section class="xcm-panel xcm-ledger">' +
            '<div class="xcm-title"><h3>关系维护</h3><span class="muted">仅已确认资源间的关系</span></div>' +
            '<form class="xcm-form" id="xcm-form">' +
              "<label>起点<select name=\"from\" required>" + options([["", "请选择"]].concat(res), "") + "</select></label>" +
              "<label>关系<select name=\"type\">" + options(types.map(function (t) { return [t, t]; }), "hosts") + "</select></label>" +
              "<label>终点<select name=\"to\" required>" + options([["", "请选择"]].concat(res), "") + "</select></label>" +
              '<button class="primary" type="submit">新增关系</button></form>' +
            '<ul class="xcm-rel">' +
            state.relations.map(function (r) {
              return '<li><span class="mono">' + esc(name(r.from)) + " → " + esc(r.type) + " → " + esc(name(r.to)) + "</span> " +
                (!r.source_id ? '<button data-delete="' + esc(r.id) + '">删除</button>' : '<span class="muted">来源关系，只读</span>') + "</li>";
            }).join("") +
            "</ul></section>" +
          '<div class="xcm-overlay" id="xcm-overlay" ' + (state.drawer ? "" : "hidden") + ">" +
            '<div class="xcm-drawer" role="dialog" aria-modal="true" aria-labelledby="xcm-drawer-title">' +
              '<div class="xcm-head"><h2 id="xcm-drawer-title">发现草稿待确认</h2><button id="xcm-close" aria-label="关闭">×</button></div>' +
              "<p>Agent 发现的主机先进入草稿，不自动进入拓扑。</p>" +
              '<div class="xcm-notice"><strong>人工确认门禁</strong><br>请核对主机身份、IP 和环境，确认后才进入拓扑。</div>' +
              state.drafts.map(function (d) {
                return '<article class="xcm-draft"><h3 class="mono">' + esc(d.name) + "</h3><p>待确认 · 来源 " + esc(d.ref_module || "Agent") + "</p>" +
                  [["类型", d.type], ["IP 地址", d.ip || "未提供"], ["环境", d.env], ["去重键", d.merge_key], ["Agent ID", d.ref_id]]
                    .map(function (x) { return '<div class="xcm-line"><span>' + esc(x[0]) + '</span><b class="mono">' + esc(x[1]) + "</b></div>"; }).join("") +
                  '<div class="xcm-actions">' +
                  '<button class="primary" data-decision="confirm" data-id="' + esc(d.uid) + '" data-version="' + esc(d.version) + '">确认入拓扑</button>' +
                  '<button data-decision="ignore" data-id="' + esc(d.uid) + '" data-version="' + esc(d.version) + '">忽略草稿</button></div></article>';
              }).join("") +
              (state.drafts.length ? "" : "<p>当前环境没有待确认草稿。可先发现已注册的 Agent。</p>") +
              '<button id="xcm-discover">发现 Agent 主机</button>' +
            "</div></div>" +
        "</div>";
      bind();
      if (focusId && document.getElementById(focusId)) document.getElementById(focusId).focus();
      else if (state.drawer) el.querySelector("#xcm-close").focus();
      // 用户未手动缩放时，拓扑过宽则自动适配画布宽度（只执行一次，避免递归）
      if (!refitted && !state.zoomed && state.graph.nodes.length) {
        var gw = el.querySelector(".xcm-graph");
        if (gw && state.graphW) {
          var fit = Math.max(0.4, Math.min(1, gw.clientWidth / state.graphW));
          if (Math.abs(fit - state.scale) > 0.01) { state.scale = fit; draw(true); }
        }
      }
    }

    function bind() {
      function get(id) { return el.querySelector("#" + id); }
      function change(id, key, fn) { get(id).onchange = function () { state[key] = this.value; fn(); }; }

      change("xcm-env", "env", refresh);
      change("xcm-center", "center", function () { state.selected = state.center; loadGraph(); });
      ["view", "rel", "direction", "depth"].forEach(function (k) { change("xcm-" + k, k, loadGraph); });
      get("xcm-refresh").onclick = refresh;

      get("xcm-open").onclick = function () { state.drawer = true; draw(); get("xcm-close").focus(); };
      get("xcm-close").onclick = function () { state.drawer = false; draw(); get("xcm-open").focus(); };
      get("xcm-overlay").onkeydown = function (e) {
        if (e.key === "Escape") { e.preventDefault(); get("xcm-close").click(); return; }
        if (e.key === "Tab") {
          var f = Array.from(get("xcm-overlay").querySelectorAll("button:not([disabled])"));
          if (!f.length) return;
          if (e.shiftKey && document.activeElement === f[0]) { e.preventDefault(); f[f.length - 1].focus(); }
          else if (!e.shiftKey && document.activeElement === f[f.length - 1]) { e.preventDefault(); f[0].focus(); }
        }
      };

      get("xcm-minus").onclick = function () { state.zoomed = true; state.scale = Math.max(0.4, state.scale - 0.2); draw(); };
      get("xcm-plus").onclick = function () { state.zoomed = true; state.scale = Math.min(2, state.scale + 0.2); draw(); };
      get("xcm-fit").onclick = function () {
        state.zoomed = true;
        state.scale = Math.max(0.4, Math.min(1, el.querySelector(".xcm-graph").clientWidth / (state.graphW || 780)));
        draw();
      };

      el.querySelectorAll("[data-node]").forEach(function (b) {
        b.onclick = function () { state.selected = b.dataset.node; state.selectedEdge = -1; draw(); };
      });
      el.querySelectorAll("[data-edge]").forEach(function (b) {
        function select() { state.selectedEdge = Number(b.dataset.edge); draw(); }
        b.onclick = select;
        b.onkeydown = function (e) { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); select(); } };
      });
      el.querySelectorAll("[data-decision]").forEach(function (b) {
        b.onclick = async function () {
          b.disabled = true;
          try {
            await api("/cmdb/resources/" + encodeURIComponent(b.dataset.id) + "/" + b.dataset.decision, {
              method: "POST", query: { env: state.env }, headers: { "If-Match": b.dataset.version }
            });
            await refresh();
          } catch (e) { err(e); }
        };
      });
      get("xcm-discover").onclick = async function () {
        this.disabled = true;
        try { await api("/cmdb/discover", { method: "POST", query: { env: state.env } }); await refresh(); }
        catch (e) { err(e); }
      };
      get("xcm-form").onsubmit = async function (e) {
        e.preventDefault();
        var f = e.currentTarget;
        try {
          await api("/cmdb/relations", {
            method: "POST", query: { env: state.env },
            body: { from: f.elements.from.value, to: f.elements.to.value, type: f.elements.type.value }
          });
          await refresh();
        } catch (ex) { err(ex); }
      };
      el.querySelectorAll("[data-delete]").forEach(function (b) {
        b.onclick = async function () {
          if (!root.confirm("删除这条关系？")) return;
          try { await api("/cmdb/relations/" + encodeURIComponent(b.dataset.delete), { method: "DELETE", query: { env: state.env } }); await refresh(); }
          catch (e) { err(e); }
        };
      });
    }

    draw();
    refresh();
  }

  root.XSCmdbTopology = { render: render, impact: impact, layout: layout, layerOf: layerOf, relationTypes: types };
})(window);

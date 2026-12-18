(function (root) {
  "use strict";
  var types = ["runs_in", "hosts", "depends_on", "exposes", "monitors", "deploys", "connects_to", "belongs_to", "backup_of"];
  function esc(v) { return String(v == null ? "" : v).replace(/[&<>"']/g, function (c) { return {"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]; }); }
  function impact(graph, id) {
    function walk(start, from, to) {
      var seen = new Set([start]), queue = [start];
      while (queue.length) { var n = queue.shift(); graph.edges.forEach(function (e) { if (e[from] === n && !seen.has(e[to])) { seen.add(e[to]); queue.push(e[to]); } }); }
      seen.delete(start); return Array.from(seen);
    }
    return {up:walk(id,"to","from"), down:walk(id,"from","to")};
  }
  function render(el) {
    var state = {env:"", center:"", view:"resource", rel:"", direction:"both", depth:"2", selected:"", selectedEdge:-1, graph:{nodes:[],edges:[]}, resources:[], drafts:[], relations:[], environments:[], scale:1, seq:0, drawer:false, error:"", stamp:""};
    var XS = root.XS;
    function api(path, options) { return XS.api(path, options || {}); }
    async function pages(path, query) {
      var all=[], page=1, data;
      do { data=await api(path,{query:Object.assign({},query,{page:page++,page_size:200})}); all=all.concat(data.items || []); } while (all.length < data.total && data.items && data.items.length);
      return all;
    }
    function byId(id) { return state.resources.find(function(r){return r.uid===id;}) || state.graph.nodes.find(function(n){return n.id===id;}); }
    function name(id) { var x=byId(id); return x ? x.name : id; }
    function options(items, current) { return items.map(function(x){return '<option value="'+esc(x[0])+'"'+(x[0]===current?' selected':'')+'>'+esc(x[1])+'</option>';}).join(''); }
    function err(e) { state.error=e && e.message || '请求失败'; draw(); }
    async function refresh() {
      var seq=++state.seq; state.error='';
      try {
        var query={env:state.env};
        var data=await Promise.all([pages('/cmdb/resources',Object.assign({status:'confirmed'},query)),pages('/cmdb/resources',Object.assign({status:'draft'},query)),pages('/cmdb/relations',query)]);
        if(seq!==state.seq || !el.isConnected)return;
        state.resources=data[0]; state.drafts=data[1]; state.relations=data[2];
        state.resources.concat(state.drafts).forEach(function(r){if(r.env && state.environments.indexOf(r.env)<0)state.environments.push(r.env);});
        if(!state.resources.some(function(r){return r.uid===state.center;})) state.center=state.resources.length?state.resources[0].uid:'';
        await loadGraph(seq);
      } catch(e) { if(seq===state.seq && el.isConnected)err(e); }
    }
    async function loadGraph(seq) {
      seq=seq || ++state.seq;
      if(!state.center){state.graph={nodes:[],edges:[]};state.selected='';state.stamp='';draw();return;}
      try {
        var graph=await api('/topology/graph',{query:{center:state.center,env:state.env,view:state.view,rel:state.rel,direction:state.direction,depth:state.depth}});
        if(seq!==state.seq || !el.isConnected)return;
        state.graph=graph; state.selectedEdge=-1; state.stamp=new Date().toLocaleString();
        if(!graph.nodes.some(function(n){return n.id===state.selected;}))state.selected=graph.nodes.some(function(n){return n.id===state.center;})?state.center:'';
        draw();
      } catch(e){if(seq===state.seq && el.isConnected)err(e);}
    }
    function graphHTML() {
      var nodes=state.graph.nodes || [], edges=state.graph.edges || [];
      if(!nodes.length)return '<p style="padding:20px">没有匹配的已确认资源。请选择中心资源或调整筛选。</p>';
      var positions={}, rows=Math.ceil(nodes.length/3), w=780, h=Math.max(326,rows*105+30);
      nodes.forEach(function(n,i){positions[n.id]={x:25+(i%3)*250,y:25+Math.floor(i/3)*105};});
      var selected=impact(state.graph,state.selected), highlighted=new Set(selected.up.concat(selected.down,[state.selected]));
      var lines=edges.map(function(e,i){var a=positions[e.from],b=positions[e.to];if(!a||!b)return '';var x1=a.x+174,y1=a.y+34,x2=b.x,y2=b.y+34,mid=(x1+x2)/2,active=highlighted.has(e.from)&&highlighted.has(e.to);return '<g data-edge="'+i+'" role="button" tabindex="0" aria-label="查看关系 '+esc(e.type)+'"><path d="M'+x1+' '+y1+' H'+mid+' V'+y2+' H'+x2+'" fill="none" stroke="'+(active?'#d9531e':'#939ba5')+'" marker-end="url(#xcm-arrow)"/><text x="'+mid+'" y="'+(Math.min(y1,y2)-4)+'" font-size="10" fill="#707984">'+esc(e.type)+'</text></g>';}).join('');
      return '<div style="width:'+(w*state.scale)+'px;height:'+(h*state.scale)+'px"><div class="xcm-diagram" style="width:'+w+'px;height:'+h+'px;transform:scale('+state.scale+')"><svg width="'+w+'" height="'+h+'" aria-label="资源关系"><defs><marker id="xcm-arrow" markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto"><path d="M0 0 L7 3.5 L0 7z" fill="#939ba5"/></marker></defs>'+lines+'</svg>'+nodes.map(function(n){var p=positions[n.id],r=byId(n.id);return '<button class="xcm-node '+(n.id===state.selected?'selected':'')+'" data-node="'+esc(n.id)+'" style="left:'+p.x+'px;top:'+p.y+'px"><strong class="mono">'+esc(n.name)+'</strong><small>'+esc(n.type)+' · '+esc(r && r.ip || n.env || '—')+'</small></button>';}).join('')+'</div></div>';
    }
    function inspector() {
      var edge=state.graph.edges[state.selectedEdge]; if(edge)return '<h3>关系检查器</h3><p class="mono">'+esc(name(edge.from))+' → '+esc(name(edge.to))+'</p><div class="xcm-line"><span>关系类型</span><b>'+esc(edge.type)+'</b></div><div class="xcm-line"><span>来源</span><b>'+(edge.inferred?'推断':'已记录')+'</b></div><div class="xcm-line"><span>置信度</span><b>'+esc(edge.confidence)+'</b></div>';
      var n=byId(state.selected); if(!n)return '<h3>节点检查器</h3><p>选择节点查看资源与影响链。</p>';
      var imp=impact(state.graph,state.selected);return '<h3>节点检查器</h3><h2 class="mono" style="margin-top:16px">'+esc(n.name)+'</h2><p>已确认 · 健康状态未接入</p>'+[['类型',n.type],['环境',n.env],['IP 地址',n.ip || '未提供'],['负责人',n.owner_team || '未提供']].map(function(x){return '<div class="xcm-line"><span>'+esc(x[0])+'</span><b class="mono">'+esc(x[1])+'</b></div>';}).join('')+'<h3 style="margin-top:18px">上下游影响面</h3><p>上游：'+esc(imp.up.map(name).join('、') || '无')+'</p><p>下游：'+esc(imp.down.map(name).join('、') || '无')+'</p>';
    }
    function draw() {
      var active=document.activeElement, focusId=active && active.id;
      var envs=state.environments.slice().sort();
      var res=state.resources.map(function(r){return [r.uid,r.name+' · '+r.env];});
      el.innerHTML='<div class="xcm"><div class="xcm-head"><div><h1>统一拓扑</h1><p>查看已确认基础设施依赖与上下游影响范围</p></div><button class="xcm-alert" id="xcm-open">'+state.drafts.length+' 条发现草稿待确认　查看</button></div>'+
        (state.error?'<p role="alert" class="xcm-error">'+esc(state.error)+'</p>':'')+
        '<div class="xcm-bar"><label>环境 <select id="xcm-env">'+options([['','全部环境']].concat(envs.map(function(e){return [e,e];})),state.env)+'</select></label><label>中心资源 <select id="xcm-center">'+options([['','请选择']].concat(res),state.center)+'</select></label><label>视图 <select id="xcm-view">'+options([['resource','资源'],['service','服务'],['business','全部类型']],state.view)+'</select></label><label>关系 <select id="xcm-rel">'+options([['','全部关系']].concat(types.map(function(t){return [t,t];})),state.rel)+'</select></label><label>方向 <select id="xcm-direction">'+options([['both','双向'],['up','上游'],['down','下游']],state.direction)+'</select></label><label>深度 <select id="xcm-depth">'+options([['1','1'],['2','2'],['3','3']],state.depth)+'</select></label><button id="xcm-refresh">刷新</button></div>'+
        '<div class="xcm-panel"><div class="xcm-title"><strong>基础设施依赖</strong><span class="muted">仅已确认资源 · 无实时健康覆盖</span><span class="spacer"></span><span class="muted">'+(state.stamp?'读取时间 '+esc(state.stamp):'')+'</span></div>'+(state.graph.truncated?'<p class="xcm-error" role="status">拓扑已截断，最多显示 2000 个节点，请缩小范围。</p>':'')+'<div class="xcm-work"><div class="xcm-canvas"><div class="xcm-title"><strong>拓扑画布</strong><span class="spacer"></span><button id="xcm-minus" aria-label="缩小">−</button><span>'+Math.round(state.scale*100)+'%</span><button id="xcm-plus" aria-label="放大">+</button><button id="xcm-fit">适应画布</button></div><div class="xcm-graph">'+graphHTML()+'</div></div><aside class="xcm-inspect">'+inspector()+'</aside></div></div>'+
        '<section class="xcm-panel xcm-ledger"><div class="xcm-title"><h3>已确认资源台账</h3><span class="muted">'+state.resources.length+' 个资源</span></div><div class="xcm-tablewrap"><table><thead><tr><th>资源名称</th><th>类型</th><th>IP 地址</th><th>环境</th><th>确认状态</th></tr></thead><tbody>'+state.resources.map(function(r){return '<tr><td class="mono">'+esc(r.name)+'</td><td>'+esc(r.type)+'</td><td class="mono">'+esc(r.ip || '—')+'</td><td>'+esc(r.env)+'</td><td>已确认</td></tr>';}).join('')+'</tbody></table></div></section>'+
        '<section class="xcm-panel xcm-ledger"><div class="xcm-title"><h3>关系维护</h3><span class="muted">仅已确认资源间的关系</span></div><form class="xcm-form" id="xcm-form"><label>起点<select name="from" required>'+options([['','请选择']].concat(res),'')+'</select></label><label>关系<select name="type">'+options(types.map(function(t){return [t,t];}),'hosts')+'</select></label><label>终点<select name="to" required>'+options([['','请选择']].concat(res),'')+'</select></label><button class="primary" type="submit">新增关系</button></form><ul class="xcm-rel">'+state.relations.map(function(r){return '<li><span class="mono">'+esc(name(r.from))+' → '+esc(r.type)+' → '+esc(name(r.to))+'</span> '+(!r.source_id?'<button data-delete="'+esc(r.id)+'">删除</button>':'<span class="muted">来源关系，只读</span>')+'</li>';}).join('')+'</ul></section>'+
        '<div class="xcm-overlay" id="xcm-overlay" '+(state.drawer?'':'hidden')+'><div class="xcm-drawer" role="dialog" aria-modal="true" aria-labelledby="xcm-drawer-title"><div class="xcm-head"><h2 id="xcm-drawer-title">发现草稿待确认</h2><button id="xcm-close" aria-label="关闭">×</button></div><p>Agent 发现的主机先进入草稿，不自动进入拓扑。</p><div class="xcm-notice"><strong>人工确认门禁</strong><br>请核对主机身份、IP 和环境，确认后才进入拓扑。</div>'+state.drafts.map(function(d){return '<article class="xcm-draft"><h3 class="mono">'+esc(d.name)+'</h3><p>待确认 · 来源 '+esc(d.ref_module || 'Agent')+'</p>'+[['类型',d.type],['IP 地址',d.ip || '未提供'],['环境',d.env],['去重键',d.merge_key],['Agent ID',d.ref_id]].map(function(x){return '<div class="xcm-line"><span>'+esc(x[0])+'</span><b class="mono">'+esc(x[1])+'</b></div>';}).join('')+'<div class="xcm-actions"><button class="primary" data-decision="confirm" data-id="'+esc(d.uid)+'" data-version="'+esc(d.version)+'">确认入拓扑</button><button data-decision="ignore" data-id="'+esc(d.uid)+'" data-version="'+esc(d.version)+'">忽略草稿</button></div></article>';}).join('')+(state.drafts.length?'':'<p>当前环境没有待确认草稿。可先发现已注册的 Agent。</p>')+'<button id="xcm-discover">发现 Agent 主机</button></div></div></div>';
      bind(); if(focusId && document.getElementById(focusId))document.getElementById(focusId).focus(); else if(state.drawer)el.querySelector('#xcm-close').focus();
    }
    function bind() {
      function get(id){return el.querySelector('#'+id);} function change(id,key,fn){get(id).onchange=function(){state[key]=this.value;fn();};}
      change('xcm-env','env',refresh);change('xcm-center','center',function(){state.selected=state.center;loadGraph();});['view','rel','direction','depth'].forEach(function(k){change('xcm-'+k,k,loadGraph);});
      get('xcm-refresh').onclick=refresh;
      get('xcm-open').onclick=function(){state.drawer=true;draw();get('xcm-close').focus();};
      get('xcm-close').onclick=function(){state.drawer=false;draw();get('xcm-open').focus();};
      get('xcm-overlay').onkeydown=function(e){if(e.key==='Escape'){e.preventDefault();get('xcm-close').click();}else if(e.key==='Tab'){var f=Array.from(get('xcm-overlay').querySelectorAll('button:not([disabled])'));if(e.shiftKey&&document.activeElement===f[0]){e.preventDefault();f[f.length-1].focus();}else if(!e.shiftKey&&document.activeElement===f[f.length-1]){e.preventDefault();f[0].focus();}}};
      get('xcm-minus').onclick=function(){state.scale=Math.max(.4,state.scale-.2);draw();};get('xcm-plus').onclick=function(){state.scale=Math.min(2,state.scale+.2);draw();};get('xcm-fit').onclick=function(){state.scale=Math.max(.4,Math.min(1,el.querySelector('.xcm-graph').clientWidth/780));draw();};
      el.querySelectorAll('[data-node]').forEach(function(b){b.onclick=function(){state.selected=b.dataset.node;state.selectedEdge=-1;draw();};});
      el.querySelectorAll('[data-edge]').forEach(function(b){function select(){state.selectedEdge=Number(b.dataset.edge);draw();} b.onclick=select;b.onkeydown=function(e){if(e.key==='Enter'||e.key===' '){e.preventDefault();select();}};});
      el.querySelectorAll('[data-decision]').forEach(function(b){b.onclick=async function(){b.disabled=true;try{await api('/cmdb/resources/'+encodeURIComponent(b.dataset.id)+'/'+b.dataset.decision,{method:'POST',query:{env:state.env},headers:{'If-Match':b.dataset.version}});await refresh();}catch(e){err(e);}};});
      get('xcm-discover').onclick=async function(){this.disabled=true;try{await api('/cmdb/discover',{method:'POST',query:{env:state.env}});await refresh();}catch(e){err(e);}};
      get('xcm-form').onsubmit=async function(e){e.preventDefault();var f=e.currentTarget;try{await api('/cmdb/relations',{method:'POST',query:{env:state.env},body:{from:f.elements.from.value,to:f.elements.to.value,type:f.elements.type.value}});await refresh();}catch(ex){err(ex);}};
      el.querySelectorAll('[data-delete]').forEach(function(b){b.onclick=async function(){if(!root.confirm('删除这条关系？'))return;try{await api('/cmdb/relations/'+encodeURIComponent(b.dataset.delete),{method:'DELETE',query:{env:state.env}});await refresh();}catch(e){err(e);}};});
    }
    draw(); refresh();
  }
  root.XSCmdbTopology={render:render,impact:impact,relationTypes:types};
})(window);

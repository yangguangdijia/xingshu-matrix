import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
const source=fs.readFileSync(new URL('../../public/xs-cmdb-topology.js',import.meta.url),'utf8');
const context={window:{}}; vm.runInNewContext(source,context);
const cmdb=context.window.XSCmdbTopology;
test('impact follows direction transitively and terminates on cycles',()=>{
  const graph={edges:[{from:'a',to:'b'},{from:'b',to:'c'},{from:'c',to:'a'},{from:'x',to:'a'}]};
  const result=cmdb.impact(graph,'b');
  assert.deepEqual(Array.from(result.up).sort(),['a','c','x']);
  assert.deepEqual(Array.from(result.down).sort(),['a','c']);
});
test('relation choices match backend allowlist',()=>{
  assert.deepEqual(Array.from(cmdb.relationTypes),['runs_in','hosts','depends_on','exposes','monitors','deploys','connects_to','belongs_to','backup_of']);
});
test('layout orders semantic SRE layers left to right',()=>{
  const nodes=[
    {id:'lb',type:'load_balancer',name:'edge-lb-01'},
    {id:'k8s',type:'cluster',name:'k8s-prod-cn-e1'},
    {id:'h1',type:'host',name:'host-e1-01'},
    {id:'db',type:'database',name:'pg-primary-01'},
    {id:'cache',type:'middleware',name:'redis-cluster-01'},
  ];
  const edges=[{from:'lb',to:'k8s',type:'exposes'},{from:'k8s',to:'h1',type:'runs_in'},{from:'k8s',to:'db',type:'connects_to'},{from:'k8s',to:'cache',type:'depends_on'}];
  const lay=cmdb.layout(nodes,edges,'k8s');
  assert.ok(lay.pos.lb.x<lay.pos.k8s.x,'接入层应在服务与计算左侧');
  assert.ok(lay.pos.k8s.x<lay.pos.h1.x,'服务与计算应在主机层左侧');
  assert.ok(lay.pos.h1.x<lay.pos.db.x,'主机层应在数据层左侧');
  assert.equal(lay.pos.db.x,lay.pos.cache.x,'数据库与中间件同列');
  assert.equal(lay.sameColumnEdges,false);
  assert.deepEqual(Array.from(lay.columns.map(c=>c.label)),['接入层','服务与计算','主机与资源池','数据与中间件']);
});
test('layout never overlaps nodes and detects same-column edges',()=>{
  const nodes=[
    {id:'db1',type:'database',name:'pg-primary-01'},
    {id:'db2',type:'database',name:'pg-replica-02'},
    {id:'h1',type:'host',name:'host-e1-03'},
  ];
  const edges=[{from:'h1',to:'db1',type:'hosts'},{from:'db2',to:'db1',type:'backup_of'}];
  const lay=cmdb.layout(nodes,edges,'db1');
  const spots=new Set(Object.values(lay.pos).map(p=>p.x+','+p.y));
  assert.equal(spots.size,3,'三个节点坐标不得重叠');
  assert.equal(lay.sameColumnEdges,true,'backup_of 同列关系需要右侧绕行走廊');
  assert.ok(lay.width>0&&lay.height>0);
});
test('layout falls back to service layer for unknown types',()=>{
  assert.equal(cmdb.layerOf('quantum_widget'),'svc');
  assert.equal(cmdb.layerOf('load_balancer'),'edge');
  assert.equal(cmdb.layerOf('host'),'host');
  assert.equal(cmdb.layerOf('database'),'data');
});

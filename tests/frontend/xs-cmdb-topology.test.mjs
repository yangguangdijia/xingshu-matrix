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

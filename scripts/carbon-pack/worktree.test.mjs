import assert from 'node:assert/strict';
import test from 'node:test';
import { selectPrWorktree } from './worktree.mjs';

const pr = { headRef: 'codex/feature', headOid: 'abc' };
function tree(path, oid, branch) {
  const ref = branch ? `branch refs/heads/${branch}` : 'detached';
  return `worktree ${path}\0HEAD ${oid}\0${ref}\0\0`;
}

test('matches the exact branch across same-named checkout directories, including local commits', () => {
  const path = 'C:/开发 工作树/wip/eri';
  const list = tree('D:/code/eri', 'abc', 'main') + tree(path, 'def', pr.headRef);
  assert.equal(selectPrWorktree(list, pr).path, path);
});

test('uses a unique PR commit for detached or renamed checkouts', () => {
  const detached = tree('/tmp/eri', 'abc');
  assert.equal(selectPrWorktree(detached, pr).path, '/tmp/eri');
  assert.equal(selectPrWorktree(detached + tree('/other', 'abc', 'other'), pr), undefined);
});

test('rejects stale, missing and ambiguous branch matches', () => {
  const local = tree('/work', 'abc', pr.headRef);
  assert.equal(selectPrWorktree(local.replace('\0\0', '\0prunable missing\0\0'), pr), undefined);
  assert.equal(selectPrWorktree(tree('/main', 'def', 'main'), pr), undefined);
  assert.equal(selectPrWorktree(local + tree('/second', 'abc', pr.headRef), pr), undefined);
});

test('a fork branch with a matching name must also match the commit', () => {
  assert.equal(selectPrWorktree(tree('/work', 'def', pr.headRef), { ...pr, crossRepo: true }), undefined);
});

// git worktree list --porcelain -z keeps spaces and non-ASCII paths unquoted.
export function selectPrWorktree(list, { headRef, headOid, crossRepo }) {
  const trees = [];
  for (const record of list.split('\0\0')) {
    const fields = record.split('\0');
    if (fields.includes('bare') || fields.some((f) => f.startsWith('prunable'))) continue;
    const path = fields.find((f) => f.startsWith('worktree '))?.slice(9);
    const oid = fields.find((f) => f.startsWith('HEAD '))?.slice(5);
    if (path && oid) trees.push({ path, oid, branch: fields.find((f) => f.startsWith('branch ')) });
  }

  // A fork can reuse a local branch name for unrelated changes.
  const named = trees.filter((t) => t.branch === `branch refs/heads/${headRef}` && (!crossRepo || t.oid === headOid));
  const candidates = named.length ? named : trees.filter((t) => t.oid === headOid);
  return candidates.length === 1 ? candidates[0] : undefined;
}

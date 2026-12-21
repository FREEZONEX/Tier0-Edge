type TopicNode = { name: string; path: string; hasChildren: boolean; children: Map<string, TopicNode> };

// Materialize just the expanded paths. A topic can contain a message and children simultaneously.
export function visibleTopics(topics: Pick<ReadonlySet<string>, 'keys'>, open: Set<string>, query: string) {
  const roots = new Map<string, TopicNode>();
  const activityTargets = new Map<string, string>();
  const search = query.toLowerCase().trim();
  for (const path of topics.keys()) {
    if (search && !path.toLowerCase().includes(search)) continue;
    let children = roots;
    let end = -1;
    do {
      const start = end + 1;
      end = path.indexOf('/', start);
      const prefix = end === -1 ? path : path.slice(0, end);
      const name = path.slice(start, end === -1 ? undefined : end);
      let node = children.get(name);
      if (!node) {
        node = { name, path: prefix, hasChildren: false, children: new Map() };
        children.set(name, node);
      }
      if (end !== -1) node.hasChildren = true;
      if (end === -1 || (!search && !open.has(prefix))) {
        activityTargets.set(path, prefix);
        break;
      }
      children = node.children;
    } while (end !== -1);
  }
  const rows: Array<{ node: TopicNode; depth: number }> = [];
  const sorted = (nodes: Map<string, TopicNode>, depth: number) =>
    [...nodes.values()].sort((a, b) => b.name.localeCompare(a.name)).map((node) => ({ node, depth }));
  const stack = sorted(roots, 0);
  while (stack.length) {
    const row = stack.pop()!;
    rows.push(row);
    for (const child of sorted(row.node.children, row.depth + 1)) stack.push(child);
  }
  return { rows, activityTargets };
}

/**
 * Pipeline Validation Utilities
 *
 * This module provides comprehensive validation for pipeline graphs.
 * It enforces DAG (Directed Acyclic Graph) rules and ensures proper
 * connectivity between consumer and producer nodes.
 *
 * Validation Rules:
 * 1. Exactly 1 consumer node
 * 2. Exactly 1 producer node
 * 3. All edges reference valid nodes
 * 4. Consumer has outgoing edges (not isolated)
 * 5. Producer is reachable from consumer
 * 6. No cycles in the graph
 * 7. No orphaned nodes (nodes not on path from consumer to producer)
 * 8. At most one output of each vendor kind that writes to one node only
 *    (ONE_NODE_OUTPUTS)
 * 9. Such an output is fed through one branch (findMerges)
 */

import type { Node, Edge } from '../types/pipeline'

/**
 * Result of pipeline validation
 */
export interface ValidationResult {
  valid: boolean
  errors: string[]
  warnings: string[]
}

/**
 * Check if a node has at least one outgoing edge
 */
export function hasOutgoingEdge(nodeId: string, edges: Edge[]): boolean {
  return edges.some((edge) => edge.source === nodeId)
}

/**
 * Check if a node has at least one incoming edge
 */
export function hasIncomingEdge(nodeId: string, edges: Edge[]): boolean {
  return edges.some((edge) => edge.target === nodeId)
}

/**
 * Build adjacency list from edges (for forward traversal)
 */
export function buildAdjacencyList(edges: Edge[]): Map<string, string[]> {
  const adjacency = new Map<string, string[]>()

  for (const edge of edges) {
    if (!adjacency.has(edge.source)) {
      adjacency.set(edge.source, [])
    }
    adjacency.get(edge.source)!.push(edge.target)
  }

  return adjacency
}

/**
 * Build reverse adjacency list from edges (for backward traversal)
 */
export function buildReverseAdjacencyList(edges: Edge[]): Map<string, string[]> {
  const adjacency = new Map<string, string[]>()

  for (const edge of edges) {
    if (!adjacency.has(edge.target)) {
      adjacency.set(edge.target, [])
    }
    adjacency.get(edge.target)!.push(edge.source)
  }

  return adjacency
}

/**
 * Multi-source BFS over a precomputed adjacency map.
 *
 * Uses an index-based queue (no array shift) so the whole traversal is
 * O(V + E) instead of O(V^2) from repeated shift() calls.
 */
function reachableFrom(sources: string[], adjacency: Map<string, string[]>): Set<string> {
  const visited = new Set<string>()
  const queue: string[] = [...sources]
  let head = 0

  while (head < queue.length) {
    const current = queue[head++]

    if (visited.has(current)) {
      continue
    }
    visited.add(current)

    const neighbors = adjacency.get(current) || []
    for (const neighbor of neighbors) {
      if (!visited.has(neighbor)) {
        queue.push(neighbor)
      }
    }
  }

  return visited
}

/**
 * Check if targetId is reachable from sourceId using BFS
 */
export function isReachable(sourceId: string, targetId: string, edges: Edge[]): boolean {
  if (sourceId === targetId) {
    return true
  }

  return reachableFrom([sourceId], buildAdjacencyList(edges)).has(targetId)
}

/**
 * Get all nodes reachable from a source node using BFS
 */
export function getReachableNodes(sourceId: string, edges: Edge[]): Set<string> {
  return reachableFrom([sourceId], buildAdjacencyList(edges))
}

/**
 * Get all nodes that can reach a target node (backward BFS)
 */
export function getNodesReachingTarget(targetId: string, edges: Edge[]): Set<string> {
  return reachableFrom([targetId], buildReverseAdjacencyList(edges))
}

/**
 * Detect if the graph has a cycle using DFS
 * Returns the cycle path if found, or null if no cycle
 */
export function findCycle(nodes: Node[], edges: Edge[]): string[] | null {
  const adjacency = buildAdjacencyList(edges)
  const nodeIds = new Set(nodes.map((n) => n.id))

  // Track visited and recursion stack
  const visited = new Set<string>()
  const recStack = new Set<string>()
  const parent = new Map<string, string>()

  function dfs(nodeId: string): string | null {
    visited.add(nodeId)
    recStack.add(nodeId)

    const neighbors = adjacency.get(nodeId) || []
    for (const neighbor of neighbors) {
      if (!nodeIds.has(neighbor)) {
        continue // Skip invalid neighbors
      }

      if (!visited.has(neighbor)) {
        parent.set(neighbor, nodeId)
        const cycleStart = dfs(neighbor)
        if (cycleStart !== null) {
          return cycleStart
        }
      } else if (recStack.has(neighbor)) {
        // Found cycle - return the start of the cycle
        parent.set(neighbor, nodeId)
        return neighbor
      }
    }

    recStack.delete(nodeId)
    return null
  }

  // Run DFS from all unvisited nodes
  for (const node of nodes) {
    if (!visited.has(node.id)) {
      const cycleStart = dfs(node.id)
      if (cycleStart !== null) {
        // Reconstruct cycle path
        const cyclePath: string[] = [cycleStart]
        let current = parent.get(cycleStart)
        while (current && current !== cycleStart) {
          cyclePath.unshift(current)
          current = parent.get(current)
        }
        cyclePath.unshift(cycleStart) // Complete the cycle
        return cyclePath
      }
    }
  }

  return null
}

/**
 * Check if graph has a cycle (simple boolean check)
 */
export function hasCycle(nodes: Node[], edges: Edge[]): boolean {
  return findCycle(nodes, edges) !== null
}

/**
 * Find orphaned nodes - nodes not on the path from consumer to producer
 *
 * A node is orphaned if:
 * - It's not reachable from the consumer, OR
 * - It cannot reach the producer
 */
export function findOrphanedNodes(
  nodes: Node[],
  edges: Edge[],
  consumerId: string,
  producerId: string
): string[] {
  // Nodes reachable from consumer (forward)
  const reachableFromConsumer = getReachableNodes(consumerId, edges)

  // Nodes that can reach producer (backward)
  const canReachProducer = getNodesReachingTarget(producerId, edges)

  const orphaned: string[] = []

  for (const node of nodes) {
    // Consumer and producer are never orphaned
    if (node.id === consumerId || node.id === producerId) {
      continue
    }

    // A node is on the valid path if it's reachable from consumer AND can reach producer
    const onPath = reachableFromConsumer.has(node.id) && canReachProducer.has(node.id)

    if (!onPath) {
      orphaned.push(node.id)
    }
  }

  return orphaned
}

/**
 * Output kinds whose worker writes to one node per pipeline (#945; the
 * server's list is src/pkg/onenode). Their APIs create orders and stock moves
 * and are mostly not idempotent, so a pipeline with two of one kind is refused
 * at start rather than fanned out. Values are the names the user knows.
 */
export const ONE_NODE_OUTPUTS: Readonly<Record<string, string>> = {
  sitoo: 'Sitoo',
  front_systems: 'Front Systems',
  visma: 'Visma',
  brightpearl: 'Brightpearl',
  business_central: 'Business Central',
  sap_s4hana: 'SAP S/4HANA',
}

/**
 * The nodes at or above nodeId that take copies from more than one place,
 * nodeId first (#967; the server's rule is Graph.Merges in src/pkg/noderoute).
 * A node takes a copy from every incoming edge, so a merge sends the same
 * record on once per branch. Edges from inputs count as one place: every
 * input leaves the copy unmarked. (A pipeline with two inputs is refused on
 * its own, #973.) Empty when the node is fed through a single branch.
 */
export function findMerges(nodeId: string, nodes: Node[], edges: Edge[]): string[] {
  const inputs = new Set(nodes.filter((n) => n.type === 'input').map((n) => n.id))
  const places = (id: string) =>
    new Set(edges.filter((e) => e.target === id && e.source).map((e) => (inputs.has(e.source) ? '' : e.source)))
  const merges: string[] = []
  const seen = new Set<string>()
  const queue = [nodeId]
  while (queue.length > 0) {
    const id = queue.shift()!
    if (seen.has(id) || inputs.has(id)) continue
    seen.add(id)
    if (places(id).size > 1) merges.push(id)
    for (const e of edges) {
      if (e.target === id && e.source) queue.push(e.source)
    }
  }
  return merges
}

/**
 * Get a user-friendly label for a node
 */
function getNodeLabel(node: Node): string {
  return node.data?.label || node.id
}

/**
 * Main validation function - validates entire pipeline
 */
export function validatePipelineConnections(nodes: Node[], edges: Edge[]): ValidationResult {
  const errors: string[] = []
  const warnings: string[] = []

  // Early return if no nodes
  if (!nodes || nodes.length === 0) {
    return {
      valid: false,
      errors: ['Pipeline has no nodes'],
      warnings: [],
    }
  }

  // Rule 1: At least 1 input
  const consumers = nodes.filter((n) => n.type === 'input')
  if (consumers.length === 0) {
    errors.push('Pipeline must have at least 1 Input')
  }

  // Rule 2: At least 1 output
  const producers = nodes.filter((n) => n.type === 'output')
  if (producers.length === 0) {
    errors.push('Pipeline must have at least 1 Output')
  }

  // If we don't have at least 1 consumer and 1 producer, can't continue validation
  if (consumers.length === 0 || producers.length === 0) {
    return { valid: false, errors, warnings }
  }

  // Rule 3: All edges reference valid nodes
  const nodeById = new Map(nodes.map((n) => [n.id, n]))
  const nodeIds = new Set(nodeById.keys())
  for (const edge of edges) {
    if (!nodeIds.has(edge.source)) {
      errors.push(`Edge references invalid source node: '${edge.source}'`)
    }
    if (!nodeIds.has(edge.target)) {
      errors.push(`Edge references invalid target node: '${edge.target}'`)
    }
  }

  // If we have invalid edge references, can't continue validation
  if (errors.length > 2 - (consumers.length === 1 ? 0 : 1) - (producers.length === 1 ? 0 : 1)) {
    // We added errors beyond consumer/producer checks
    const invalidEdgeErrors = errors.filter((e) => e.includes('Edge references invalid'))
    if (invalidEdgeErrors.length > 0) {
      return { valid: false, errors, warnings }
    }
  }

  // One input per pipeline (#973; the server's rule is validateOneSource in
  // src/pkg/managementapi). Every input counts, connected or not. With several,
  // this is the only thing said about the inputs: "connect it" next to "you
  // have one too many" would send the user the wrong way.
  const severalInputs = consumers.length > 1
  if (severalInputs) {
    errors.push(
      `The pipeline has ${consumers.length} inputs (${consumers.map((c) => `'${getNodeLabel(c)}'`).join(', ')}); it can have one. ` +
        `Keep one and give each of the others a pipeline of its own`
    )
  }

  // Rule 4: The consumer has outgoing edges
  for (const c of severalInputs ? [] : consumers) {
    if (!hasOutgoingEdge(c.id, edges)) {
      errors.push(`Input '${getNodeLabel(c)}' is not connected to any other nodes`)
    }
  }

  // Rule 5: Each producer has incoming edges
  for (const p of producers) {
    if (!hasIncomingEdge(p.id, edges)) {
      errors.push(`Output '${getNodeLabel(p)}' has no incoming connections`)
    }
  }

  // Rule 6: Each producer is reachable from at least one consumer
  for (const p of producers) {
    if (!hasIncomingEdge(p.id, edges)) continue
    const reachable = consumers.some((c) => hasOutgoingEdge(c.id, edges) && isReachable(c.id, p.id, edges))
    if (!reachable) {
      errors.push(`Output '${getNodeLabel(p)}' is not reachable from any Input`)
    }
  }

  // Rule 7: No cycles
  const cyclePath = findCycle(nodes, edges)
  if (cyclePath !== null) {
    // Get labels for cycle nodes
    const cycleLabels = cyclePath.map((id) => {
      const node = nodeById.get(id)
      return node ? getNodeLabel(node) : id
    })
    errors.push(`Cycle detected in pipeline: ${cycleLabels.join(' -> ')}`)
  }

  // Rule 8: No orphaned nodes (only check if no cycles)
  if (cyclePath === null) {
    // Build adjacency maps once, then run a single multi-source BFS in each
    // direction: forward from all consumers, backward from all producers.
    const forward = buildAdjacencyList(edges)
    const reverse = buildReverseAdjacencyList(edges)
    const reachableFromConsumers = reachableFrom(consumers.map((c) => c.id), forward)
    const canReachProducers = reachableFrom(producers.map((p) => p.id), reverse)

    const orphaned = nodes
      .filter((n) => !(severalInputs && n.type === 'input'))
      .filter((n) => !reachableFromConsumers.has(n.id) || !canReachProducers.has(n.id))
      .map((n) => n.id)
    if (orphaned.length > 0) {
      const orphanedLabels = orphaned.map((id) => {
        const node = nodeById.get(id)
        return node ? getNodeLabel(node) : id
      })
      errors.push(`Orphaned node(s) not connected to data flow: ${orphanedLabels.join(', ')}`)
    }
  }

  // One output per one-node vendor kind (#945)
  const outputsByKind = new Map<string, Node[]>()
  for (const p of producers) {
    const kind = p.data?.config?.type
    if (typeof kind !== 'string' || !Object.hasOwn(ONE_NODE_OUTPUTS, kind)) continue
    outputsByKind.set(kind, [...(outputsByKind.get(kind) ?? []), p])
  }
  for (const [kind, outs] of outputsByKind) {
    if (outs.length < 2) continue
    errors.push(
      `A pipeline can have one ${ONE_NODE_OUTPUTS[kind]} output, this one has ${outs.length} ` +
        `(${outs.map(getNodeLabel).join(', ')}). Keep one and give the others a pipeline each`
    )
  }

  // A one-node vendor output is fed through one branch (#967)
  const labelOf = (id: string) => {
    const node = nodes.find((n) => n.id === id)
    return node ? getNodeLabel(node) : id
  }
  for (const [kind, outs] of outputsByKind) {
    for (const out of outs) {
      const merges = findMerges(out.id, nodes, edges)
      if (merges.length === 0) continue
      const parts = merges.map((m) => {
        const feeders = [...new Set(edges.filter((e) => e.target === m && e.source).map((e) => e.source))]
        return `${labelOf(m)} takes from ${feeders.map(labelOf).join(', ')}`
      })
      errors.push(
        `The ${ONE_NODE_OUTPUTS[kind]} output ${getNodeLabel(out)} can be fed through one branch, or it writes a record once per branch: ` +
          `${parts.join('; ')}. Keep one branch, or give each branch a pipeline of its own`
      )
    }
  }

  return {
    valid: errors.length === 0,
    errors,
    warnings,
  }
}

/**
 * Get nodes that are on the valid data path (for visual highlighting)
 */
export function getNodesOnPath(
  nodes: Node[],
  edges: Edge[],
  consumerId: string,
  producerId: string
): Set<string> {
  const reachableFromConsumer = getReachableNodes(consumerId, edges)
  const canReachProducer = getNodesReachingTarget(producerId, edges)

  const onPath = new Set<string>()

  for (const node of nodes) {
    if (reachableFromConsumer.has(node.id) && canReachProducer.has(node.id)) {
      onPath.add(node.id)
    }
  }

  return onPath
}

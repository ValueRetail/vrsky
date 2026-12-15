/**
 * Comprehensive tests for Pipeline Validation Utilities
 *
 * Test coverage:
 * - Valid pipelines (simple and complex)
 * - Consumer/producer count validation
 * - Edge reference validation
 * - Cycle detection
 * - Reachability checks
 * - Orphaned node detection
 * - Error message clarity
 */

import { describe, it, expect } from 'vitest'
import type { Node, Edge } from '../types/pipeline'
import {
  validatePipelineConnections,
  hasOutgoingEdge,
  hasIncomingEdge,
  isReachable,
  hasCycle,
  findCycle,
  findOrphanedNodes,
  getNodesOnPath,
  buildAdjacencyList,
  buildReverseAdjacencyList,
  getReachableNodes,
  getNodesReachingTarget,
  ONE_NODE_OUTPUTS,
  findMerges,
} from './validation'

// =============================================================================
// Test Helpers
// =============================================================================

function createNode(
  id: string,
  type: 'input' | 'filter' | 'converter' | 'output',
  label?: string
): Node {
  return {
    id,
    type,
    data: {
      label: label || `${type}-${id}`,
      config: {},
    },
    position: { x: 0, y: 0 },
  }
}

function createEdge(source: string, target: string, id?: string): Edge {
  return {
    id: id || `edge-${source}-${target}`,
    source,
    target,
  }
}

// =============================================================================
// Helper Function Tests
// =============================================================================

describe('hasOutgoingEdge', () => {
  it('returns true when node has outgoing edge', () => {
    const edges = [createEdge('input', 'output')]
    expect(hasOutgoingEdge('input', edges)).toBe(true)
  })

  it('returns false when node has no outgoing edge', () => {
    const edges = [createEdge('input', 'output')]
    expect(hasOutgoingEdge('output', edges)).toBe(false)
  })

  it('returns false for empty edges array', () => {
    expect(hasOutgoingEdge('input', [])).toBe(false)
  })
})

describe('hasIncomingEdge', () => {
  it('returns true when node has incoming edge', () => {
    const edges = [createEdge('input', 'output')]
    expect(hasIncomingEdge('output', edges)).toBe(true)
  })

  it('returns false when node has no incoming edge', () => {
    const edges = [createEdge('input', 'output')]
    expect(hasIncomingEdge('input', edges)).toBe(false)
  })
})

describe('buildAdjacencyList', () => {
  it('builds correct adjacency list', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('a', 'c'),
      createEdge('b', 'c'),
    ]
    const adj = buildAdjacencyList(edges)

    expect(adj.get('a')).toEqual(['b', 'c'])
    expect(adj.get('b')).toEqual(['c'])
    expect(adj.has('c')).toBe(false)
  })
})

describe('buildReverseAdjacencyList', () => {
  it('builds correct reverse adjacency list', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('a', 'c'),
      createEdge('b', 'c'),
    ]
    const adj = buildReverseAdjacencyList(edges)

    expect(adj.get('b')).toEqual(['a'])
    expect(adj.get('c')).toEqual(['a', 'b'])
    expect(adj.has('a')).toBe(false)
  })
})

describe('isReachable', () => {
  it('returns true for directly connected nodes', () => {
    const edges = [createEdge('a', 'b')]
    expect(isReachable('a', 'b', edges)).toBe(true)
  })

  it('returns true for indirectly connected nodes', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'c'),
      createEdge('c', 'd'),
    ]
    expect(isReachable('a', 'd', edges)).toBe(true)
  })

  it('returns false for unreachable nodes', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('c', 'd'),
    ]
    expect(isReachable('a', 'd', edges)).toBe(false)
  })

  it('returns true when source equals target', () => {
    expect(isReachable('a', 'a', [])).toBe(true)
  })

  it('returns false for reverse direction', () => {
    const edges = [createEdge('a', 'b')]
    expect(isReachable('b', 'a', edges)).toBe(false)
  })
})

describe('getReachableNodes', () => {
  it('returns all reachable nodes', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'c'),
      createEdge('a', 'd'),
    ]
    const reachable = getReachableNodes('a', edges)

    expect(reachable.has('a')).toBe(true)
    expect(reachable.has('b')).toBe(true)
    expect(reachable.has('c')).toBe(true)
    expect(reachable.has('d')).toBe(true)
  })

  it('does not include unreachable nodes', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('c', 'd'),
    ]
    const reachable = getReachableNodes('a', edges)

    expect(reachable.has('a')).toBe(true)
    expect(reachable.has('b')).toBe(true)
    expect(reachable.has('c')).toBe(false)
    expect(reachable.has('d')).toBe(false)
  })
})

describe('getNodesReachingTarget', () => {
  it('returns all nodes that can reach target', () => {
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'c'),
      createEdge('d', 'c'),
    ]
    const reaching = getNodesReachingTarget('c', edges)

    expect(reaching.has('c')).toBe(true)
    expect(reaching.has('b')).toBe(true)
    expect(reaching.has('a')).toBe(true)
    expect(reaching.has('d')).toBe(true)
  })
})

// =============================================================================
// Cycle Detection Tests
// =============================================================================

describe('hasCycle', () => {
  it('returns false for acyclic graph', () => {
    const nodes = [
      createNode('a', 'input'),
      createNode('b', 'filter'),
      createNode('c', 'output'),
    ]
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'c'),
    ]

    expect(hasCycle(nodes, edges)).toBe(false)
  })

  it('returns true for simple cycle', () => {
    const nodes = [
      createNode('a', 'input'),
      createNode('b', 'filter'),
    ]
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'a'),
    ]

    expect(hasCycle(nodes, edges)).toBe(true)
  })

  it('returns true for longer cycle', () => {
    const nodes = [
      createNode('a', 'input'),
      createNode('b', 'filter'),
      createNode('c', 'converter'),
      createNode('d', 'output'),
    ]
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'c'),
      createEdge('c', 'a'), // Cycle back
      createEdge('c', 'd'),
    ]

    expect(hasCycle(nodes, edges)).toBe(true)
  })

  it('returns false for diamond-shaped DAG', () => {
    const nodes = [
      createNode('a', 'input'),
      createNode('b', 'filter'),
      createNode('c', 'filter'),
      createNode('d', 'output'),
    ]
    const edges = [
      createEdge('a', 'b'),
      createEdge('a', 'c'),
      createEdge('b', 'd'),
      createEdge('c', 'd'),
    ]

    expect(hasCycle(nodes, edges)).toBe(false)
  })
})

describe('findCycle', () => {
  it('returns null for acyclic graph', () => {
    const nodes = [
      createNode('a', 'input'),
      createNode('b', 'output'),
    ]
    const edges = [createEdge('a', 'b')]

    expect(findCycle(nodes, edges)).toBe(null)
  })

  it('returns cycle path for cyclic graph', () => {
    const nodes = [
      createNode('a', 'input'),
      createNode('b', 'filter'),
    ]
    const edges = [
      createEdge('a', 'b'),
      createEdge('b', 'a'),
    ]

    const cycle = findCycle(nodes, edges)
    expect(cycle).not.toBe(null)
    expect(cycle!.length).toBeGreaterThanOrEqual(2)
  })
})

// =============================================================================
// Orphaned Node Detection Tests
// =============================================================================

describe('findOrphanedNodes', () => {
  it('returns empty array for valid pipeline', () => {
    const nodes = [
      createNode('input', 'input'),
      createNode('filter', 'filter'),
      createNode('output', 'output'),
    ]
    const edges = [
      createEdge('input', 'filter'),
      createEdge('filter', 'output'),
    ]

    const orphaned = findOrphanedNodes(nodes, edges, 'input', 'output')
    expect(orphaned).toEqual([])
  })

  it('detects node not reachable from consumer', () => {
    const nodes = [
      createNode('input', 'input'),
      createNode('filter', 'filter'),
      createNode('output', 'output'),
    ]
    const edges = [
      createEdge('input', 'output'),
      // filter is not connected
    ]

    const orphaned = findOrphanedNodes(nodes, edges, 'input', 'output')
    expect(orphaned).toContain('filter')
  })

  it('detects node that cannot reach producer', () => {
    const nodes = [
      createNode('input', 'input'),
      createNode('filter1', 'filter'),
      createNode('filter2', 'filter'),
      createNode('output', 'output'),
    ]
    const edges = [
      createEdge('input', 'filter1'),
      createEdge('input', 'filter2'),
      createEdge('filter1', 'output'),
      // filter2 cannot reach producer
    ]

    const orphaned = findOrphanedNodes(nodes, edges, 'input', 'output')
    expect(orphaned).toContain('filter2')
  })

  it('does not include consumer or producer as orphaned', () => {
    const nodes = [
      createNode('input', 'input'),
      createNode('output', 'output'),
    ]
    const edges: Edge[] = []

    const orphaned = findOrphanedNodes(nodes, edges, 'input', 'output')
    expect(orphaned).not.toContain('input')
    expect(orphaned).not.toContain('output')
  })
})

describe('getNodesOnPath', () => {
  it('returns all nodes on valid path', () => {
    const nodes = [
      createNode('input', 'input'),
      createNode('filter', 'filter'),
      createNode('output', 'output'),
    ]
    const edges = [
      createEdge('input', 'filter'),
      createEdge('filter', 'output'),
    ]

    const onPath = getNodesOnPath(nodes, edges, 'input', 'output')

    expect(onPath.has('input')).toBe(true)
    expect(onPath.has('filter')).toBe(true)
    expect(onPath.has('output')).toBe(true)
  })

  it('excludes orphaned nodes', () => {
    const nodes = [
      createNode('input', 'input'),
      createNode('filter', 'filter'),
      createNode('orphan', 'converter'),
      createNode('output', 'output'),
    ]
    const edges = [
      createEdge('input', 'filter'),
      createEdge('filter', 'output'),
    ]

    const onPath = getNodesOnPath(nodes, edges, 'input', 'output')

    expect(onPath.has('input')).toBe(true)
    expect(onPath.has('filter')).toBe(true)
    expect(onPath.has('output')).toBe(true)
    expect(onPath.has('orphan')).toBe(false)
  })
})

// =============================================================================
// Main Validation Function Tests
// =============================================================================

describe('validatePipelineConnections', () => {
  describe('Valid Pipelines', () => {
    it('validates simple consumer -> producer pipeline', () => {
      const nodes = [
        createNode('input', 'input', 'HTTP Consumer'),
        createNode('output', 'output', 'File Producer'),
      ]
      const edges = [createEdge('input', 'output')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(true)
      expect(result.errors).toHaveLength(0)
    })

    it('accepts a direct source, which has no settings, as the input', () => {
      // "Published into VRSky": an outside publisher writes into the pipeline
      // itself, so the node carries only its type.
      const input = createNode('input', 'input', 'Published into VRSky')
      input.data.config = { type: 'direct' }
      const output = createNode('output', 'output', 'HTTP Producer')
      output.data.config = { type: 'http', http: { url: 'https://example.test/intake' } }
      const filter = createNode('filter', 'filter')
      const edges = [createEdge('input', 'filter'), createEdge('filter', 'output')]

      const result = validatePipelineConnections([input, filter, output], edges)

      expect(result.valid).toBe(true)
      expect(result.errors).toHaveLength(0)
    })

    it('validates consumer -> filter -> producer pipeline', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter', 'filter'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('input', 'filter'),
        createEdge('filter', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(true)
      expect(result.errors).toHaveLength(0)
    })

    it('validates consumer -> filter -> converter -> producer pipeline', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter', 'filter'),
        createNode('converter', 'converter'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('input', 'filter'),
        createEdge('filter', 'converter'),
        createEdge('converter', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(true)
      expect(result.errors).toHaveLength(0)
    })

    it('validates diamond-shaped pipeline', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter1', 'filter'),
        createNode('filter2', 'filter'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('input', 'filter1'),
        createEdge('input', 'filter2'),
        createEdge('filter1', 'output'),
        createEdge('filter2', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(true)
      expect(result.errors).toHaveLength(0)
    })
  })

  describe('Input Validation', () => {
    it('fails when no consumer', () => {
      const nodes = [
        createNode('filter', 'filter'),
        createNode('output', 'output'),
      ]
      const edges = [createEdge('filter', 'output')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors).toContain('Pipeline must have at least 1 Input')
    })

    // Until #973 this said a second input was fine. Production never started
    // such a pipeline.
    it('refuses multiple consumers', () => {
      const nodes = [
        createNode('consumer1', 'input'),
        createNode('consumer2', 'input'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('consumer1', 'output'),
        createEdge('consumer2', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
    })
  })

  describe('Output Validation', () => {
    it('fails when no producer', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter', 'filter'),
      ]
      const edges = [createEdge('input', 'filter')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors).toContain('Pipeline must have at least 1 Output')
    })

    it('allows multiple producers', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('producer1', 'output'),
        createNode('producer2', 'output'),
      ]
      const edges = [
        createEdge('input', 'producer1'),
        createEdge('input', 'producer2'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(true)
    })
  })

  describe('Edge Validation', () => {
    it('fails when edge references invalid source node', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('output', 'output'),
      ]
      const edges = [createEdge('unknown', 'output')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('invalid source node'))).toBe(true)
    })

    it('fails when edge references invalid target node', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('output', 'output'),
      ]
      const edges = [createEdge('input', 'unknown')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('invalid target node'))).toBe(true)
    })
  })

  describe('Connectivity Validation', () => {
    it('fails when consumer is isolated (no outgoing edges)', () => {
      const nodes = [
        createNode('input', 'input', 'HTTP Consumer'),
        createNode('output', 'output'),
      ]
      const edges: Edge[] = []

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('not connected to any other nodes'))).toBe(true)
    })

    it('fails when producer has no incoming edges', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter', 'filter'),
        createNode('output', 'output', 'File Producer'),
      ]
      const edges = [createEdge('input', 'filter')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('has no incoming connections'))).toBe(true)
    })

    it('fails when producer is not reachable from consumer', () => {
      // Case where consumer and producer both have connections but no path exists
      const nodes = [
        createNode('input', 'input', 'HTTP Consumer'),
        createNode('filter1', 'filter'),
        createNode('filter2', 'filter'),
        createNode('output', 'output', 'File Producer'),
      ]
      const edges = [
        createEdge('input', 'filter1'),
        createEdge('filter2', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('not reachable from any Input') || e.includes('Orphaned'))).toBe(true)
    })
  })

  describe('Cycle Detection', () => {
    it('fails when graph has a simple cycle', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter', 'filter'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('input', 'filter'),
        createEdge('filter', 'input'), // Cycle
        createEdge('filter', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('Cycle detected'))).toBe(true)
    })

    it('fails when graph has a longer cycle', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter1', 'filter'),
        createNode('filter2', 'filter'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('input', 'filter1'),
        createEdge('filter1', 'filter2'),
        createEdge('filter2', 'filter1'), // Cycle
        createEdge('filter2', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('Cycle detected'))).toBe(true)
    })
  })

  describe('Orphaned Node Detection', () => {
    it('fails when node is not connected to main flow', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter', 'filter', 'Orphan Filter'),
        createNode('output', 'output'),
      ]
      const edges = [createEdge('input', 'output')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('Orphaned node'))).toBe(true)
      expect(result.errors.some((e) => e.includes('Orphan Filter'))).toBe(true)
    })

    it('fails with multiple orphaned nodes', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter1', 'filter', 'Filter 1'),
        createNode('filter2', 'filter', 'Filter 2'),
        createNode('output', 'output'),
      ]
      const edges = [createEdge('input', 'output')]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('Orphaned node'))).toBe(true)
    })

    it('detects node reachable from consumer but not to producer', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('filter1', 'filter', 'Dead End Filter'),
        createNode('filter2', 'filter'),
        createNode('output', 'output'),
      ]
      const edges = [
        createEdge('input', 'filter1'),
        createEdge('input', 'filter2'),
        createEdge('filter2', 'output'),
        // filter1 goes nowhere
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      expect(result.errors.some((e) => e.includes('Dead End Filter'))).toBe(true)
    })
  })

  describe('Edge Cases', () => {
    it('handles empty nodes array', () => {
      const result = validatePipelineConnections([], [])

      expect(result.valid).toBe(false)
      expect(result.errors).toContain('Pipeline has no nodes')
    })

    it('handles null/undefined nodes', () => {
      // TypeScript would catch this but test runtime behavior
      const result = validatePipelineConnections(null as unknown as Node[], [])

      expect(result.valid).toBe(false)
    })

    it('validates with empty edges array (consumer and producer only)', () => {
      const nodes = [
        createNode('input', 'input'),
        createNode('output', 'output'),
      ]
      const edges: Edge[] = []

      const result = validatePipelineConnections(nodes, edges)

      expect(result.valid).toBe(false)
      // Should fail because consumer is not connected
      expect(result.errors.some((e) => e.includes('not connected'))).toBe(true)
    })
  })

  describe('Error Message Quality', () => {
    it('includes node labels in error messages', () => {
      const nodes = [
        createNode('input', 'input', 'My HTTP Consumer'),
        createNode('output', 'output', 'My File Producer'),
      ]
      const edges: Edge[] = []

      const result = validatePipelineConnections(nodes, edges)

      expect(result.errors.some((e) => e.includes('My HTTP Consumer'))).toBe(true)
    })

    it('provides clear error for cycle detection', () => {
      const nodes = [
        createNode('input', 'input', 'Start'),
        createNode('filter', 'filter', 'Middle'),
        createNode('output', 'output', 'End'),
      ]
      const edges = [
        createEdge('input', 'filter'),
        createEdge('filter', 'input'),
        createEdge('filter', 'output'),
      ]

      const result = validatePipelineConnections(nodes, edges)

      expect(result.errors.some((e) => e.includes('Cycle detected'))).toBe(true)
      expect(result.errors.some((e) => e.includes('->'))).toBe(true)
    })
  })
})

// =============================================================================
// One output per vendor kind (#945)
// =============================================================================

describe('validatePipelineConnections: one output per vendor kind', () => {
  // input -> each output, every output configured as the given kind.
  function fanOut(kinds: string[]) {
    const input = createNode('in', 'input', 'Webhook')
    input.data.config = { type: 'http' }
    const outputs = kinds.map((kind, i) => {
      const out = createNode(`o${i + 1}`, 'output', `Out ${i + 1}`)
      out.data.config = { type: kind, [kind]: {} }
      return out
    })
    return validatePipelineConnections(
      [input, ...outputs],
      outputs.map((o) => createEdge('in', o.id))
    )
  }

  it.each([
    { kinds: ['sitoo'], refused: [] },
    { kinds: ['http', 'http'], refused: [] },
    { kinds: ['sitoo', 'http'], refused: [] },
    { kinds: ['sitoo', 'visma'], refused: [] },
    // A key every object inherits is not a vendor kind.
    { kinds: ['toString', 'toString'], refused: [] },
    { kinds: ['sitoo', 'sitoo'], refused: ['one Sitoo output, this one has 2 (Out 1, Out 2)'] },
    {
      kinds: ['sap_s4hana', 'brightpearl', 'sap_s4hana', 'brightpearl', 'sap_s4hana'],
      refused: ['one SAP S/4HANA output, this one has 3 (Out 1, Out 3, Out 5)', 'one Brightpearl output, this one has 2 (Out 2, Out 4)'],
    },
  ])('$kinds', ({ kinds, refused }) => {
    const result = fanOut(kinds)
    const got = result.errors.filter((e) => e.includes('A pipeline can have one'))
    expect(got).toHaveLength(refused.length)
    for (const r of refused) expect(got.some((e) => e.includes(r))).toBe(true)
    expect(result.valid).toBe(refused.length === 0)
  })

  it('refuses two outputs of every one-node kind, by its own name', () => {
    for (const [kind, label] of Object.entries(ONE_NODE_OUTPUTS)) {
      const result = fanOut([kind, kind])
      expect(result.valid).toBe(false)
      expect(result.errors).toContain(
        `A pipeline can have one ${label} output, this one has 2 (Out 1, Out 2). Keep one and give the others a pipeline each`
      )
    }
  })

  it('lists the same kinds as the server (src/pkg/onenode)', () => {
    expect(Object.keys(ONE_NODE_OUTPUTS).sort()).toEqual(
      ['brightpearl', 'business_central', 'front_systems', 'sap_s4hana', 'sitoo', 'visma']
    )
  })
})

// =============================================================================
// A vendor output is fed through one branch (#967)
// =============================================================================

describe('validatePipelineConnections: a vendor output is fed through one branch', () => {
  // nodes: id -> [type, output kind]; edges: "source>target".
  function build(spec: Record<string, ['input' | 'filter' | 'converter' | 'output', string?]>, edgeSpec: string[]) {
    const nodes = Object.entries(spec).map(([id, [type, kind]]) => {
      const n = createNode(id, type, id.toUpperCase())
      n.data.config = kind ? { type: kind, [kind]: {} } : { type: 'http' }
      return n
    })
    const edges = edgeSpec.map((e) => {
      const [s, t] = e.split('>')
      return createEdge(s, t)
    })
    return { nodes, edges }
  }
  const branchErrors = (r: { errors: string[] }) => r.errors.filter((e) => e.includes('fed through one branch'))

  it.each([
    { name: 'source straight in', spec: { in: ['input'], p1: ['output', 'visma'] }, edges: ['in>p1'], refused: [] },
    {
      name: 'converter in front',
      spec: { in: ['input'], cv: ['converter'], p1: ['output', 'visma'] },
      edges: ['in>cv', 'cv>p1'],
      refused: [],
    },
    {
      name: 'two filters into an http output',
      spec: { in: ['input'], f1: ['filter'], f2: ['filter'], h1: ['output', 'http'] },
      edges: ['in>f1', 'in>f2', 'f1>h1', 'f2>h1'],
      refused: [],
    },
    {
      name: 'two filters into the vendor output',
      spec: { in: ['input'], f1: ['filter'], f2: ['filter'], p1: ['output', 'visma'] },
      edges: ['in>f1', 'in>f2', 'f1>p1', 'f2>p1'],
      refused: ['The Visma output P1 can be fed through one branch', 'P1 takes from F1, F2'],
    },
    {
      name: 'the input and a converter into the vendor output',
      spec: { in: ['input'], cv: ['converter'], p1: ['output', 'business_central'] },
      edges: ['in>p1', 'in>cv', 'cv>p1'],
      refused: ['The Business Central output P1', 'P1 takes from IN, CV'],
    },
    {
      name: 'two filters into the converter in front',
      spec: { in: ['input'], f1: ['filter'], f2: ['filter'], cv: ['converter'], p1: ['output', 'sap_s4hana'] },
      edges: ['in>f1', 'in>f2', 'f1>cv', 'f2>cv', 'cv>p1'],
      refused: ['The SAP S/4HANA output P1', 'CV takes from F1, F2'],
    },
  ] as const)('$name', ({ spec, edges, refused }) => {
    const { nodes, edges: es } = build(spec as never, [...edges])
    const result = validatePipelineConnections(nodes, es)
    const got = branchErrors(result)
    expect(got).toHaveLength(refused.length === 0 ? 0 : 1)
    for (const r of refused) expect(got[0]).toContain(r)
    expect(result.valid).toBe(refused.length === 0)
  })

  it('refuses fan-in into every one-node kind, by its own name', () => {
    for (const [kind, label] of Object.entries(ONE_NODE_OUTPUTS)) {
      const { nodes, edges } = build(
        { in: ['input'], f1: ['filter'], f2: ['filter'], p1: ['output', kind] },
        ['in>f1', 'in>f2', 'f1>p1', 'f2>p1']
      )
      const got = branchErrors(validatePipelineConnections(nodes, edges))
      expect(got).toHaveLength(1)
      expect(got[0]).toContain(`The ${label} output P1`)
    }
  })
})

// =============================================================================
// A pipeline has one input (#973)
// =============================================================================

describe('validatePipelineConnections: a pipeline has one input', () => {
  const input = (id: string, label: string) => createNode(id, 'input', label)
  const out = (id: string) => createNode(id, 'output', id.toUpperCase())
  const conv = createNode('cv', 'converter', 'CV')
  const two =
    "The pipeline has 2 inputs ('Orders', 'Stock'); it can have one. Keep one and give each of the others a pipeline of its own"
  const a = input('a', 'Orders')
  const b = input('b', 'Stock')

  it.each([
    { name: 'one input', nodes: [a, out('p1')], edges: ['a>p1'], want: [] },
    { name: 'one input, two outputs', nodes: [a, out('p1'), out('p2')], edges: ['a>p1', 'a>p2'], want: [] },
    { name: 'an output each', nodes: [a, b, out('p1'), out('p2')], edges: ['a>p1', 'b>p2'], want: [two] },
    { name: 'both into one output', nodes: [a, b, out('p1')], edges: ['a>p1', 'b>p1'], want: [two] },
    { name: 'both into one converter', nodes: [a, b, conv, out('p1')], edges: ['a>cv', 'b>cv', 'cv>p1'], want: [two] },
    // One reason, not "connect it" as well.
    { name: 'the second input is not connected', nodes: [a, b, out('p1')], edges: ['a>p1'], want: [two] },
    {
      name: 'a node that is not an input is still reported when it leads nowhere',
      nodes: [a, b, conv, out('p1')],
      edges: ['a>p1', 'b>cv'],
      want: [two, 'Orphaned node(s) not connected to data flow: CV'],
    },
    {
      name: 'three inputs',
      nodes: [a, b, input('c', 'Prices'), out('p1')],
      edges: ['a>p1', 'b>p1', 'c>p1'],
      want: [
        "The pipeline has 3 inputs ('Orders', 'Stock', 'Prices'); it can have one. Keep one and give each of the others a pipeline of its own",
      ],
    },
    // A lone input still hears that it isn't connected.
    {
      name: 'one input, not connected',
      nodes: [a, out('p1')],
      edges: [],
      want: [
        "Input 'Orders' is not connected to any other nodes",
        "Output 'P1' has no incoming connections",
        'Orphaned node(s) not connected to data flow: Orders, P1',
      ],
    },
  ])('$name', ({ nodes, edges, want }) => {
    const result = validatePipelineConnections(
      nodes,
      edges.map((e) => {
        const [s, t] = e.split('>')
        return createEdge(s, t)
      })
    )
    expect(result.errors).toEqual(want)
    expect(result.valid).toBe(want.length === 0)
  })

  it('two inputs straight into a vendor output are refused for the inputs, not as a merge', () => {
    const visma = out('p1')
    visma.data.config = { type: 'visma', visma: {} }
    const result = validatePipelineConnections([a, b, visma], [createEdge('a', 'p1'), createEdge('b', 'p1')])
    expect(result.errors).toEqual([two])
  })
})

describe('findMerges', () => {
  const n = (id: string, type: 'input' | 'filter' | 'converter' | 'output') => createNode(id, type)
  const nodes = [n('in', 'input'), n('in2', 'input'), n('a', 'filter'), n('b', 'filter'), n('c', 'converter'), n('p', 'output')]

  it.each([
    { edges: ['in>p'], want: [] },
    { edges: ['in>p', 'in2>p'], want: [] },
    { edges: ['in>a', 'in>b', 'a>p', 'b>p'], want: ['p'] },
    { edges: ['in>a', 'in>b', 'a>c', 'b>c', 'c>p', 'in>p'], want: ['p', 'c'] },
    { edges: ['in>a', 'a>p', 'a>p'], want: [] },
    // A merge on another path is not this node's.
    { edges: ['in>p', 'in>a', 'in>b', 'a>c', 'b>c'], want: [] },
    // A cycle ends.
    { edges: ['in>a', 'b>a', 'a>b', 'a>p'], want: ['a'] },
  ])('$edges', ({ edges, want }) => {
    const es = edges.map((e) => {
      const [s, t] = e.split('>')
      return createEdge(s, t)
    })
    expect(findMerges('p', nodes, es)).toEqual(want)
  })
})

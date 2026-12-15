/**
 * Why the API refused a save or a start (#964).
 *
 * A refused save answers 400 DAGValidationError "pipeline validation failed",
 * a refused start 400 NodeConfigError "pipeline is not fully configured". The
 * reasons are in the response's `details.errors`, one string per problem and
 * most of them prefixed with a node id ("node input-17…: no type selected").
 * Showing only the top-level message leaves the user guessing what to fix.
 *
 * apiClient wraps the response body into VRSkyAPIError.details, so the
 * response's own `details` lands at error.details.details. The other places
 * the list can sit (a raw axios error, an error built by hand) are read too.
 * Everything is treated as untrusted: only strings come out, and callers
 * render them as text.
 */

import { getErrorMessage } from './errors'

/** Most reasons shown at once; the rest are counted. */
export const MAX_REASONS = 5
const MAX_REASON_LENGTH = 300

/** What refusalMessage puts between the message and the first reason. */
const LIST_START = ':\n• '

/** True when a message was built by refusalMessage and carries reasons. */
export function carriesReasons(message: string): boolean {
  return message.includes(LIST_START)
}

/** Node id -> the name the user sees on the canvas. */
export type NodeNames = Record<string, string> | ReadonlyMap<string, string>

function asRecord(v: unknown): Record<string, unknown> | undefined {
  return typeof v === 'object' && v !== null ? (v as Record<string, unknown>) : undefined
}

function rawErrors(err: unknown): unknown[] {
  const e = asRecord(err)
  const candidates = [
    asRecord(asRecord(e?.details)?.details)?.errors, // VRSkyAPIError wrapping the body
    asRecord(e?.details)?.errors, // the body's details, passed directly
    asRecord(asRecord(asRecord(e?.response)?.data)?.details)?.errors, // raw axios error
  ]
  for (const c of candidates) if (Array.isArray(c)) return c
  return []
}

function reasonText(item: unknown): string {
  if (typeof item === 'string') return item
  const o = asRecord(item)
  if (!o) return ''
  for (const key of ['message', 'reason', 'error']) {
    if (typeof o[key] === 'string') return o[key] as string
  }
  return ''
}

function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

/**
 * Swaps node ids for the nodes' names, in one pass, so a name that happens to
 * equal another node's id is never replaced again. Only an id the server
 * writes as a node reference is touched, so an id such as `file` is left
 * alone in ordinary text. The forms, from src/pkg/managementapi and
 * src/pkg/onenode:
 *   node X: ...            node X (kind): ...        'X'
 *   orphaned nodes [a b c]: ...
 *   ... destination nodes (a, b); ...
 *   ... destination node X is fed through more than one branch
 *       (m takes from f1, f2; n takes from f3); ...
 * Unknown ids stay as they are.
 */
function nameNodes(reason: string, names: NodeNames | undefined): string {
  if (!names) return reason
  const entries = names instanceof Map ? [...names.entries()] : Object.entries(names)
  const byId = new Map<string, string>()
  for (const [id, name] of entries) if (id && name && name !== id) byId.set(id, name)
  if (byId.size === 0) return reason
  // Longest id first, so an id that starts another is not cut short.
  const alt = [...byId.keys()].sort((x, y) => y.length - x.length).map(escapeRegExp).join('|')
  const sw = (id: string) => byId.get(id) ?? id
  const list = (text: string, sep: string) => text.split(sep).map(sw).join(sep)
  const re = new RegExp(
    [
      `(?<a>node )(?<ai>${alt})(?=:| \\()`,
      `(?<q>')(?<qi>${alt})(?=')`,
      `(?<o>orphaned nodes \\[)(?<ol>[^\\]]*)(?=\\]:)`,
      `(?<d>destination nodes \\()(?<dl>[^)]*)(?=\\);)`,
      `(?<e>destination node )(?<ei>${alt})(?= is fed through more than one branch)`,
      `(?<f> is fed through more than one branch \\()(?<fl>[^)]*)(?=\\);)`,
    ].join('|'),
    'g',
  )
  return reason.replace(re, (...args) => {
    const g = args[args.length - 1] as Record<string, string | undefined>
    if (g.a !== undefined) return g.a + sw(g.ai as string)
    if (g.q !== undefined) return g.q + sw(g.qi as string)
    if (g.o !== undefined) return g.o + list(g.ol as string, ' ')
    if (g.d !== undefined) return g.d + list(g.dl as string, ', ')
    if (g.e !== undefined) return g.e + sw(g.ei as string)
    // "m takes from f1, f2" parts, joined by "; "
    const parts = (g.fl as string).split('; ').map((part) => {
      const i = part.indexOf(' takes from ')
      if (i < 0) return part
      return `${sw(part.slice(0, i))} takes from ${list(part.slice(i + ' takes from '.length), ', ')}`
    })
    return (g.f as string) + parts.join('; ')
  })
}

/** Every reason the API gave, cleaned up, with node ids named when names is given. */
export function refusalReasons(err: unknown, names?: NodeNames): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const item of rawErrors(err)) {
    const raw = reasonText(item).replace(/\s+/g, ' ').trim()
    // Dedupe the server's own text, before naming, so two different nodes
    // that share a name never merge into one reason.
    if (!raw || seen.has(raw)) continue
    seen.add(raw)
    let text = nameNodes(raw, names)
    if (text.length > MAX_REASON_LENGTH) text = `${text.slice(0, MAX_REASON_LENGTH)}…`
    out.push(text)
  }
  return out
}

/**
 * The API's message followed by its reasons, one per line (the toast keeps
 * line breaks). With no reasons this is exactly getErrorMessage(err), so an
 * error without details reads as it did before.
 */
export function refusalMessage(err: unknown, names?: NodeNames): string {
  const base = getErrorMessage(err)
  const reasons = refusalReasons(err, names)
  if (reasons.length === 0) return base
  const shown = reasons.slice(0, MAX_REASONS).map((r) => `• ${r}`)
  if (reasons.length > MAX_REASONS) shown.push(`…and ${reasons.length - MAX_REASONS} more`)
  return `${base}:\n${shown.join('\n')}`
}

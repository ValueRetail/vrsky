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

/** Swaps node ids in a reason for the nodes' names. Unknown ids stay as they are. */
function nameNodes(reason: string, names: NodeNames | undefined): string {
  if (!names) return reason
  const entries = names instanceof Map ? [...names.entries()] : Object.entries(names)
  // Longest id first, so an id that starts another is not cut short.
  entries.sort((a, b) => b[0].length - a[0].length)
  let out = reason
  for (const [id, name] of entries) {
    if (!id || !name || name === id) continue
    out = out.replace(new RegExp(`(?<![\\w.-])${escapeRegExp(id)}(?![\\w-])`, 'g'), () => name)
  }
  return out
}

/** Every reason the API gave, cleaned up, with node ids named when names is given. */
export function refusalReasons(err: unknown, names?: NodeNames): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const item of rawErrors(err)) {
    let text = reasonText(item).replace(/\s+/g, ' ').trim()
    if (!text) continue
    text = nameNodes(text, names)
    if (text.length > MAX_REASON_LENGTH) text = `${text.slice(0, MAX_REASON_LENGTH)}…`
    if (seen.has(text)) continue
    seen.add(text)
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

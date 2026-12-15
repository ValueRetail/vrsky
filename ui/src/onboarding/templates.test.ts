/**
 * Invariants for the onboarding template catalog.
 *
 * The wizard is the path a non-developer takes to their first pipeline, and
 * every failure below is silent — the wizard renders, the user fills the form,
 * deploy returns 200, and the resulting pipeline is wrong. None of it would
 * throw where anyone is looking.
 */

import { describe, it, expect } from 'vitest'
import { SECRET_FIELDS } from '../utils/secrets'
import { connectorKeysFor, CONVERTER_MAPPING_TYPES } from '../types/nodeConfig'
import { TEMPLATES, type PipelineTemplate, type TemplateField } from './templates'
import sitooToBusinessCentral from './testdata/sitoo-to-business-central.json'
import businessCentralToSitoo from './testdata/business-central-to-sitoo.json'
import bifrostSalesConverter from './testdata/bifrost-sales-to-retailhero.json'
import bifrostSalesFilter from './testdata/bifrost-sales-filter.json'
import bifrostDayCloseConverter from './testdata/bifrost-day-close-to-retailhero.json'
import bifrostDayCloseFilter from './testdata/bifrost-day-close-filter.json'
import retailheroToBifrost from './testdata/retailhero-to-bifrost.json'

// Walks a dot-path without creating anything, mirroring the wizard's readObj.
function at(root: Record<string, unknown>, path: string): unknown {
  if (!path) return root
  let cur: unknown = root
  for (const part of path.split('.')) {
    if (!cur || typeof cur !== 'object') return undefined
    cur = (cur as Record<string, unknown>)[part]
  }
  return cur
}

const each = (fn: (t: PipelineTemplate) => void) =>
  TEMPLATES.forEach((t) => it(t.id, () => fn(t)))

// Every place a field's value is written: the field itself, then its copies
// (#880), which carry the field's key. The checks below hold a copy to the
// same rules as the field, since the wizard writes both.
type Placement = { f: TemplateField; nodeId: string; objectPath: string; key: string; suffix?: string }
const placements = (t: PipelineTemplate): Placement[] =>
  t.fields.flatMap((f) => [
    { f, nodeId: f.nodeId, objectPath: f.objectPath, key: f.key },
    ...(f.copies ?? []).map((c) => ({ f, nodeId: c.nodeId, objectPath: c.objectPath, key: f.key, suffix: c.suffix })),
  ])

describe('the catalog is not empty', () => {
  it('ships templates, and each has a unique id', () => {
    expect(TEMPLATES.length).toBeGreaterThan(0)
    const ids = TEMPLATES.map((t) => t.id)
    expect(new Set(ids).size).toBe(ids.length)
  })
})

describe('every field points at a node that exists', () => {
  // A field whose nodeId is a typo writes into `configs[undefined]`. The input
  // renders, accepts what the user types, and the value goes nowhere — so the
  // pipeline deploys with an empty URL or no credential at all.
  each((t) => {
    const nodeIds = new Set(t.nodes.map((n) => n.id))
    for (const p of placements(t)) {
      expect(nodeIds, `field ${p.key} targets unknown node ${p.nodeId}`).toContain(p.nodeId)
    }
  })
})

describe('every edge connects nodes that exist', () => {
  each((t) => {
    const nodeIds = new Set(t.nodes.map((n) => n.id))
    for (const e of t.edges) {
      expect(nodeIds, `edge source ${e.source} is not a node`).toContain(e.source)
      expect(nodeIds, `edge target ${e.target} is not a node`).toContain(e.target)
    }
  })
})

describe('every template is a deployable pipeline', () => {
  // The backend rejects a connection without exactly this shape, but the user
  // only finds out at the end, after filling in credentials.
  each((t) => {
    // One source: the start refuses a second (#973).
    expect(t.nodes.filter((n) => n.type === 'consumer')).toHaveLength(1)
    expect(t.nodes.filter((n) => n.type === 'producer').length).toBeGreaterThanOrEqual(1)
    expect(t.edges.length).toBeGreaterThanOrEqual(1)
    for (const n of t.nodes) {
      // Sources and destinations name their connector; a converter is the
      // data-converter (or data-filter) by its node type and keeps its
      // settings flat.
      if (n.type === 'converter' || n.type === 'filter') continue
      expect(typeof n.config.type, `node ${n.id} has no connector type`).toBe('string')
    }
  })
})

describe('secret fields are actually encrypted at deploy', () => {
  // THE IMPORTANT ONE. materializeSecrets only mints a tenant secret for keys
  // in SECRET_FIELDS. A field marked `secret: true` whose key is not in that
  // set renders as a masked input — so it looks handled — and is then persisted
  // as PLAINTEXT in the connection config. The mask is the whole lie.
  each((t) => {
    for (const f of t.fields.filter((f) => f.secret)) {
      expect(
        SECRET_FIELDS.has(f.key),
        `${t.id}: field "${f.key}" is marked secret but is not in SECRET_FIELDS, so ` +
          `materializeSecrets will not encrypt it and it will be stored in plaintext`
      ).toBe(true)
    }
  })
})

describe('no template ships a hardcoded credential', () => {
  // A non-secret field may absolutely be pre-filled — "/data/output" and a 60s
  // poll interval are sensible defaults the user can override, and the wizard
  // treats them as already satisfied. A SECRET field is the opposite: a value
  // baked into the catalog is a credential committed to the repo, and every
  // tenant using that template would share it.
  each((t) => {
    for (const p of placements(t).filter((p) => p.f.secret)) {
      const obj = at(t.nodes.find((n) => n.id === p.nodeId)!.config as Record<string, unknown>, p.objectPath)
      const pre = obj && typeof obj === 'object' ? (obj as Record<string, unknown>)[p.key] : undefined
      expect(
        pre === undefined || pre === '',
        `${t.id}: secret field "${p.key}" ships with the value ${JSON.stringify(pre)} baked in on node ${p.nodeId}`
      ).toBe(true)
    }
  })
})

describe('webhook templates can demonstrate themselves', () => {
  // The "Send a sample event" button POSTs samplePayload. Without one the done
  // screen offers a button that proves nothing.
  each((t) => {
    if (!t.webhookSource) return
    expect(t.samplePayload, `${t.id} is a webhook template with no samplePayload`).toBeDefined()
  })
})

describe('direct-source templates tell the publisher where to write', () => {
  // A direct source has no settings and no URL: nothing arrives until the
  // outside publisher is pointed at this connection. A template with such a
  // source and no directSource text would deploy a pipeline that waits for
  // ever, and the done screen would never show the connection id.
  each((t) => {
    const src = t.nodes.find((n) => n.type === 'consumer')!
    const isDirect = src.config.type === 'direct'
    expect(Boolean(t.directSource), `${t.id}: a direct source and directSource must come together`).toBe(isDirect)
    if (!isDirect) return
    expect(t.directSource!.publisherSetup.trim(), `${t.id}: directSource.publisherSetup is empty`).not.toBe('')
    expect(placements(t).filter((p) => p.nodeId === src.id), `${t.id}: a direct source has nothing to fill in`).toEqual([])
  })
})

describe('gallery cards are presentable', () => {
  each((t) => {
    for (const k of ['name', 'summary', 'icon', 'sourceLabel', 'destLabel'] as const) {
      expect(typeof t[k], `${t.id}.${k}`).toBe('string')
      expect((t[k] as string).trim(), `${t.id}.${k} is empty`).not.toBe('')
    }
    for (const f of t.fields) {
      expect(f.label.trim(), `${t.id}: a field has no label`).not.toBe('')
      expect(f.help.trim(), `${t.id}: field "${f.key}" has no help text`).not.toBe('')
    }
  })
})

// --- What the connectors actually read (plans/template-fields.md) ----------
// The checks above are about the catalog's shape. These are about whether a
// deployed template does anything: on 2026-10-22 "API poll → File" wrote
// api.url / api.interval (the consumer reads base_url / endpoints /
// poll_interval_seconds) and "CSV → Database" wrote database.connection_string
// (the producer reads host/port/user/…), so one polled nothing and the other
// was refused at start. Each check names the key so the fix is obvious.

// The settings object a node's keys live in: config[block], or the config
// itself for a converter.
function settings(n: PipelineTemplate['nodes'][number], block: string): Record<string, unknown> {
  if (!block) return n.config
  const b = n.config[block]
  return b && typeof b === 'object' ? (b as Record<string, unknown>) : {}
}

describe('every node uses a connector whose keys are known', () => {
  each((t) => {
    for (const n of t.nodes) {
      expect(
        connectorKeysFor(n.type, n.config),
        `${t.id}: node ${n.id} (${n.type}/${String(n.config.type)}) is not in CONNECTOR_KEYS; add it there first`
      ).toBeDefined()
    }
  })
})

describe('no template writes a key its connector ignores', () => {
  each((t) => {
    for (const n of t.nodes) {
      const ck = connectorKeysFor(n.type, n.config)
      if (!ck) continue
      if (ck.block) {
        for (const k of Object.keys(n.config)) {
          expect(['type', ck.block], `${t.id}: node ${n.id} has a stray top-level key "${k}"`).toContain(k)
        }
      }
      for (const k of Object.keys(settings(n, ck.block))) {
        expect(ck.keys, `${t.id}: node ${n.id} sets "${k}", which ${n.type}/${String(n.config.type ?? n.type)} never reads`).toContain(k)
      }
    }
  })
})

describe('every key the connector needs is there or asked for', () => {
  each((t) => {
    for (const n of t.nodes) {
      const ck = connectorKeysFor(n.type, n.config)
      if (!ck) continue
      const s = settings(n, ck.block)
      for (const k of ck.required) {
        const asked = placements(t).some((p) => p.nodeId === n.id && p.key === k && p.objectPath === ck.block)
        const pre = s[k]
        const present = Array.isArray(pre) ? pre.length > 0 : pre !== undefined && pre !== ''
        expect(present || asked, `${t.id}: node ${n.id} needs "${k}", which is neither pre-filled nor a wizard field`).toBe(true)
      }
    }
  })
})

describe('numbers stay numbers', () => {
  // The Go structs read these as ints; a string fails to unmarshal.
  each((t) => {
    for (const n of t.nodes) {
      const ck = connectorKeysFor(n.type, n.config)
      if (!ck) continue
      const s = settings(n, ck.block)
      for (const k of ck.numeric) {
        if (s[k] !== undefined) {
          expect(typeof s[k], `${t.id}: node ${n.id} pre-fills "${k}" as ${typeof s[k]}`).toBe('number')
        }
      }
      for (const p of placements(t).filter((p) => p.nodeId === n.id)) {
        expect(
          Boolean(p.f.numeric),
          `${t.id}: wizard field "${p.key}" must be ${ck.numeric.includes(p.key) ? '' : 'not '}marked numeric`
        ).toBe(ck.numeric.includes(p.key))
      }
    }
  })
})

describe('every wizard field lands on a key the connector reads', () => {
  each((t) => {
    for (const f of placements(t)) {
      const n = t.nodes.find((n) => n.id === f.nodeId)
      if (!n) continue // reported by "every field points at a node that exists"
      const ck = connectorKeysFor(n.type, n.config)
      if (!ck) continue
      // Path segments below the settings block: api.endpoints.0 → [endpoints, 0]
      // for an api source; mappings.0 → [mappings, 0] for a converter, whose
      // settings are the config root.
      const segs = f.objectPath ? f.objectPath.split('.') : []
      if (ck.block) {
        expect(segs[0], `${t.id}: field "${f.key}" writes into "${f.objectPath}", outside the ${ck.block} settings`).toBe(ck.block)
        segs.shift()
      }
      if (segs.length === 0) {
        expect(ck.keys, `${t.id}: field "${f.key}" is a key the connector never reads`).toContain(f.key)
      } else {
        // A nested path must start at a key the connector reads.
        expect(ck.keys, `${t.id}: field "${f.key}" is nested under an unknown key`).toContain(segs[0])
      }
    }
  })
})

// --- Converter mappings (#435) ----------------------------------------------
// The retail templates carry a field mapping. The converter skips a mapping
// type it does not know without a word, and a wizard value written anywhere
// but a static mapping's value is ignored; both deploy a pipeline that drops a
// field the target needs.

type Mapping = { type?: string; value?: unknown; mappings?: Mapping[] }

function allMappings(ms: Mapping[] | undefined): Mapping[] {
  return (ms ?? []).flatMap((m) => [m, ...allMappings(m.mappings)])
}

describe('converter mappings use types the converter implements', () => {
  each((t) => {
    for (const n of t.nodes.filter((n) => n.type === 'converter')) {
      for (const m of allMappings(n.config.mappings as Mapping[] | undefined)) {
        expect(CONVERTER_MAPPING_TYPES, `${t.id}: node ${n.id} uses mapping type "${m.type}"`).toContain(m.type)
        if (m.type === 'each') {
          expect(m.mappings?.length, `${t.id}: an "each" mapping in node ${n.id} has no nested mappings`).toBeGreaterThan(0)
        }
      }
    }
  })
})

describe('a wizard value inside a converter mapping is a static value', () => {
  each((t) => {
    for (const p of placements(t)) {
      const n = t.nodes.find((n) => n.id === p.nodeId)
      if (n?.type !== 'converter' || !p.objectPath.startsWith('mappings.')) continue
      const m = at(n.config, p.objectPath) as Mapping | undefined
      expect(m?.type, `${t.id}: field "${p.f.label}" writes into a ${m?.type} mapping on ${p.nodeId}, which ignores "value"`).toBe('static')
      expect(p.key, `${t.id}: field "${p.f.label}" sets "${p.key}" on a static mapping`).toBe('value')
    }
  })
})

describe('a copy of a wizard value is a second place, not the same one', () => {
  // A suffix on a secret would store a credential nobody issued, and on a
  // number it would turn the number into text the connector refuses. A copy
  // onto the field's own place would be overwritten with the suffix.
  each((t) => {
    for (const f of t.fields) {
      for (const c of f.copies ?? []) {
        expect(c.nodeId === f.nodeId && c.objectPath === f.objectPath, `${t.id}: field "${f.label}" copies onto itself`).toBe(false)
        if (c.suffix === undefined) continue
        expect(c.suffix, `${t.id}: field "${f.label}" has an empty suffix`).not.toBe('')
        expect(Boolean(f.secret || f.numeric), `${t.id}: field "${f.label}" puts a suffix on a secret or numeric value`).toBe(false)
      }
    }
  })
})

describe('the retail templates deploy the mapping the Go tests check', () => {
  // src/cmd/data-converter/template_mapping_test.go runs the real converter
  // with these files on Sitoo and BC fixtures (and retailhero_template_test.go
  // on Retailhero's Bifrost catalogue fixtures). A mapping changed here but not
  // there would ship untested.
  const goTestdata: Record<string, unknown> = {
    'sitoo-to-business-central': sitooToBusinessCentral,
    'business-central-to-sitoo': businessCentralToSitoo,
    'retailhero-to-bifrost': retailheroToBifrost,
  }
  for (const [id, want] of Object.entries(goTestdata)) {
    it(id, () => {
      const t = TEMPLATES.find((t) => t.id === id)
      expect(t, `template ${id} is not in the catalog`).toBeDefined()
      const conv = t!.nodes.filter((n) => n.type === 'converter')
      expect(conv).toHaveLength(1)
      expect(conv[0].config).toEqual(want)
    })
  }
})

describe('the retail templates', () => {
  it('both directions are in the gallery and say they are beta', () => {
    for (const id of ['sitoo-to-business-central', 'business-central-to-sitoo']) {
      const t = TEMPLATES.find((t) => t.id === id)
      expect(t, id).toBeDefined()
      expect(t!.summary).toMatch(/^Beta: verify the mapping/)
    }
  })

  it('a BC destination skips sales invoices it already has', () => {
    // The Sitoo source re-reads every receipt on each poll and split_records
    // republishes a whole page on redelivery: without this BC gets duplicates.
    const dst = TEMPLATES.find((t) => t.id === 'sitoo-to-business-central')!.nodes.find((n) => n.id === 'dst')!
    expect((dst.config.business_central as Record<string, unknown>).dedupe_fields).toEqual(['externalDocumentNumber'])
  })
})

describe('Bifrost sales → Retailhero (#817)', () => {
  const t = () => TEMPLATES.find((t) => t.id === 'bifrost-sales-to-retailhero')!
  const node = (id: string) => t().nodes.find((n) => n.id === id)!

  it('deploys the converters and filters the Go tests check', () => {
    // src/cmd/data-converter/bifrost_sales_test.go and
    // src/cmd/data-filter/bifrost_sales_test.go read these files.
    expect(node('conv').config).toEqual(bifrostSalesConverter)
    expect(node('flt').config).toEqual(bifrostSalesFilter)
    expect(node('conv-z').config).toEqual(bifrostDayCloseConverter)
    expect(node('flt-z').config).toEqual(bifrostDayCloseFilter)
  })

  it('runs source, filter, converter, destination for sales, and a branch of its own for the day close (#880)', () => {
    expect(t().nodes.map((n) => `${n.id}:${n.type}`)).toEqual([
      'src:consumer', 'flt:filter', 'conv:converter', 'dst:producer',
      'flt-z:filter', 'conv-z:converter', 'dst-z:producer',
    ])
    expect(t().edges).toEqual([
      { source: 'src', target: 'flt' },
      { source: 'flt', target: 'conv' },
      { source: 'conv', target: 'dst' },
      { source: 'src', target: 'flt-z' },
      { source: 'flt-z', target: 'conv-z' },
      { source: 'conv-z', target: 'dst-z' },
    ])
  })

  it('forwards only a till day close on the day-close branch', () => {
    const rules = node('flt-z').config.rules as { field: string; operator: string; value: string }[]
    expect(rules).toEqual([
      { field: 'event_type', operator: 'equals', value: 'basket.day-closed' },
      { field: 'source.kind', operator: 'equals', value: 'pos' },
      { field: 'event_id', operator: 'is_not_empty', value: '' },
    ])
    expect(node('flt-z').config.logic).toBe('and')
  })

  it('sends a day close as bifrost-day-close-<event_id> at its Z number, which it requires', () => {
    const entries = (node('conv-z').config.mappings as Mapping[]).find((m) => m.type === 'each')!
    const ms = entries.mappings as { target?: string; type?: string; source?: string; expression?: string; required?: boolean }[]
    expect(ms.find((m) => m.target === 'operationId')).toMatchObject({ type: 'template', expression: 'bifrost-day-close-{event_id}' })
    expect(ms.find((m) => m.target === 'journalPosition')).toEqual({ type: 'to_string', source: 'data.z_number', target: 'journalPosition', required: true })
  })

  it('writes the journal ID with -Z onto the day-close journal, and asks for nothing new', () => {
    expect(t().fields.map((f) => f.label)).toEqual(['Retailhero journal ID', 'Retailhero intake URL', 'Retailhero intake credential'])
    const f = t().fields.find((f) => f.label === 'Retailhero journal ID')!
    expect(f.copies).toEqual([{ nodeId: 'conv-z', objectPath: 'mappings.3', suffix: '-Z' }])
    const m = at(node('conv-z').config, 'mappings.3') as { type?: string; target?: string; value?: unknown }
    expect(m).toMatchObject({ type: 'static', target: 'journalId', value: '' })
  })

  it('sends day closes to the same intake with the same credential', () => {
    expect(node('dst-z').config).toEqual(node('dst').config)
    for (const key of ['url', 'token']) {
      const f = t().fields.find((f) => f.nodeId === 'dst' && f.key === key)!
      expect(f.copies, key).toEqual([{ nodeId: 'dst-z', objectPath: 'http' }])
    }
  })

  it('takes what Basket publishes into the pipeline and posts JSON over HTTP', () => {
    // Basket writes finished envelopes into VRSKY_DATA itself (Bifrost ADR
    // 0002). A NATS source would read Basket's envelope as a body and wrap it
    // in a second one, so the filter would never see the event.
    expect(node('src').config).toEqual({ type: 'direct' })
    expect(node('dst').config).toMatchObject({ type: 'http', http: { method: 'POST', headers: { 'Content-Type': 'application/json' } } })
    expect(t().edges.filter((e) => e.source === 'src').map((e) => e.target)).toEqual(['flt', 'flt-z'])
  })

  it("tells the user to give Basket the connection id and this workspace's id", () => {
    const setup = t().directSource?.publisherSetup ?? ''
    expect(setup).toContain('BASKET_VRSKY_INTEGRATION_ID')
    expect(setup).toMatch(/tenant must be this workspace's id/)
  })

  it('forwards only till sales and returns, because Retailhero refuses a batch on any other event type', () => {
    const rules = (node('flt').config.rules as { field: string; operator: string; value: string }[])
    expect(rules).toContainEqual({ field: 'event_type', operator: 'in', value: 'basket.sale-recorded,basket.return-recorded' })
    expect(rules).toContainEqual({ field: 'source.kind', operator: 'equals', value: 'pos' })
    expect(rules).toContainEqual({ field: 'event_id', operator: 'is_not_empty', value: '' })
    expect(node('flt').config.logic).toBe('and')
  })

  it('derives the operation ID from the event type, the Basket event ID and revision 1, with no random part', () => {
    const entries = (node('conv').config.mappings as Mapping[]).find((m) => m.type === 'each')!
    const op = (entries.mappings as { target?: string; type?: string; required?: boolean; values?: Record<string, string> }[])
      .find((m) => m.target === 'operationId')!
    expect(op.type).toBe('lookup')
    expect(op.required).toBe(true)
    expect(op.values).toEqual({
      'basket.sale-recorded': 'bifrost-sale-{event_id}-r1',
      'basket.return-recorded': 'bifrost-return-{event_id}-r1',
    })
  })

  it('sends the till journal_sequence as journalPosition, and requires it (#851)', () => {
    const entries = (node('conv').config.mappings as Mapping[]).find((m) => m.type === 'each')!
    const jp = (entries.mappings as { target?: string; type?: string; source?: string; required?: boolean }[])
      .find((m) => m.target === 'journalPosition')!
    expect(jp).toEqual({ type: 'to_string', source: 'data.journal_sequence', target: 'journalPosition', required: true })
  })

  it('asks for the journal ID on the static journalId mapping, never ships one', () => {
    const f = t().fields.find((f) => f.label === 'Retailhero journal ID')!
    expect(f.nodeId).toBe('conv')
    const m = at(node('conv').config, f.objectPath) as { target?: string; value?: unknown }
    expect(m.target).toBe('journalId')
    expect(m.value).toBe('')
  })

  it('ships no Authorization header, because a bearer in a header would be stored in plain text', () => {
    // The intake credential goes through auth_type bearer instead (below).
    const headers = (node('dst').config.http as { headers: Record<string, string> }).headers
    expect(Object.keys(headers).map((k) => k.toLowerCase())).not.toContain('authorization')
  })

  it('sends the intake credential as a bearer token from a stored secret (#850)', () => {
    const http = node('dst').config.http as Record<string, unknown>
    expect(http.auth_type).toBe('bearer')
    expect(http.token).toBe('')
    const f = t().fields.find((f) => f.nodeId === 'dst' && f.key === 'token')!
    expect(f.objectPath).toBe('http')
    expect(f.secret).toBe(true)
    // Minted into http.token_secret_id on deploy, which the producer reads.
    expect(SECRET_FIELDS.has('token')).toBe(true)
  })

  it('says it is beta', () => {
    expect(t().summary).toMatch(/^Beta:/)
  })
})

describe('the Retailhero → Bifrost template', () => {
  const t = () => TEMPLATES.find((t) => t.id === 'retailhero-to-bifrost')!

  it('says it is beta and why', () => {
    expect(t().summary).toMatch(/^Beta:/)
  })

  it('sends a delta, because a Retailhero batch is not the whole catalogue', () => {
    const dst = t().nodes.find((n) => n.id === 'dst')!
    expect((dst.config.bifrost_catalogue as Record<string, unknown>).mode).toBe('delta')
  })

  it("binds Retailhero's partner durable for the batch event, one batch at a time", () => {
    const nats = t().nodes.find((n) => n.id === 'src')!.config.nats as Record<string, unknown>
    // Retailhero's operator creates the durable; the partner account imports
    // the JetStream API under JS.RH.API (#859).
    expect(nats).toMatchObject({ auth_type: 'nkey', api_prefix: 'JS.RH.API', create_durable: false, stream: 'RH_EVT_V1_POS_PUBLICATION' })
    // One batch forwarded and acked before the next is fetched: a later batch
    // that overtook an earlier one would make Bifrost refuse the earlier one
    // with 409, and its rows would be lost.
    expect(nats.batch_size).toBe(1)
    expect(t().fields.map((f) => f.key)).toEqual(expect.arrayContaining(['nkey_seed', 'inbox_prefix', 'durable', 'filter_subject']))
    expect(t().fields.find((f) => f.key === 'nkey_seed')?.secret).toBe(true)
  })

  it("numbers each import with Retailhero's fact.sequence, never a timestamp", () => {
    const conv = t().nodes.find((n) => n.id === 'conv')!
    const top = conv.config.mappings as { type: string; source?: string; target?: string; required?: boolean }[]
    expect(top.find((m) => m.target === 'sequence')).toEqual({ type: 'rename', source: 'fact.sequence', target: 'sequence', required: true })
    expect(top.find((m) => m.type === 'each')?.source).toBe('fact.rows')
    expect(JSON.stringify(conv.config)).not.toContain('recordedAt')
  })

  it('never turns a price into a number', () => {
    // to_number goes through a float; Bifrost takes the price as a string.
    const conv = t().nodes.find((n) => n.id === 'conv')!
    const types = allMappings(conv.config.mappings as Mapping[]).map((m) => m.type)
    expect(types).not.toContain('to_number')
  })

  it('asks for the server as a one-entry list', () => {
    const src = t().nodes.find((n) => n.id === 'src')!
    expect((src.config.nats as Record<string, unknown>).servers).toEqual([''])
    expect(t().fields.find((f) => f.key === '0')?.objectPath).toBe('nats.servers')
  })
})

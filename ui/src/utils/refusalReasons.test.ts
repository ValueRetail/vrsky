import { describe, it, expect } from 'vitest'
import { VRSkyAPIError } from '@/services/api'
import { MAX_REASONS, refusalMessage, refusalReasons } from './refusalReasons'

// What apiClient rejects with for the API's 400 answer: the body's own
// `details` ends up at details.details.
const refused = (code: string, message: string, errors: unknown) =>
  new VRSkyAPIError(message, code, { status: 400, error: code, message, details: { errors } })

describe('refusalReasons / refusalMessage (#964)', () => {
  it('a refused start (400 NodeConfigError) lists both reasons', () => {
    const err = refused('NodeConfigError', 'pipeline is not fully configured', [
      'node in-1: no http type selected',
      'node out-2 (file): path is required',
    ])
    expect(refusalReasons(err)).toEqual(['node in-1: no http type selected', 'node out-2 (file): path is required'])
    expect(refusalMessage(err)).toBe(
      'pipeline is not fully configured:\n• node in-1: no http type selected\n• node out-2 (file): path is required',
    )
  })

  it('a refused save (400 DAGValidationError) lists each reason', () => {
    const err = refused('DAGValidationError', 'pipeline validation failed', [
      "consumer node 'a' is isolated: no outgoing edges to other nodes",
      "orphaned node 'b': not on path from consumer to producer",
    ])
    const msg = refusalMessage(err)
    expect(msg).toContain('pipeline validation failed')
    expect(msg).toContain("• consumer node 'a' is isolated")
    expect(msg).toContain("• orphaned node 'b'")
  })

  it('reads the list from a raw axios error and from details passed directly', () => {
    const raw = { message: 'x', response: { data: { details: { errors: ['r1'] } } } }
    expect(refusalReasons(raw)).toEqual(['r1'])
    expect(refusalReasons({ code: 'C', message: 'x', details: { errors: ['r2'] } })).toEqual(['r2'])
  })

  it('names nodes instead of showing ids, in every form the server writes them', () => {
    const err = refused('NodeConfigError', 'pipeline is not fully configured', [
      'node input-17.5: no type selected',
      "orphaned node 'filter-9': not on path",
      'node input-17.5-b (http): url is required',
      'node unknown-1: missing',
    ])
    const names = { 'input-17.5': 'Webhook in', 'filter-9': 'Filter 1', 'input-17.5-b': 'Other' }
    expect(refusalReasons(err, names)).toEqual([
      'node Webhook in: no type selected',
      "orphaned node 'Filter 1': not on path",
      'node Other (http): url is required',
      'node unknown-1: missing',
    ])
    expect(refusalReasons(err, new Map(Object.entries(names)))[0]).toBe('node Webhook in: no type selected')
  })

  it('caps a long list and says how many were left out', () => {
    const errors = Array.from({ length: MAX_REASONS + 3 }, (_, i) => `node n${i}: bad`)
    const msg = refusalMessage(refused('NodeConfigError', 'not configured', errors))
    expect(msg.split('\n')).toHaveLength(1 + MAX_REASONS + 1)
    expect(msg).toContain('…and 3 more')
    expect(msg).not.toContain(`node n${MAX_REASONS}:`)
  })

  it('accepts objects, drops duplicates and blanks, and cuts very long text', () => {
    const err = refused('X', 'm', [{ message: 'from object' }, { reason: 'from reason' }, 'dup', 'dup', '  ', '', 7, null, { a: 1 }, 'z'.repeat(1000)])
    const out = refusalReasons(err)
    expect(out.slice(0, 3)).toEqual(['from object', 'from reason', 'dup'])
    expect(out).toHaveLength(4)
    expect(out[3].length).toBeLessThan(400)
  })

  it('an error without details reads as it did before', () => {
    expect(refusalMessage(new VRSkyAPIError('quota reached', 'HTTP_409'))).toBe('quota reached')
    expect(refusalMessage(new Error('plain'))).toBe('plain')
    expect(refusalMessage('boom')).toBe('boom')
    expect(refusalMessage(undefined)).toBe('An unknown error occurred')
  })

  it.each([
    ['errors is a string', { details: { details: { errors: 'nope' } } }],
    ['errors is an object', { details: { details: { errors: { a: 1 } } } }],
    ['details is a string', { details: 'x' }],
    ['details.details is null', { details: { details: null } }],
    ['response is null', { response: null }],
    ['an empty list', { details: { details: { errors: [] } } }],
    ['null', null],
    ['a number', 42],
  ])('malformed details do not crash: %s', (_n, err) => {
    expect(refusalReasons(err)).toEqual([])
    expect(() => refusalMessage(err)).not.toThrow()
  })

  it('keeps server text as plain text (no markup interpretation)', () => {
    const err = refused('X', 'm', ['node a: <img src=x onerror=alert(1)>'])
    expect(refusalReasons(err)).toEqual(['node a: <img src=x onerror=alert(1)>'])
  })

  it('names nodes in one pass: a name equal to another node\'s id is not replaced again', () => {
    const err = refused('NodeConfigError', 'm', ['node n1: bad', 'node n2: worse'])
    expect(refusalReasons(err, { n1: 'n2', n2: 'Output' })).toEqual(['node n2: bad', 'node Output: worse'])
  })

  it('replaces an id only where it is written as a node reference', () => {
    const err = refused('NodeConfigError', 'm', [
      'node file: no type selected',
      'node x (file): file output path is required',
      "orphaned node 'file': not on path",
      'the file could not be read',
    ])
    expect(refusalReasons(err, { file: 'Output', x: 'X' })).toEqual([
      'node Output: no type selected',
      'node X (file): file output path is required',
      "orphaned node 'Output': not on path",
      'the file could not be read',
    ])
  })

  it('dedupes the server text before naming: two nodes with one name stay two reasons', () => {
    const err = refused('NodeConfigError', 'm', ['node a: bad', 'node b: bad', 'node a: bad'])
    expect(refusalReasons(err, { a: 'Output', b: 'Output' })).toEqual(['node Output: bad', 'node Output: bad'])
  })

  describe('the other id formats the server writes', () => {
    const names = { a: 'Input 1', b: 'Filter', c: 'Out', m: 'Merge', f1: 'Feed 1', f2: 'Feed 2' }
    const name = (text: string) => refusalReasons(refused('DAGValidationError', 'm', [text]), names)[0]

    it('orphaned nodes [a b c]', () => {
      expect(name('orphaned nodes [a b c]: not on path from consumer to producer')).toBe(
        'orphaned nodes [Input 1 Filter Out]: not on path from consumer to producer',
      )
    })

    it('the pipeline has N destination nodes (a, b)', () => {
      expect(
        name('the pipeline has 2 sitoo destination nodes (a, b); it can have one. Keep one and give the others a pipeline each'),
      ).toBe('the pipeline has 2 sitoo destination nodes (Input 1, Filter); it can have one. Keep one and give the others a pipeline each')
    })

    it('a destination node fed through more than one branch', () => {
      expect(
        name(
          'the sitoo destination node c is fed through more than one branch (m takes from f1, f2; b takes from a); it can be fed through one, or it writes a record once per branch. Keep one branch, or give each branch a pipeline of its own',
        ),
      ).toBe(
        'the sitoo destination node Out is fed through more than one branch (Merge takes from Feed 1, Feed 2; Filter takes from Input 1); it can be fed through one, or it writes a record once per branch. Keep one branch, or give each branch a pipeline of its own',
      )
    })

    it('ordinary text in brackets is not touched', () => {
      for (const text of ['value is [a b c] here', 'see (a, b); then', 'the list (a takes from b) is odd', 'orphaned thing [a b]']) {
        expect(name(text)).toBe(text)
      }
    })
  })
})

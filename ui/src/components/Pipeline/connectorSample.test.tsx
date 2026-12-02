/**
 * The builder's Test Connection, sample-data and Test Transform calls go
 * through the management API (#753). The workers answer only the API now, so a
 * fetch at http://localhost:<worker-port> would fail everywhere but in compose.
 */

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { useState } from 'react'
import { render, screen, fireEvent } from '@testing-library/react'

const post = vi.fn()
vi.mock('../../services/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('../../services/api')>()
  return { ...real, default: { post: (...a: unknown[]) => post(...a), get: vi.fn() } }
})

import { VRSkyAPIError } from '../../services/api'
import { fetchConnectorSample, previewConversion, testDraftConnection } from './connectorSample'
import { DatabaseConsumerConfig, DatabaseProducerConfig } from './DatabaseConfigEditors'

beforeEach(() => {
  post.mockReset()
})

describe('connectorSample helpers', () => {
  it('posts a sample request to the API for the source type', async () => {
    post.mockResolvedValue({ data: { ok: true, data: [{ a: 1 }] } })
    const out = await fetchConnectorSample('kafka', { brokers: 'b:9092', topic: 't' })
    expect(post).toHaveBeenCalledWith('/api/v1/connector-sample/kafka', { brokers: 'b:9092', topic: 't' })
    expect(out).toEqual({ ok: true, data: [{ a: 1 }] })
  })

  it("returns a connector's own refusal as {ok:false,error}", async () => {
    post.mockRejectedValue(new VRSkyAPIError('HTTP Error 400', 'host required', { status: 400, ok: false, error: 'host required' }))
    expect(await fetchConnectorSample('database', { host: '' })).toEqual({ ok: false, error: 'host required' })
  })

  it("returns the API's message when the API refuses", async () => {
    post.mockRejectedValue(new VRSkyAPIError('url points at a private address', 'InvalidConfig', { status: 400 }))
    expect(await fetchConnectorSample('api', { base_url: 'http://10.0.0.1' }))
      .toEqual({ ok: false, error: 'url points at a private address' })
  })

  it('never throws on a transport failure', async () => {
    post.mockRejectedValue(new Error('boom'))
    expect(await testDraftConnection({ type: 'sftp' }, 'consumer')).toEqual({ ok: false, error: 'boom' })
  })

  it('tests a draft with its role', async () => {
    post.mockResolvedValue({ data: { ok: true, tables: ['t'] } })
    await testDraftConnection({ type: 'database', database: { host: 'h' } }, 'producer')
    expect(post).toHaveBeenCalledWith('/api/v1/connections/test', { type: 'database', database: { host: 'h' }, role: 'producer' })
  })

  it('sends the converter preview to the API', async () => {
    post.mockResolvedValue({ data: { result_text: 'x' } })
    expect(await previewConversion({ mappings: [] })).toEqual({ result_text: 'x' })
    expect(post).toHaveBeenCalledWith('/api/v1/converter-preview', { mappings: [] })
  })
})

const db = { host: 'db.example.com', port: 5432, user: 'u', password: 'p', database: 'shop', table: 'orders' }

// Renders an editor the way PropertyEditor does: the host owns the config.
function mount(role: 'consumer' | 'producer') {
  function Host() {
    const [config, setConfig] = useState<Record<string, unknown>>({ type: 'database', database: db })
    return role === 'consumer'
      ? <DatabaseConsumerConfig config={config} setConfig={setConfig} />
      : <DatabaseProducerConfig config={config} setConfig={setConfig} />
  }
  render(<Host />)
}

describe('database editors call the API, not a worker port', () => {
  it('source: Test Connection goes to /api/v1/connections/test as a consumer and offers the tables', async () => {
    post.mockResolvedValue({ data: { ok: true, tables: ['orders', 'customers'] } })
    mount('consumer')
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }))
    await screen.findByText('Connected!')
    expect(post).toHaveBeenCalledTimes(1)
    expect(post).toHaveBeenCalledWith('/api/v1/connections/test', {
      type: 'database', role: 'consumer',
      database: { host: 'db.example.com', port: 5432, user: 'u', password: 'p', database: 'shop', table: 'orders' },
    })
    expect(screen.getByText('Tables: orders, customers')).toBeTruthy()
    // The table list becomes a picker.
    expect(screen.getByRole('option', { name: 'customers' })).toBeTruthy()
  })

  it('source: a connector refusal is shown', async () => {
    post.mockRejectedValue(new VRSkyAPIError('HTTP Error 400', 'host required', { status: 400, ok: false, error: 'host required' }))
    mount('consumer')
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }))
    await screen.findByText('host required')
  })

  it('destination: Test Connection goes to the API as a producer and shows its error', async () => {
    post.mockResolvedValue({ data: { ok: false, error: 'password authentication failed' } })
    mount('producer')
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }))
    await screen.findByText('password authentication failed')
    expect(post).toHaveBeenCalledWith('/api/v1/connections/test', {
      type: 'database', role: 'producer',
      database: { host: 'db.example.com', port: 5432, user: 'u', password: 'p', database: 'shop' },
    })
  })
})

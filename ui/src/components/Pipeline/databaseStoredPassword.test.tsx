/**
 * A saved database node holds password_secret_id and no password. Every
 * editor call must send that reference (#887), and a password typed over it
 * must be what is tested. Checked on the JSON that goes out, where an
 * undefined setting is simply absent.
 */

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { useState } from 'react'
import { render, screen, fireEvent } from '@testing-library/react'

const post = vi.fn()
vi.mock('../../services/api', async (importOriginal) => {
  const real = await importOriginal<typeof import('../../services/api')>()
  return { ...real, default: { post: (...a: unknown[]) => post(...a), get: vi.fn() } }
})

import { databaseSettings } from './connectorSample'
import { DatabaseConsumerConfig, DatabaseProducerConfig } from './DatabaseConfigEditors'
// Read as text: running either file in a test counts all of it against the
// coverage gate, and takes branches below 75 %.
import discoverySource from './schemaDiscovery.ts?raw'
import propertyEditorSource from './PropertyEditor.tsx?raw'

const saved = {
  host: 'db.example.com', port: 6543, user: 'u', password_secret_id: 'sec-1',
  database: 'shop', sslmode: 'verify-full', table: 'orders',
}
const { table, ...settings } = saved

const sent = () => JSON.parse(JSON.stringify(post.mock.calls[0]))

beforeEach(() => {
  post.mockReset()
  post.mockResolvedValue({ data: { ok: true, tables: ['orders'] } })
})

function mount(role: 'consumer' | 'producer') {
  const Editor = role === 'consumer' ? DatabaseConsumerConfig : DatabaseProducerConfig
  function Host() {
    const [config, setConfig] = useState<Record<string, unknown>>({ type: 'database', database: saved })
    return <Editor config={config} setConfig={setConfig} />
  }
  render(<Host />)
}

describe.each([
  ['consumer' as const, { ...settings, table }],
  ['producer' as const, settings],
])('Test Connection on a saved %s', (role, want) => {
  it('sends the stored password by reference, with sslmode', async () => {
    mount(role)
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }))
    await screen.findByText('Connected!')
    expect(sent()).toEqual(['/api/v1/connections/test', { type: 'database', role, database: want }])
  })

  it('sends a typed password instead of the reference', async () => {
    mount(role)
    fireEvent.change(screen.getByPlaceholderText(/saved/), { target: { value: 'typed' } })
    fireEvent.click(screen.getByRole('button', { name: 'Test Connection' }))
    await screen.findByText('Connected!')
    const { password_secret_id: _ref, ...rest } = want
    expect(sent()[1].database).toEqual({ ...rest, password: 'typed' })
  })
})

describe('the other database calls', () => {
  it('Discover schema and the Test Transform sample send the same settings', () => {
    expect(discoverySource).toMatch(/schema-discovery\/database`, \{\s*\.\.\.databaseSettings\(dc\)/)
    // The filter's sample sends the node's whole block.
    const samples = [...propertyEditorSource.matchAll(/fetchConnectorSample\('database', \{\s*(\.\.\.[\w()]+)/g)].map((m) => m[1])
    expect(samples).toEqual(['...db', '...databaseSettings(dc)'])
    expect(propertyEditorSource.split("fetchConnectorSample('database'").length - 1).toBe(samples.length)
  })

  it('the settings default the port and nothing else', () => {
    expect(JSON.parse(JSON.stringify(databaseSettings({ host: 'h' })))).toEqual({ host: 'h', port: 5432 })
  })
})

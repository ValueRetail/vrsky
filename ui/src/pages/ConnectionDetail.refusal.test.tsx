/**
 * What the connection detail page shows when the API refuses to start or
 * clone (create) a connection: each reason from details.errors (#964).
 * Only the HTTP client is mocked.
 */

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { MemoryRouter, Routes, Route } from 'react-router-dom'

vi.mock(import('@/services/api'), async (importOriginal) => ({
  ...(await importOriginal()),
  default: { get: vi.fn(), post: vi.fn(), put: vi.fn(), delete: vi.fn() } as never,
}))
vi.mock('@/hooks/useMetrics', () => ({
  useMetrics: () => ({ metrics: null, isConnected: false, error: null, history: [] }),
}))
vi.mock('@/components/TestData/TestMessageForm', () => ({ TestMessageForm: () => null }))

import apiClient, { VRSkyAPIError } from '@/services/api'
import { useUIStore } from '@/store/uiStore'
import ConnectionDetail from './ConnectionDetail'

const get = vi.mocked(apiClient.get)
const post = vi.mocked(apiClient.post)

const stopped = {
  id: 'conn-1',
  tenant_id: 't',
  name: 'Orders',
  status: 'stopped',
  nodes: [{ id: 'n1', type: 'consumer', config: {}, enabled: true }],
  edges: [],
  created_at: '2026-10-20T09:22:54Z',
  updated_at: '2026-10-28T13:26:01Z',
}

const refused = (code: string, message: string) =>
  new VRSkyAPIError(message, code, {
    status: 400,
    details: { errors: ['node n1: no type selected', 'node n2 (file): path is required'] },
  })

const last = () => useUIStore.getState().notifications.at(-1)

beforeEach(() => {
  get.mockReset()
  post.mockReset()
  get.mockResolvedValue({ data: { data: stopped } } as never)
  useUIStore.setState(useUIStore.getInitialState(), true)
})

const show = async () => {
  render(
    <MemoryRouter initialEntries={['/connections/conn-1']}>
      <Routes>
        <Route path="/connections/:id" element={<ConnectionDetail />} />
      </Routes>
    </MemoryRouter>,
  )
  await screen.findByText('Orders')
}

describe('ConnectionDetail: refused start and clone (#964)', () => {
  it('Start shows both reasons of a 400 NodeConfigError', async () => {
    await show()
    post.mockRejectedValueOnce(refused('NodeConfigError', 'pipeline is not fully configured'))
    fireEvent.click(screen.getByRole('button', { name: 'Start Connection' }))
    await waitFor(() => expect(last()).toMatchObject({ type: 'error' }))
    expect(last()?.message).toBe(
      'pipeline is not fully configured:\n• node n1: no type selected\n• node n2 (file): path is required',
    )
  })

  it('Clone shows both reasons of a 400 DAGValidationError', async () => {
    await show()
    post.mockRejectedValueOnce(refused('DAGValidationError', 'pipeline validation failed'))
    fireEvent.click(screen.getByRole('button', { name: 'Clone' }))
    await waitFor(() => expect(last()).toMatchObject({ type: 'error' }))
    expect(last()?.message).toBe(
      'pipeline validation failed:\n• node n1: no type selected\n• node n2 (file): path is required',
    )
  })

  it('without details the message is the API message, as before', async () => {
    await show()
    post.mockRejectedValueOnce(new VRSkyAPIError('pipeline is not fully configured', 'NodeConfigError'))
    fireEvent.click(screen.getByRole('button', { name: 'Start Connection' }))
    await waitFor(() => expect(last()?.message).toBe('pipeline is not fully configured'))
  })
})

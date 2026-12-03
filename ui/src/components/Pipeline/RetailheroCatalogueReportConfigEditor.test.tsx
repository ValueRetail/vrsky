/**
 * The Retailhero catalogue report destination block (#898). These check it
 * stores what the connector reads (config.retailhero_catalogue_report) and
 * keeps the credential as a field the deploy step mints into a secret.
 */

import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import { useState } from 'react'

vi.mock('../../services/api', () => ({ default: { post: vi.fn() } }))

import RetailheroCatalogueReportConfigEditor from './RetailheroCatalogueReportConfigEditor'
import { SECRET_FIELDS } from '../../utils/secrets'

function renderEditor(block: Record<string, unknown> = {}) {
  const onChange = vi.fn()
  function Host() {
    const [config, setConfig] = useState<Record<string, unknown>>({
      type: 'retailhero_catalogue_report',
      retailhero_catalogue_report: block,
    })
    return <RetailheroCatalogueReportConfigEditor config={config} setConfig={(c) => { setConfig(c); onChange(c) }} />
  }
  render(<Host />)
  const last = () => onChange.mock.calls.at(-1)?.[0] as Record<string, unknown>
  return { last }
}

describe('RetailheroCatalogueReportConfigEditor', () => {
  it('stores the URL and the store id as the connector reads them', () => {
    const { last } = renderEditor()
    fireEvent.change(screen.getByLabelText(/report intake url/i), {
      target: { value: 'https://rh.example.com/api/v1/pos-publication/catalogue-reports' },
    })
    fireEvent.change(screen.getByLabelText(/store id/i), { target: { value: 'D1-store-5' } })
    expect(last().type).toBe('retailhero_catalogue_report')
    expect(last().retailhero_catalogue_report).toMatchObject({
      url: 'https://rh.example.com/api/v1/pos-publication/catalogue-reports',
      store_id: 'D1-store-5',
    })
  })

  it('keeps settings already there when one changes', () => {
    const { last } = renderEditor({ url: 'https://rh.example.com/r', token_secret_id: 's1' })
    fireEvent.change(screen.getByLabelText(/store id/i), { target: { value: 'S-2' } })
    expect(last().retailhero_catalogue_report).toEqual({ url: 'https://rh.example.com/r', token_secret_id: 's1', store_id: 'S-2' })
  })

  it('keeps the credential under a field the deploy step turns into a secret', () => {
    expect(SECRET_FIELDS.has('token')).toBe(true)
    renderEditor({ token_secret_id: '00000000-0000-0000-0000-000000000001' })
    expect(screen.getByText(/retailhero credential/i)).toBeTruthy()
  })
})

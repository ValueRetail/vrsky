/**
 * The webhook source's signature block. On the hosted service the management
 * API refuses a webhook client CA until its mTLS edge is rolled out (#839), so
 * the panel points to the signature instead, with or without one set.
 */

import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'

vi.mock('../../services/api', () => ({ default: { post: vi.fn() } }))

import WebhookSignatureConfig from './WebhookSignatureConfig'

const note = /client certificates \(mutual tls\) for webhooks are not available on the hosted service yet\. use an hmac signature instead/i

describe('WebhookSignatureConfig', () => {
  it('says client certificates are not available yet when no signature is set', () => {
    render(<WebhookSignatureConfig http={{}} onChange={vi.fn()} />)
    expect(screen.getByText(note)).toBeInTheDocument()
  })

  it('keeps the note when a signature is set', () => {
    render(
      <WebhookSignatureConfig
        http={{ signature: { header: 'X-Hub-Signature-256', algorithm: 'hmac-sha256', encoding: 'hex', prefix: 'sha256=' } }}
        onChange={vi.fn()}
      />,
    )
    expect(screen.getByText(note)).toBeInTheDocument()
  })

  it('stores the chosen provider preset under http.signature', () => {
    const onChange = vi.fn()
    render(<WebhookSignatureConfig http={{ other: 1 }} onChange={onChange} />)
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'GitHub' } })
    expect(onChange).toHaveBeenCalledWith({
      other: 1,
      signature: { header: 'X-Hub-Signature-256', algorithm: 'hmac-sha256', encoding: 'hex', prefix: 'sha256=', secret_id: undefined },
    })
  })
})

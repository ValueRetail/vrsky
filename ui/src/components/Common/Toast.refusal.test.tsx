/**
 * A toast that lists refusal reasons stays until dismissed; a plain one
 * goes after its usual 5 seconds (#964).
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, act } from '@testing-library/react'
import Toast from './Toast'
import { useUIStore } from '../../store/uiStore'
import { refusalMessage } from '../../utils/refusalReasons'

const withReasons = refusalMessage({
  message: 'pipeline is not fully configured',
  code: 'NodeConfigError',
  details: { details: { errors: ['node a: bad', 'node b: worse'] } },
})

beforeEach(() => {
  vi.useFakeTimers()
  useUIStore.setState(useUIStore.getInitialState(), true)
})
afterEach(() => vi.useRealTimers())

describe('Toast with refusal reasons', () => {
  it('is still there after 30 s and goes on dismiss', () => {
    render(<Toast />)
    act(() => {
      useUIStore.getState().showErrorNotification('Error', withReasons)
    })
    act(() => {
      vi.advanceTimersByTime(30_000)
    })
    expect(screen.getByText(/• node b: worse/)).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Dismiss notification' }))
    expect(screen.queryByText(/• node b: worse/)).not.toBeInTheDocument()
  })

  it('a message without reasons still goes after 5 s', () => {
    render(<Toast />)
    act(() => {
      useUIStore.getState().showErrorNotification('Error', 'quota reached')
    })
    expect(screen.getByText('quota reached')).toBeInTheDocument()
    act(() => {
      vi.advanceTimersByTime(5_001)
    })
    expect(screen.queryByText('quota reached')).not.toBeInTheDocument()
  })

  it('an explicit duration is kept', () => {
    render(<Toast />)
    act(() => {
      useUIStore.getState().showErrorNotification('Error', withReasons, 1000)
    })
    act(() => {
      vi.advanceTimersByTime(1_001)
    })
    expect(screen.queryByText(/• node b: worse/)).not.toBeInTheDocument()
  })

  it('the same refusal twice gives one toast; two different ones give two', () => {
    const other = refusalMessage({ message: 'validation failed', code: 'X', details: { details: { errors: ['node c: no'] } } })
    act(() => {
      const { showErrorNotification } = useUIStore.getState()
      showErrorNotification('Error', withReasons)
      showErrorNotification('Error', withReasons)
    })
    expect(useUIStore.getState().notifications).toHaveLength(1)
    act(() => {
      useUIStore.getState().showErrorNotification('Error', other)
    })
    expect(useUIStore.getState().notifications).toHaveLength(2)
  })

  it('after a dismiss, the same refusal shows again', () => {
    act(() => {
      useUIStore.getState().showErrorNotification('Error', withReasons)
    })
    act(() => {
      useUIStore.getState().removeNotification(useUIStore.getState().notifications[0].id)
    })
    act(() => {
      useUIStore.getState().showErrorNotification('Error', withReasons)
    })
    expect(useUIStore.getState().notifications).toHaveLength(1)
  })

  it('two identical plain toasts still give two', () => {
    act(() => {
      useUIStore.getState().showErrorNotification('Error', 'quota reached')
      useUIStore.getState().showErrorNotification('Error', 'quota reached')
    })
    expect(useUIStore.getState().notifications).toHaveLength(2)
  })
})

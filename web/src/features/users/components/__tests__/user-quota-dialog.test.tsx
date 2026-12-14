/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createInstance } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import {
  DEFAULT_CURRENCY_CONFIG,
  useSystemConfigStore,
} from '@/stores/system-config-store'

import { UserQuotaDialog } from '../user-quota-dialog'

const i18n = createInstance()
await i18n.init({
  lng: 'en',
  resources: { en: { translation: {} } },
  initAsync: false,
})

function renderDialog(options?: {
  onOpenChange?: (open: boolean) => void
  onSuccess?: () => void
}) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const invalidateSpy = vi.spyOn(client, 'invalidateQueries')
  const onOpenChange = options?.onOpenChange ?? vi.fn()
  const onSuccess = options?.onSuccess ?? vi.fn()
  const result = render(
    <I18nextProvider i18n={i18n}>
      <QueryClientProvider client={client}>
        <UserQuotaDialog
          open
          onOpenChange={onOpenChange}
          userId={42}
          currentQuota={500_000}
          onSuccess={onSuccess}
        />
      </QueryClientProvider>
    </I18nextProvider>
  )
  return { ...result, client, invalidateSpy, onOpenChange, onSuccess }
}

beforeEach(() => {
  useSystemConfigStore
    .getState()
    .setConfig({ currency: { ...DEFAULT_CURRENCY_CONFIG } })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  useSystemConfigStore
    .getState()
    .setConfig({ currency: { ...DEFAULT_CURRENCY_CONFIG } })
})

it('counts added balance toward lottery by default and refreshes lottery queries', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const user = userEvent.setup()
  const { client, invalidateSpy, onOpenChange, onSuccess } = renderDialog()

  const toggle = screen.getByRole('switch', { name: 'Count toward lottery' })
  expect(toggle).toBeChecked()

  await user.type(screen.getByPlaceholderText('Enter amount in USD'), '10')
  await user.click(screen.getByRole('button', { name: 'Confirm' }))

  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/user/manage', {
      id: 42,
      action: 'add_quota',
      mode: 'add',
      value: 5_000_000,
      count_for_lottery: true,
    })
  )
  expect(invalidateSpy).toHaveBeenCalledWith({
    queryKey: ['lottery-activities'],
  })
  expect(invalidateSpy).toHaveBeenCalledWith({
    queryKey: ['lottery-attempt-history'],
  })
  expect(onOpenChange).toHaveBeenCalledWith(false)
  expect(onSuccess).toHaveBeenCalled()
  client.clear()
})

it('allows opting out of lottery counting in add mode', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const user = userEvent.setup()
  const { client, invalidateSpy } = renderDialog()

  const toggle = screen.getByRole('switch', { name: 'Count toward lottery' })
  await user.click(toggle)
  expect(toggle).not.toBeChecked()

  await user.type(screen.getByPlaceholderText('Enter amount in USD'), '10')
  await user.click(screen.getByRole('button', { name: 'Confirm' }))

  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/user/manage', {
      id: 42,
      action: 'add_quota',
      mode: 'add',
      value: 5_000_000,
      count_for_lottery: false,
    })
  )
  expect(invalidateSpy).not.toHaveBeenCalled()
  client.clear()
})

it('hides the lottery toggle and omits count_for_lottery in subtract and override modes', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const user = userEvent.setup()
  const { client } = renderDialog()

  await user.click(screen.getByRole('button', { name: 'Subtract' }))
  expect(
    screen.queryByRole('switch', { name: 'Count toward lottery' })
  ).not.toBeInTheDocument()
  await user.type(screen.getByPlaceholderText('Enter amount in USD'), '1')
  await user.click(screen.getByRole('button', { name: 'Confirm' }))

  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/user/manage', {
      id: 42,
      action: 'add_quota',
      mode: 'subtract',
      value: 500_000,
    })
  )

  await user.click(screen.getByRole('button', { name: 'Override' }))
  expect(
    screen.queryByRole('switch', { name: 'Count toward lottery' })
  ).not.toBeInTheDocument()
  await user.type(screen.getByPlaceholderText('Enter amount in USD'), '2')
  await user.click(screen.getByRole('button', { name: 'Confirm' }))

  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/user/manage', {
      id: 42,
      action: 'add_quota',
      mode: 'override',
      value: 1_000_000,
    })
  )
  client.clear()
})

it('resets the lottery toggle to enabled when canceled', async () => {
  const user = userEvent.setup()
  const { client } = renderDialog()

  const toggle = screen.getByRole('switch', { name: 'Count toward lottery' })
  await user.click(toggle)
  expect(toggle).not.toBeChecked()

  await user.click(screen.getByRole('button', { name: 'Cancel' }))
  expect(
    screen.getByRole('switch', { name: 'Count toward lottery' })
  ).toBeChecked()
  client.clear()
})

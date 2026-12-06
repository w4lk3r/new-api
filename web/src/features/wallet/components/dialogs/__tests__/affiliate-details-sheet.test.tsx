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
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import { afterEach, beforeEach, expect, test } from 'vitest'

import { api } from '@/lib/api'

import { AffiliateDetailsSheet } from '../affiliate-details-sheet'

const originalAdapter = api.defaults.adapter
let client: QueryClient

beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  Object.defineProperty(HTMLElement.prototype, 'getAnimations', {
    configurable: true,
    value: () => [],
  })
})

afterEach(() => {
  cleanup()
  client.clear()
  api.defaults.adapter = originalAdapter
  Reflect.deleteProperty(HTMLElement.prototype, 'getAnimations')
})

test('self referral details use privacy-safe data and paginate without requesting administrator APIs', async () => {
  const requests: string[] = []
  api.defaults.adapter = async (config) => {
    requests.push(config.url ?? '')
    const url = new URL(config.url ?? '', 'http://localhost')
    let items: unknown[]
    if (url.pathname === '/api/user/invited-users') {
      items = [
        {
          invitee: url.searchParams.get('p') === '2' ? 'second***' : 'first***',
          registered_date: '2026-07-01',
        },
      ]
    } else if (url.pathname === '/api/user/invitation-rewards') {
      items = [
        {
          type: 'recharge',
          invitee: 'first***',
          reward_quota: 500000,
          reward_date: '2026-07-02',
        },
      ]
    } else throw new Error(`Unexpected API ${config.url}`)
    return {
      data: { success: true, data: { items, total: 21 } },
      status: 200,
      statusText: 'OK',
      headers: {},
      config,
    }
  }
  render(
    <QueryClientProvider client={client}>
      <AffiliateDetailsSheet open user={null} onOpenChange={() => undefined} />
    </QueryClientProvider>
  )
  expect(await screen.findByText('first***')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Previous page' })).toBeDisabled()
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }))
  expect(await screen.findByText('second***')).toBeVisible()
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Next page' })).toBeDisabled()
  )
  fireEvent.click(screen.getByRole('tab', { name: 'Reward History' }))
  expect(await screen.findByText('Recharge Commission')).toBeVisible()
  expect(screen.getByText('2026-07-02')).toBeVisible()
  expect(
    screen.queryByRole('columnheader', { name: 'Calculation' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('columnheader', { name: 'Recharge Amount' })
  ).not.toBeInTheDocument()
  expect(requests).toContain('/api/user/invited-users?p=2&page_size=20')
})

test('a failed referral lookup can be retried instead of showing an empty ledger', async () => {
  let available = false
  api.defaults.adapter = async (config) => ({
    data:
      !available && config.url?.includes('invited-users')
        ? { success: false, message: 'Lookup unavailable' }
        : { success: true, data: { items: [], total: 0 } },
    status: 200,
    statusText: 'OK',
    headers: {},
    config,
  })
  render(
    <QueryClientProvider client={client}>
      <AffiliateDetailsSheet open user={null} onOpenChange={() => undefined} />
    </QueryClientProvider>
  )
  expect(await screen.findByText('Lookup unavailable')).toBeVisible()
  expect(screen.queryByText('No invited users')).not.toBeInTheDocument()
  available = true
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  expect(await screen.findByText('No invited users')).toBeVisible()
})
